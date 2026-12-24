package dialog_test

import (
	"bytes"
	"context"
	"encoding/json"
	"iter"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/header"
)

type ackProducer struct {
	mu      sync.Mutex
	onFirst func()
	req     *sip.RequestEnvelope
	elm     *sip.Element
	calls   int
	err     error
}

func (p *ackProducer) ProduceRequestAttempts(
	ctx context.Context,
	req *sip.RequestEnvelope,
	opts ...sip.LookupMessageAddrsOptions,
) (iter.Seq[*sip.RequestAttempt], error) {
	p.mu.Lock()
	p.calls++
	first := p.calls == 1
	p.req = req.Clone().(*sip.RequestEnvelope)
	p.mu.Unlock()
	if first && p.onFirst != nil {
		p.onFirst()
	}
	if p.err != nil {
		if req.Method() == sip.RequestMethodAck {
			req.WithMessage(func(r *sip.Request) {
				r.Method = sip.RequestMethodBye
				r.Headers.Delete("Authorization")
				if len(r.Body) > 0 {
					r.Body[0]++
				}
			})
		}
		return nil, p.err
	}
	return p.elm.ProduceRequestAttempts(ctx, req, opts...)
}

func TestDialog_SendAck(t *testing.T) {
	t.Parallel()

	t.Run("transport failure and recovery", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			fx := newCloseMemPair(t)
			invite, _ := newInvite(t)
			res := newInviteRes(t, invite, sip.ResponseStatusOK, "fork-b")
			res.Headers.Set(header.Contact{{URI: peerURI(fx.peer.addr, "bob")}})
			uac, err := dialog.NewUAC(fx.elmA, invite, res)
			if err != nil {
				t.Fatalf("NewUAC() error = %v, want nil", err)
			}
			handler, seen := snapshotRecorder()
			defer uac.BindSnapshotHandler(handler)()
			const sendErr = errors.Error("transport failure")
			fx.tpA.onSend = func(closeMemSend) error { return sendErr }
			if err := uac.SendAck(t.Context()); !errors.Is(err, sendErr) {
				t.Fatalf("Dialog.SendAck() error = %v, want transport failure", err)
			}
			if _, err := uac.Snapshot(); !errors.Is(err, dialog.ErrSnapshotUnstable) {
				t.Fatalf("Dialog.Snapshot() error = %v, want ErrSnapshotUnstable", err)
			}
			fx.tpA.onSend = nil
			for range 2 {
				if err := uac.SendAck(t.Context()); err != nil {
					t.Fatalf("Dialog.SendAck() after transport recovery error = %v, want nil", err)
				}
			}
			synctest.Wait()
			if len(seen) != 1 {
				t.Fatalf("snapshot publications = %d, want 1", len(seen))
			}
			assertSameSnap(t, *mustSnapshot(t, uac), *<-seen)
		})
	})

	t.Run("Timer L is not acknowledgment", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			fx := newCloseMemPair(t)
			timing := sip.TimingConfig{T1: 30 * time.Millisecond}
			uas, tx := managedUAS(t, fx.elmA, fx.addrA, fx.peer, testCallID, timing, true)
			if err := fx.mng.RegisterDialog(uas, dialog.RegisterOptions{InitialServerInviteTransaction: tx}); err != nil {
				t.Fatalf("Manager.RegisterDialog() error = %v, want nil", err)
			}
			synctest.Wait()
			time.Sleep(timing.TimeL())
			synctest.Wait()
			if inviteSrvTx(fx.elmA) != nil {
				t.Fatal("bound INVITE transaction survived Timer L expiry")
			}
			if snap, err := uas.Snapshot(); snap != nil || !errors.Is(err, dialog.ErrSnapshotUnstable) {
				t.Fatalf("Dialog.Snapshot() after Timer L = %+v, %v, want nil, ErrSnapshotUnstable", snap, err)
			}

			fx.accept(t, wireDiagReq(t, uas.ID(), sip.RequestMethodAck, testInviteSeq, nil))
			snap, err := uas.Snapshot()
			if err != nil || !snap.Restorable() || !snap.Acknowledged || snap.Revision != 1 {
				t.Fatalf("Dialog.Snapshot() after late ACK = %+v, %v, want acknowledged restorable revision 1, nil", snap, err)
			}

			termErr := make(chan error, 1)
			go func() { termErr <- uas.Terminate(t.Context(), nil) }()
			fx.reply(t, testutil.WaitResult(t, fx.tpA.requests, "dialog BYE"))
			if err := testutil.WaitResult(t, termErr, "Dialog.Terminate()"); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Dialog.Terminate() error = %v, want %v", err, context.DeadlineExceeded)
			}
			snap, err = uas.Snapshot()
			if err != nil || snap == nil || snap.State != dialog.StateTerminated ||
				snap.TerminationReason != dialog.TerminationReasonTimeout {
				t.Fatalf("Dialog.Snapshot() after close = %+v, %v, want terminal timeout, nil", snap, err)
			}
		})
	})

	fx := newCloseMemPair(t)
	prod := &ackProducer{elm: fx.elmA}
	invite := credentialedInvite(t)
	res := newInviteRes(t, invite, sip.ResponseStatusOK, "fork-b")
	res.Headers.Set(header.Contact{{URI: &sip.URI{Addr: sip.MakeHostPortAddr("127.0.0.1", fx.addrB.Port())}}})
	uac, err := dialog.NewUAC(prod, invite, res)
	if err != nil {
		t.Fatalf("NewUAC() error = %v, want nil", err)
	}
	uas, err := dialog.NewUAS(prod, invite, res)
	if err != nil {
		t.Fatalf("NewUAS() error = %v, want nil", err)
	}

	ctx := t.Context()
	if err := uas.SendAck(ctx); !errors.Is(err, dialog.ErrInvalidState) {
		t.Errorf("Dialog.SendAck() on UAS error = %v, want ErrInvalidState", err)
	}
	for _, name := range []string{"Via", "Authorization", "Proxy-Authorization"} {
		opts := dialog.RequestOptions{Headers: make(sip.Headers).Set(&header.Any{Name: name, Value: "override"})}
		if err := uac.SendAck(ctx, opts); !errors.Is(err, dialog.ErrInvalidMessage) {
			t.Errorf("Dialog.SendAck() with %s error = %v, want ErrInvalidMessage", name, err)
		}
	}
	opts := dialog.RequestOptions{Body: []byte("private-answer")}
	if err := uac.SendAck(ctx, opts); !errors.Is(err, dialog.ErrInvalidMessage) {
		t.Errorf("Dialog.SendAck() without Content-Type error = %v, want ErrInvalidMessage", err)
	}
	if prod.calls != 0 {
		t.Fatalf("producer calls = %d, want 0", prod.calls)
	}
	const sendErr = errors.Error("producer failure")
	prod.err = sendErr
	ctype := &header.ContentType{Type: "application", Subtype: "sdp"}
	opts.Headers = make(sip.Headers).Set(ctype)
	if err := uac.SendAck(ctx, opts); !errors.Is(err, sendErr) {
		t.Fatalf("Dialog.SendAck() error = %v, want producer failure", err)
	}
	if _, err := uac.Snapshot(); !errors.Is(err, dialog.ErrSnapshotUnstable) {
		t.Fatalf("Dialog.Snapshot() error = %v, want ErrSnapshotUnstable", err)
	}
	ack := prod.req
	opts.Body[0]++
	ctype.Type = "tampered"
	prod.err = nil
	if err := uac.SendAck(ctx); err != nil {
		t.Fatalf("Dialog.SendAck() retry error = %v, want nil", err)
	}
	if !ack.Message().Equal(prod.req.Message()) || string(prod.req.Message().Body) != "private-answer" {
		t.Fatal("retry did not preserve the initial ACK")
	}
	before := mustSnapshot(t, uac)
	data, err := json.Marshal(before)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v, want nil", err)
	}
	for _, marker := range []string{"bearer-1", "proxy-1", "private-answer", "cHJpdmF0ZS1hbnN3ZXI=", "Authorization"} {
		if bytes.Contains(data, []byte(marker)) {
			t.Error("snapshot contains transient ACK data")
		}
	}
	const transportErr = errors.Error("transport failure")
	fx.tpA.onSend = func(closeMemSend) error { return transportErr }
	if err := uac.SendAck(ctx); !errors.Is(err, transportErr) {
		t.Fatalf("Dialog.SendAck() on replay error = %v, want %v", err, transportErr)
	}
	assertSameSnap(t, *before, *mustSnapshot(t, uac))
	restored, err := dialog.RestoreDialog(prod, before)
	if err != nil {
		t.Fatalf("RestoreDialog() error = %v, want nil", err)
	}
	if err := restored.SendAck(ctx); !errors.Is(err, dialog.ErrInvalidState) || prod.calls != 3 {
		t.Fatalf("Dialog.SendAck() restored error = %v, calls = %d, want ErrInvalidState, 3", err, prod.calls)
	}
	fx.tpA.onSend = nil
	if snap, err := uac.Snapshot(); err != nil || !snap.Restorable() || snap.Revision != 1 {
		t.Fatalf("Dialog.Snapshot() after failed replay = %+v, %v, want restorable revision 1, nil", snap, err)
	}
	for _, sent := range fx.drainRequests() {
		if sent.tx != nil {
			t.Fatal("stateless ACK carried a client transaction")
		}
	}
	if err := fx.mng.RegisterDialog(uas); err != nil {
		t.Fatalf("Manager.RegisterDialog() on UAS error = %v, want nil", err)
	}
	for range 2 {
		fx.accept(t, ack.Message())
		if snap, err := uas.Snapshot(); err != nil || !snap.Restorable() || snap.Revision != 1 {
			t.Fatalf("Dialog.Snapshot() after inbound ACK on UAS = %+v, %v, want restorable revision 1, nil", snap, err)
		}
	}
}

