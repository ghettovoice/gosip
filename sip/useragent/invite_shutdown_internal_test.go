package useragent

import (
	"context"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
)

// TestUserAgent_InviteShutdown covers a graceful shutdown racing three
// live exchanges: the established session's drain BYE crosses a remote
// BYE that wins the terminal commit, a pending outbound INVITE earns
// exactly one eligible CANCEL, and the retained inbound responder gets
// its best-effort final before sealing. The in-memory transport makes
// the crossing ordering explicit — captured sends prove both exchanges
// started — instead of relying on a real Timer F window the crossed
// request had to fit inside.
func TestUserAgent_InviteShutdown(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		timing := sip.TimingConfig{T1: 30 * time.Millisecond, T4: 50 * time.Millisecond, TimeD: 150 * time.Millisecond}
		gotIn := make(chan *IncomingInvite, 1)
		fx := newInviteMemFixture(t, Options{
			OnInvite: func(_ context.Context, in *IncomingInvite) { gotIn <- in },
		})
		outCtx := sip.ContextWithElement(ctx, fx.elm)
		peer, local := inviteAttemptTarget(memPeerAddr), inviteAttemptTarget(memLocAddr)

		// Final server resCh — the drain's 480 for the retained
		// INVITE and the in-dialog BYE answers — are captured at the
		// chain's tail: the real interceptors commit the inbound
		// responder's send slot around it, and an interceptor that
		// fails early cannot satisfy a wire assertion.
		resCh := make(chan *sip.ResponseEnvelope, 8)
		type responseKey struct {
			callID string
			seq    uint
			method sip.RequestMethod
			status sip.ResponseStatus
		}
		var seenMu sync.Mutex
		seen := make(map[responseKey]struct{})
		capture := sip.ResponseSenderFunc(func(ctx context.Context, res *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
			if !res.Status().IsFinal() {
				return nil
			}
			if _, ok := sip.ServerTransactionFromContext(ctx); !ok {
				return errors.Error("final response has no server transaction")
			}
			msg := res.Message()
			cseq, _ := msg.Headers.CSeq()
			callID, _ := msg.Headers.CallID()
			if cseq == nil || callID == "" {
				return errors.Error("invalid final response identity")
			}
			// The 480 is retransmitted until ACK or Timer H:
			// dedupe by exchange identity.
			key := responseKey{string(callID), cseq.SeqNum, cseq.Method, msg.Status}
			seenMu.Lock()
			_, duplicate := seen[key]
			seen[key] = struct{}{}
			seenMu.Unlock()
			if !duplicate {
				select {
				case resCh <- res.Clone().(*sip.ResponseEnvelope):
				default:
					return errors.Error("test response capture queue full")
				}
			}
			return nil
		})
		fx.tp.sendRes = func(ctx context.Context, res *sip.ResponseEnvelope, opts ...sip.SendResponseOptions) error {
			return sip.InterceptOutboundResponse(
				slices.Collect(fx.base.OutboundResponseInterceptors.All()),
				capture,
			).SendResponse(ctx, res, opts...)
		}
		deliver := func(req *sip.RequestEnvelope) {
			fx.deliver(t,
				req.SetTransport(sip.UDPMetadata()).
					SetLocalAddr(memLocAddr).
					SetRemoteAddr(memPeerAddr),
			)
		}
		expectFinal := func(mtd sip.RequestMethod, sts sip.ResponseStatus) {
			res := testutil.WaitResult(t, resCh, "final for "+string(mtd))
			cseq, ok := res.Message().Headers.CSeq()
			if got := res.Message().Status; !got.Equal(sts) || !ok || cseq == nil || !cseq.Method.Equal(mtd) {
				t.Fatalf("final response = %v (CSeq %v, %t), want %v for %s",
					res.Message().Status,
					cseq,
					ok,
					sts,
					mtd,
				)
			}
		}

		// A separately owned endpoint mounts the foreign manager. Closing the
		// first endpoint must leave this independent route usable.
		sepMng := &dialog.Manager{}
		other := newInviteMemFixture(t, Options{Components: []sip.ElementComponent{sepMng}})
		other.tp.sendRes = fx.tp.sendRes
		sd, _ := newSessDiag(t, other.elm, "shutdown-standalone@example.test", sip.ResponseStatusOK)
		if err := sepMng.RegisterDialog(sd); err != nil {
			t.Fatalf("dialog.Manager.RegisterDialog() error = %v, want nil", err)
		}
		if got, ok := sepMng.LookupDialog(sd.ID()); !ok || got != sd {
			t.Fatal("foreign manager route missing before shutdown")
		}

		startInvite := func() (*InviteOperation, inviteWireReq) {
			op, err := fx.ua.DoInvite(outCtx, peer, InviteOptions{Timing: timing})
			if err != nil {
				t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
			}
			return op, fx.next(t, sip.RequestMethodInvite, "")
		}

		// An established session: the peer confirms the INVITE with a
		// 200 and the operation publishes once its own ACK left.
		op1, inv1 := startInvite()
		feed(t, inv1, taggedRes(t, inv1, sip.ResponseStatusOK, "tagA", Body{}))
		fx.next(t, sip.RequestMethodAck, "tagA")
		synctest.Wait()
		sessA, err := op1.First(ctx)
		if err != nil {
			t.Fatalf("InviteOperation.First() on op1 error = %v, want nil", err)
		}

		// A pending outbound INVITE whose only answer so far is a
		// tagged provisional: the drain runs one eligible CANCEL and
		// still covers a late successful fork through cleanup.
		op2, inv2 := startInvite()
		feed(t, inv2, taggedRes(t, inv2, sip.ResponseStatusRinging, "tagB", Body{}))
		synctest.Wait()

		// A retained inbound INVITE responder with no committed final.
		deliver(sip.NewRequestEnvelope(sessInvite(t, "shutdown-retained@example.test")))
		in := testutil.WaitResult(t, gotIn, "retained inbound INVITE")

		termCh := make(chan dialog.Termination, 1)
		t.Cleanup(sessA.Dialog().BindEventHandler(dialog.EventHandlerFunc(func(ev dialog.Event) {
			if ev, ok := ev.(dialog.TerminatedEvent); ok {
				termCh <- ev.Termination
			}
		})))

		shutDone := make(chan error, 1)
		go func() { shutDone <- fx.ua.Shutdown(ctx) }()
		synctest.Wait()

		// The drain's best-effort final for the retained responder is
		// observable before the crossed BYE ever goes in.
		expectFinal(sip.RequestMethodInvite, sip.ResponseStatusTemporarilyUnavailable)

		// The send barrier: the drain's CANCEL and session BYE are
		// both captured while the virtual clock never reached Timer F
		// — the crossed remote BYE wins the race by ordering, not by
		// outrunning a shortened real timer.
		var cnc, localBye inviteWireReq
		for len(fx.out) > 0 {
			got := <-fx.out
			switch {
			case got.env.Method().Equal(sip.RequestMethodCancel) && cnc.env == nil:
				cnc = got
			case got.env.Method().Equal(sip.RequestMethodBye) &&
				memToTag(got.env.Message()) == "tagA" && localBye.env == nil:
				localBye = got
			default:
				t.Fatalf("unexpected drain request %s (tag %q)", got.env.Method(), memToTag(got.env.Message()))
			}
		}
		if cnc.env == nil || localBye.env == nil {
			t.Fatal("drain did not emit both CANCEL and the session BYE")
		}
		if got := localBye.tx.State(); got != sip.TransactionStateTrying {
			t.Fatalf("local BYE tx state = %v, want %v", got, sip.TransactionStateTrying)
		}
		select {
		case err := <-shutDone:
			t.Fatalf("UserAgent.Shutdown() settled before the crossed BYE with %v", err)
		default:
		}

		// The crossed remote BYE gets a stateful 200 through the kept
		// ingress and wins the terminal commit: the dialog ends
		// remotely, the local BYE exchange never needs an answer.
		deliver(memInDiagBye(t, local, sessA.Dialog().ID(), 77))
		expectFinal(sip.RequestMethodBye, sip.ResponseStatusOK)
		term := testutil.WaitResult(t, termCh, "crossed BYE termination")
		if term.Reason != dialog.TerminationReasonRemoteBye || term.Error != nil {
			t.Fatalf("sessA termination = %+v, want remote BYE with nil error", term)
		}
		testutil.WaitClosed(t, sessA.Done(), "session done")
		feed(t, cnc, resOK(t, cnc))

		// The retained responder is sealed: the 480 won and any
		// further responder work reports ErrClosed.
		if err := in.Ringing(ctx); !errors.Is(err, ErrClosed) {
			t.Fatalf("IncomingInvite.Ringing() on in after seal error = %v, want ErrClosed", err)
		}
		if err := in.Decline(ctx, sip.ResponseStatusBusyHere); !errors.Is(err, ErrClosed) {
			t.Fatalf("IncomingInvite.Decline() on in after seal error = %v, want ErrClosed", err)
		}

		// A late successful fork on the canceled operation is still
		// ACKed and torn down through the cleanup path — never
		// published.
		feed(t, inv2, taggedRes(t, inv2, sip.ResponseStatusOK, "tagC", Body{}))
		fx.next(t, sip.RequestMethodAck, "tagC")
		byeC := fx.next(t, sip.RequestMethodBye, "tagC")
		feed(t, byeC, resOK(t, byeC))
		if _, err := op2.Wait(ctx); !errors.Is(err, ErrCanceled) {
			t.Fatalf("InviteOperation.Wait() on op2 error = %v, want ErrCanceled", err)
		}
		if got := len(op2.Sessions()); got != 0 {
			t.Fatalf("InviteOperation.Sessions() on op2 len = %d, want 0 — a canceled operation publishes nothing", got)
		}

		// The drain settles once the exchanges' retained observation
		// windows close — Timer M bounds the wait for the late-fork
		// cleanup — on virtual time.
		time.Sleep(timing.TimeM() + time.Millisecond)
		synctest.Wait()
		if err := testutil.WaitResult(t, shutDone, "graceful shutdown"); err != nil {
			t.Fatalf("UserAgent.Shutdown() error = %v, want nil", err)
		}

		// Nothing but the unanswered local BYE's retransmissions may
		// remain on the wire: exactly one CANCEL and no second BYE for
		// the session dialog ever left.
		localSeq, _ := localBye.env.Message().Headers.CSeq()
		for len(fx.out) > 0 {
			got := <-fx.out
			cseq, ok := got.env.Message().Headers.CSeq()
			if !got.env.Method().Equal(sip.RequestMethodBye) ||
				memToTag(got.env.Message()) != "tagA" || !ok || cseq.SeqNum != localSeq.SeqNum {
				t.Fatalf("unexpected late wire request %s (tag %q)", got.env.Method(), memToTag(got.env.Message()))
			}
		}

		// After the first endpoint closes, the separate endpoint's manager
		// route still answers in-dialog requests, and the agent itself is
		// sealed.
		if got, ok := sepMng.LookupDialog(sd.ID()); !ok || got != sd {
			t.Fatal("foreign manager route missing after owned endpoint shutdown")
		}
		other.deliver(t, memInDiagBye(t, local, sd.ID(), 55).
			SetTransport(sip.UDPMetadata()).
			SetLocalAddr(memLocAddr).
			SetRemoteAddr(memPeerAddr))
		expectFinal(sip.RequestMethodBye, sip.ResponseStatusOK)
		if _, err := fx.ua.DoInvite(outCtx, peer); !errors.Is(err, ErrClosed) {
			t.Fatalf("UserAgent.DoInvite() after shutdown error = %v, want ErrClosed", err)
		}
	})
}

