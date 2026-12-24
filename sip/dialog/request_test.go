package dialog_test

import (
	"bytes"
	"net/netip"
	"reflect"
	"testing"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/header"
)

func TestDialog_RequestSurface(t *testing.T) {
	t.Parallel()

	if _, ok := reflect.TypeFor[*dialog.Dialog]().MethodByName("NewRequest"); ok {
		t.Error("Dialog still exports NewRequest")
	}
	if _, ok := reflect.TypeFor[*dialog.Dialog]().MethodByName("NewAck"); ok {
		t.Error("Dialog still exports NewAck")
	}
}

func registerRequestDialog(t *testing.T, dlg *dialog.Dialog) *dialog.Manager {
	t.Helper()

	m := new(dialog.Manager)
	if err := m.RegisterDialog(dlg); err != nil {
		t.Fatalf("Manager.RegisterDialog() error = %v, want nil", err)
	}
	t.Cleanup(func() { m.UnregisterDialog(dlg) })
	return m
}

func recordingUAC(t *testing.T, invite *sip.Request, res *sip.Response) (*dialog.Dialog, *ackProducer) {
	t.Helper()

	prod := &ackProducer{err: errors.Error("stop before transport")}
	dlg, err := dialog.NewUAC(prod, invite, res)
	if err != nil {
		t.Fatalf("NewUAC() error = %v, want nil", err)
	}
	return dlg, prod
}

func recordingRoutes(t *testing.T, routes header.RecordRoute) (*dialog.Dialog, *sip.Request, *ackProducer) {
	t.Helper()

	invite, _ := newInvite(t)
	res := newInviteRes(t, invite, sip.ResponseStatusOK, "fork-b")
	res.Headers.Set(header.Contact{{URI: calleeContactURI()}})
	if len(routes) > 0 {
		res.Headers.Set(routes)
	}
	dlg, prod := recordingUAC(t, invite, res)
	return dlg, invite, prod
}

func captureInfo(t *testing.T, dlg *dialog.Dialog, prod *ackProducer, opts ...dialog.RequestOptions) *sip.RequestEnvelope {
	t.Helper()

	calls := prod.calls
	_, err := dlg.DoRequest(t.Context(), sip.RequestMethodInfo, opts...)
	if !errors.Is(err, prod.err) || prod.calls != calls+1 || prod.req == nil {
		t.Fatalf("Dialog.DoRequest(INFO) error = %v, producer calls = %d, want one new attempt", err, prod.calls)
	}
	return prod.req
}

func TestDialog_DoRequest_Options(t *testing.T) {
	t.Parallel()

	ct := &header.ContentType{Type: "application", Subtype: "sdp"}
	tests := map[string]dialog.RequestOptions{
		"empty values":      {Headers: sip.Headers{"X-Test": nil}},
		"hidden line":       {Headers: make(sip.Headers).Set(&header.Any{Name: "X-Test", Value: "one\r\nVia: invalid"})},
		"hidden Via":        {Headers: sip.Headers{"X-Test": {&header.Any{Name: "Via"}}}},
		"mismatched names":  {Headers: sip.Headers{"X-Test": {&header.Any{Name: "X-Other"}}}},
		"invalid name":      {Headers: sip.Headers{"X Test": {&header.Any{Name: "X Test"}}}},
		"invalid key":       {Headers: sip.Headers{" X-Test": {&header.Any{Name: "X-Test"}}}},
		"invalid value":     {Headers: sip.Headers{"X-Test": {&header.Any{Name: " X-Test"}}}},
		"nil":               {Headers: sip.Headers{"X-Test": {nil}}},
		"typed nil":         {Headers: sip.Headers{"X-Test": {(*header.Any)(nil)}}},
		"missing type":      {Body: []byte("v=0")},
		"duplicate type":    {Headers: sip.Headers{"Content-Type": {ct, ct}}},
		"compact duplicate": {Headers: sip.Headers{"Content-Type": {ct}, "C": {ct}}},
		"invalid type":      {Headers: make(sip.Headers).Set(&header.ContentType{})},
		"untyped type":      {Headers: sip.Headers{"c": {&header.Any{Name: "c", Value: "application/sdp"}}}},
	}
	for _, name := range []sip.HeaderName{
		"Call-ID", "From", "To", "CSeq", "Route", "Via", "Content-Length", "Max-Forwards",
		"I", "f", "T", "v", "L", "i", "F", "t", "V", "l", "rOuTe",
	} {
		tests[string(name)] = dialog.RequestOptions{Headers: sip.Headers{name: {&header.Any{Name: string(name)}}}}
	}
	for name, opts := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dlg, _, prod := recordingRoutes(t, nil)
			registerRequestDialog(t, dlg)
			seq, calls := dlg.LocalCSeq(), prod.calls
			_, err := dlg.DoRequest(t.Context(), sip.RequestMethodInfo, opts)
			if !errors.Is(err, dialog.ErrInvalidMessage) || prod.calls != calls || dlg.LocalCSeq() != seq {
				t.Fatalf("Dialog.DoRequest() error = %v, calls = %d, CSeq = %d", err, prod.calls, dlg.LocalCSeq())
			}
			// A rejected request must release the first-send gate.
			captureInfo(t, dlg, prod)
		})
	}
	dlg, _, prod := recordingRoutes(t, nil)
	registerRequestDialog(t, dlg)
	out := captureInfo(t, dlg, prod, dialog.RequestOptions{Headers: sip.Headers{"C": {ct}}})
	if got, ok := out.Headers().ContentType(); !ok || !ct.Equal(got) {
		t.Fatalf("typed empty INFO Content-Type = %v, want application/sdp", got)
	}
}