// credentialedInvite returns the fixture INVITE carrying two
// Authorization and two Proxy-Authorization fields.
func credentialedInvite(tb testing.TB) *sip.Request {
	tb.Helper()

	invite, _ := newInvite(tb)
	digestURI := &sip.URI{Addr: sip.MakeHostAddr("example.test")}
	invite.Headers.Append(
		&header.Authorization{AuthCredentials: &header.DigestCredentials{
			Username: "alice",
			Realm:    "example.test",
			Nonce:    "n1",
			URI:      digestURI,
			Response: "0123456789abcdef0123456789abcdef",
		}},
		&header.Authorization{AuthCredentials: &header.BearerCredentials{Token: "bearer-1"}},
		&header.ProxyAuthorization{AuthCredentials: &header.BearerCredentials{Token: "proxy-1"}},
		&header.ProxyAuthorization{AuthCredentials: &header.DigestCredentials{
			Username: "alice",
			Realm:    "proxy.test",
			Nonce:    "n2",
			URI:      digestURI,
			Response: "fedcba9876543210fedcba9876543210",
		}},
	)
	return invite
}

func hdrVals(tb testing.TB, hdrs sip.Headers, name string) []string {
	tb.Helper()

	hs := hdrs.Get(sip.HeaderName(name))
	vals := make([]string, 0, len(hs))
	for _, h := range hs {
		vals = append(vals, h.RenderValue())
	}
	return vals
}

