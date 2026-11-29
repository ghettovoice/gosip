package useragent_test

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/useragent"
)

// inviteOffer is an opaque offer payload: the stack never parses media,
// so any typed body is a valid offer.
var inviteOffer = useragent.Body{
	Data:        []byte("v=0\r\no=- 0 0 IN IP4 127.0.0.1\r\ns=-\r\n"),
	ContentType: "application/sdp",
}

// inviteAnswer is the answer payload carried by provisional responses;
// inviteAnswerAlt conflicts with it for the preview-consistency checks.
var (
	inviteAnswer = useragent.Body{
		Data:        []byte("v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=answer\r\n"),
		ContentType: "application/sdp",
	}
	inviteAnswerAlt = useragent.Body{
		Data:        []byte("v=0\r\no=- 2 2 IN IP4 127.0.0.1\r\ns=other\r\n"),
		ContentType: "application/sdp",
	}
)

// newInviteReq builds the untagged initial INVITE envelope the raw peer
// sends to the element addressed by ruri; contact is the peer's own
// reachable address used as the dialog remote target. Optional
// decorators mutate the bare request before it is enveloped.
func newInviteReq(tb testing.TB, ruri, contact *sip.URI, opts ...func(*sip.Request)) *sip.RequestEnvelope {
	tb.Helper()

	caller := &sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("voip.test")}
	callee := &sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("voip.test")}
	req, err := sip.NewRequest(sip.RequestMethodInvite, ruri, caller, callee, sip.RequestOptions{RPort: true})
	if err != nil {
		tb.Fatalf("useragent: sip.NewRequest(INVITE) error = %v, want nil", err)
	}
	req.Headers.Set(header.Contact{{URI: contact}})
	for _, fn := range opts {
		fn(req)
	}
	return sip.NewRequestEnvelope(req)
}

// withHeader adds h to the request at build time.
func withHeader(h sip.Header) func(*sip.Request) {
	return func(req *sip.Request) { req.Headers.Set(h) }
}

// withOffer attaches the opaque offer body and its Content-Type.
func withOffer(tb testing.TB, offer useragent.Body) func(*sip.Request) {
	tb.Helper()
	ct, err := sip.ParseHeader("Content-Type: " + offer.ContentType)
	if err != nil {
		tb.Fatalf("useragent: sip.ParseHeader(Content-Type) error = %v, want nil", err)
	}
	return func(req *sip.Request) {
		req.Body = offer.Data
		req.Headers.Set(ct)
		// The decorator runs after NewRequest stamped Content-Length
		// for an empty body: stream transports frame on this length,
		// so it must cover the attached offer.
		req.Headers.Set(header.ContentLength(len(offer.Data)))
	}
}

// peerAddr returns the loopback address the raw peer socket owns.
func peerAddr(peer *net.UDPConn) netip.AddrPort {
	return peer.LocalAddr().(*net.UDPAddr).AddrPort()
}

// readResExcluding reads wire responses until one whose status is not in
// skip arrives: the INVITE server transaction retransmits its committed
// final on unreliable transports (Timer G), and the automatic 100 Trying
// may land anywhere, so reads must ignore both classes of replay.
func readResExcluding(tb testing.TB, pc net.PacketConn, skip ...sip.ResponseStatus) *sip.ResponseEnvelope {
	tb.Helper()

	for {
		res := readRes(tb, pc)
		if slices.Contains(skip, res.Message().Status) {
			continue
		}
		return res
	}
}

// readNonTrying reads until a response that is not the automatic
// 100 Trying arrives.
func readNonTrying(tb testing.TB, pc net.PacketConn) *sip.ResponseEnvelope {
	tb.Helper()
	return readResExcluding(tb, pc, sip.ResponseStatusTrying)
}

// drainWire reads datagrams for the negative window: every received
// datagram must be a response whose status is in allowed — transaction
// retransmissions of an already-seen answer. Anything else fails the
// test; silence passes.
func drainWire(tb testing.TB, pc net.PacketConn, allowed ...sip.ResponseStatus) {
	tb.Helper()

	if err := pc.SetReadDeadline(time.Now().Add(wireNoResponseWindow)); err != nil {
		tb.Fatalf("useragent: set read deadline: %v", err)
	}

	buf := make([]byte, 64*1024)
	for {
		num, _, err := pc.ReadFrom(buf)
		if err != nil {
			return
		}
		msg, err := sip.ParseMessage(buf[:num])
		if err != nil {
			tb.Fatalf("useragent: parse datagram: %v", err)
		}
		res, ok := msg.(*sip.Response)
		if !ok {
			tb.Fatalf("useragent: unexpected datagram of %d bytes:\n%s", num, buf[:num])
		}
		if !slices.Contains(allowed, res.Status) {
			tb.Fatalf("useragent: unexpected response status %v:\n%s", res.Status, buf[:num])
		}
	}
}

// resToTag extracts the response's To tag or fails.
func resToTag(tb testing.TB, res *sip.ResponseEnvelope) string {
	tb.Helper()

	to, ok := res.Headers().To()
	if !ok || to == nil {
		tb.Fatalf("useragent: response %d has no To header", res.Message().Status)
	}
	tag, ok := to.Tag()
	if !ok || tag == "" {
		tb.Fatalf("useragent: response %d has no To tag", res.Message().Status)
	}
	return tag
}

