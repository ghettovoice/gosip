package dialog_test

import (
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
	"github.com/ghettovoice/gosip/uri"
)

func TestDialog_RouteSet(t *testing.T) {
	t.Parallel()

	invite := routedInvite(t)
	res180 := newInviteRes(t, invite, sip.ResponseStatusRinging, "fork-b")
	setRecRoute(res180.Headers)
	res200 := newInviteRes(t, invite, sip.ResponseStatusOK, "fork-b")
	setRecRoute(res200.Headers)

	wantWire := []wantRoute{
		{host: "edge.example.test", params: map[string]string{"x": "one"}, flags: []string{"lr"}},
		{host: "core.example.test", secured: true, params: map[string]string{"transport": "tls", "x": "two"}},
		{host: "hub.example.test", flags: []string{"lr"}},
	}
	wantReversed := []wantRoute{
		{host: "hub.example.test", flags: []string{"lr"}},
		{host: "core.example.test", secured: true, params: map[string]string{"transport": "tls", "x": "two"}},
		{host: "edge.example.test", params: map[string]string{"x": "one"}, flags: []string{"lr"}},
	}

	// The caller's early dialog reverses the response Record-Route and
	// takes the remote target from the response Contact, not the request
	// URI.
	uac, err := dialog.NewUAC(newElem(t), invite, res180)
	if err != nil {
		t.Fatalf("NewUAC(180) error = %v, want nil", err)
	}
	uacSnap := uac.Snapshot()
	if uacSnap.RemoteTarget == nil {
		t.Fatal("uac Dialog.Snapshot().RemoteTarget = nil, want response Contact URI")
	}
	if uacSnap.RemoteTarget.Addr.Host() != "bob.example.test" {
		t.Fatalf("uac Dialog.Snapshot().RemoteTarget host = %q, want %q (peer Contact, not request URI)",
			uacSnap.RemoteTarget.Addr.Host(), "bob.example.test",
		)
	}
	assertRoutes(t, uacSnap.RouteSet, wantReversed)
	if got, _ := uacSnap.RouteSet[2].Params.First("hop"); got != "a" {
		t.Fatalf("uac Dialog.Snapshot().RouteSet[2] param hop = %q, want %q", got, "a")
	}

	// The callee's dialog keeps the request Record-Route in wire order and
	// takes the remote target from the request Contact.
	uas, err := dialog.NewUAS(newElem(t), invite, res200)
	if err != nil {
		t.Fatalf("NewUAS() error = %v, want nil", err)
	}
	uasSnap := uas.Snapshot()
	if uasSnap.RemoteTarget == nil || uasSnap.RemoteTarget.Addr.Host() != "alice.example.test" {
		t.Fatalf("uas Dialog.Snapshot().RemoteTarget = %+v, want request Contact host %q",
			uasSnap.RemoteTarget, "alice.example.test",
		)
	}
	assertRoutes(t, uasSnap.RouteSet, wantWire)

	// Mutating the establishing messages cannot leak into stored routing
	// state: target and hops were cloned at construction.
	for c := range res180.Headers.Contacts() {
		if u, ok := c.URI.(*sip.URI); ok {
			u.Addr = sip.MakeHostAddr("evil.example.test")
		}
	}
	if got := uac.Snapshot().RemoteTarget.Addr.Host(); got != "bob.example.test" {
		t.Fatalf("uac Dialog.Snapshot().RemoteTarget host after contact mutation = %q, want %q", got, "bob.example.test")
	}
	hop, _ := res180.Headers.FirstRecordRoute()
	if hopURI, ok := hop.URI.(*sip.URI); ok {
		hopURI.Addr = sip.MakeHostAddr("evil.example.test")
		hopURI.Params.Set("x", "tampered")
	}
	assertRoutes(t, uac.Snapshot().RouteSet, wantReversed)

	// Mutating a returned snapshot cannot leak back into the dialog.
	out := uac.Snapshot()
	out.RemoteTarget.Addr = sip.MakeHostAddr("evil.example.test")
	out.RouteSet[0] = header.RouteHop{URI: &sip.URI{Addr: sip.MakeHostAddr("evil.example.test")}}
	if hopURI, ok := out.RouteSet[1].URI.(*sip.URI); ok {
		hopURI.Params.Set("x", "tampered")
	}
	out.RouteSet[2].Params.Set("hop", "tampered")
	fresh := uac.Snapshot()
	assertRoutes(t, fresh.RouteSet, wantReversed)
	if got := fresh.RemoteTarget.Addr.Host(); got != "bob.example.test" {
		t.Fatalf("uac Dialog.Snapshot().RemoteTarget host after snapshot mutation = %q, want %q", got, "bob.example.test")
	}
	if got, _ := fresh.RouteSet[2].Params.First("hop"); got != "a" {
		t.Fatalf("uac Dialog.Snapshot().RouteSet[2] param hop after snapshot mutation = %q, want %q", got, "a")
	}

	// Invalid Record-Route input is rejected without committing state.
	badRoutes := []struct {
		name string
		mut  hdrMut
	}{
		{"empty Record-Route field", setHdr(header.RecordRoute{})},
		{"wrong-typed Record-Route", setHdr(&header.Any{Name: "Record-Route", Value: "sip:x.example.test"})},
		{"non-SIP route URI", setHdr(header.RecordRoute{{URI: &uri.Tel{Number: "+123456"}}})},
		{"nil route URI", setHdr(header.RecordRoute{{}})},
		{"empty SIP route URI", setHdr(header.RecordRoute{{URI: &sip.URI{}}})},
	}
	for _, tt := range badRoutes {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			req := routedInvite(t)
			tt.mut(req.Headers)
			res := newInviteRes(t, req, sip.ResponseStatusOK, "fork-b")
			if _, err := dialog.NewUAS(newElem(t), req, res); !errors.Is(err, dialog.ErrInvalidMessage) {
				t.Errorf("NewUAS() error = %v, want %v", err, dialog.ErrInvalidMessage)
			}

			good := routedInvite(t)
			res = newInviteRes(t, good, sip.ResponseStatusOK, "fork-b")
			tt.mut(res.Headers)
			if _, err := dialog.NewUAC(newElem(t), good, res); !errors.Is(err, dialog.ErrInvalidMessage) {
				t.Errorf("NewUAC() error = %v, want %v", err, dialog.ErrInvalidMessage)
			}
		})
	}
}