func TestDialog_SendAck_Concurrent(t *testing.T) {
	t.Parallel()

	invite, _ := newInvite(t)
	uac, prod := recordingUAC(t, invite, newInviteRes(t, invite, sip.ResponseStatusOK, "fork-b"))
	entered, block := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(block) })
	t.Cleanup(release)
	prod.onFirst = func() {
		close(entered)
		<-block
	}
	ctx := t.Context()
	done := make(chan error, 1)
	go func() { done <- errors.Wrap(uac.SendAck(ctx)) }()
	testutil.WaitClosed(t, entered, "ACK producer entry")
	if err := uac.SendAck(ctx, dialog.RequestOptions{}); !errors.Is(err, dialog.ErrInvalidState) {
		t.Errorf("Dialog.SendAck() with replacement options error = %v, want ErrInvalidState", err)
	}
	release()
	if err := testutil.WaitResult(t, done, "initial ACK"); !errors.Is(err, prod.err) || prod.calls != 1 {
		t.Fatalf("initial ACK error = %v, calls = %d, want producer failure, 1", err, prod.calls)
	}
	if err := uac.SendAck(ctx); !errors.Is(err, prod.err) || prod.calls != 2 {
		t.Fatalf("ACK retry error = %v, calls = %d, want producer failure, 2", err, prod.calls)
	}
}

