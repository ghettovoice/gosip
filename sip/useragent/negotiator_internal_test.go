package useragent

import (
	"bytes"
	"mime"
	"testing"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

func TestInviteBody_Ownership(t *testing.T) {
	t.Parallel()

	// The payload deliberately is not SDP: bodies stay opaque to the
	// stack even when labeled with a media type.
	payload := []byte{0x00, 0xFF, 0x10, 'n', 'o', 't', '-', 's', 'd', 'p'}
	const contentType = "application/sdp; charset=utf-8"

	// normalizeBody validates the media type and detaches the payload
	// into the dialog request options.
	opts, err := normalizeBody(Body{Data: payload, ContentType: contentType})
	if err != nil {
		t.Fatalf("useragent.normalizeBody() error = %v, want nil", err)
	}
	if !bytes.Equal(opts.Body, payload) {
		t.Fatalf("useragent.normalizeBody() body = %x, want %x", opts.Body, payload)
	}
	if opts.ContentType == nil {
		t.Fatal("useragent.normalizeBody() ContentType = nil, want a typed header")
	}
	if got := opts.ContentType.Type; got != "application" {
		t.Errorf("opts.ContentType.Type = %q, want %q", got, "application")
	}
	if got := opts.ContentType.Subtype; got != "sdp" {
		t.Errorf("opts.ContentType.Subtype = %q, want %q", got, "sdp")
	}
	if got, ok := opts.ContentType.Params.Last("charset"); !ok || got != "utf-8" {
		t.Errorf("opts.ContentType.Params[charset] = %q, %v, want %q, true", got, ok, "utf-8")
	}

	// Detachment holds in both directions: mutating the input leaves the
	// normalized snapshot intact, and mutating the snapshot never writes
	// back into the caller's payload.
	snapshot := bytes.Clone(opts.Body)
	for i := range payload {
		payload[i] ^= 0xFF
	}
	if !bytes.Equal(opts.Body, snapshot) {
		t.Fatalf("input mutation changed the normalized body: got %x, want %x", opts.Body, snapshot)
	}
	payloadSnapshot := bytes.Clone(payload)
	for i := range opts.Body {
		opts.Body[i] = 0
	}
	if !bytes.Equal(payload, payloadSnapshot) {
		t.Fatal("snapshot mutation wrote back into the caller's payload")
	}

	// An empty body without a type is legal and produces no Content-Type;
	// a type on an empty body is still validated and carried through.
	opts, err = normalizeBody(Body{})
	if err != nil {
		t.Fatalf("useragent.normalizeBody() empty body error = %v, want nil", err)
	}
	if len(opts.Body) != 0 || opts.ContentType != nil {
		t.Fatalf("useragent.normalizeBody() empty body = %x, %v, want empty untyped payload", opts.Body, opts.ContentType)
	}
	opts, err = normalizeBody(Body{ContentType: contentType})
	if err != nil {
		t.Fatalf("useragent.normalizeBody() typed empty body error = %v, want nil", err)
	}
	if len(opts.Body) != 0 || opts.ContentType == nil {
		t.Fatalf("useragent.normalizeBody() typed empty body = %x, %v, want empty payload with a type", opts.Body, opts.ContentType)
	}

	// A nonempty body requires an absent-malformed type to be rejected,
	// including a type carrying a CR/LF injection.
	rejects := []struct {
		name string
		body Body
	}{
		{"absent type", Body{Data: []byte("x")}},
		{"malformed type", Body{Data: []byte("x"), ContentType: "not a media type"}},
		{"type with CRLF", Body{Data: []byte("x"), ContentType: "application/sdp\r\nX-Injected: 1"}},
	}
	for _, tt := range rejects {
		if _, err := normalizeBody(tt.body); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("useragent.normalizeBody() %s error = %v, want %v", tt.name, err, ErrInvalidRequest)
		}
	}

	// msgBody detaches a received payload together with its Content-Type.
	wire := []byte{0xDE, 0xAD, 'm', 's', 'g'}
	ctHdr, err := sip.ParseHeader("Content-Type: " + contentType)
	if err != nil {
		t.Fatalf("sip.ParseHeader() error = %v, want nil", err)
	}
	got, err := msgBody(wire, make(sip.Headers).Set(ctHdr))
	if err != nil {
		t.Fatalf("useragent.msgBody() error = %v, want nil", err)
	}
	if !bytes.Equal(got.Data, wire) {
		t.Fatalf("useragent.msgBody() data = %x, want %x", got.Data, wire)
	}
	mt, ps, err := mime.ParseMediaType(got.ContentType)
	if err != nil {
		t.Fatalf("useragent.msgBody() ContentType %q does not parse: %v", got.ContentType, err)
	}
	if mt != "application/sdp" || ps["charset"] != "utf-8" {
		t.Fatalf("useragent.msgBody() ContentType = %q %v, want application/sdp with charset=utf-8", mt, ps)
	}
	wire[0] = 0
	if got.Data[0] != 0xDE {
		t.Fatal("wire buffer mutation changed the extracted body")
	}

	// A received nonempty payload without a type — or with an invalid
	// one — is rejected; an empty payload without a type is legal.
	if _, err := msgBody([]byte("x"), make(sip.Headers)); !errors.Is(err, sip.ErrInvalidMessage) {
		t.Errorf("useragent.msgBody() untyped nonempty body error = %v, want %v", err, sip.ErrInvalidMessage)
	}
	badHdrs := make(sip.Headers).Set(&header.ContentType{Type: "bad type", Subtype: "sdp"})
	if _, err := msgBody([]byte("x"), badHdrs); !errors.Is(err, sip.ErrInvalidMessage) {
		t.Errorf("useragent.msgBody() invalid Content-Type error = %v, want %v", err, sip.ErrInvalidMessage)
	}
	got, err = msgBody(nil, make(sip.Headers))
	if err != nil {
		t.Fatalf("useragent.msgBody() empty body error = %v, want nil", err)
	}
	if len(got.Data) != 0 || got.ContentType != "" {
		t.Fatalf("useragent.msgBody() empty body = %+v, want empty untyped body", got)
	}

	// sameAnswer matches detached equivalent bodies by bytes plus parsed
	// media type and parameter sets; different bytes, a different type or
	// parameter set, and malformed or empty inputs are never eligible.
	a := Body{Data: []byte("answer-one"), ContentType: "application/sdp; charset=utf-8; level=1"}
	b := Body{Data: bytes.Clone(a.Data), ContentType: "application/sdp;charset=UTF-8;level=1"}
	if !sameAnswer(a, b) {
		t.Error("useragent.sameAnswer() detached equivalent bodies = false, want true")
	}
	mismatches := []struct {
		name string
		b    Body
	}{
		{"different bytes", Body{Data: []byte("answer-two"), ContentType: a.ContentType}},
		{"different type", Body{Data: a.Data, ContentType: "text/plain; charset=utf-8; level=1"}},
		{"different params", Body{Data: a.Data, ContentType: "application/sdp; charset=utf-8; level=2"}},
		{"missing param", Body{Data: a.Data, ContentType: "application/sdp; charset=utf-8"}},
		{"extra param", Body{Data: a.Data, ContentType: "application/sdp; charset=utf-8; level=1; x=9"}},
		{"malformed type", Body{Data: a.Data, ContentType: "bogus"}},
		{"absent type", Body{Data: a.Data}},
		{"empty body", Body{ContentType: a.ContentType}},
	}
	for _, tt := range mismatches {
		if sameAnswer(a, tt.b) {
			t.Errorf("useragent.sameAnswer() %s = true, want false", tt.name)
		}
	}
	if sameAnswer(Body{}, a) {
		t.Error("useragent.sameAnswer() empty first input = true, want false")
	}
}