func TestDialog_Confirm_RouteSet(t *testing.T) {
	t.Parallel()

	invite := routedInvite(t)

	// The early response uses a different Contact than the final 2xx and
	// carries the wire-order route set, which a UAC dialog holds reversed.
	res180 := newInviteRes(t, invite, sip.ResponseStatusRinging, "fork-b")
	res180.Headers.Set(header.Contact{
		{URI: &sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("bob-early.example.test")}},
	})
	setRecRoute(res180.Headers)

	early, err := dialog.NewUAC(newElem(t), invite, res180)
	if err != nil {
		t.Fatalf("NewUAC(180) error = %v, want nil", err)
	}
	// Advance both counters through public actions; confirmation must
	// preserve them.
	if _, err := early.NewRequest(sip.RequestMethodBye); err != nil {
		t.Fatalf("Dialog.NewRequest(BYE) on early error = %v, want nil", err)
	}
	if err := early.ValidateRequest(newDiagReq(t, early.ID(), sip.RequestMethodBye, 50)); err != nil {
		t.Fatalf("Dialog.ValidateRequest() on early error = %v, want nil", err)
	}
	before := early.Snapshot()
	if want := uint(testInviteSeq + 1); before.LocalCSeq != want {
		t.Fatalf("before Dialog.Snapshot().LocalCSeq = %d, want %d", before.LocalCSeq, want)
	}
	if want := uint(50); before.RemoteCSeq != want {
		t.Fatalf("before Dialog.Snapshot().RemoteCSeq = %d, want %d", before.RemoteCSeq, want)
	}
	if before.RemoteTarget == nil || before.RemoteTarget.Addr.Host() != "bob-early.example.test" {
		t.Fatalf("early Dialog.Snapshot().RemoteTarget = %+v, want host %q", before.RemoteTarget, "bob-early.example.test")
	}
	assertRoutes(t, before.RouteSet, []wantRoute{
		{host: "hub.example.test", flags: []string{"lr"}},
		{host: "core.example.test", secured: true, params: map[string]string{"transport": "tls", "x": "two"}},
		{host: "edge.example.test", params: map[string]string{"x": "one"}, flags: []string{"lr"}},
	})

	// A matching 2xx with malformed Record-Route commits nothing.
	res200Bad := newInviteRes(t, invite, sip.ResponseStatusOK, "fork-b")
	res200Bad.Headers.Set(header.RecordRoute{{URI: &uri.Tel{Number: "+123456"}}})
	if changed, err := early.Confirm(res200Bad); changed || !errors.Is(err, dialog.ErrInvalidMessage) {
		t.Fatalf("Dialog.Confirm(bad routes) on early = (%v, %v), want (false, %v)", changed, err, dialog.ErrInvalidMessage)
	}
	assertSameSnap(t, before, early.Snapshot())

	// A matching 2xx with a different Contact and a different route set
	// replaces only the routes: the early target and both CSeq baselines
	// survive per RFC 3261 13.2.2.4.
	res200 := newInviteRes(t, invite, sip.ResponseStatusOK, "fork-b")
	res200.Headers.Set(header.RecordRoute{
		{URI: &sip.URI{Addr: sip.MakeHostAddr("final.example.test"), Params: make(header.Values).Set("lr", "")}},
	})
	if changed, err := early.Confirm(res200); err != nil || !changed {
		t.Fatalf("Dialog.Confirm(2xx) on early = (%v, %v), want (true, nil)", changed, err)
	}
	confirmed := early.Snapshot()
	assertRoutes(t, confirmed.RouteSet, []wantRoute{
		{host: "final.example.test", flags: []string{"lr"}},
	})
	if confirmed.RemoteTarget == nil || confirmed.RemoteTarget.Addr.Host() != "bob-early.example.test" {
		t.Fatalf("confirmed Dialog.Snapshot().RemoteTarget = %+v, want early target host %q",
			confirmed.RemoteTarget, "bob-early.example.test",
		)
	}
	if confirmed.LocalCSeq != before.LocalCSeq || confirmed.RemoteCSeq != before.RemoteCSeq {
		t.Fatalf("confirmed Dialog.Snapshot() CSeq = (%d, %d), want (%d, %d)",
			confirmed.LocalCSeq, confirmed.RemoteCSeq,
			before.LocalCSeq, before.RemoteCSeq,
		)
	}

	// A replayed 200 leaves the installed routes untouched.
	if changed, err := early.Confirm(res200); err != nil || changed {
		t.Fatalf("Dialog.Confirm(replayed 2xx) on early = (%v, %v), want (false, nil)", changed, err)
	}
	assertSameSnap(t, confirmed, early.Snapshot())

	// A final response with no Record-Route empties the route set while
	// preserving everything else.
	early2, err := dialog.NewUAC(newElem(t), invite, res180)
	if err != nil {
		t.Fatalf("NewUAC(180) error = %v, want nil", err)
	}
	before2 := early2.Snapshot()
	if changed, err := early2.Confirm(newInviteRes(t, invite, sip.ResponseStatusOK, "fork-b")); err != nil || !changed {
		t.Fatalf("Dialog.Confirm(2xx no routes) on early2 = (%v, %v), want (true, nil)", changed, err)
	}
	want := before2
	want.State, want.RouteSet = dialog.StateConfirmed, nil
	got := early2.Snapshot()
	if len(got.RouteSet) == 0 {
		got.RouteSet = nil // nil and non-nil empty are equivalent here
	}
	if diff := cmp.Diff(want, got, snapCmpOpts); diff != "" {
		t.Errorf("Dialog.Snapshot() on early2 mismatch (-want +got):\n%s", diff)
	}

	// The callee keeps its request-derived routes when its own response
	// confirms the dialog, regardless of the response's Record-Route.
	uasEarly, err := dialog.NewUAS(newElem(t), invite, res180)
	if err != nil {
		t.Fatalf("NewUAS(180) error = %v, want nil", err)
	}
	uasBefore := uasEarly.Snapshot()
	if changed, err := uasEarly.Confirm(res200Bad); changed || !errors.Is(err, dialog.ErrInvalidMessage) {
		t.Fatalf("Dialog.Confirm(bad routes) on uasEarly = (%v, %v), want (false, %v)", changed, err, dialog.ErrInvalidMessage)
	}
	assertSameSnap(t, uasBefore, uasEarly.Snapshot())
	res200Other := newInviteRes(t, invite, sip.ResponseStatusOK, "fork-b")
	res200Other.Headers.Set(header.RecordRoute{
		{URI: &sip.URI{Addr: sip.MakeHostAddr("unused.example.test"), Params: make(header.Values).Set("lr", "")}},
	})
	if changed, err := uasEarly.Confirm(res200Other); err != nil || !changed {
		t.Fatalf("Dialog.Confirm(2xx) on uasEarly = (%v, %v), want (true, nil)", changed, err)
	}
	uasSnap := uasEarly.Snapshot()
	if uasSnap.State != dialog.StateConfirmed {
		t.Fatalf("uasEarly Dialog.Snapshot().State = %v, want %v", uasSnap.State, dialog.StateConfirmed)
	}
	assertRoutes(t, uasSnap.RouteSet, []wantRoute{
		{host: "edge.example.test", params: map[string]string{"x": "one"}, flags: []string{"lr"}},
		{host: "core.example.test", secured: true, params: map[string]string{"transport": "tls", "x": "two"}},
		{host: "hub.example.test", flags: []string{"lr"}},
	})
}