func TestDialog_SendAck_Options(t *testing.T) {
	t.Parallel()

	for name, status := range map[string]sip.ResponseStatus{"early": sip.ResponseStatusRinging, "confirmed": sip.ResponseStatusOK} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			invite := credentialedInvite(t)
			want := invite.Headers.Clone()
			res200B := newInviteRes(t, invite, sip.ResponseStatusOK, "fork-b")
			res200B.Headers.Set(header.RecordRoute{{URI: looseRouteURI()}})
			res := res200B
			if status == sip.ResponseStatusRinging {
				res = newInviteRes(t, invite, status, "fork-b")
			}
			dlg, prod := recordingUAC(t, invite, res)
			creds := invite.Headers.Get("Authorization")[0].(*header.Authorization)
			creds.AuthCredentials.(*header.DigestCredentials).Username = "mallory"
			invite.Headers.Delete("Proxy-Authorization")
			if status == sip.ResponseStatusRinging {
				if err := dlg.SendAck(t.Context()); !errors.Is(err, dialog.ErrInvalidState) || prod.calls != 0 {
					t.Fatalf("early ACK error = %v, calls = %d, want ErrInvalidState, 0", err, prod.calls)
				}
				if changed, err := dlg.Confirm(res200B); err != nil || !changed {
					t.Fatalf("Dialog.Confirm() = %v, %v, want true, nil", changed, err)
				}
			}
			registerRequestDialog(t, dlg)
			// Advance the local counter: the ACK must not consume a number.
			captureInfo(t, dlg, prod)

			body := []byte{0, 1, 255}
			ctype := &header.ContentType{Type: "application", Subtype: "octet-stream"}
			opts := dialog.RequestOptions{Body: body, Headers: make(sip.Headers).Set(ctype)}
			if err := dlg.SendAck(t.Context(), opts); !errors.Is(err, prod.err) {
				t.Fatalf("Dialog.SendAck() error = %v, want producer failure", err)
			}
			ack := prod.req
			body[0] = 99
			ctype.Type = "tampered"
			if err := dlg.SendAck(t.Context()); !errors.Is(err, prod.err) {
				t.Fatalf("Dialog.SendAck() retry error = %v, want producer failure", err)
			}
			if !ack.Message().Equal(prod.req.Message()) {
				t.Fatal("ACK changed on retry")
			}
			target := &sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("bob.example.test")}
			if !target.Equal(ack.URI()) {
				t.Errorf("ACK target = %v, want %v", ack.URI(), target)
			}
			assertRoutes(t, routeHops(ack.Headers()), []wantRoute{{host: "192.0.2.20", port: 5060, flags: []string{"lr"}}})
			if got := ack.Method(); got != sip.RequestMethodAck {
				t.Fatalf("sip.RequestEnvelope.Method() on ack = %v, want %v", got, sip.RequestMethodAck)
			}
			// The ACK reuses the initial INVITE's sequence number, not the
			// dialog's next local number.
			if cseq, ok := ack.Headers().CSeq(); !ok || cseq.SeqNum != 42 || cseq.Method != sip.RequestMethodAck {
				t.Fatalf("ack sip.RequestEnvelope.Headers().CSeq() = %v, want 42 ACK", cseq)
			}
			hdrs := ack.Headers()
			if cid, _ := hdrs.CallID(); string(cid) != testCallID {
				t.Errorf("Call-ID = %q, want %q", cid, testCallID)
			}
			id, err := dialog.IDFromRequest(ack.Message())
			if err != nil || id.LocalTag != "fork-b" || id.RemoteTag != "alice" {
				t.Errorf("IDFromRequest() = %+v, %v, want receiver fork-b and sender alice, nil", id, err)
			}
			via, _ := hdrs.FirstVia()
			branch, _ := via.Branch()
			invVia, _ := invite.Headers.FirstVia()
			invBranch, _ := invVia.Branch()
			if !sip.IsRFC3261Branch(branch) || branch == invBranch {
				t.Errorf("ack Via branch = %q, want fresh RFC 3261 branch != %q", branch, invBranch)
			}
			// Credentials copied byte-for-byte from the actual INVITE.
			for _, name := range []string{"Authorization", "Proxy-Authorization"} {
				if !slices.Equal(hdrVals(t, hdrs, name), hdrVals(t, want, name)) {
					t.Errorf("ACK %s differs from original INVITE", name)
				}
			}
			if !bytes.Equal(ack.Message().Body, []byte{0, 1, 255}) {
				t.Error("ACK body differs from original answer")
			}
			if ct, ok := hdrs.ContentType(); !ok || ct.Type != "application" || ct.Subtype != "octet-stream" {
				t.Errorf("ack Content-Type = %+v, want application/octet-stream", ct)
			}
			if ack.Forwarded() || ack.RemoteAddr().IsValid() || ack.Transport().IsValid() {
				t.Error("ack envelope carries inherited transport metadata")
			}
			// Counters unchanged: the ACK allocates nothing.
			if got := dlg.LocalCSeq(); got != 43 {
				t.Errorf("Dialog.LocalCSeq() = %d, want 43 (ACK consumes nothing)", got)
			}

			if got := dlg.RemoteCSeq(); got != 0 {
				t.Errorf("Dialog.RemoteCSeq() = %d, want 0", got)
			}
		})
	}
}

