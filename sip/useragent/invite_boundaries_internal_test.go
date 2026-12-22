package useragent

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
)

// TestInviteOperation_PreviewWithoutCallback covers early-media
// preview recording without a subscribed callback: the stored preview
// is a wire fact, not a delivery artifact, so a 2xx answer that
// differs from it still steers the fork to the cleanup path — ACK then
// BYE — rather than publishing an unverified answer.
func TestInviteOperation_PreviewWithoutCallback(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		timing := sip.TimingConfig{T1: 50 * time.Millisecond, T4: 100 * time.Millisecond}
		fx := newInviteMemFixture(t, Options{})

		op, err := fx.ua.DoInvite(
			sip.ContextWithElement(t.Context(), fx.elm),
			inviteAttemptTarget(memPeerAddr),
			InviteOptions{Timing: timing, Offer: memOffer},
		)
		if err != nil {
			t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
		}
		inv := fx.next(t, sip.RequestMethodInvite, "")

		// The 183 preview is recorded even though no callback exists;
		// the differing 2xx body then fails the answer match.
		feed(t, inv, taggedRes(t, inv, sip.ResponseStatusSessionProgress, "tagB", memAnswer))
		feed(t, inv, taggedRes(t, inv, sip.ResponseStatusOK, "tagB", memOffer))

		fx.next(t, sip.RequestMethodAck, "tagB")
		bye := fx.next(t, sip.RequestMethodBye, "tagB")
		if got := len(op.Sessions()); got != 0 {
			t.Fatalf("InviteOperation.Sessions() len = %d, want 0 for a mismatched answer", got)
		}
		feed(t, bye, resOK(t, bye))
	})
}

// TestInviteOperation_AckAfterRegisterFailure covers a first 2xx whose
// dialog route cannot register — the manager already holds the same ID
// under a foreign dialog: the prepared ACK still leaves and replays on
// duplicates, but nothing publishes and no BYE exchange can open
// without the route.
func TestInviteOperation_AckAfterRegisterFailure(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		provisional bool
	}{
		{"first 2xx", false},
		{"after provisional", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				timing := sip.TimingConfig{T1: 50 * time.Millisecond, T4: 100 * time.Millisecond}
				fx := newInviteMemFixture(t, Options{})

				var binds atomic.Int64
				unbind := fx.ua.BindDialogHandler(DialogHandlerFunc(func(context.Context, *dialog.Dialog) {
					binds.Add(1)
				}))
				defer unbind()

				op, err := fx.ua.DoInvite(
					sip.ContextWithElement(t.Context(), fx.elm),
					inviteAttemptTarget(memPeerAddr),
					InviteOptions{Timing: timing, Offer: memOffer},
				)
				if err != nil {
					t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
				}
				inv := fx.next(t, sip.RequestMethodInvite, "")

				// A foreign dialog holding the same ID makes the
				// branch's registration a duplicate.
				res := taggedRes(t, inv, sip.ResponseStatusOK, "tagB", memAnswer)
				existing, err := dialog.NewUAC(fx.elm, inv.env.Message(), res.Message())
				if err != nil {
					t.Fatalf("dialog.NewUAC() error = %v, want nil", err)
				}
				if err := fx.ua.dlgMng.RegisterDialog(existing); err != nil {
					t.Fatalf("dialog.Manager.RegisterDialog() error = %v, want nil", err)
				}

				// An early branch fails registration at the provisional;
				// the final must still get its cleanup ACK on a fresh
				// private dialog — the early one died with the rollback.
				if tt.provisional {
					feed(t, inv, taggedRes(t, inv, sip.ResponseStatusRinging, "tagB", Body{}))
					synctest.Wait()
				}
				feed(t, inv, res)
				fx.next(t, sip.RequestMethodAck, "tagB")

				// A duplicate still replays the cached ACK.
				feed(t, inv, res)
				fx.next(t, sip.RequestMethodAck, "tagB")
				synctest.Wait()

				if got := binds.Load(); got != 1 {
					t.Fatalf("ua.BindDialogHandler calls = %d, want a single registration attempt", got)
				}
				if got := len(op.Sessions()); got != 0 {
					t.Fatalf("InviteOperation.Sessions() len = %d, want 0 for a failed registration", got)
				}
				if got, ok := fx.ua.dlgMng.LookupDialog(existing.ID()); !ok || got != existing {
					t.Fatalf("ua dialog.Manager.LookupDialog() = %v, %t, want the pre-registered dialog", got, ok)
				}
				if got := existing.Snapshot().State; got != dialog.StateConfirmed {
					t.Fatalf("existing dialog state = %v, want %v", got, dialog.StateConfirmed)
				}
				fx.quiet(t, "after the duplicate")
			})
		})
	}
}