func TestDialog_DoRequest_Routing(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		resRoutes   header.RecordRoute // wire order on the establishing 2xx
		wantRoutes  []wantRoute        // logical Route order in the request
		wantNextHop wantRoute
		strict      bool
	}{
		{
			name:        "no routes",
			wantNextHop: wantRoute{host: "192.0.2.30", port: 5060},
		},
		{
			name:        "loose first hop",
			resRoutes:   header.RecordRoute{{URI: looseRouteURI()}},
			wantRoutes:  []wantRoute{{host: "192.0.2.20", port: 5060, flags: []string{"lr"}}},
			wantNextHop: wantRoute{host: "192.0.2.20", port: 5060},
		},
		{
			name: "strict first hop",
			// The UAC reverses the response Record-Route, so the wire
			// order [loose, strict] stores the dialog routes
			// [strict, loose].
			resRoutes: header.RecordRoute{
				{URI: looseRouteURI()},
				{URI: strictRouteURI()},
			},
			wantRoutes: []wantRoute{
				{host: "192.0.2.10", port: 5060},
				{host: "192.0.2.20", port: 5060, flags: []string{"lr"}},
			},
			wantNextHop: wantRoute{host: "192.0.2.10", port: 5060},
			strict:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dlg, invite, prod := recordingRoutes(t, tt.resRoutes)
			registerRequestDialog(t, dlg)
			out := captureInfo(t, dlg, prod)

			// Logical form before any resolution: Request-URI is the
			// remote Contact and Route carries the dialog routes in order.
			if got := out.Method(); got != sip.RequestMethodInfo {
				t.Fatalf("sip.RequestEnvelope.Method() = %v, want %v", got, sip.RequestMethodInfo)
			}
			reqURI, ok := out.URI().(*sip.URI)
			if !ok || reqURI == nil {
				t.Fatalf("sip.RequestEnvelope.URI() type = %T, want *sip.URI", out.URI())
			}
			if got := reqURI.Addr.Host(); got != "192.0.2.30" {
				t.Errorf("Request-URI host = %q, want Contact %q", got, "192.0.2.30")
			}
			if port, ok := reqURI.Addr.Port(); !ok || port != 5060 {
				t.Errorf("Request-URI port = %v, want %d", port, 5060)
			}
			hdrs := out.Headers()
			assertRoutes(t, routeHops(hdrs), tt.wantRoutes)
			if cid, _ := hdrs.CallID(); string(cid) != testCallID {
				t.Errorf("Call-ID = %q, want %q", cid, testCallID)
			}
			from, _ := hdrs.From()
			if tag, _ := from.Tag(); tag != "alice" {
				t.Errorf("From tag = %q, want %q", tag, "alice")
			}
			if u, ok := from.URI.(*sip.URI); !ok || u == nil || u.Addr.Host() != "alice.example.test" {
				t.Errorf("From URI = %v, want host %q", from.URI, "alice.example.test")
			}
			to, _ := hdrs.To()
			if tag, _ := to.Tag(); tag != "fork-b" {
				t.Errorf("To tag = %q, want %q", tag, "fork-b")
			}
			if u, ok := to.URI.(*sip.URI); !ok || u == nil || u.Addr.Host() != "example.test" {
				t.Errorf("To URI = %v, want host %q", to.URI, "example.test")
			}
			if cseq, ok := hdrs.CSeq(); !ok || cseq.SeqNum != 43 || cseq.Method != sip.RequestMethodInfo {
				t.Fatalf("sip.RequestEnvelope.Headers().CSeq() = %v, want 43 INFO", cseq)
			}
			via, _ := hdrs.FirstVia()
			branch, _ := via.Branch()
			if !sip.IsRFC3261Branch(branch) {
				t.Errorf("Via branch = %q, want RFC 3261 branch", branch)
			}
			invVia, _ := invite.Headers.FirstVia()
			if invBranch, _ := invVia.Branch(); branch == invBranch {
				t.Errorf("Via branch = %q, want a fresh branch different from the INVITE", branch)
			}
			if n := len(hdrs.Get("Authorization")) + len(hdrs.Get("Proxy-Authorization")); n != 0 {
				t.Errorf("credential header count = %d, want 0", n)
			}
			if out.Forwarded() {
				t.Error("sip.RequestEnvelope.Forwarded() = true, want false")
			}
			if out.RemoteAddr().IsValid() {
				t.Errorf("sip.RequestEnvelope.RemoteAddr() = %v, want unset", out.RemoteAddr())
			}
			if out.Transport().IsValid() {
				t.Errorf("sip.RequestEnvelope.Transport() = %v, want unset", out.Transport())
			}

			// Resolution on a fresh Element: the next hop is the Contact
			// or the first Route, and strict routing rewrites once.
			elm := &sip.Element{}
			t.Cleanup(func() { elm.Close() })
			for range 2 {
				trgt, err := elm.ResolveRequestTarget(t.Context(), out)
				if err != nil {
					t.Fatalf("sip.Element.ResolveRequestTarget() error = %v, want nil", err)
				}
				if got := trgt.Addr.Host(); got != tt.wantNextHop.host {
					t.Errorf("resolved next hop host = %q, want %q", got, tt.wantNextHop.host)
				}
				if tt.wantNextHop.port != 0 {
					if port, ok := trgt.Addr.Port(); !ok || port != tt.wantNextHop.port {
						t.Errorf("resolved next hop port = %v, want %d", port, tt.wantNextHop.port)
					}
				}
			}

			if !tt.strict {
				return
			}
			outURI, _ := out.URI().(*sip.URI)
			if got := outURI.Addr.Host(); got != "192.0.2.10" {
				t.Fatalf("wire Request-URI host after strict resolve = %q, want %q", got, "192.0.2.10")
			}
			assertRoutes(t, routeHops(out.Headers()), []wantRoute{
				{host: "192.0.2.20", port: 5060, flags: []string{"lr"}},
				{host: "192.0.2.30", port: 5060},
			})
		})
	}
}