func TestInviteContact_Selection(t *testing.T) {
	t.Parallel()

	aor := sessAOR(t)
	contact, err := sip.ParseURI("sip:alice@alice.example.test:5077")
	if err != nil {
		t.Fatalf("sip.ParseURI() contact error = %v, want nil", err)
	}
	target, err := sip.ParseURI("sip:bob@bob.example.test")
	if err != nil {
		t.Fatalf("sip.ParseURI() target error = %v, want nil", err)
	}
	offer := Body{Data: []byte("opaque-offer"), ContentType: "application/sdp; charset=utf-8"}

	ua, err := New(Options{AOR: aor, Contact: contact})
	if err != nil {
		t.Fatalf("useragent.New() error = %v, want nil", err)
	}

	// inviteContact returns the configured contact detached: mutating a
	// returned URI never reaches the next call.
	got := ua.inviteContact()
	if !contact.Equal(got) {
		t.Fatalf("ua.inviteContact() = %v, want %v", got, contact)
	}
	got.Addr = sip.MakeHostAddr("mallory.example.test")
	if again := ua.inviteContact(); !contact.Equal(again) {
		t.Fatalf("ua.inviteContact() after mutation = %v, want %v", again, contact)
	}

	// The built INVITE carries the AOR as From, the target as Request-URI,
	// RPort in the top Via, exactly one Contact with the configured URI,
	// and the detached offer body under its typed Content-Type.
	req1, err := ua.buildInviteReq(target, offer)
	if err != nil {
		t.Fatalf("ua.buildInviteReq() error = %v, want nil", err)
	}
	msg1 := req1.Message()
	if !msg1.Method.Equal(sip.RequestMethodInvite) {
		t.Errorf("request method = %v, want %v", msg1.Method, sip.RequestMethodInvite)
	}
	if !msg1.URI.Equal(target) {
		t.Errorf("request URI = %v, want %v", msg1.URI, target)
	}
	from, ok := msg1.Headers.From()
	if !ok || !aor.Equal(from.URI) {
		t.Errorf("From = %v, want the address of record %v", from, aor)
	}
	hop, ok := msg1.Headers.FirstVia()
	if !ok || !hop.Params.Has("rport") {
		t.Error("top Via misses the rport parameter")
	}
	contacts1 := msg1.Headers.Get("Contact")
	if len(contacts1) != 1 {
		t.Fatalf("Contact headers = %d, want exactly one", len(contacts1))
	}
	c1, ok := contacts1[0].(header.Contact)
	if !ok || len(c1) != 1 {
		t.Fatalf("Contact values = %v, want exactly one address", contacts1[0])
	}
	if !contact.Equal(c1[0].URI) {
		t.Errorf("Contact URI = %v, want %v", c1[0].URI, contact)
	}
	if !bytes.Equal(msg1.Body, offer.Data) {
		t.Fatalf("request body = %x, want %x", msg1.Body, offer.Data)
	}
	ct, ok := msg1.Headers.ContentType()
	if !ok || ct.Type != "application" || ct.Subtype != "sdp" {
		t.Fatalf("Content-Type = %v, want application/sdp", ct)
	}

	// Mutating a built request — its Contact URI and its body — cannot
	// leak into later builds.
	c1[0].URI.(*sip.URI).Addr = sip.MakeHostAddr("mallory.example.test")
	msg1.Body[0] = 'X'
	req2, err := ua.buildInviteReq(target, offer)
	if err != nil {
		t.Fatalf("ua.buildInviteReq() second build error = %v, want nil", err)
	}
	msg2 := req2.Message()
	contacts2 := msg2.Headers.Get("Contact")
	if len(contacts2) != 1 {
		t.Fatalf("second build Contact headers = %d, want exactly one", len(contacts2))
	}
	c2, _ := contacts2[0].(header.Contact)
	if len(c2) != 1 || !contact.Equal(c2[0].URI) {
		t.Errorf("second build Contact = %v, want %v", c2, contact)
	}
	if !bytes.Equal(msg2.Body, offer.Data) {
		t.Fatalf("second build body = %x, want %x", msg2.Body, offer.Data)
	}

	// An offerless invite still carries exactly one Contact and no
	// Content-Type; a nonempty body without a type is rejected.
	req3, err := ua.buildInviteReq(target, Body{})
	if err != nil {
		t.Fatalf("ua.buildInviteReq() empty offer error = %v, want nil", err)
	}
	msg3 := req3.Message()
	if len(msg3.Body) != 0 || msg3.Headers.Has("Content-Type") {
		t.Error("empty offer carries a body or Content-Type, want neither")
	}
	if got := len(msg3.Headers.Get("Contact")); got != 1 {
		t.Errorf("empty offer Contact headers = %d, want exactly one", got)
	}
	if _, err := ua.buildInviteReq(target, Body{Data: []byte("x")}); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("ua.buildInviteReq() untyped body error = %v, want %v", err, ErrInvalidRequest)
	}
	if _, err := ua.buildInviteReq(nil, offer); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("ua.buildInviteReq() nil target error = %v, want %v", err, ErrInvalidRequest)
	}

	// Without a configured contact the invite falls back to the address
	// of record — still exactly one Contact.
	ua2, err := New(Options{AOR: aor})
	if err != nil {
		t.Fatalf("useragent.New() error = %v, want nil", err)
	}
	if !aor.Equal(ua2.inviteContact()) {
		t.Errorf("ua.inviteContact() fallback = %v, want the address of record %v", ua2.inviteContact(), aor)
	}
	req4, err := ua2.buildInviteReq(target, offer)
	if err != nil {
		t.Fatalf("ua.buildInviteReq() fallback error = %v, want nil", err)
	}
	contacts4 := req4.Message().Headers.Get("Contact")
	if len(contacts4) != 1 {
		t.Fatalf("fallback Contact headers = %d, want exactly one", len(contacts4))
	}
	c4, _ := contacts4[0].(header.Contact)
	if len(c4) != 1 || !aor.Equal(c4[0].URI) {
		t.Errorf("fallback Contact = %v, want the address of record %v", c4, aor)
	}

	// The standalone contract is unchanged: OPTIONS carries the
	// configured contact when one is set, MESSAGE never carries one, and
	// neither falls back to the AOR.
	msgReq, err := ua.buildReq(sip.RequestMethodMessage, target, []byte("hi"), "")
	if err != nil {
		t.Fatalf("ua.buildReq(MESSAGE) error = %v, want nil", err)
	}
	if got := msgReq.Message().Headers.Get("Contact"); len(got) != 0 {
		t.Errorf("MESSAGE Contact = %v, want none", got)
	}
	optReq, err := ua.buildReq(sip.RequestMethodOptions, target, nil, "")
	if err != nil {
		t.Fatalf("ua.buildReq(OPTIONS) error = %v, want nil", err)
	}
	optContacts := optReq.Message().Headers.Get("Contact")
	if len(optContacts) != 1 {
		t.Fatalf("OPTIONS Contact headers = %d, want exactly one", len(optContacts))
	}
	oc, _ := optContacts[0].(header.Contact)
	if len(oc) != 1 || !contact.Equal(oc[0].URI) {
		t.Errorf("OPTIONS Contact = %v, want %v", oc, contact)
	}
	optReq2, err := ua2.buildReq(sip.RequestMethodOptions, target, nil, "")
	if err != nil {
		t.Fatalf("ua.buildReq(OPTIONS) unconfigured error = %v, want nil", err)
	}
	if got := optReq2.Message().Headers.Get("Contact"); len(got) != 0 {
		t.Errorf("unconfigured OPTIONS Contact = %v, want none", got)
	}
}