func TestDialog_SendAck_StrictRoute(t *testing.T) {
	t.Parallel()
	// Strict first hop resolves through Element exactly once, as for
	// ordinary requests.
	invite2, _ := newInvite(t)
	res2 := newInviteRes(t, invite2, sip.ResponseStatusOK, "fork-b")
	res2.Headers.Set(header.Contact{{URI: calleeContactURI()}})
	res2.Headers.Set(header.RecordRoute{
		{URI: looseRouteURI()},
		{URI: strictRouteURI()},
	})

	sdlg, prod := recordingUAC(t, invite2, res2)
	if err := sdlg.SendAck(t.Context()); !errors.Is(err, prod.err) {
		t.Fatalf("Dialog.SendAck() error = %v, want producer failure", err)
	}
	sack := prod.req
	elm := &sip.Element{}
	t.Cleanup(func() { elm.Close() })
	for range 2 {
		trgt, err := elm.ResolveRequestTarget(t.Context(), sack)
		if err != nil {
			t.Fatalf("sip.Element.ResolveRequestTarget() error = %v, want nil", err)
		}
		if got := trgt.Addr.Host(); got != "192.0.2.10" {
			t.Errorf("ack next hop = %q, want strict hop %q", got, "192.0.2.10")
		}
	}
	outURI, _ := sack.URI().(*sip.URI)
	if got := outURI.Addr.Host(); got != "192.0.2.10" {
		t.Fatalf("ack wire Request-URI = %q, want %q", got, "192.0.2.10")
	}
	assertRoutes(t, routeHops(sack.Headers()), []wantRoute{
		{host: "192.0.2.20", port: 5060, flags: []string{"lr"}},
		{host: "192.0.2.30", port: 5060},
	})
}

func TestDialog_SendAck_Establishment(t *testing.T) {
	t.Parallel()

	invite, _ := newInvite(t)
	dlg, prod := recordingUAC(t, invite, newInviteRes(t, invite, sip.ResponseStatusRinging, "fork-b"))
	for _, tc := range []struct {
		name string
		mut  hdrMut
	}{
		{"attempt key", newBranch},
		{"Call-ID", setCallID("other@example.test")},
		{"From tag", setFromTag("alice-x")},
		{"CSeq", setCSeqNum(testInviteSeq + 1)},
	} {
		other := invite.Clone().(*sip.Request)
		tc.mut(other.Headers)
		if _, err := dialog.NewUAC(prod, other, newInviteRes(t, invite, sip.ResponseStatusOK, "fork-b")); !errors.Is(err, dialog.ErrMismatch) {
			t.Errorf("%s: NewUAC() error = %v, want ErrMismatch", tc.name, err)
		}
		res := resCase(sip.ResponseStatusOK, tc.mut)(t, invite)
		if _, err := dlg.Confirm(res); !errors.Is(err, dialog.ErrMismatch) {
			t.Errorf("%s: Dialog.Confirm() error = %v, want ErrMismatch", tc.name, err)
		}
	}
	if _, err := dlg.Confirm(newInviteRes(t, invite, sip.ResponseStatusOK, "fork-c")); !errors.Is(err, dialog.ErrMismatch) {
		t.Errorf("other fork: Dialog.Confirm() error = %v, want ErrMismatch", err)
	}
	if changed, err := dlg.Confirm(newInviteRes(t, invite, sip.ResponseStatusOK, "fork-b")); err != nil || !changed {
		t.Fatalf("Dialog.Confirm() = %v, %v, want true, nil", changed, err)
	}
	if err := dlg.Terminate(t.Context(), nil); err != nil {
		t.Fatalf("Dialog.Terminate() error = %v, want nil", err)
	}
	if err := dlg.SendAck(t.Context()); !errors.Is(err, dialog.ErrTerminated) || prod.calls != 0 {
		t.Fatalf("terminated ACK error = %v, calls = %d, want ErrTerminated, 0", err, prod.calls)
	}
}