func TestDialog_DoRequest_Ownership(t *testing.T) {
	t.Parallel()

	// The establishing INVITE arrives on an envelope carrying unrelated
	// transport state; none of it may leak into built requests.
	src, _ := newInvite(t)
	srcEnv := sip.NewRequestEnvelope(src)
	srcEnv.SetRemoteAddr(netip.MustParseAddrPort("192.0.2.99:5090"))
	srcEnv.SetTransport(sip.TCPMetadata())
	srcEnv.MarkForwarded()

	invite := srcEnv.Message()
	res := newInviteRes(t, invite, sip.ResponseStatusOK, "fork-b")
	res.Headers.Set(header.Contact{{URI: calleeContactURI()}})
	res.Headers.Set(header.RecordRoute{{URI: looseRouteURI()}})

	dlg, prod := recordingUAC(t, invite, res)
	registerRequestDialog(t, dlg)
	body := []byte("v=0")
	ctype := &header.ContentType{Type: "application", Subtype: "sdp"}
	extra := &header.Any{Name: "X-Test", Value: "one"}
	out := captureInfo(t, dlg, prod, dialog.RequestOptions{Body: body, Headers: make(sip.Headers).Set(ctype, extra), RPort: true})
	via, _ := out.Headers().FirstVia()
	if value, ok := via.Params.Last("rport"); !ok || value != "" {
		t.Errorf("INFO rport before resolution = %q, %v, want empty, true", value, ok)
	}
	if out.Forwarded() {
		t.Error("sip.RequestEnvelope.Forwarded() on out = true, want false")
	}
	if out.RemoteAddr().IsValid() {
		t.Errorf("sip.RequestEnvelope.RemoteAddr() on out = %v, want unset", out.RemoteAddr())
	}
	if out.Transport().IsValid() {
		t.Errorf("sip.RequestEnvelope.Transport() on out = %v, want unset", out.Transport())
	}

	// Caller inputs are cloned: mutating them leaves the request intact.
	body[0] = 'X'
	ctype.Type = "tampered"
	extra.Value = "changed"
	if got := hdrVals(t, out.Headers(), "X-Test"); len(got) != 1 || got[0] != "one" {
		t.Errorf("captured X-Test = %v, want [one]", got)
	}
	if got := out.Message().Body; !bytes.Equal(got, []byte("v=0")) {
		t.Errorf("out body = %q, want %q", got, "v=0")
	}
	if ct, ok := out.Headers().ContentType(); !ok || ct.Type != "application" {
		t.Errorf("Content-Type = %+v, want application", ct)
	}

	// Mutating the output's routes does not touch the stored set, and a
	// later build consumes the next CSeq number.
	out.WithMessage(func(r *sip.Request) {
		if hop, ok := r.Headers.FirstRoute(); ok {
			if u, ok := hop.URI.(*sip.URI); ok {
				u.Addr = sip.MakeHostAddr("evil.example.test")
			}
		}
	})
	later := captureInfo(t, dlg, prod)
	assertRoutes(t, routeHops(later.Headers()), []wantRoute{
		{host: "192.0.2.20", port: 5060, flags: []string{"lr"}},
	})
	if cseq, ok := later.Headers().CSeq(); !ok || cseq.SeqNum != 44 {
		t.Errorf("later sip.RequestEnvelope.Headers().CSeq() = %v, want 44 (each build consumes a number)", cseq)
	}
}

