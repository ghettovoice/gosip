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
		tb.Fatalf("sip.NewRequest(INVITE) error = %v, want nil", err)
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
		tb.Fatalf("sip.ParseHeader(Content-Type) error = %v, want nil", err)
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

// resToTag extracts the response's To tag or fails.
func resToTag(tb testing.TB, res *sip.ResponseEnvelope) string {
	tb.Helper()

	to, ok := res.Headers().To()
	if !ok || to == nil {
		tb.Fatalf("response %d has no To header", res.Message().Status)
	}
	tag, ok := to.Tag()
	if !ok || tag == "" {
		tb.Fatalf("response %d has no To tag", res.Message().Status)
	}
	return tag
}

// resCSeqMethod returns the response's CSeq method, used to distinguish
// a CANCEL transaction answer from an INVITE transaction answer.
func resCSeqMethod(tb testing.TB, res *sip.ResponseEnvelope) sip.RequestMethod {
	tb.Helper()

	cseq, ok := res.Headers().CSeq()
	if !ok || cseq == nil {
		tb.Fatalf("response %d has no CSeq header", res.Message().Status)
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
		tb.Fatalf("sip.NewRequest(OPTIONS in-dialog) error = %v, want nil", err)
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
		tb.Fatalf("incoming invite not notified within %s", wireReadTimeout)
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
		tb.Fatalf("dialog setup not notified within %s", wireReadTimeout)
		return nil
	}
}