func TestDialog_MatchAck(t *testing.T) {
	t.Parallel()

	invite, _ := newInvite(t)
	res200B := newInviteRes(t, invite, sip.ResponseStatusOK, "fork-b")
	uac, err := dialog.NewUAC(newElem(t), invite, res200B)
	if err != nil {
		t.Fatalf("NewUAC() error = %v, want nil", err)
	}
	uas, err := dialog.NewUAS(newElem(t), invite, res200B)
	if err != nil {
		t.Fatalf("NewUAS() error = %v, want nil", err)
	}
	ack := newDiagReq(t, uas.ID(), sip.RequestMethodAck, testInviteSeq)

	// The UAS remote baseline advances past the INVITE number; the ACK
	// still matches the original INVITE CSeq.
	if err := uas.ValidateRequest(newDiagReq(t, uas.ID(), sip.RequestMethodBye, 50)); err != nil {
		t.Fatalf("Dialog.ValidateRequest() on uas error = %v, want nil", err)
	}
	if !uas.MatchAck(ack) {
		t.Fatal("Dialog.MatchAck() on uas = false, want true after remote CSeq advanced")
	}

	uasID := uas.ID()
	badCSeqMethod := newDiagReq(t, uasID, sip.RequestMethodAck, testInviteSeq)
	badCSeqMethod.Headers.Set(&header.CSeq{SeqNum: testInviteSeq, Method: sip.RequestMethodBye})
	cases := []struct {
		name string
		dlg  *dialog.Dialog
		req  *sip.Request
	}{
		{"nil request", uas, nil},
		{
			"wrong Call-ID",
			uas,
			newDiagReq(t, dialog.ID{
				CallID:    "other@example.test",
				LocalTag:  uasID.LocalTag,
				RemoteTag: uasID.RemoteTag,
			}, sip.RequestMethodAck, testInviteSeq),
		},
		{"swapped tags", uas, newDiagReq(t, uac.ID(), sip.RequestMethodAck, testInviteSeq)},
		{"wrong CSeq number", uas, newDiagReq(t, uasID, sip.RequestMethodAck, testInviteSeq+1)},
		{"non-ACK method", uas, newDiagReq(t, uasID, sip.RequestMethodBye, testInviteSeq)},
		{"lowercase ack", uas, newDiagReq(t, uasID, "ack", testInviteSeq)},
		{"mismatched CSeq method", uas, badCSeqMethod},
		{"UAC dialog", uac, ack},
	}
	for _, tt := range cases {
		if tt.dlg.MatchAck(tt.req) {
			t.Errorf("%s: MatchAck() = true, want false", tt.name)
		}
	}

	// Early and terminated UAS dialogs do not recognize an ACK either.
	early, err := dialog.NewUAS(newElem(t), invite, newInviteRes(t, invite, sip.ResponseStatusRinging, "fork-b"))
	if err != nil {
		t.Fatalf("NewUAS(180) error = %v, want nil", err)
	}
	if early.MatchAck(ack) {
		t.Error("early Dialog.MatchAck() on uas = true, want false")
	}
	if err := uas.Terminate(t.Context(), nil); err != nil {
		t.Fatalf("Dialog.Terminate() on uas error = %v, want nil", err)
	}
	if uas.MatchAck(ack) {
		t.Error("terminated Dialog.MatchAck() on uas = true, want false")
	}

	// Recognition never touches sequence state.
	if got := uas.RemoteCSeq(); got != 50 {
		t.Errorf("uas Dialog.RemoteCSeq() = %d, want 50 (MatchAck mutates nothing)", got)
	}
}