func TestDialog_DoRequest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		method sip.RequestMethod
		opts   []dialog.RequestOptions
		want   error
	}{
		{"ACK", sip.RequestMethodAck, nil, dialog.ErrUnsupportedMethod},
		{"lowercase ack", "ack", nil, dialog.ErrUnsupportedMethod},
		{"CANCEL", sip.RequestMethodCancel, nil, dialog.ErrUnsupportedMethod},
		{"INVITE", sip.RequestMethodInvite, nil, dialog.ErrUnsupportedMethod},
		{"UPDATE", sip.RequestMethodUpdate, nil, dialog.ErrUnsupportedMethod},
		{"mixed-case update", "Update", nil, dialog.ErrUnsupportedMethod},
		{"empty method", "", nil, dialog.ErrInvalidMessage},
		{"invalid method token", "BY E", nil, dialog.ErrInvalidMessage},
		{
			"body without Content-Type", sip.RequestMethodInfo,
			[]dialog.RequestOptions{{Body: []byte("v=0")}},
			dialog.ErrInvalidMessage,
		},
		{
			"invalid Content-Type", sip.RequestMethodInfo,
			[]dialog.RequestOptions{{Body: []byte("v=0"), Headers: make(sip.Headers).Set(&header.ContentType{})}},
			dialog.ErrInvalidMessage,
		},
		{
			"invalid Content-Type with empty body", sip.RequestMethodInfo,
			[]dialog.RequestOptions{{Headers: make(sip.Headers).Set(&header.ContentType{})}},
			dialog.ErrInvalidMessage,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dlg, _, _ := recordingRoutes(t, nil)
			registerRequestDialog(t, dlg)
			if _, err := dlg.DoRequest(t.Context(), tt.method, tt.opts...); !errors.Is(err, tt.want) {
				t.Errorf("Dialog.DoRequest(%q) error = %v, want %v", tt.method, err, tt.want)
			}
		})
	}

	// The last whole options value wins: the empty trailing value drops
	// the body and Content-Type of the earlier one.
	dlg, _, prod := recordingRoutes(t, nil)
	m := registerRequestDialog(t, dlg)
	out := captureInfo(t, dlg, prod, dialog.RequestOptions{
		MaxForwards: 12,
		RPort:       true,
		Body:        []byte("v=0"),
		Headers:     make(sip.Headers).Set(&header.ContentType{Type: "application", Subtype: "sdp"}),
	}, dialog.RequestOptions{})
	if got := out.Message().Body; len(got) != 0 {
		t.Errorf("out body = %q, want empty (last options wins)", got)
	}
	if n := len(out.Headers().Get("Content-Type")); n != 0 {
		t.Errorf("Content-Type header count = %d, want 0", n)
	}
	if got, ok := out.Headers().MaxForwards(); !ok || got != sip.DefaultMaxForwards {
		t.Errorf("Max-Forwards = %d, want %d", got, sip.DefaultMaxForwards)
	}
	via, _ := out.Headers().FirstVia()
	if _, ok := via.Params.Last("rport"); ok {
		t.Error("INFO Via has rport, want default without rport")
	}

	// A terminated dialog refuses new requests.
	if !m.UnregisterDialog(dlg) {
		t.Fatal("Manager.UnregisterDialog() = false, want true")
	}
	if err := dlg.Terminate(t.Context(), nil); err != nil {
		t.Fatalf("Dialog.Terminate() error = %v, want nil", err)
	}
	if _, err := dlg.DoRequest(t.Context(), sip.RequestMethodInfo); !errors.Is(err, dialog.ErrTerminated) {
		t.Fatalf("Dialog.DoRequest() on terminated dialog error = %v, want %v", err, dialog.ErrTerminated)
	}
}
