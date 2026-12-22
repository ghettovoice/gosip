package useragent

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
)

// nextStrict returns the first captured request of method carrying To
// tag tag, failing on any unrelated first send; only same-transaction
// retransmissions of the in-flight requests may pass while waiting —
// fx.next's silent skip must not hide a wrong-method send between
// scripted stages.
func nextStrict(
	tb testing.TB,
	fx *inviteMemFixture,
	method sip.RequestMethod,
	tag string,
	inflight ...inviteWireReq,
) inviteWireReq {
	tb.Helper()

	deadline := time.After(wireAttemptTimeout)
	for {
		select {
		case got := <-fx.out:
			req := got.env.Message()
			if req.Method.Equal(method) && memToTag(req) == tag {
				return got
			}
			lawful := false
			for _, sent := range inflight {
				if sameSessTx(req, sent.env.Message()) {
					lawful = true
					break
				}
			}
			if !lawful {
				tb.Fatalf("outbound %v (Call-ID %s, To tag %q), want %s for tag %q",
					req.Method,
					callIDOf(req),
					memToTag(req),
					method,
					tag,
				)
			}
		case <-deadline:
			tb.Fatalf("no %s with To tag %q captured", method, tag)
		}
	}
}

// drainExcept asserts every already-captured outbound request is
// residual work of the open exchanges: hop-by-hop ACKs plus
// same-transaction retransmissions of firsts. A second distinct CANCEL,
// an extra BYE exchange, or any new send fails the test.
func drainExcept(tb testing.TB, fx *inviteMemFixture, firsts ...inviteWireReq) {
	tb.Helper()

	synctest.Wait()
	for {
		select {
		case got := <-fx.out:
			req := got.env.Message()
			if req.Method.Equal(sip.RequestMethodAck) {
				continue
			}
			lawful := false
			for _, first := range firsts {
				if sameSessTx(req, first.env.Message()) {
					lawful = true
					break
				}
			}
			if !lawful {
				tb.Fatalf("outbound %v (Call-ID %s, To tag %q), want only retransmissions of in-flight exchanges",
					req.Method,
					callIDOf(req),
					memToTag(req),
				)
			}
		default:
			return
		}
	}
}

// feedAbsorbed delivers res to the captured transaction while the
// transaction itself may refuse it: a final that races in behind a 2xx
// lands on the accepted-state FSM, which rejects the trigger — on a
// real transport the manager drops that datagram with a warning, so a
// refusal is the same absorbed outcome rather than a script failure.
func feedAbsorbed(tb testing.TB, wreq inviteWireReq, res *sip.ResponseEnvelope) {
	tb.Helper()

	if wreq.tx == nil {
		tb.Fatal("captured request carries no client transaction")
	}
	if err := wreq.tx.RecvResponse(tb.Context(), res); err != nil && !errors.Is(err, sip.ErrTransactionActionNotAllowed) {
		tb.Fatalf("sip.ClientTransaction.RecvResponse() error = %v, want nil", err)
	}
}

// countInviteTxTerm counts Terminated state deliveries on the captured
// INVITE client transaction: exactly one delivery proves the operation's
// observer bindings released once when the transaction window closed.
func countInviteTxTerm(tb testing.TB, inv inviteWireReq) *atomic.Int32 {
	tb.Helper()

	var count atomic.Int32
	tb.Cleanup(inv.tx.BindStateHandler(sip.TransactionStateHandlerFunc(func(_ context.Context, _, to sip.TransactionState) {
		if to == sip.TransactionStateTerminated {
			count.Add(1)
		}
	})))
	return &count
}