// TestInviteOperation_TimerMOutlivesCleanupBudget covers observation
// outliving the cleanup deadline's original anchor: the wire scope
// must not expire on a fixed clock, so a 2xx accepted near the old
// TimeC boundary still replays its ACK for Timer M, and a late fork
// inside that window negotiates, ACKs, and publishes.
func TestInviteOperation_TimerMOutlivesCleanupBudget(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		timing := sip.TimingConfig{T1: 50 * time.Millisecond, T4: 100 * time.Millisecond}
		fx := newInviteMemFixture(t, Options{})

		op, err := fx.ua.DoInvite(
			sip.ContextWithElement(t.Context(), fx.elm),
			inviteAttemptTarget(memPeerAddr),
			InviteOptions{Timing: timing, Offer: memOffer},
		)
		if err != nil {
			t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
		}
		inv := fx.next(t, sip.RequestMethodInvite, "")

		// A provisional moves the transaction to Proceeding —
		// retransmissions stop without producing any outbound
		// message — then the clock advances almost the whole original
		// cleanup budget.
		feed(t, inv, taggedRes(t, inv, sip.ResponseStatusRinging, "tagA", memAnswer))
		fx.quiet(t, "after provisional response")
		time.Sleep(timing.TimeC() - time.Millisecond)

		resA := taggedRes(t, inv, sip.ResponseStatusOK, "tagA", memAnswer)
		feed(t, inv, resA)
		fx.next(t, sip.RequestMethodAck, "tagA")

		// Past the old TimeC and inside Timer M: the duplicate replays
		// the ACK and the sibling publishes.
		time.Sleep(2 * time.Millisecond)
		feed(t, inv, resA)
		fx.next(t, sip.RequestMethodAck, "tagA")
		feed(t, inv, taggedRes(t, inv, sip.ResponseStatusOK, "tagB", memAnswer))
		fx.next(t, sip.RequestMethodAck, "tagB")
		synctest.Wait()
		if got := len(op.Sessions()); got != 2 {
			t.Fatalf("InviteOperation.Sessions() len = %d past the old cleanup deadline, want 2", got)
		}
	})
}

// TestInviteOperation_BoundsLateCancellation covers the cleanup
// deadline's fresh anchor: it is armed by the cancellation commit,
// not by operation start, so a cancel landing past the original TimeC
// still gets a full TimeC of admitted wire cleanup before observation
// ends.
func TestInviteOperation_BoundsLateCancellation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		timing := sip.TimingConfig{T1: 50 * time.Millisecond, T4: 100 * time.Millisecond}
		fx := newInviteMemFixture(t, Options{})

		op, err := fx.ua.DoInvite(
			sip.ContextWithElement(t.Context(), fx.elm),
			inviteAttemptTarget(memPeerAddr),
			InviteOptions{Timing: timing, Offer: memOffer},
		)
		if err != nil {
			t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
		}
		inv := fx.next(t, sip.RequestMethodInvite, "")

		// Proceeding past the original operation-start TimeC: under a
		// fixed absolute bound the cleanup window would already be
		// dead, under the cancellation-armed one it has not started.
		feed(t, inv, taggedRes(t, inv, sip.ResponseStatusRinging, "tagA", Body{}))
		time.Sleep(timing.TimeC() + time.Millisecond)

		if err := op.Cancel(t.Context()); err != nil {
			t.Fatalf("InviteOperation.Cancel() error = %v, want nil", err)
		}
		if _, err := op.Wait(t.Context()); !errors.Is(err, ErrCanceled) {
			t.Fatalf("InviteOperation.Wait() error = %v, want %v", err, ErrCanceled)
		}
		// The pending INVITE still earns its automatic CANCEL inside
		// the fresh cleanup budget; the cancel transaction gets its
		// final answer while the INVITE's stays withheld.
		cnc := fx.next(t, sip.RequestMethodCancel, "")
		feed(t, cnc, resOK(t, cnc))
		synctest.Wait()
		select {
		case <-op.exited:
			t.Fatal("cleanup ended before its cancellation budget")
		default:
		}

		// The armed TimeC then bounds the wait: observation ends on
		// the deadline without a final INVITE response.
		time.Sleep(timing.TimeC() + time.Millisecond)
		synctest.Wait()
		select {
		case <-op.exited:
		default:
			t.Fatal("cleanup is still observing after its cancellation budget")
		}
	})
}