// resCSeqMethod returns the response's CSeq method, used to distinguish
// a CANCEL transaction answer from an INVITE transaction answer.
func resCSeqMethod(tb testing.TB, res *sip.ResponseEnvelope) sip.RequestMethod {
	tb.Helper()

	cseq, ok := res.Headers().CSeq()
	if !ok || cseq == nil {
		tb.Fatalf("useragent: response %d has no CSeq header", res.Message().Status)
	}
	return cseq.Method
}

// newInDiagReq builds an in-dialog request the raw peer sends to the
// element: the dialog-ID headers match id while CSeq advances the
// remote sequence. A distinct CSeq keeps every probe on its own
// transaction so retransmission replay never answers it.
func newInDiagReq(tb testing.TB, ruri *sip.URI, id dialog.ID, seq uint) *sip.RequestEnvelope {
	tb.Helper()

	caller := &sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("voip.test")}
	callee := &sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("voip.test")}
	req, err := sip.NewRequest(sip.RequestMethodOptions, ruri, caller, callee, sip.RequestOptions{
		CallID:    id.CallID,
		LocalTag:  id.RemoteTag,
		RemoteTag: id.LocalTag,
		SeqNum:    seq,
		RPort:     true,
	})
	if err != nil {
		tb.Fatalf("useragent: sip.NewRequest(OPTIONS in-dialog) error = %v, want nil", err)
	}
	req.Headers.Set(header.Contact{{URI: caller}})
	return sip.NewRequestEnvelope(req)
}

// waitIncoming waits for one retained invite responder within a bounded
// wait.
func waitIncoming(tb testing.TB, ch <-chan *useragent.IncomingInvite) *useragent.IncomingInvite {
	tb.Helper()

	select {
	case in := <-ch:
		return in
	case <-time.After(wireReadTimeout):
		tb.Fatalf("useragent: incoming invite not notified within %s", wireReadTimeout)
		return nil
	}
}

// waitDiag waits for one branch-setup notification within a bounded
// wait.
func waitDiag(tb testing.TB, ch <-chan *dialog.Dialog) *dialog.Dialog {
	tb.Helper()

	select {
	case d := <-ch:
		return d
	case <-time.After(wireReadTimeout):
		tb.Fatalf("useragent: dialog setup not notified within %s", wireReadTimeout)
		return nil
	}
}

// callIDOf extracts the request's Call-ID or fails.
func callIDOf(tb testing.TB, req *sip.RequestEnvelope) string {
	tb.Helper()

	callID, ok := req.Headers().CallID()
	if !ok {
		tb.Fatalf("useragent: request has no Call-ID header")
	}
	return string(callID)
}

func TestIncomingInvite_Claim(t *testing.T) {
	t.Parallel()

	aor := testAOR(t)
	w := newWireElem(t)

	newClaimInvite := func(tb testing.TB, toTag string) *sip.RequestEnvelope {
		tb.Helper()

		target := &sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("voip.test")}
		caller := &sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("voip.test")}
		req, err := sip.NewRequest(sip.RequestMethodInvite, target, caller, target, sip.RequestOptions{RemoteTag: toTag})
		if err != nil {
			tb.Fatalf("sip.NewRequest(INVITE) error = %v, want nil", err)
		}
		return sip.NewRequestEnvelope(req).
			SetTransport(sip.UDPMetadata()).
			SetRemoteAddr(netip.MustParseAddrPort("127.0.0.1:5060")).
			SetLocalAddr(w.addr)
	}

	t.Run("unclaimed without handler reaches next unchanged", func(t *testing.T) {
		t.Parallel()

		ua, err := useragent.New(useragent.Options{AOR: aor})
		if err != nil {
			t.Fatalf("useragent.New() error = %v, want nil", err)
		}
		t.Cleanup(func() { ua.Close() })

		ctx := sip.ContextWithElement(t.Context(), w.elm)
		req := newClaimInvite(t, "")

		var nextCalls atomic.Int32
		var gotReq *sip.RequestEnvelope
		next := sip.RequestReceiverFunc(func(_ context.Context, nextReq *sip.RequestEnvelope) error {
			nextCalls.Add(1)
			gotReq = nextReq
			return errNext
		})

		if err := ua.InterceptInboundRequest(ctx, next, req); !errors.Is(err, errNext) {
			t.Fatalf("ua.InterceptInboundRequest() error = %v, want %v", err, errNext)
		}
		if got := nextCalls.Load(); got != 1 {
			t.Errorf("next receiver calls = %d, want 1", got)
		}
		if gotReq != req {
			t.Errorf("next receiver request changed, want the same envelope")
		}
	})

	t.Run("claimed invite invokes handler once", func(t *testing.T) {
		t.Parallel()

		var calls atomic.Int32
		gotIn := make(chan *useragent.IncomingInvite, 1)
		ua, err := useragent.New(useragent.Options{
			AOR: aor,
			OnInvite: func(_ context.Context, in *useragent.IncomingInvite) {
				calls.Add(1)
				gotIn <- in
			},
		})
		if err != nil {
			t.Fatalf("useragent.New() error = %v, want nil", err)
		}
		t.Cleanup(func() { ua.Close() })

		ctx := sip.ContextWithElement(t.Context(), w.elm)
		req := newClaimInvite(t, "")

		var nextCalls atomic.Int32
		next := sip.RequestReceiverFunc(func(context.Context, *sip.RequestEnvelope) error {
			nextCalls.Add(1)
			return errNext
		})

		if err := ua.InterceptInboundRequest(ctx, next, req); err != nil {
			t.Fatalf("ua.InterceptInboundRequest() error = %v, want nil", err)
		}
		if got := calls.Load(); got != 1 {
			t.Errorf("OnInvite calls = %d, want 1", got)
		}
		if got := nextCalls.Load(); got != 0 {
			t.Errorf("next receiver calls = %d, want 0", got)
		}

		in := waitIncoming(t, gotIn)
		if got, want := callIDOf(t, in.Request()), callIDOf(t, req); got != want {
			t.Errorf("in.Request() Call-ID = %q, want %q", got, want)
		}

		if err := ua.InterceptInboundRequest(ctx, next, req); err != nil {
			t.Fatalf("duplicate INVITE interception error = %v, want nil", err)
		}
		if got := calls.Load(); got != 1 {
			t.Errorf("OnInvite calls after duplicate = %d, want 1", got)
		}
		if got := nextCalls.Load(); got != 0 {
			t.Errorf("next receiver calls after duplicate = %d, want 0", got)
		}
	})

	t.Run("tagged invite falls through", func(t *testing.T) {
		t.Parallel()

		var calls atomic.Int32
		ua, err := useragent.New(useragent.Options{
			AOR: aor,
			OnInvite: func(context.Context, *useragent.IncomingInvite) {
				calls.Add(
					1,
				)
			},
		})
		if err != nil {
			t.Fatalf("useragent.New() error = %v, want nil", err)
		}
		t.Cleanup(func() { ua.Close() })

		ctx := sip.ContextWithElement(t.Context(), w.elm)
		req := newClaimInvite(t, "foreign")

		var nextCalls atomic.Int32
		next := sip.RequestReceiverFunc(func(context.Context, *sip.RequestEnvelope) error {
			nextCalls.Add(1)
			return errNext
		})

		if err := ua.InterceptInboundRequest(ctx, next, req); !errors.Is(err, errNext) {
			t.Fatalf("ua.InterceptInboundRequest() error = %v, want %v", err, errNext)
		}
		if got := calls.Load(); got != 0 {
			t.Errorf("OnInvite calls = %d, want 0", got)
		}
		if got := nextCalls.Load(); got != 1 {
			t.Errorf("next receiver calls = %d, want 1", got)
		}
	})
}