func TestUserAgent_InviteCancelPending(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name         string
		parentCancel bool
	}{
		{"explicit cancel", false},
		{"creation context", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runCancelPending(t, tc.parentCancel)
		})
	}

	// An offered exchange that already saw a 183 preview ends through the
	// same single CANCEL: the early branch finishes locally, no session
	// publishes, and no per-tag CANCEL is ever issued. The short Timer D
	// closes the completed INVITE transaction's window quickly.
	t.Run("offered preview", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			timing := sip.TimingConfig{
				T1:    150 * time.Millisecond,
				T4:    100 * time.Millisecond,
				TimeD: 100 * time.Millisecond,
			}
			fx := newInviteMemFixture(t, Options{})

			setups := make(chan *dialog.Dialog, 8)
			t.Cleanup(fx.ua.BindDialogHandler(DialogHandlerFunc(func(_ context.Context, d *dialog.Dialog) {
				setups <- d
			})))
			medias := make(chan struct{}, 4)
			sessions := make(chan *Session, 4)

			opCtx, stop := context.WithCancel(ctx)
			defer stop()
			op, err := fx.ua.DoInvite(
				sip.ContextWithElement(opCtx, fx.elm),
				inviteAttemptTarget(memPeerAddr),
				InviteOptions{
					Timing:       timing,
					Offer:        memOffer,
					OnEarlyMedia: func(context.Context, *dialog.Dialog, Body) { medias <- struct{}{} },
					OnSession:    func(_ context.Context, s *Session) { sessions <- s },
				},
			)
			if err != nil {
				t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
			}
			inv := fx.next(t, sip.RequestMethodInvite, "")

			feed(t, inv, taggedRes(t, inv, sip.ResponseStatusSessionProgress, "tagB", memAnswer))
			dlgB := testutil.WaitResult(t, setups, "early B dialog setup")
			testutil.WaitResult(t, medias, "early media preview")

			if err := op.Cancel(ctx); err != nil {
				t.Fatalf("InviteOperation.Cancel() error = %v, want nil", err)
			}
			cnc := nextStrict(t, fx, sip.RequestMethodCancel, "", inv)
			feed(t, cnc, resOK(t, cnc))
			feed(t, inv, taggedRes(t, inv, sip.ResponseStatusRequestTerminated, "tagB", Body{}))

			synctest.Wait()
			time.Sleep(timing.TimeD)
			synctest.Wait()
			testutil.WaitClosed(t, op.Done(), "operation terminal outcome")
			if _, err := op.Wait(ctx); !errors.Is(err, ErrCanceled) {
				t.Fatalf("InviteOperation.Wait() error = %v, want ErrCanceled", err)
			}
			testutil.WaitClosed(t, dlgB.Done(), "early B dialog terminal result")
			testutil.WaitClosed(t, op.exited, "INVITE operation exit")
			if got := len(op.Sessions()); got != 0 {
				t.Fatalf("InviteOperation.Sessions() len = %d, want 0", got)
			}
			select {
			case extra := <-sessions:
				t.Fatalf("canceled operation delivered OnSession: %v", extra.Dialog())
			default:
			}
			drainExcept(t, fx, inv, cnc)
		})
	})
}