// TestInviteOperation_RedirectDeadline covers the redirect policy's
// shared timeout as an operation outcome: it commits the wait as a
// deadline — never as a caller cancellation — while the wire still
// drives the eligible CANCEL and admits late ACK/BYE work inside the
// cleanup budget armed by the commit. A final accepted before the
// deadline keeps its full Timer M observation and never sees the
// policy clock again.
func TestInviteOperation_RedirectDeadline(t *testing.T) {
	t.Parallel()

	policy := func() *RedirectPolicy {
		return &RedirectPolicy{
			Timeout: 100 * time.Millisecond,
			AllowTarget: func(context.Context, *sip.RequestEnvelope, *sip.URI) (bool, error) {
				return true, nil
			},
		}
	}
	timing := sip.TimingConfig{T1: 50 * time.Millisecond, T4: 100 * time.Millisecond}

	assertDeadline := func(t *testing.T, fx *inviteMemFixture, op *InviteOperation, inv inviteWireReq) {
		t.Helper()

		feed(t, inv, taggedRes(t, inv, sip.ResponseStatusRinging, "tagB", Body{}))
		time.Sleep(policy().Timeout + 10*time.Millisecond)
		// The deadline commits the operation while the pending INVITE
		// still earns its automatic CANCEL on the live wire scope.
		cnc := fx.next(t, sip.RequestMethodCancel, "")
		feed(t, cnc, resOK(t, cnc))
		synctest.Wait()
		select {
		case <-op.done:
		default:
			t.Fatal("operation still waiting after redirect policy deadline")
		}
		if res, err := op.Wait(t.Context()); res != nil || !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrCanceled) {
			t.Fatalf("InviteOperation.Wait() = %v, %v, want nil, wrapped %v", res, err, context.DeadlineExceeded)
		}
		select {
		case <-op.exited:
			t.Fatal("cleanup ended before its deadline-armed budget")
		default:
		}
	}

	t.Run("deadline settles without final", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			fx := newInviteMemFixture(t, Options{RedirectPolicy: policy()})
			op, err := fx.ua.DoInvite(
				sip.ContextWithElement(t.Context(), fx.elm),
				inviteAttemptTarget(memPeerAddr),
				InviteOptions{Timing: timing, Offer: memOffer},
			)
			if err != nil {
				t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
			}
			assertDeadline(t, fx, op, fx.next(t, sip.RequestMethodInvite, ""))

			// The withheld final ends observation on the armed cleanup
			// deadline alone.
			time.Sleep(timing.TimeC() + time.Millisecond)
			synctest.Wait()
			select {
			case <-op.exited:
			default:
				t.Fatal("cleanup is still observing after its deadline-armed budget")
			}
		})
	})

	t.Run("late final still cleans up", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			fx := newInviteMemFixture(t, Options{RedirectPolicy: policy()})
			op, err := fx.ua.DoInvite(
				sip.ContextWithElement(t.Context(), fx.elm),
				inviteAttemptTarget(memPeerAddr),
				InviteOptions{Timing: timing, Offer: memOffer},
			)
			if err != nil {
				t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
			}
			inv := fx.next(t, sip.RequestMethodInvite, "")
			assertDeadline(t, fx, op, inv)

			// A 2xx arriving inside the cleanup window is ACKed and
			// torn down — it can never publish past the commit.
			feed(t, inv, taggedRes(t, inv, sip.ResponseStatusOK, "tagB", memAnswer))
			fx.next(t, sip.RequestMethodAck, "tagB")
			bye := fx.next(t, sip.RequestMethodBye, "tagB")
			feed(t, bye, resOK(t, bye))
			synctest.Wait()
			if got := len(op.Sessions()); got != 0 {
				t.Fatalf("InviteOperation.Sessions() len = %d, want 0 past the deadline commit", got)
			}
			if res, err := op.Wait(t.Context()); res != nil ||
				!errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("InviteOperation.Wait() = %v, %v, want the sticky %v", res, err, context.DeadlineExceeded)
			}
		})
	})

	t.Run("timely final keeps Timer M", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			p := policy()
			fx := newInviteMemFixture(t, Options{RedirectPolicy: p})
			op, err := fx.ua.DoInvite(
				sip.ContextWithElement(t.Context(), fx.elm),
				inviteAttemptTarget(memPeerAddr),
				InviteOptions{Timing: timing, Offer: memOffer},
			)
			if err != nil {
				t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
			}
			inv := fx.next(t, sip.RequestMethodInvite, "")

			res := taggedRes(t, inv, sip.ResponseStatusOK, "tagB", memAnswer)
			feed(t, inv, res)
			fx.next(t, sip.RequestMethodAck, "tagB")
			synctest.Wait()
			if got := len(op.Sessions()); got != 1 {
				t.Fatalf("InviteOperation.Sessions() len = %d, want 1 for the timely answer", got)
			}

			// Past the policy deadline the send is already finished:
			// nothing settles, and Timer M keeps its full replay and
			// fork window.
			time.Sleep(p.Timeout + 10*time.Millisecond)
			select {
			case <-op.done:
				t.Fatal("policy deadline settled an already-accepted operation")
			default:
			}
			feed(t, inv, res)
			fx.next(t, sip.RequestMethodAck, "tagB")
			resB := taggedRes(t, inv, sip.ResponseStatusOK, "tagC", memAnswer)
			feed(t, inv, resB)
			fx.next(t, sip.RequestMethodAck, "tagC")
			synctest.Wait()
			if got := len(op.Sessions()); got != 2 {
				t.Fatalf("InviteOperation.Sessions() len = %d, want 2 with the late fork", got)
			}

			// Observation ends on Timer M, not on the policy clock.
			time.Sleep(timing.TimeM() + time.Millisecond)
			synctest.Wait()
			if st := inv.tx.State(); st != sip.TransactionStateTerminated {
				t.Fatalf("invite tx state = %v, want %v", st, sip.TransactionStateTerminated)
			}
			if got, err := op.Wait(t.Context()); got == nil || err != nil {
				t.Fatalf("InviteOperation.Wait() = %v, %v, want the accepted 2xx, nil", got, err)
			}
		})
	})
}