// TestUserAgent_InviteForcedClose covers the immediate seal: a Close
// invoked from inside the OnInvite callback itself still returns, the
// owned session, its dialog, and a pending fork's early branch all
// terminate locally, and the never-established inbound responder is
// sealed without a single best-effort final — no CANCEL, no BYE. A
// foreign manager's dialog on a separate endpoint stays open and answers a
// later BYE.
func TestUserAgent_InviteForcedClose(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		timing := sip.TimingConfig{T1: 100 * time.Millisecond}
		gotIn := make(chan *IncomingInvite, 1)
		fx := newInviteMemFixture(t, Options{
			OnInvite: func(_ context.Context, in *IncomingInvite) {
				gotIn <- in
			},
		})
		outCtx := sip.ContextWithElement(ctx, fx.elm)
		peer := inviteAttemptTarget(memPeerAddr)

		// Final responses an owned responder or a foreign dialog sends
		// through the transport land in the capture.
		resCh := make(chan *sip.ResponseEnvelope, 8)
		fx.tp.sendRes = func(_ context.Context, res *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
			if res.Status().IsFinal() {
				resCh <- res
			}
			return nil
		}
		deliver := func(req *sip.RequestEnvelope) {
			fx.deliver(t,
				req.SetTransport(sip.UDPMetadata()).
					SetLocalAddr(memLocAddr).
					SetRemoteAddr(memPeerAddr),
			)
		}

		// A separately owned endpoint mounts the foreign manager. Closing the
		// first endpoint must leave this independent route usable.
		sepMng := &dialog.Manager{}
		other := newInviteMemFixture(t, Options{Components: []sip.ElementComponent{sepMng}})
		other.tp.sendRes = fx.tp.sendRes
		sd, _ := newSessDiag(t, other.elm, "forced-close-standalone@example.test", sip.ResponseStatusOK)
		if err := sepMng.RegisterDialog(sd); err != nil {
			t.Fatalf("dialog.Manager.RegisterDialog() error = %v, want nil", err)
		}
		if got, ok := sepMng.LookupDialog(sd.ID()); !ok || got != sd {
			t.Fatal("foreign manager route missing before Close")
		}

		startInvite := func() (*InviteOperation, inviteWireReq) {
			op, err := fx.ua.DoInvite(outCtx, peer, InviteOptions{Timing: timing})
			if err != nil {
				t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
			}
			return op, fx.next(t, sip.RequestMethodInvite, "")
		}

		// An established session: the peer confirms the INVITE with a
		// 200 and the operation publishes once its own ACK left.
		op1, inv1 := startInvite()
		feed(t, inv1, taggedRes(t, inv1, sip.ResponseStatusOK, "tagA", Body{}))
		fx.next(t, sip.RequestMethodAck, "tagA")
		synctest.Wait()
		sessA, err := op1.First(ctx)
		if err != nil {
			t.Fatalf("InviteOperation.First() on op1 error = %v, want nil", err)
		}

		// A pending outbound INVITE admitted before the seal, answered
		// so far only by a tagged provisional.
		op2, inv2 := startInvite()
		resB := taggedRes(t, inv2, sip.ResponseStatusRinging, "tagB", Body{})
		feed(t, inv2, resB)
		synctest.Wait()
		id, err := dialogcore.IDFromResponse(resB.Message())
		if err != nil {
			t.Fatalf("dialogcore.IDFromResponse() error = %v, want nil", err)
		}
		dlgB, ok := fx.ua.dlgMng.LookupDialog(id)
		if !ok {
			t.Fatalf("dialog.Manager.LookupDialog(%v) = (_, false), want the early branch", id)
		}

		// The claimed inbound runs the callback-triggered forced seal:
		// the responder it retains is released by its own Close.
		deliver(sip.NewRequestEnvelope(sessInvite(t, "forced-close@example.test")))
		in := testutil.WaitResult(t, gotIn, "inbound INVITE")
		if err := fx.ua.Close(); err != nil {
			t.Fatalf("UserAgent.Close() error = %v, want nil", err)
		}

		// Owned dialogs terminate locally: the published session, its
		// dialog, and the pending fork's early branch. The foreign
		// manager's dialog is untouched.
		testutil.WaitClosed(t, sessA.Done(), "session done")
		testutil.WaitClosed(t, sessA.Dialog().Done(), "session dialog done")
		testutil.WaitClosed(t, dlgB.Done(), "early branch done")
		select {
		case <-sd.Done():
			t.Fatal("standalone dialog finished by the user agent's Close, want untouched")
		default:
		}

		// Endpoint Close terminates the pending transaction. No late response
		// can be fed through the closed connection, and no new UA BYE or final
		// may appear; the Element's documented transaction cleanup may emit at
		// most one best-effort CANCEL.
		if inv2.tx.State() != sip.TransactionStateTerminated {
			t.Fatal("pending INVITE transaction still live after endpoint Close")
		}
		synctest.Wait()
		cancels := 0
		for len(fx.out) > 0 {
			got := <-fx.out
			switch {
			case got.env.Method().Equal(sip.RequestMethodCancel):
				cancels++
			case got.env.Method().Equal(sip.RequestMethodBye):
				t.Fatal("BYE request appeared after the forced seal")
			}
		}
		if cancels > 1 {
			t.Fatalf("CANCEL requests after forced seal = %d, want at most 1", cancels)
		}
		select {
		case res := <-resCh:
			t.Fatalf("unexpected final %v after the forced seal, want none", res.Message().Status)
		default:
		}

		// Responder and operation work fail post-seal.
		if err := in.Ringing(ctx); !errors.Is(err, ErrClosed) {
			t.Fatalf("IncomingInvite.Ringing() on in after seal error = %v, want ErrClosed", err)
		}
		if err := in.Decline(ctx, sip.ResponseStatusBusyHere); !errors.Is(err, ErrClosed) {
			t.Fatalf("IncomingInvite.Decline() on in after seal error = %v, want ErrClosed", err)
		}
		if _, err := fx.ua.DoInvite(outCtx, peer); !errors.Is(err, ErrClosed) {
			t.Fatalf("UserAgent.DoInvite() after seal error = %v, want ErrClosed", err)
		}
		if _, err := op2.Wait(ctx); !errors.Is(err, ErrCanceled) {
			t.Fatalf("InviteOperation.Wait() on op2 error = %v, want ErrCanceled", err)
		}
		if got := len(op2.Sessions()); got != 0 {
			t.Fatalf("InviteOperation.Sessions() on op2 len = %d, want 0 — a forced seal publishes nothing", got)
		}

		// The separate endpoint route still answers after the first endpoint
		// has closed.
		if got, ok := sepMng.LookupDialog(sd.ID()); !ok || got != sd {
			t.Fatal("foreign manager route missing after owned endpoint Close")
		}
		other.deliver(t, memInDiagBye(t, inviteAttemptTarget(memLocAddr), sd.ID(), 55).
			SetTransport(sip.UDPMetadata()).
			SetLocalAddr(memLocAddr).
			SetRemoteAddr(memPeerAddr))
		res := testutil.WaitResult(t, resCh, "foreign BYE answer")
		cseq, ok := res.Message().Headers.CSeq()
		if got := res.Message().Status; !got.Equal(sip.ResponseStatusOK) || !ok || cseq == nil || !cseq.Method.Equal(sip.RequestMethodBye) {
			t.Fatalf("foreign BYE final = %v (CSeq %v), want 200 BYE", got, cseq)
		}
	})
}