// runCancelPending drives one canceled-still-pending INVITE exchange:
// a provisional establishes an early branch, the cancellation commits,
// the single eligible CANCEL goes out, and a racing 2xx fork is ACKed
// then BYEd without ever publishing. parentCancel picks the operation's
// creation context over the explicit Cancel call.
func runCancelPending(t *testing.T, parentCancel bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		timing := sip.TimingConfig{
			T1:    150 * time.Millisecond,
			T4:    100 * time.Millisecond,
			TimeD: 100 * time.Millisecond,
		}
		fx := newInviteMemFixture(t, Options{})

		setups := make(chan *dialog.Dialog, 8)
		t.Cleanup(fx.ua.BindDialogHandler(DialogHandlerFunc(func(_ context.Context, d *dialog.Dialog) {
			setups <- d
		})))
		sessions := make(chan *Session, 4)

		opCtx, stop := context.WithCancel(ctx)
		defer stop()
		op, err := fx.ua.DoInvite(
			sip.ContextWithElement(opCtx, fx.elm),
			inviteAttemptTarget(memPeerAddr),
			InviteOptions{
				Timing:    timing,
				OnSession: func(_ context.Context, s *Session) { sessions <- s },
			},
		)
		if err != nil {
			t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
		}
		inv := fx.next(t, sip.RequestMethodInvite, "")
		termCount := countInviteTxTerm(t, inv)

		feed(t, inv, taggedRes(t, inv, sip.ResponseStatusRinging, "tagB", Body{}))
		dlgB := testutil.WaitResult(t, setups, "early B dialog setup")

		// A waiter's canceled context only rejects its own wait, and a
		// Cancel call whose ctx is already done is rejected without
		// committing: the wire must stay quiet except for INVITE
		// retransmissions.
		waiterCtx, waiterCancel := context.WithCancel(ctx)
		waiterCancel()
		if _, err := op.Wait(waiterCtx); !errors.Is(err, context.Canceled) {
			t.Fatalf("InviteOperation.Wait(canceled waiter ctx) error = %v, want context.Canceled", err)
		}
		deadCtx, deadCancel := context.WithCancel(ctx)
		deadCancel()
		if err := op.Cancel(deadCtx); !errors.Is(err, context.Canceled) {
			t.Fatalf("InviteOperation.Cancel(canceled ctx) error = %v, want context.Canceled", err)
		}
		drainExcept(t, fx, inv)

		// The commit is idempotent: repeated cancels change nothing.
		if parentCancel {
			stop()
			stop()
		} else {
			if err := op.Cancel(ctx); err != nil {
				t.Fatalf("InviteOperation.Cancel() error = %v, want nil", err)
			}
			if err := op.Cancel(ctx); err != nil {
				t.Fatalf("InviteOperation.Cancel() second call error = %v, want nil", err)
			}
		}
		cnc := nextStrict(t, fx, sip.RequestMethodCancel, "", inv)

		// A new fork racing the cancellation commit gets ACK then BYE
		// through the cleanup path: no setup, no OnSession, no Session.
		feed(t, inv, taggedRes(t, inv, sip.ResponseStatusOK, "tagC", Body{}))
		nextStrict(t, fx, sip.RequestMethodAck, "tagC", inv, cnc)
		byeC := nextStrict(t, fx, sip.RequestMethodBye, "tagC", inv, cnc)
		feed(t, byeC, resOK(t, byeC))
		if got := len(op.Sessions()); got != 0 {
			t.Fatalf("InviteOperation.Sessions() len = %d, want 0 — a canceled operation publishes nothing", got)
		}

		// The element's pending-INVITE CANCEL completed the exchange:
		// answer it, then answer the INVITE transaction's own final.
		feed(t, cnc, resOK(t, cnc))
		feedAbsorbed(t, inv, taggedRes(t, inv, sip.ResponseStatusRequestTerminated, "tagB", Body{}))

		synctest.Wait()
		time.Sleep(timing.TimeM())
		synctest.Wait()
		testutil.WaitClosed(t, op.Done(), "operation terminal outcome")
		if res, err := op.Wait(ctx); !errors.Is(err, ErrCanceled) || res != nil {
			t.Fatalf("InviteOperation.Wait() = (%v, %v), want (nil, ErrCanceled)", res, err)
		}
		if sess, err := op.First(ctx); sess != nil || !errors.Is(err, ErrCanceled) {
			t.Fatalf("InviteOperation.First() = (%v, %v), want (nil, ErrCanceled)", sess, err)
		}
		testutil.WaitClosed(t, dlgB.Done(), "early B dialog terminal result")
		testutil.WaitClosed(t, op.exited, "INVITE operation exit")
		if got := termCount.Load(); got != 1 {
			t.Fatalf("INVITE transaction terminations = %d, want exactly one", got)
		}
		select {
		case extra := <-setups:
			t.Fatalf("cleanup-only racing fork ran public dialog setup: %v", extra.ID())
		default:
		}
		select {
		case extra := <-sessions:
			t.Fatalf("canceled operation delivered OnSession: %v", extra.Dialog())
		default:
		}
		drainExcept(t, fx, inv, cnc, byeC)
	})
}

func TestUserAgent_InviteCancelAfterFirst(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name         string
		parentCancel bool
	}{
		{"explicit cancel", false},
		{"creation context", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runCancelAfterFirst(t, tc.parentCancel)
		})
	}
}