func TestReInviteTarget_Snapshot(t *testing.T) {
	t.Parallel()

	// wantWire is the wire Route set after one resolution: a strict first
	// hop rewrites once and moves the refreshed target to the tail, while
	// loose or absent routes leave the request unrewritten.
	tests := []struct {
		name        string
		resRoutes   header.RecordRoute // wire order on the establishing 2xx
		wantNextHop string
		wantWire    []wantRoute
	}{
		{"no routes", nil, "192.0.2.99", nil},
		{"loose first hop", header.RecordRoute{{URI: looseRouteURI()}}, "192.0.2.20", nil},
		{
			"strict first hop",
			header.RecordRoute{{URI: looseRouteURI()}, {URI: strictRouteURI()}},
			"192.0.2.10",
			[]wantRoute{
				{host: "192.0.2.20", port: 5060, flags: []string{"lr"}},
				{host: "192.0.2.99", port: 5070},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dlg, _ := diagWithRoutes(t, tt.resRoutes)
			m := &dialog.Manager{}
			if err := m.RegisterDialog(dlg); err != nil {
				t.Fatalf("Manager.RegisterDialog() error = %v, want nil", err)
			}

			before := dlg.Snapshot()
			newTarget := &sip.URI{
				User: sip.MakeUserInfo("callee"),
				Addr: sip.MakeHostPortAddr("192.0.2.99", 5070),
			}
			changed, err := dialogcore.RefreshReInviteTarget(t.Context(), dlg, newTarget)
			if err != nil {
				t.Fatalf("dialogcore.RefreshReInviteTarget() error = %v, want nil", err)
			}
			if !changed {
				t.Error("dialogcore.RefreshReInviteTarget() changed = false, want true")
			}

			after := dlg.Snapshot()
			if after.ID != before.ID {
				t.Errorf("dialog ID = %v, want unchanged %v", after.ID, before.ID)
			}
			if diff := cmp.Diff(before.RouteSet, after.RouteSet, snapCmpOpts); diff != "" {
				t.Errorf("route set changed (-want +got):\n%s", diff)
			}
			if !after.RemoteTarget.Equal(newTarget) {
				t.Errorf("remote target = %v, want %v", after.RemoteTarget, newTarget)
			}

			// Neither mutating the supplied Contact nor a returned snapshot
			// can reach the stored target.
			newTarget.Addr = sip.MakeHostAddr("evil.example.test")
			mut := dlg.Snapshot()
			mut.RemoteTarget.Addr = sip.MakeHostAddr("evil.example.test")
			if got := dlg.Snapshot().RemoteTarget.Addr.Host(); got != "192.0.2.99" {
				t.Fatalf("remote target host after mutations = %q, want %q", got, "192.0.2.99")
			}

			// One built request resolves through the refreshed snapshot.
			out, err := dlg.NewRequest(sip.RequestMethodBye)
			if err != nil {
				t.Fatalf("Dialog.NewRequest(BYE) error = %v, want nil", err)
			}
			elm := &sip.Element{}
			t.Cleanup(func() { elm.Close() })
			trgt, err := elm.ResolveRequestTarget(t.Context(), out)
			if err != nil {
				t.Fatalf("sip.Element.ResolveRequestTarget() error = %v, want nil", err)
			}
			if got := trgt.Addr.Host(); got != tt.wantNextHop {
				t.Errorf("resolved next hop host = %q, want %q", got, tt.wantNextHop)
			}
			if tt.wantWire != nil {
				assertRoutes(t, routeHops(out.Headers()), tt.wantWire)
			}
		})
	}
}