func TestIncomingInvite_RingingDecline(t *testing.T) {
	t.Parallel()

	t.Run("shared to tag and early route lifecycle", func(t *testing.T) {
		t.Parallel()

		gotIn := make(chan *useragent.IncomingInvite, 1)
		fx := newWireFixture(t, useragent.Options{
			// The in-dialog probes must reach the fallback on a retired
			// route: the OPTIONS auto answer would claim them first.
			DisableOptionsAutoAnswer: true,
			OnInvite:                 func(_ context.Context, in *useragent.IncomingInvite) { gotIn <- in },
		})

		contact := uriFor(peerAddr(fx.peer))
		invite := newInviteReq(t,
			uriFor(fx.addr),
			contact,
			withHeader(header.RecordRoute{{URI: contact}}),
		)

		// Holding the first branch-setup handler proves the early route
		// is established before the tagged provisional is exposed: the
		// send cannot pass registration while setup is still running.
		setupGate := make(chan struct{})
		var gateOnce sync.Once
		release := func() { gateOnce.Do(func() { close(setupGate) }) }
		t.Cleanup(release)

		setupDlg := make(chan *dialog.Dialog, 1)
		fx.ua.BindDialogHandler(func(_ context.Context, d *dialog.Dialog) {
			setupDlg <- d
			<-setupGate
		})

		sendReq(t, fx.peer, fx.addr, invite)
		in := waitIncoming(t, gotIn)

		ringErr := make(chan error, 1)
		go func() { ringErr <- in.Ringing(t.Context()) }()

		dlg := waitDiag(t, setupDlg)
		dlgID := dlg.ID()
		release()

		res := readNonTrying(t, fx.peer)
		if got := res.Message().Status; got != sip.ResponseStatusRinging {
			t.Fatalf("provisional status = %v, want %v", got, sip.ResponseStatusRinging)
		}
		tag := resToTag(t, res)
		if tag != dlgID.LocalTag {
			t.Fatalf("180 To tag = %q, want the dialog local tag %q", tag, dlgID.LocalTag)
		}
		if err := waitResCh(t, ringErr, "Ringing() result"); err != nil {
			t.Fatalf("in.Ringing() error = %v, want nil", err)
		}

		// The early route answers in-dialog requests for the exposed tag.
		sendReq(t, fx.peer, fx.addr, newInDiagReq(t, uriFor(fx.addr), dlgID, 2))
		res = readNonTrying(t, fx.peer)
		if res.Message().Status != sip.ResponseStatusMethodNotAllowed {
			t.Fatalf("in-dialog probe status = %v, want %v", res.Message().Status, sip.ResponseStatusMethodNotAllowed)
		}

		// A second 180 carries the same generated tag.
		if err := in.Ringing(t.Context()); err != nil {
			t.Fatalf("in.Ringing() error = %v, want nil", err)
		}
		res = readNonTrying(t, fx.peer)
		if got := res.Message().Status; got != sip.ResponseStatusRinging {
			t.Fatalf("provisional status = %v, want %v", got, sip.ResponseStatusRinging)
		}
		if got := resToTag(t, res); got != tag {
			t.Fatalf("second 180 To tag = %q, want %q", got, tag)
		}

		// Decline commits the single final with the same tag.
		if err := in.Decline(t.Context(), sip.ResponseStatusBusyHere); err != nil {
			t.Fatalf("in.Decline() error = %v, want nil", err)
		}
		res = readNonTrying(t, fx.peer)
		if got := res.Message().Status; got != sip.ResponseStatusBusyHere {
			t.Fatalf("final status = %v, want %v", got, sip.ResponseStatusBusyHere)
		}
		if got := resToTag(t, res); got != tag {
			t.Fatalf("486 To tag = %q, want %q", got, tag)
		}

		// The abandoned branch's route is retired: the same probe now
		// misses the dialog manager and reaches the stateless fallback.
		sendReq(t, fx.peer, fx.addr, newInDiagReq(t, uriFor(fx.addr), dlgID, 3))
		res = readResExcluding(t, fx.peer, sip.ResponseStatusBusyHere)
		if res.Message().Status != sip.ResponseStatusServiceUnavailable {
			t.Fatalf("post-decline in-dialog probe status = %v, want %v",
				res.Message().Status,
				sip.ResponseStatusServiceUnavailable,
			)
		}

		if err := in.Ringing(t.Context()); !errors.Is(err, useragent.ErrResponseFinal) {
			t.Fatalf("in.Ringing() error = %v, want %v", err, useragent.ErrResponseFinal)
		}
		if err := in.Progress(t.Context()); !errors.Is(err, useragent.ErrResponseFinal) {
			t.Fatalf("in.Progress() error = %v, want %v", err, useragent.ErrResponseFinal)
		}
		drainWire(t, fx.peer, sip.ResponseStatusBusyHere)
	})

	t.Run("single final decision", func(t *testing.T) {
		t.Parallel()

		gotIn := make(chan *useragent.IncomingInvite, 1)
		fx := newWireFixture(t, useragent.Options{
			OnInvite: func(_ context.Context, in *useragent.IncomingInvite) { gotIn <- in },
		})

		invite := newInviteReq(t, uriFor(fx.addr), uriFor(peerAddr(fx.peer)))
		sendReq(t, fx.peer, fx.addr, invite)
		in := waitIncoming(t, gotIn)

		// Two concurrent final attempts: one wins, one reports
		// ErrResponseFinal, and the wire sees exactly one final decision.
		errs := make(chan error, 2)
		go func() { errs <- in.Decline(t.Context(), sip.ResponseStatusBusyHere) }()
		go func() { errs <- in.Decline(t.Context(), sip.ResponseStatusDecline) }()

		res := readNonTrying(t, fx.peer)
		if !res.Message().Status.IsFinal() {
			t.Fatalf("response status = %v, want a final", res.Message().Status)
		}
		resToTag(t, res)

		var gotFinal, gotGate int
		for range 2 {
			switch err := waitResCh(t, errs, "Decline() result"); {
			case err == nil:
				gotFinal++
			case errors.Is(err, useragent.ErrResponseFinal):
				gotGate++
			default:
				t.Fatalf("in.Decline() error = %v, want nil or %v", err, useragent.ErrResponseFinal)
			}
		}
		if gotFinal != 1 || gotGate != 1 {
			t.Fatalf("concurrent Decline results = (%d ok, %d final), want (1, 1)", gotFinal, gotGate)
		}
		if err := in.Decline(t.Context(), sip.ResponseStatusBusyHere); !errors.Is(err, useragent.ErrResponseFinal) {
			t.Fatalf("in.Decline() error = %v, want %v", err, useragent.ErrResponseFinal)
		}
		drainWire(t, fx.peer, sip.ResponseStatusBusyHere, sip.ResponseStatusDecline)
	})

	t.Run("no provisional after final", func(t *testing.T) {
		t.Parallel()

		gotIn := make(chan *useragent.IncomingInvite, 1)
		fx := newWireFixture(t, useragent.Options{
			OnInvite: func(_ context.Context, in *useragent.IncomingInvite) { gotIn <- in },
		})

		// Hold an admitted 180 inside the outbound send path, then race
		// a final against it: the send slot keeps the provisional ahead
		// of the final on the wire and no provisional follows the final.
		entered := make(chan struct{}, 1)
		gate := make(chan struct{})
		var gateOnce sync.Once
		release := func() { gateOnce.Do(func() { close(gate) }) }
		t.Cleanup(release)
		fx.elm.UseComponent(sip.OutboundResponseInterceptorFunc(func(ctx context.Context, next sip.ResponseSender, res *sip.ResponseEnvelope, opts ...sip.SendResponseOptions) error {
			if res.Message().Status.Equal(sip.ResponseStatusRinging) {
				select {
				case entered <- struct{}{}:
				default:
				}
				select {
				case <-gate:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return next.SendResponse(ctx, res, opts...)
		}))

		invite := newInviteReq(t, uriFor(fx.addr), uriFor(peerAddr(fx.peer)))
		sendReq(t, fx.peer, fx.addr, invite)
		in := waitIncoming(t, gotIn)

		ringErr := make(chan error, 1)
		go func() { ringErr <- in.Ringing(t.Context()) }()
		select {
		case <-entered:
		case <-time.After(wireReadTimeout):
			t.Fatalf("useragent: 180 send not admitted within %s", wireReadTimeout)
		}

		decErr := make(chan error, 1)
		go func() { decErr <- in.Decline(t.Context(), sip.ResponseStatusBusyHere) }()
		release()

		res := readNonTrying(t, fx.peer)
		if got := res.Message().Status; got != sip.ResponseStatusRinging {
			t.Fatalf("first response status = %v, want %v", got, sip.ResponseStatusRinging)
		}
		res = readNonTrying(t, fx.peer)
		if got := res.Message().Status; got != sip.ResponseStatusBusyHere {
			t.Fatalf("second response status = %v, want %v", got, sip.ResponseStatusBusyHere)
		}
		if err := waitResCh(t, ringErr, "Ringing() result"); err != nil {
			t.Fatalf("in.Ringing() error = %v, want nil", err)
		}
		if err := waitResCh(t, decErr, "Decline() result"); err != nil {
			t.Fatalf("in.Decline() error = %v, want nil", err)
		}
		drainWire(t, fx.peer, sip.ResponseStatusBusyHere)
	})
}

func TestIncomingInvite_CancelMatch(t *testing.T) {
	t.Parallel()

	newCancel := func(tb testing.TB, invite *sip.RequestEnvelope) *sip.RequestEnvelope {
		tb.Helper()

		cancel, err := sip.NewCancelRequestEnvelope(invite)
		if err != nil {
			tb.Fatalf("useragent: sip.NewCancelRequestEnvelope() error = %v, want nil", err)
		}
		return cancel
	}

	// readCancelPair collects the 200-on-CANCEL and 487-on-INVITE
	// answers a matched pre-final CANCEL produces.
	readCancelPair := func(tb testing.TB, pc net.PacketConn) {
		tb.Helper()

		var sawCancelOK, saw487 bool
		for !sawCancelOK || !saw487 {
			res := readRes(tb, pc)
			switch {
			case res.Message().Status.Equal(sip.ResponseStatusTrying):
			case resCSeqMethod(tb, res).Equal(sip.RequestMethodCancel) &&
				res.Message().Status.Equal(sip.ResponseStatusOK):
				sawCancelOK = true
			case resCSeqMethod(tb, res).Equal(sip.RequestMethodInvite) &&
				res.Message().Status.Equal(sip.ResponseStatusRequestTerminated):
				saw487 = true
			default:
				t.Fatalf("unexpected response status = %v CSeq method = %v",
					res.Message().Status,
					resCSeqMethod(tb, res),
				)
			}
		}
	}

	t.Run("cancel before final", func(t *testing.T) {
		t.Parallel()

		var cancelCalls atomic.Int32
		gotIn := make(chan *useragent.IncomingInvite, 1)
		fx := newWireFixture(t, useragent.Options{
			OnInvite: func(_ context.Context, in *useragent.IncomingInvite) {
				in.OnCancel(func() { cancelCalls.Add(1) })
				gotIn <- in
			},
		})

		invite := newInviteReq(t, uriFor(fx.addr), uriFor(peerAddr(fx.peer)))
		sendReq(t, fx.peer, fx.addr, invite)
		waitIncoming(t, gotIn)

		cancel := newCancel(t, invite)
		sendReq(t, fx.peer, fx.addr, cancel)

		// The CANCEL gets its own stateful 200 while the INVITE exchange
		// ends with the single 487 the cancel decision produced.
		readCancelPair(t, fx.peer)
		if got := cancelCalls.Load(); got != 1 {
			t.Fatalf("opts.OnCancel calls = %d, want 1", got)
		}

		// A retransmission of the same CANCEL is matched by its own
		// transaction and replays 200 without deciding the INVITE again.
		sendReq(t, fx.peer, fx.addr, cancel)
		res := readResExcluding(t, fx.peer, sip.ResponseStatusTrying, sip.ResponseStatusRequestTerminated)
		if !resCSeqMethod(t, res).Equal(sip.RequestMethodCancel) ||
			!res.Message().Status.Equal(sip.ResponseStatusOK) {
			t.Fatalf("retransmitted CANCEL response = %v CSeq method = %v, want 200 CANCEL",
				res.Message().Status,
				resCSeqMethod(t, res),
			)
		}
		drainWire(t, fx.peer, sip.ResponseStatusTrying, sip.ResponseStatusRequestTerminated)
		if got := cancelCalls.Load(); got != 1 {
			t.Fatalf("opts.OnCancel calls = %d, want 1", got)
		}
	})

	t.Run("cancel after final still answers", func(t *testing.T) {
		t.Parallel()

		var cancelCalls atomic.Int32
		gotIn := make(chan *useragent.IncomingInvite, 1)
		fx := newWireFixture(t, useragent.Options{
			OnInvite: func(_ context.Context, in *useragent.IncomingInvite) {
				in.OnCancel(func() { cancelCalls.Add(1) })
				gotIn <- in
			},
		})

		invite := newInviteReq(t, uriFor(fx.addr), uriFor(peerAddr(fx.peer)))
		sendReq(t, fx.peer, fx.addr, invite)
		in := waitIncoming(t, gotIn)

		if err := in.Decline(t.Context(), sip.ResponseStatusBusyHere); err != nil {
			t.Fatalf("in.Decline() error = %v, want nil", err)
		}
		res := readNonTrying(t, fx.peer)
		if got := res.Message().Status; got != sip.ResponseStatusBusyHere {
			t.Fatalf("final status = %v, want %v", got, sip.ResponseStatusBusyHere)
		}

		// Ownership survives the final: a matching CANCEL still gets its
		// own 200 but produces no additional INVITE final decision.
		sendReq(t, fx.peer, fx.addr, newCancel(t, invite))
		res = readResExcluding(t, fx.peer, sip.ResponseStatusTrying, sip.ResponseStatusBusyHere)
		if !resCSeqMethod(t, res).Equal(sip.RequestMethodCancel) ||
			!res.Message().Status.Equal(sip.ResponseStatusOK) {
			t.Fatalf("CANCEL response = %v CSeq method = %v, want 200 CANCEL",
				res.Message().Status,
				resCSeqMethod(t, res),
			)
		}
		drainWire(t, fx.peer, sip.ResponseStatusTrying, sip.ResponseStatusBusyHere)
	})

	t.Run("cancel matching is element scoped", func(t *testing.T) {
		t.Parallel()

		gotIn := make(chan *useragent.IncomingInvite, 1)
		fx := newWireFixture(t, useragent.Options{
			OnInvite: func(_ context.Context, in *useragent.IncomingInvite) { gotIn <- in },
		})

		// The same user agent mounted on a second element shares dialog
		// lookup but not transaction ownership.
		w2 := newWireElem(t)
		if unbind := w2.elm.UseComponent(fx.ua); unbind == nil {
			t.Fatal("elm.UseComponent() unbind = nil, want non-nil")
		}
		peer2 := newRawPeer(t)

		invite := newInviteReq(t, uriFor(fx.addr), uriFor(peerAddr(fx.peer)))
		sendReq(t, fx.peer, fx.addr, invite)
		waitIncoming(t, gotIn)

		// A CANCEL whose key matches the INVITE transaction on A but
		// arriving on B passes to the fallback and decides nothing.
		cancel := newCancel(t, invite)
		sendReq(t, peer2, w2.addr, cancel)
		res := readRes(t, peer2)
		if got := res.Message().Status; got != sip.ResponseStatusServiceUnavailable {
			t.Fatalf("CANCEL on wrong element response = %v, want %v",
				got,
				sip.ResponseStatusServiceUnavailable,
			)
		}
		drainWire(t, fx.peer, sip.ResponseStatusTrying)

		// An unmatched CANCEL to the original element falls through too.
		other := newInviteReq(t, uriFor(fx.addr), uriFor(peerAddr(fx.peer)))
		sendReq(t, fx.peer, fx.addr, newCancel(t, other))
		res = readResExcluding(t, fx.peer, sip.ResponseStatusTrying)
		if got := res.Message().Status; got != sip.ResponseStatusServiceUnavailable {
			t.Fatalf("unmatched CANCEL response = %v, want %v",
				got,
				sip.ResponseStatusServiceUnavailable,
			)
		}

		// The same CANCEL on the receiving element still gets 200/487.
		sendReq(t, fx.peer, fx.addr, cancel)
		readCancelPair(t, fx.peer)
	})
}

func TestIncomingInvite_Progress(t *testing.T) {
	t.Parallel()

	t.Run("answer preview and early dialog", func(t *testing.T) {
		t.Parallel()

		gotIn := make(chan *useragent.IncomingInvite, 1)
		setupDlg := make(chan *dialog.Dialog, 1)
		fx := newWireFixture(t, useragent.Options{
			OnInvite: func(_ context.Context, in *useragent.IncomingInvite) { gotIn <- in },
		})
		fx.ua.BindDialogHandler(func(_ context.Context, d *dialog.Dialog) { setupDlg <- d })

		invite := newInviteReq(t, uriFor(fx.addr), uriFor(peerAddr(fx.peer)), withOffer(t, inviteOffer))
		sendReq(t, fx.peer, fx.addr, invite)
		in := waitIncoming(t, gotIn)

		if err := in.Ringing(t.Context()); err != nil {
			t.Fatalf("in.Ringing() error = %v, want nil", err)
		}
		res := readNonTrying(t, fx.peer)
		if got := res.Message().Status; got != sip.ResponseStatusRinging {
			t.Fatalf("provisional status = %v, want %v", got, sip.ResponseStatusRinging)
		}
		tag := resToTag(t, res)
		dlg := waitDiag(t, setupDlg)
		dlgID := dlg.ID()
		if tag != dlgID.LocalTag {
			t.Fatalf("180 To tag = %q, want the dialog local tag %q", tag, dlgID.LocalTag)
		}

		// Progress carries the answer on the same dialog and tag.
		if err := in.Progress(t.Context(), useragent.ProgressOptions{Body: inviteAnswer}); err != nil {
			t.Fatalf("in.Progress() error = %v, want nil", err)
		}
		res = readNonTrying(t, fx.peer)
		if got := res.Message().Status; got != sip.ResponseStatusSessionProgress {
			t.Fatalf("provisional status = %v, want %v", got, sip.ResponseStatusSessionProgress)
		}
		if got := resToTag(t, res); got != tag {
			t.Fatalf("183 To tag = %q, want %q", got, tag)
		}
		if got := res.Message().Body; string(got) != string(inviteAnswer.Data) {
			t.Fatalf("183 body = %q, want %q", got, inviteAnswer.Data)
		}
		if ct, ok := res.Headers().ContentType(); !ok || ct == nil ||
			ct.RenderValue() != inviteAnswer.ContentType {
			t.Fatalf("183 Content-Type = %v, want %q", ct, inviteAnswer.ContentType)
		}

		// The early route established before the provisional stays live.
		sendReq(t, fx.peer, fx.addr, newInDiagReq(t, uriFor(fx.addr), dlgID, 2))
		res = readNonTrying(t, fx.peer)
		if res.Message().Status != sip.ResponseStatusMethodNotAllowed {
			t.Fatalf("in-dialog probe status = %v, want %v",
				res.Message().Status,
				sip.ResponseStatusMethodNotAllowed,
			)
		}

		// A duplicate identical preview is legal; a conflicting second
		// preview is rejected before the wire.
		if err := in.Progress(t.Context(), useragent.ProgressOptions{Body: inviteAnswer}); err != nil {
			t.Fatalf("in.Progress() duplicate error = %v, want nil", err)
		}
		res = readNonTrying(t, fx.peer)
		if got := res.Message().Status; got != sip.ResponseStatusSessionProgress {
			t.Fatalf("provisional status = %v, want %v", got, sip.ResponseStatusSessionProgress)
		}
		if err := in.Progress(t.Context(), useragent.ProgressOptions{Body: inviteAnswerAlt}); !errors.Is(err, useragent.ErrInvalidRequest) {
			t.Fatalf("in.Progress() conflicting error = %v, want %v", err, useragent.ErrInvalidRequest)
		}

		if err := in.Decline(t.Context(), sip.ResponseStatusBusyHere); err != nil {
			t.Fatalf("in.Decline() error = %v, want nil", err)
		}
		res = readNonTrying(t, fx.peer)
		if got := res.Message().Status; got != sip.ResponseStatusBusyHere {
			t.Fatalf("final status = %v, want %v", got, sip.ResponseStatusBusyHere)
		}
		if err := in.Progress(t.Context()); !errors.Is(err, useragent.ErrResponseFinal) {
			t.Fatalf("in.Progress() error = %v, want %v", err, useragent.ErrResponseFinal)
		}
	})

	t.Run("offerless invite rejects bodied progress", func(t *testing.T) {
		t.Parallel()

		gotIn := make(chan *useragent.IncomingInvite, 1)
		fx := newWireFixture(t, useragent.Options{
			OnInvite: func(_ context.Context, in *useragent.IncomingInvite) { gotIn <- in },
		})

		invite := newInviteReq(t, uriFor(fx.addr), uriFor(peerAddr(fx.peer)))
		sendReq(t, fx.peer, fx.addr, invite)
		in := waitIncoming(t, gotIn)

		if err := in.Progress(t.Context(), useragent.ProgressOptions{Body: inviteAnswer}); !errors.Is(err, useragent.ErrInvalidRequest) {
			t.Fatalf("in.Progress() error = %v, want %v", err, useragent.ErrInvalidRequest)
		}
		// A bodyless Progress stays a plain informational provisional.
		if err := in.Progress(t.Context()); err != nil {
			t.Fatalf("in.Progress() error = %v, want nil", err)
		}
		res := readNonTrying(t, fx.peer)
		if got := res.Message().Status; got != sip.ResponseStatusSessionProgress {
			t.Fatalf("provisional status = %v, want %v", got, sip.ResponseStatusSessionProgress)
		}
		if got := len(res.Message().Body); got != 0 {
			t.Fatalf("183 body length = %d, want 0", got)
		}
	})

	t.Run("failed first preview does not commit", func(t *testing.T) {
		t.Parallel()

		gotIn := make(chan *useragent.IncomingInvite, 1)
		fx := newWireFixture(t, useragent.Options{
			OnInvite: func(_ context.Context, in *useragent.IncomingInvite) { gotIn <- in },
		})
		dlgCh := make(chan *dialog.Dialog, 2)
		fx.ua.BindDialogHandler(func(_ context.Context, d *dialog.Dialog) { dlgCh <- d })

		// Inject one transport failure on the first 183 send.
		var failOnce atomic.Bool
		failOnce.Store(true)
		injected := errors.New("injected send failure")
		fx.elm.UseComponent(sip.OutboundResponseInterceptorFunc(func(ctx context.Context, next sip.ResponseSender, res *sip.ResponseEnvelope, opts ...sip.SendResponseOptions) error {
			if res.Message().Status.Equal(sip.ResponseStatusSessionProgress) &&
				failOnce.CompareAndSwap(true, false) {
				return injected
			}
			return next.SendResponse(ctx, res, opts...)
		}))

		invite := newInviteReq(t, uriFor(fx.addr), uriFor(peerAddr(fx.peer)), withOffer(t, inviteOffer))
		sendReq(t, fx.peer, fx.addr, invite)
		in := waitIncoming(t, gotIn)

		if err := in.Progress(t.Context(), useragent.ProgressOptions{Body: inviteAnswer}); !errors.Is(err, injected) {
			t.Fatalf("in.Progress() error = %v, want %v", err, injected)
		}
		failed := waitDiag(t, dlgCh)
		waitChan(t, failed.Done(), "failed early dialog termination")

		// A retransmitted INVITE must not expose the failed preview.
		sendReq(t, fx.peer, fx.addr, invite)
		drainWire(t, fx.peer, sip.ResponseStatusTrying)

		// The failed send committed no preview, so a different answer is
		// still allowed.
		if err := in.Progress(t.Context(), useragent.ProgressOptions{Body: inviteAnswerAlt}); err != nil {
			t.Fatalf("in.Progress() error = %v, want nil", err)
		}
		res := readNonTrying(t, fx.peer)
		if got := res.Message().Status; got != sip.ResponseStatusSessionProgress {
			t.Fatalf("provisional status = %v, want %v", got, sip.ResponseStatusSessionProgress)
		}
		if got := res.Message().Body; string(got) != string(inviteAnswerAlt.Data) {
			t.Fatalf("183 body = %q, want %q", got, inviteAnswerAlt.Data)
		}
		early := waitDiag(t, dlgCh)
		if early == failed || early.ID() != failed.ID() {
			t.Fatalf("second early dialog = %p (%v), want a new dialog with ID %v", early, early.ID(), failed.ID())
		}
		sess, err := in.Accept(t.Context())
		if err != nil || sess == nil {
			t.Fatalf("Accept() session = %p, error = %v; want non-nil, nil", sess, err)
		}
		if sess.Dialog() != early {
			t.Fatalf("Accept() session dialog = %p, want %p", sess.Dialog(), early)
		}
		final := readNonTrying(t, fx.peer)
		if msg := final.Message(); msg.Status != sip.ResponseStatusOK || string(msg.Body) != string(inviteAnswerAlt.Data) {
			t.Fatalf("final response = %v with %q, want 200 with %q", msg.Status, msg.Body, inviteAnswerAlt.Data)
		}
		sendReq(t, fx.peer, fx.addr,
			newDiagReq(t, uriFor(fx.addr), early.ID(), sip.RequestMethodAck, inviteSeq(t, invite)))
	})
}

func TestIncomingInvite_Require100rel(t *testing.T) {
	t.Parallel()

	t.Run("require 100rel rejected with 420", func(t *testing.T) {
		t.Parallel()

		var calls atomic.Int32
		fx := newWireFixture(t, useragent.Options{
			OnInvite: func(context.Context, *useragent.IncomingInvite) {
				calls.Add(
					1,
				)
			},
		})

		invite := newInviteReq(t,
			uriFor(fx.addr),
			uriFor(peerAddr(fx.peer)),
			withHeader(header.Require{header.OptionTag("100rel")}),
		)
		sendReq(t, fx.peer, fx.addr, invite)

		res := readNonTrying(t, fx.peer)
		if got := res.Message().Status; got != sip.ResponseStatusBadExtension {
			t.Fatalf("response status = %v, want %v", got, sip.ResponseStatusBadExtension)
		}
		var unsupported bool
		for _, h := range res.Headers().Get("Unsupported") {
			var tags []header.OptionTag
			switch u := h.(type) {
			case header.Unsupported:
				tags = u
			case *header.Unsupported:
				tags = *u
			}
			for _, tag := range tags {
				if tag.Equal(header.OptionTag("100rel")) {
					unsupported = true
				}
			}
		}
		if !unsupported {
			t.Fatalf("420 lacks Unsupported: 100rel, headers = %v", res.Headers().Get("Unsupported"))
		}
		if got := calls.Load(); got != 0 {
			t.Fatalf("opts.OnInvite calls = %d, want 0", got)
		}

		// The 420 is stateful: a retransmitted INVITE replays it instead
		// of redispatching.
		sendReq(t, fx.peer, fx.addr, invite)
		res = readResExcluding(t, fx.peer, sip.ResponseStatusTrying)
		if got := res.Message().Status; got != sip.ResponseStatusBadExtension {
			t.Fatalf("retransmission response status = %v, want %v", got, sip.ResponseStatusBadExtension)
		}
		if got := calls.Load(); got != 0 {
			t.Fatalf("opts.OnInvite calls = %d, want 0", got)
		}
	})

	t.Run("supported 100rel ignored", func(t *testing.T) {
		t.Parallel()

		gotIn := make(chan *useragent.IncomingInvite, 1)
		fx := newWireFixture(t, useragent.Options{
			OnInvite: func(_ context.Context, in *useragent.IncomingInvite) { gotIn <- in },
		})

		invite := newInviteReq(t,
			uriFor(fx.addr),
			uriFor(peerAddr(fx.peer)),
			withHeader(header.Supported{header.OptionTag("100rel")}),
		)
		sendReq(t, fx.peer, fx.addr, invite)

		in := waitIncoming(t, gotIn)
		if err := in.Ringing(t.Context()); err != nil {
			t.Fatalf("in.Ringing() error = %v, want nil", err)
		}
		res := readNonTrying(t, fx.peer)
		if got := res.Message().Status; got != sip.ResponseStatusRinging {
			t.Fatalf("provisional status = %v, want %v", got, sip.ResponseStatusRinging)
		}
	})
}