// lateOfferSpy answers a remote offer only while the context the
// negotiator receives stays live: it distinguishes the bounded
// wire-cleanup scope from the already-canceled application context.
type lateOfferSpy struct {
	offerSpy
}

func (s *lateOfferSpy) MakeAnswer(ctx context.Context, id dialog.ID, b Body) (Body, error) {
	if err := ctx.Err(); err != nil {
		return Body{}, err
	}
	return s.offerSpy.MakeAnswer(ctx, id, b)
}

// TestInviteOperation_AnswersLateOfferAfterCancel covers an offerless
// exchange canceled before a late 2xx arrives carrying the remote
// offer: the cleanup ACK still carries a real answer, produced under
// the bounded wire-cleanup context — never the canceled application
// context — and no session publishes.
func TestInviteOperation_AnswersLateOfferAfterCancel(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		timing := sip.TimingConfig{T1: 50 * time.Millisecond, T4: 100 * time.Millisecond}
		fx := newInviteMemFixture(t, Options{
			Negotiator: &lateOfferSpy{offerSpy{answer: memAnswer}},
		})

		op, err := fx.ua.DoInvite(
			sip.ContextWithElement(t.Context(), fx.elm),
			inviteAttemptTarget(memPeerAddr),
			InviteOptions{Timing: timing, Offerless: true},
		)
		if err != nil {
			t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
		}
		inv := fx.next(t, sip.RequestMethodInvite, "")

		feed(t, inv, taggedRes(t, inv, sip.ResponseStatusRinging, "tagB", Body{}))
		if err := op.Cancel(t.Context()); err != nil {
			t.Fatalf("InviteOperation.Cancel() error = %v, want nil", err)
		}
		if _, err := op.Wait(t.Context()); !errors.Is(err, ErrCanceled) {
			t.Fatalf("InviteOperation.Wait() error = %v, want %v", err, ErrCanceled)
		}
		fx.next(t, sip.RequestMethodCancel, "")

		// The late 2xx still gets ACKed — with the negotiated answer —
		// then torn down.
		feed(t, inv, taggedRes(t, inv, sip.ResponseStatusOK, "tagB", memOffer))
		ack := fx.next(t, sip.RequestMethodAck, "tagB")
		if got := ack.env.Message().Body; !bytes.Equal(got, memAnswer.Data) {
			t.Fatalf("cleanup ACK body = %q, want the negotiated answer %q", got, memAnswer.Data)
		}
		ct, ok := ack.env.Message().Headers.ContentType()
		if !ok || ct == nil || ct.RenderValue() != memAnswer.ContentType {
			t.Fatalf("cleanup ACK Content-Type = %v, want %q", ct, memAnswer.ContentType)
		}
		bye := fx.next(t, sip.RequestMethodBye, "tagB")
		feed(t, bye, resOK(t, bye))
		if got := len(op.Sessions()); got != 0 {
			t.Fatalf("InviteOperation.Sessions() len = %d, want 0 for a canceled operation", got)
		}
	})
}