// runCancelAfterFirst drives one cancel-after-publication exchange: the
// accepted INVITE transaction is never canceled, a later successful
// fork is ACKed and BYEd through cleanup, and the published session
// stays open and owned by the application. parentCancel picks the
// operation's creation context over the explicit Cancel call.
func runCancelAfterFirst(t *testing.T, parentCancel bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		timing := sip.TimingConfig{T1: 150 * time.Millisecond, T4: 100 * time.Millisecond}
		fx := newInviteMemFixture(t, Options{})

		sessions := make(chan *Session, 8)

		opCtx, stop := context.WithCancel(ctx)
		defer stop()
		op, err := fx.ua.DoInvite(
			sip.ContextWithElement(opCtx, fx.elm),
			inviteAttemptTarget(memPeerAddr),
			InviteOptions{
				Timing:    timing,
				OnSession: func(_ context.Context, s *Session) { sessions <- s },
			},
		)
		if err != nil {
			t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
		}
		inv := fx.next(t, sip.RequestMethodInvite, "")
		termCount := countInviteTxTerm(t, inv)

		feed(t, inv, taggedRes(t, inv, sip.ResponseStatusOK, "tagB", Body{}))
		sessB := testutil.WaitResult(t, sessions, "OnSession B")
		nextStrict(t, fx, sip.RequestMethodAck, "tagB", inv)
		if got := op.Sessions(); len(got) != 1 || got[0] != sessB {
			t.Fatalf("InviteOperation.Sessions() = %v, want only the published session", got)
		}

		if parentCancel {
			stop()
			stop()
		} else {
			if err := op.Cancel(ctx); err != nil {
				t.Fatalf("InviteOperation.Cancel() error = %v, want nil", err)
			}
			if err := op.Cancel(ctx); err != nil {
				t.Fatalf("InviteOperation.Cancel() second call error = %v, want nil", err)
			}
		}

		// A new fork after the commit gets ACK then BYE; the published
		// fork replays ACK only and stays open; a replay of the
		// cleaned-up fork is ACK only, never a second BYE.
		feed(t, inv, taggedRes(t, inv, sip.ResponseStatusOK, "tagC", Body{}))
		nextStrict(t, fx, sip.RequestMethodAck, "tagC", inv)
		byeC := nextStrict(t, fx, sip.RequestMethodBye, "tagC", inv)
		feed(t, byeC, resOK(t, byeC))
		feed(t, inv, taggedRes(t, inv, sip.ResponseStatusOK, "tagB", Body{}))
		nextStrict(t, fx, sip.RequestMethodAck, "tagB", inv, byeC)
		feed(t, inv, taggedRes(t, inv, sip.ResponseStatusOK, "tagC", Body{}))
		nextStrict(t, fx, sip.RequestMethodAck, "tagC", inv, byeC)

		// First keeps the published handle even after the cancellation
		// commit; Wait reports the canceled outcome.
		if sess, err := op.First(ctx); err != nil || sess != sessB {
			t.Fatalf("InviteOperation.First() = (%v, %v), want the published session and nil error", sess, err)
		}
		if _, err := op.Wait(ctx); !errors.Is(err, ErrCanceled) {
			t.Fatalf("InviteOperation.Wait() error = %v, want ErrCanceled", err)
		}
		if got := op.Sessions(); len(got) != 1 || got[0] != sessB {
			t.Fatalf("InviteOperation.Sessions() = %v, want only the published session", got)
		}
		select {
		case <-sessB.Done():
			t.Fatal("cancellation revoked the already published session")
		default:
		}
		synctest.Wait()
		select {
		case extra := <-sessions:
			t.Fatalf("canceled operation delivered OnSession: %v", extra.Dialog())
		default:
		}

		time.Sleep(timing.TimeM())
		synctest.Wait()
		testutil.WaitClosed(t, op.exited, "INVITE operation exit")
		if got := termCount.Load(); got != 1 {
			t.Fatalf("INVITE transaction terminations = %d, want exactly one", got)
		}
		drainExcept(t, fx, inv, byeC)
	})
}