func TestIncomingInvite_RingingDecline_Integration(t *testing.T) {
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
		tap := newWireTap(t, fx.elm)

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
		fx.ua.BindDialogHandler(useragent.DialogHandlerFunc(func(_ context.Context, d *dialog.Dialog) {
			setupDlg <- d
			<-setupGate
		}))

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
			t.Fatalf("IncomingInvite.Ringing() on in error = %v, want nil", err)
		}

		// The early route answers in-dialog requests for the exposed tag.
		sendReq(t, fx.peer, fx.addr, newInDiagReq(t, uriFor(fx.addr), dlgID, 2))
		res = readNonTrying(t, fx.peer)
		if res.Message().Status != sip.ResponseStatusMethodNotAllowed {
			t.Fatalf("in-dialog probe status = %v, want %v", res.Message().Status, sip.ResponseStatusMethodNotAllowed)
		}

		// A second 180 carries the same generated tag.
		if err := in.Ringing(t.Context()); err != nil {
			t.Fatalf("IncomingInvite.Ringing() on in error = %v, want nil", err)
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
			t.Fatalf("IncomingInvite.Decline() on in error = %v, want nil", err)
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

		mark := len(tap.getOutRess())
		if err := in.Ringing(t.Context()); !errors.Is(err, useragent.ErrResponseFinal) {
			t.Fatalf("IncomingInvite.Ringing() on in error = %v, want %v", err, useragent.ErrResponseFinal)
		}
		if err := in.Progress(t.Context()); !errors.Is(err, useragent.ErrResponseFinal) {
			t.Fatalf("IncomingInvite.Progress() on in error = %v, want %v", err, useragent.ErrResponseFinal)
		}
		tapDrain(t, tap, mark, sip.ResponseStatusBusyHere)
	})

	t.Run("single final decision", func(t *testing.T) {
		t.Parallel()

		gotIn := make(chan *useragent.IncomingInvite, 1)
		fx := newWireFixture(t, useragent.Options{
			OnInvite: func(_ context.Context, in *useragent.IncomingInvite) { gotIn <- in },
		})
		tap := newWireTap(t, fx.elm)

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
		wantFinal := res.Message().Status
		resToTag(t, res)

		var gotFinal, gotGate int
		for range 2 {
			switch err := waitResCh(t, errs, "Decline() result"); {
			case err == nil:
				gotFinal++
			case errors.Is(err, useragent.ErrResponseFinal):
				gotGate++
			default:
				t.Fatalf("IncomingInvite.Decline() on in error = %v, want nil or %v", err, useragent.ErrResponseFinal)
			}
		}
		if gotFinal != 1 || gotGate != 1 {
			t.Fatalf("concurrent Decline results = (%d ok, %d final), want (1, 1)", gotFinal, gotGate)
		}
		if err := in.Decline(t.Context(), sip.ResponseStatusBusyHere); !errors.Is(err, useragent.ErrResponseFinal) {
			t.Fatalf("IncomingInvite.Decline() on in error = %v, want %v", err, useragent.ErrResponseFinal)
		}
		// From the start only the automatic Trying and the observed winner
		// (plus its same-status retries) may appear; the loser's status
		// never reached the wire.
		tapDrain(t, tap, 0, sip.ResponseStatusTrying, wantFinal)
	})

	t.Run("no provisional after final", func(t *testing.T) {
		t.Parallel()

		gotIn := make(chan *useragent.IncomingInvite, 1)
		fx := newWireFixture(t, useragent.Options{
			OnInvite: func(_ context.Context, in *useragent.IncomingInvite) { gotIn <- in },
		})
		tap := newWireTap(t, fx.elm)

		// Hold an admitted 180 inside the outbound send path, then race
		// a final against it: the send slot keeps the provisional ahead
		// of the final on the wire and no provisional follows the final.
		entered := make(chan struct{}, 1)
		gate := make(chan struct{})
		var gateOnce sync.Once
		release := func() { gateOnce.Do(func() { close(gate) }) }
		t.Cleanup(release)
		fx.elm.UseComponent(sip.OutboundResponseInterceptorFunc(func(
			ctx context.Context,
			next sip.ResponseSender,
			res *sip.ResponseEnvelope,
			opts ...sip.SendResponseOptions,
		) error {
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
			t.Fatalf("180 send not admitted within %s", wireReadTimeout)
		}

		decErr := make(chan error, 1)
		go func() { decErr <- in.Decline(t.Context(), sip.ResponseStatusBusyHere) }()
		release()

		res := readNonTrying(t, fx.peer)
		if got := res.Message().Status; got != sip.ResponseStatusRinging {
			t.Fatalf("first response status = %v, want %v", got, sip.ResponseStatusRinging)
		}
		// The provisional is visibly on the wire; only the final phase
		// may still send.
		mark := len(tap.getOutRess())
		res = readNonTrying(t, fx.peer)
		if got := res.Message().Status; got != sip.ResponseStatusBusyHere {
			t.Fatalf("second response status = %v, want %v", got, sip.ResponseStatusBusyHere)
		}
		if err := waitResCh(t, ringErr, "Ringing() result"); err != nil {
			t.Fatalf("IncomingInvite.Ringing() on in error = %v, want nil", err)
		}
		if err := waitResCh(t, decErr, "Decline() result"); err != nil {
			t.Fatalf("IncomingInvite.Decline() on in error = %v, want nil", err)
		}
		tapDrain(t, tap, mark, sip.ResponseStatusTrying, sip.ResponseStatusBusyHere)
	})
}

func TestIncomingInvite_CancelMatch_Integration(t *testing.T) {
	t.Parallel()

	newCancel := func(tb testing.TB, invite *sip.RequestEnvelope) *sip.RequestEnvelope {
		tb.Helper()

		cancel, err := sip.NewCancelRequestEnvelope(invite)
		if err != nil {
			tb.Fatalf("sip.NewCancelRequestEnvelope() error = %v, want nil", err)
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
		tap := newWireTap(t, fx.elm)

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
		if !resCSeqMethod(t, res).Equal(sip.RequestMethodCancel) || !res.Message().Status.Equal(sip.ResponseStatusOK) {
			t.Fatalf("retransmitted CANCEL response = %v CSeq method = %v, want 200 CANCEL",
				res.Message().Status,
				resCSeqMethod(t, res),
			)
		}
		tapDrain(t, tap, 0,
			sip.ResponseStatusTrying,
			sip.ResponseStatusRequestTerminated,
			sip.ResponseStatusOK)
		// Every captured 200 must answer the CANCEL, never the INVITE.
		for _, r := range tap.getOutRess() {
			if !r.Status.Equal(sip.ResponseStatusOK) {
				continue
			}
			if m := resCSeqMethod(t, sip.NewResponseEnvelope(r)); !m.Equal(sip.RequestMethodCancel) {
				t.Fatalf("outbound 200 CSeq method = %v, want %v", m, sip.RequestMethodCancel)
			}
		}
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
		tap := newWireTap(t, fx.elm)

		invite := newInviteReq(t, uriFor(fx.addr), uriFor(peerAddr(fx.peer)))
		sendReq(t, fx.peer, fx.addr, invite)
		in := waitIncoming(t, gotIn)

		if err := in.Decline(t.Context(), sip.ResponseStatusBusyHere); err != nil {
			t.Fatalf("IncomingInvite.Decline() on in error = %v, want nil", err)
		}
		res := readNonTrying(t, fx.peer)
		if got := res.Message().Status; got != sip.ResponseStatusBusyHere {
			t.Fatalf("final status = %v, want %v", got, sip.ResponseStatusBusyHere)
		}

		// Ownership survives the final: a matching CANCEL still gets its
		// own 200 but produces no additional INVITE final decision.
		sendReq(t, fx.peer, fx.addr, newCancel(t, invite))
		res = readResExcluding(t, fx.peer, sip.ResponseStatusTrying, sip.ResponseStatusBusyHere)
		if !resCSeqMethod(t, res).Equal(sip.RequestMethodCancel) || !res.Message().Status.Equal(sip.ResponseStatusOK) {
			t.Fatalf("CANCEL response = %v CSeq method = %v, want 200 CANCEL",
				res.Message().Status,
				resCSeqMethod(t, res),
			)
		}
		tapDrain(t, tap, 0,
			sip.ResponseStatusTrying,
			sip.ResponseStatusBusyHere,
			sip.ResponseStatusOK)
		// Every captured 200 must answer the CANCEL, never the INVITE.
		for _, r := range tap.getOutRess() {
			if !r.Status.Equal(sip.ResponseStatusOK) {
				continue
			}
			if m := resCSeqMethod(t, sip.NewResponseEnvelope(r)); !m.Equal(sip.RequestMethodCancel) {
				t.Fatalf("outbound 200 CSeq method = %v, want %v", m, sip.RequestMethodCancel)
			}
		}
	})

	t.Run("cancel matching is element scoped", func(t *testing.T) {
		t.Parallel()

		gotIn := make(chan *useragent.IncomingInvite, 1)
		fx := newWireFixture(t, useragent.Options{
			OnInvite: func(_ context.Context, in *useragent.IncomingInvite) { gotIn <- in },
		})
		tap := newWireTap(t, fx.elm)

		// A distinct endpoint with the same address of record has no
		// ownership of the first endpoint's INVITE transaction.
		endpoint2 := newWireUA(t, useragent.Options{AOR: testAOR(t)})
		peer2 := newRawPeer(t)

		invite := newInviteReq(t, uriFor(fx.addr), uriFor(peerAddr(fx.peer)))
		sendReq(t, fx.peer, fx.addr, invite)
		waitIncoming(t, gotIn)

		// A CANCEL whose key matches the INVITE transaction on A but
		// arriving on B passes to the fallback and decides nothing.
		cancel := newCancel(t, invite)
		sendReq(t, peer2, endpoint2.addr, cancel)
		res := readRes(t, peer2)
		if got := res.Message().Status; got != sip.ResponseStatusServiceUnavailable {
			t.Fatalf("CANCEL on wrong element response = %v, want %v", got, sip.ResponseStatusServiceUnavailable)
		}
		// Element A sent only its Trying: the wrong-element CANCEL
		// produced nothing on it.
		tapDrain(t, tap, 0, sip.ResponseStatusTrying)

		// An unmatched CANCEL to the original element falls through too.
		other := newInviteReq(t, uriFor(fx.addr), uriFor(peerAddr(fx.peer)))
		sendReq(t, fx.peer, fx.addr, newCancel(t, other))
		res = readResExcluding(t, fx.peer, sip.ResponseStatusTrying)
		if got := res.Message().Status; got != sip.ResponseStatusServiceUnavailable {
			t.Fatalf("unmatched CANCEL response = %v, want %v", got, sip.ResponseStatusServiceUnavailable)
		}

		// The same CANCEL on the receiving element still gets 200/487.
		sendReq(t, fx.peer, fx.addr, cancel)
		readCancelPair(t, fx.peer)
	})
}

func TestIncomingInvite_Progress_Integration(t *testing.T) {
	t.Parallel()

	t.Run("answer preview and early dialog", func(t *testing.T) {
		t.Parallel()

		gotIn := make(chan *useragent.IncomingInvite, 1)
		setupDlg := make(chan *dialog.Dialog, 1)
		fx := newWireFixture(t, useragent.Options{
			OnInvite: func(_ context.Context, in *useragent.IncomingInvite) { gotIn <- in },
		})
		fx.ua.BindDialogHandler(useragent.DialogHandlerFunc(func(_ context.Context, d *dialog.Dialog) { setupDlg <- d }))

		invite := newInviteReq(t, uriFor(fx.addr), uriFor(peerAddr(fx.peer)), withOffer(t, inviteOffer))
		sendReq(t, fx.peer, fx.addr, invite)
		in := waitIncoming(t, gotIn)

		if err := in.Ringing(t.Context()); err != nil {
			t.Fatalf("IncomingInvite.Ringing() on in error = %v, want nil", err)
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
			t.Fatalf("IncomingInvite.Progress() on in error = %v, want nil", err)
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
			t.Fatalf("IncomingInvite.Progress() on in duplicate error = %v, want nil", err)
		}
		res = readNonTrying(t, fx.peer)
		if got := res.Message().Status; got != sip.ResponseStatusSessionProgress {
			t.Fatalf("provisional status = %v, want %v", got, sip.ResponseStatusSessionProgress)
		}
		if err := in.Progress(t.Context(), useragent.ProgressOptions{Body: inviteAnswerAlt}); !errors.Is(err, useragent.ErrInvalidRequest) {
			t.Fatalf("IncomingInvite.Progress() on in conflicting error = %v, want %v", err, useragent.ErrInvalidRequest)
		}

		if err := in.Decline(t.Context(), sip.ResponseStatusBusyHere); err != nil {
			t.Fatalf("IncomingInvite.Decline() on in error = %v, want nil", err)
		}
		res = readNonTrying(t, fx.peer)
		if got := res.Message().Status; got != sip.ResponseStatusBusyHere {
			t.Fatalf("final status = %v, want %v", got, sip.ResponseStatusBusyHere)
		}
		if err := in.Progress(t.Context()); !errors.Is(err, useragent.ErrResponseFinal) {
			t.Fatalf("IncomingInvite.Progress() on in error = %v, want %v", err, useragent.ErrResponseFinal)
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
			t.Fatalf("IncomingInvite.Progress() on in error = %v, want %v", err, useragent.ErrInvalidRequest)
		}
		// A bodyless Progress stays a plain informational provisional.
		if err := in.Progress(t.Context()); err != nil {
			t.Fatalf("IncomingInvite.Progress() on in error = %v, want nil", err)
		}
		res := readNonTrying(t, fx.peer)
		if got := res.Message().Status; got != sip.ResponseStatusSessionProgress {
			t.Fatalf("provisional status = %v, want %v", got, sip.ResponseStatusSessionProgress)
		}
		if got := len(res.Message().Body); got != 0 {
			t.Fatalf("183 body length = %d, want 0", got)
		}
	})
}

func TestIncomingInvite_Require100rel_Integration(t *testing.T) {
	t.Parallel()

	t.Run("require 100rel rejected with 420", func(t *testing.T) {
		t.Parallel()

		var calls atomic.Int32
		fx := newWireFixture(t, useragent.Options{
			OnInvite: func(context.Context, *useragent.IncomingInvite) { calls.Add(1) },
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
			t.Fatalf("IncomingInvite.Ringing() on in error = %v, want nil", err)
		}
		res := readNonTrying(t, fx.peer)
		if got := res.Message().Status; got != sip.ResponseStatusRinging {
			t.Fatalf("provisional status = %v, want %v", got, sip.ResponseStatusRinging)
		}
	})
}