// TestInviteOperation_PublishesSessionClosedDuringAck covers a session
// whose dialog terminates — a remote BYE — while its ACK send is still
// in flight: the staged session publishes anyway, with the terminal
// outcome already committed, so First returns the session whose Done
// is closed rather than reporting no usable fork.
func TestInviteOperation_PublishesSessionClosedDuringAck(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		timing := sip.TimingConfig{T1: 50 * time.Millisecond, T4: 100 * time.Millisecond}
		fx := newInviteMemFixture(t, Options{})

		releaseAck := make(chan struct{})
		open := sync.OnceFunc(func() { close(releaseAck) })
		t.Cleanup(open)
		resCh := make(chan *sip.ResponseEnvelope, 4)
		fx.tp.sendRes = func(_ context.Context, res *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
			resCh <- res
			return nil
		}
		capture := fx.tp.send
		fx.tp.send = func(ctx context.Context, req *sip.RequestEnvelope) error {
			if req.Method().Equal(sip.RequestMethodAck) {
				if err := capture(ctx, req); err != nil {
					return err
				}
				select {
				case <-releaseAck:
					return nil
				case <-ctx.Done():
					return errors.Wrap(ctx.Err())
				}
			}
			return capture(ctx, req)
		}

		op, err := fx.ua.DoInvite(
			sip.ContextWithElement(t.Context(), fx.elm),
			inviteAttemptTarget(memPeerAddr),
			InviteOptions{Timing: timing, Offer: memOffer},
		)
		if err != nil {
			t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
		}
		inv := fx.next(t, sip.RequestMethodInvite, "")

		// The 2xx is handled: route registered, ACK built — and its
		// send parked before the session could publish.
		res := taggedRes(t, inv, sip.ResponseStatusOK, "tagB", memAnswer)
		feed(t, inv, res)
		fx.next(t, sip.RequestMethodAck, "tagB")
		if got := len(op.Sessions()); got != 0 {
			t.Fatalf("InviteOperation.Sessions() len = %d before the ACK send returns, want 0", got)
		}
		id, err := dialogcore.IDFromResponse(res.Message())
		if err != nil {
			t.Fatalf("dialogcore.IDFromResponse() error = %v, want nil", err)
		}
		d, ok := fx.ua.dlgMng.LookupDialog(id)
		if !ok {
			t.Fatal("registered dialog route not found")
		}

		// The remote BYE lands on the parked ACK: the dialog answers
		// 200 and commits remotely while the send is still blocked.
		bye := memInDiagBye(t, inviteAttemptTarget(memPeerAddr), d.ID(), 77)
		bye.SetTransport(sip.UDPMetadata()).
			SetLocalAddr(memLocAddr).
			SetRemoteAddr(memPeerAddr)
		fx.deliver(t, bye)
		resOK := testutil.WaitResult(t, resCh, "remote BYE answer")
		if got := resOK.Message().Status; !got.Equal(sip.ResponseStatusOK) {
			t.Fatalf("remote BYE answer = %v, want 200 OK", got)
		}
		testutil.WaitClosed(t, d.Done(), "dialog done")

		open()
		synctest.Wait()
		sess, err := op.First(t.Context())
		if err != nil {
			t.Fatalf("InviteOperation.First() error = %v, want the staged session", err)
		}
		if sess.Dialog() != d {
			t.Fatalf("session dialog = %v, want the remotely ended %v", sess.Dialog(), d)
		}
		select {
		case <-sess.Done():
		default:
			t.Fatal("session Done open after a remote teardown, want committed")
		}
		if err := sess.Terminate(t.Context(), nil); err != nil {
			t.Fatalf("Session.Terminate() error = %v, want the replayed nil outcome", err)
		}
	})
}

// memInDiagBye builds an in-dialog BYE delivered straight into the
// element's inbound chain: the dialog-ID headers match id while CSeq
// advances the remote sequence, so the probe lands on its own server
// transaction.
func memInDiagBye(tb testing.TB, ruri *sip.URI, id dialog.ID, seq uint) *sip.RequestEnvelope {
	tb.Helper()

	caller := &sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("voip.test")}
	callee := &sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("voip.test")}
	req, err := sip.NewRequest(sip.RequestMethodBye, ruri, caller, callee, sip.RequestOptions{
		CallID:    id.CallID,
		LocalTag:  id.RemoteTag,
		RemoteTag: id.LocalTag,
		SeqNum:    seq,
		RPort:     true,
	})
	if err != nil {
		tb.Fatalf("sip.NewRequest(BYE in-dialog) error = %v, want nil", err)
	}
	req.Headers.Set(header.Contact{{URI: caller}})
	return sip.NewRequestEnvelope(req)
}
