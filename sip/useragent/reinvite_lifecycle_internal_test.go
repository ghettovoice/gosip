package useragent

import (
	"context"
	"net/netip"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

type reInviteHandlerCall struct {
	ctx context.Context
	in  *IncomingReInvite
}

func reInviteLifecycleFixture(
	t *testing.T, release <-chan struct{},
) (*inviteMemFixture, <-chan reInviteHandlerCall, <-chan *sip.ResponseEnvelope) {
	t.Helper()
	calls := make(chan reInviteHandlerCall, 4)
	fx := newInviteMemFixture(t, Options{
		InviteServerTiming: reInviteServerTiming,
		OnReInvite: func(ctx context.Context, in *IncomingReInvite) {
			calls <- reInviteHandlerCall{ctx, in}
			<-release // Intentionally ignore ctx cancellation.
		},
	})
	responses := make(chan *sip.ResponseEnvelope, 16)
	captureReInviteRess(fx, func(ctx context.Context, res *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if res.Status().IsFinal() {
			responses <- res
		}
		return nil
	})
	return fx, calls, responses
}

func reInviteLifecycleRemoteBye(t *testing.T, fx *inviteMemFixture, s *Session, seq uint) {
	t.Helper()
	fx.deliver(t, inReInviteEnvelope(sessDiagReq(t, s.Dialog().ID(), sip.RequestMethodBye, seq)))
	testutil.WaitClosed(t, s.Done(), "remote BYE session close")
}

func TestReInviteLifecycle_RemoteBye(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		fx, calls, responses := reInviteLifecycleFixture(t, release)
		s := reInviteSess(t, fx, reInviteServerTiming)
		target := s.Dialog().Snapshot().RemoteTarget
		fx.deliver(t, inReInviteEnvelope(inReInvite(t, s, 1)))
		call := testutil.WaitResult(t, calls, "blocked OnReInvite")

		reInviteLifecycleRemoteBye(t, fx, s, 2)
		synctest.Wait()
		if call.ctx.Err() == nil {
			t.Error("BYE left the handler context live")
		}
		want := map[sip.RequestMethod]sip.ResponseStatus{
			sip.RequestMethodBye: sip.ResponseStatusOK, sip.RequestMethodInvite: sip.ResponseStatusRequestTerminated,
		}
		for len(responses) > 0 {
			res := <-responses
			seq, _ := res.Message().Headers.CSeq()
			if res.Status() != want[seq.Method] {
				t.Errorf("final for %s = %v, want %v", seq.Method, res.Status(), want[seq.Method])
			}
			delete(want, seq.Method)
		}
		if len(want) != 0 {
			t.Errorf("missing finals while handler is blocked: %v", want)
		}
		if err := call.in.Accept(t.Context(), memAnswer); !errors.Is(err, ErrResponseFinal) {
			t.Errorf("Accept after BYE = %v, want %v", err, ErrResponseFinal)
		}
		if got := s.Dialog().Snapshot().RemoteTarget; !target.Equal(got) {
			t.Errorf("target after late Accept = %v, want %v", got, target)
		}
		synctest.Wait()
		if len(responses) != 0 {
			t.Error("late Accept sent a final")
		}
	})
}

func TestReInviteLifecycle_LateSuccess(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"caller cancellation", "remote BYE", "local BYE"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				fx := newInviteMemFixture(t, Options{})
				s := reInviteSess(t, fx, reInviteServerTiming)
				dlg := s.Dialog()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				call := callReInvite(ctx, s, memOffer)
				inv := fx.next(t, sip.RequestMethodInvite, dlg.ID().RemoteTag)
				var localBye inviteWireReq
				localResult := make(chan error, 1)
				switch mode {
				case "caller cancellation":
					feed(t, inv, reInviteAnswer(t, inv, sip.ResponseStatusRinging, Body{}))
					cancel()
				case "remote BYE":
					reInviteLifecycleRemoteBye(t, fx, s, 1)
				case "local BYE":
					go func() { localResult <- s.Terminate(t.Context(), nil) }()
					localBye = fx.next(t, sip.RequestMethodBye, dlg.ID().RemoteTag)
				}
				synctest.Wait()
				select {
				case result := <-call:
					if !errors.Is(result.err, ErrCanceled) && !errors.Is(result.err, ErrClosed) {
						t.Errorf("DoReInvite() = %+v, want a canceled or closed outcome", result)
					}
				default:
					t.Error("dialog close did not settle the caller before a final")
				}
				if localBye.tx != nil {
					feed(t, localBye, resOK(t, localBye))
					if err := testutil.WaitResult(t, localResult, "local BYE"); err != nil {
						t.Fatalf("Terminate() = %v, want nil", err)
					}
				}
				if mode == "caller cancellation" {
					cnc := fx.next(t, sip.RequestMethodCancel, dlg.ID().RemoteTag)
					feed(t, cnc, resOK(t, cnc))
					// Accept one T1 before the canceled pending window would end.
					time.Sleep(reInviteServerTiming.TimeM() - reInviteServerTiming.T1)
				}

				closedTarget := dlg.Snapshot().RemoteTarget
				ackAddr := netip.MustParseAddrPort("127.0.0.1:5099")
				res := reInviteAnswer(t, inv, sip.ResponseStatusOK, memAnswer).
					WithMessage(func(res *sip.Response) {
						res.Headers.Set(header.Contact{{URI: inviteAttemptTarget(ackAddr)}})
					})
				checkAck := func() {
					t.Helper()
					ack := rawNext(t, fx)
					wantSeq, _ := inv.env.Message().Headers.CSeq()
					gotSeq, _ := ack.env.Message().Headers.CSeq()
					if ack.tx != nil || gotSeq == nil || gotSeq.Method != sip.RequestMethodAck ||
						gotSeq.SeqNum != wantSeq.SeqNum || ack.env.RemoteAddr() != ackAddr {
						t.Errorf("ACK = (%+v, %v, %v), want stateless %d ACK to %v", gotSeq, ack.env.RemoteAddr(), ack.tx, wantSeq.SeqNum, ackAddr)
					}
				}
				feed(t, inv, res)
				checkAck()
				if mode == "caller cancellation" {
					bye := fx.next(t, sip.RequestMethodBye, dlg.ID().RemoteTag)
					if got := bye.env.RemoteAddr(); got != ackAddr {
						t.Errorf("cleanup BYE remote = %v, want refreshed target %v", got, ackAddr)
					}
					feed(t, bye, resOK(t, bye))
					testutil.WaitClosed(t, s.Done(), "late success BYE")
					time.Sleep(2 * reInviteServerTiming.T1) // Beyond the pending window, within Timer M.
				}
				duplicate := reInviteAnswer(t, inv, sip.ResponseStatusOK, memAnswer).
					WithMessage(func(res *sip.Response) {
						res.Headers.Set(header.Contact{{URI: inviteAttemptTarget(memLocAddr)}})
					})
				feed(t, inv, duplicate)
				checkAck()
				synctest.Wait()
				fx.quiet(t, "late 2xx replay after BYE")
				wantTarget := closedTarget
				if mode == "caller cancellation" {
					// The valid Contact of the accepted late success
					// commits even though the caller already left.
					wantTarget = inviteAttemptTarget(ackAddr)
				}
				if got := dlg.Snapshot().RemoteTarget; !wantTarget.Equal(got) {
					t.Errorf("target after late 2xx = %v, want %v", got, wantTarget)
				}
			})
		})
	}
}

func TestReInviteLifecycle_Shutdown(t *testing.T) {
	t.Parallel()
	for _, graceful := range []bool{true, false} {
		name := "forced"
		if graceful {
			name = "graceful budget"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				defer close(release)
				fx, calls, responses := reInviteLifecycleFixture(t, release)
				fx.tp.send = func(ctx context.Context, req *sip.RequestEnvelope) error {
					if err := ctx.Err(); err != nil {
						return err
					}
					return fx.captureSend(ctx, req)
				}
				inbound := reInviteSess(t, fx, reInviteServerTiming)
				pending := reInviteSess(t, fx, reInviteServerTiming)
				accepted := reInviteSess(t, fx, reInviteServerTiming)

				fx.deliver(t, inReInviteEnvelope(inReInvite(t, inbound, 1)))
				blocked := testutil.WaitResult(t, calls, "blocked OnReInvite")
				call := callReInvite(t.Context(), pending, memOffer)
				inv := fx.next(t, sip.RequestMethodInvite, pending.Dialog().ID().RemoteTag)
				ringing := reInviteAnswer(t, inv, sip.ResponseStatusRinging, Body{})
				if graceful {
					feed(t, inv, ringing)
				}

				acceptedCall := callReInvite(t.Context(), accepted, memOffer)
				acceptedInv := fx.next(t, sip.RequestMethodInvite, accepted.Dialog().ID().RemoteTag)
				answer := reInviteAnswer(t, acceptedInv, sip.ResponseStatusOK, memAnswer)
				feed(t, acceptedInv, answer)
				if result := testutil.WaitResult(t, acceptedCall, "accepted update"); result.err != nil {
					t.Fatalf("accepted DoReInvite() = %v, want nil", result.err)
				}
				fx.next(t, sip.RequestMethodAck, accepted.Dialog().ID().RemoteTag)

				if graceful {
					ctx, cancel := context.WithTimeout(t.Context(), 3*reInviteServerTiming.T1)
					defer cancel()
					result := make(chan error, 1)
					go func() { result <- fx.ua.Shutdown(ctx) }()
					synctest.Wait()
					if len(responses) != 1 {
						t.Errorf("finals in graceful budget = %d, want one 487", len(responses))
					} else {
						reInviteFinal(t, responses, sip.ResponseStatusRequestTerminated)
					}
					cancels, byes := 0, 0
					for len(fx.out) > 0 {
						wire := <-fx.out
						switch wire.env.Method() {
						case sip.RequestMethodBye:
							byes++
							feed(t, wire, resOK(t, wire))
						case sip.RequestMethodCancel:
							cancels++
							feed(t, wire, resOK(t, wire))
						default:
							t.Errorf("unexpected request during graceful shutdown: %s", wire.env.Method())
						}
					}
					if cancels != 1 || byes != 3 {
						t.Errorf("graceful sends = %d CANCEL, %d BYE; want 1, 3", cancels, byes)
					}
					testutil.WaitClosed(t, accepted.Done(), "accepted session BYE")
					feed(t, acceptedInv, answer)
					fx.next(t, sip.RequestMethodAck, accepted.Dialog().ID().RemoteTag)
					if err := testutil.WaitResult(t, result, "shutdown budget"); !errors.Is(err, context.DeadlineExceeded) {
						t.Errorf("UserAgent.Shutdown() = %v, want deadline ending accepted observation", err)
					}
				} else if err := fx.ua.Close(); err != nil {
					t.Fatalf("UserAgent.Close() = %v, want nil", err)
				}

				synctest.Wait()
				select {
				case <-fx.ua.drained:
				default:
					t.Error("protocol drain still waits while the application handler is blocked")
				}
				select {
				case result := <-call:
					if !errors.Is(result.err, ErrCanceled) && !errors.Is(result.err, ErrClosed) {
						t.Errorf("Session.DoReInvite() on pending = %+v, want canceled or closed", result)
					}
				default:
					t.Error("shutdown did not settle pending update")
				}
				if blocked.ctx.Err() == nil {
					t.Error("shutdown left handler context live")
				}
				if err := blocked.in.Accept(t.Context(), memAnswer); !errors.Is(err, ErrResponseFinal) {
					t.Errorf("late Accept after shutdown = %v, want %v", err, ErrResponseFinal)
				}
				if _, err := accepted.DoReInvite(t.Context(), memOffer); !errors.Is(err, ErrClosed) {
					t.Errorf("ReInvite after shutdown = %v, want %v", err, ErrClosed)
				}
				if _, registered := fx.elm.LookupClientTransaction(inv.tx.Key()); registered {
					t.Error("pending re-INVITE transaction is still registered after shutdown")
				}
				recv := sip.InterceptInboundResponse(
					slices.Collect(fx.base.InboundResponseInterceptors.All()),
					sip.ResponseReceiverFunc(func(context.Context, *sip.ResponseEnvelope) error { return nil }),
				)
				ingress := sip.ContextWithTransport(sip.ContextWithElement(t.Context(), fx.elm), fx.tp)
				late := []*sip.ResponseEnvelope{reInviteAnswer(t, inv, sip.ResponseStatusOK, memAnswer), answer}
				if !graceful {
					late = append([]*sip.ResponseEnvelope{ringing}, late...)
				}
				for _, res := range late {
					if err := recv.RecvResponse(ingress, res); err != nil {
						t.Errorf("late %v after shutdown: %v", res.Status(), err)
					}
				}
				synctest.Wait()
				fx.quiet(t, "after shutdown")
				if len(responses) != 0 {
					t.Errorf("responses after shutdown = %d, want none", len(responses))
				}
				fx.ua.mu.Lock()
				correlations := len(fx.ua.inReInviteWires)
				workers := len(fx.ua.reInviteWorks)
				fx.ua.mu.Unlock()
				if sessions := len(fx.ua.sessReg.snapshot()); correlations != 0 || workers != 0 || sessions != 0 {
					t.Errorf("after shutdown: %d CANCEL correlations, %d workers, %d sessions; want none", correlations, workers, sessions)
				}
				peer, local := inviteAttemptTarget(memPeerAddr), inviteAttemptTarget(memLocAddr)
				probe, err := sip.NewRequest(sip.RequestMethodOptions, peer, local, peer)
				if err != nil {
					t.Fatalf("sip.NewRequest(OPTIONS) = %v, want nil", err)
				}
				if err := fx.elm.SendRequestStateless(t.Context(), sip.NewRequestEnvelope(probe)); !errors.Is(err, sip.ErrElementClosed) {
					t.Fatalf("owned Element probe = %v, want %v", err, sip.ErrElementClosed)
				}
			})
		})
	}
}

func TestReInviteLifecycle_ForcedResponse(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		result := make(chan error, 1)
		fx := newInviteMemFixture(t, Options{
			InviteServerTiming: reInviteServerTiming,
			OnReInvite: func(ctx context.Context, in *IncomingReInvite) {
				result <- in.Accept(context.WithoutCancel(ctx), memAnswer)
			},
		})
		s := reInviteSess(t, fx, reInviteServerTiming)
		target := s.Dialog().Snapshot().RemoteTarget
		started := make(chan struct{})
		captureReInviteRess(fx, func(ctx context.Context, res *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
			if res.Status() != sip.ResponseStatusOK {
				return nil
			}
			close(started)
			<-ctx.Done()
			return ctx.Err()
		})
		fx.deliver(t, inReInviteEnvelope(inReInvite(t, s, 1)))
		testutil.WaitClosed(t, started, "first 2xx send")
		if err := fx.ua.Close(); err != nil {
			t.Fatalf("UserAgent.Close() = %v, want nil", err)
		}
		if err := testutil.WaitResult(t, result, "revoked Accept"); !errors.Is(err, context.Canceled) {
			t.Errorf("in-flight Accept = %v, want context.Canceled", err)
		}
		if got := s.Dialog().Snapshot().RemoteTarget; !target.Equal(got) {
			t.Errorf("target after revoked Accept = %v, want %v", got, target)
		}
		synctest.Wait()
		testutil.WaitClosed(t, fx.ua.drained, "protocol drain")
		fx.quiet(t, "after revoking in-flight response")
	})
}

func TestReInviteLifecycle_CloseDuringReplay(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		accepted := make(chan error, 1)
		fx := newInviteMemFixture(t, Options{
			InviteServerTiming: reInviteServerTiming,
			OnReInvite: func(ctx context.Context, in *IncomingReInvite) {
				accepted <- in.Accept(ctx, memAnswer)
			},
		})
		s := reInviteSess(t, fx, reInviteServerTiming)
		replaying := make(chan struct{})
		replayResult := make(chan error, 1)
		var firstSent bool
		captureReInviteRess(fx, func(ctx context.Context, res *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
			seq, _ := res.Message().Headers.CSeq()
			if seq.Method != sip.RequestMethodInvite || res.Status() != sip.ResponseStatusOK {
				return nil
			}
			if !firstSent {
				firstSent = true
				return nil
			}
			close(replaying)
			<-ctx.Done()
			replayResult <- ctx.Err()
			return ctx.Err()
		})
		fx.deliver(t, inReInviteEnvelope(inReInvite(t, s, 1)))
		if err := testutil.WaitResult(t, accepted, "Accept"); err != nil {
			t.Fatalf("IncomingReInvite.Accept() = %v, want nil", err)
		}
		testutil.WaitClosed(t, replaying, "2xx retransmit in the transport")
		reInviteLifecycleRemoteBye(t, fx, s, 2)
		synctest.Wait()
		select {
		case err := <-replayResult:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("interrupted retransmit = %v, want context.Canceled", err)
			}
		default:
			t.Error("BYE did not stop the in-flight 2xx retransmit")
		}
	})
}

func TestReInviteLifecycle_ForcedRetainedCancel(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fx := newInviteMemFixture(t, Options{})
		fx.tp.send = func(ctx context.Context, req *sip.RequestEnvelope) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			return fx.captureSend(ctx, req)
		}
		s := reInviteSess(t, fx, reInviteServerTiming)
		tag := s.Dialog().ID().RemoteTag
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		call := callReInvite(ctx, s, memOffer)
		inv := fx.next(t, sip.RequestMethodInvite, tag)
		feed(t, inv, reInviteAnswer(t, inv, sip.ResponseStatusRinging, Body{}))
		cancel()
		if result := testutil.WaitResult(t, call, "canceled update"); !errors.Is(result.err, ErrCanceled) {
			t.Fatalf("Session.DoReInvite() = %v, want %v", result.err, ErrCanceled)
		}
		fx.next(t, sip.RequestMethodCancel, tag)
		feed(t, inv, reInviteAnswer(t, inv, sip.ResponseStatusRequestTerminated, Body{}))
		fx.next(t, sip.RequestMethodAck, tag)
		synctest.Wait()

		fx.ua.mu.Lock()
		retained := len(fx.ua.reInviteWorks)
		fx.ua.mu.Unlock()
		if retained != 1 {
			t.Errorf("workers after 487 with CANCEL unanswered = %d, want 1", retained)
		}
		if err := fx.ua.Close(); err != nil {
			t.Fatalf("Close() = %v, want nil", err)
		}
		synctest.Wait()
		testutil.WaitClosed(t, fx.ua.drained, "protocol drain")
		time.Sleep(2 * reInviteServerTiming.T1) // Cross the canceled CANCEL's Timer E boundary.
		synctest.Wait()
		fx.quiet(t, "retained CANCEL after force")
	})
}

func TestReInviteLifecycle_ProceedingTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fx := newInviteMemFixture(t, Options{})
		s := reInviteSess(t, fx, reInviteServerTiming)
		call := callReInvite(t.Context(), s, memOffer)
		inv := fx.next(t, sip.RequestMethodInvite, "tagB")
		feed(t, inv, reInviteAnswer(t, inv, sip.ResponseStatusRinging, Body{}))
		synctest.Wait()
		time.Sleep(reInviteServerTiming.TimeC() + reInviteServerTiming.TimeM() + time.Millisecond)
		result := testutil.WaitResult(t, call, "re-INVITE deadline")
		if !errors.Is(result.err, sip.ErrTransactionTimedOut) {
			t.Fatalf("re-INVITE result = %v, want timeout", result.err)
		}
		synctest.Wait()
		if _, registered := fx.elm.LookupClientTransaction(inv.tx.Key()); registered {
			t.Errorf("after timeout: transaction still registered, state %v", inv.tx.State())
		}
		select {
		case bye := <-fx.out:
			if bye.env.Method() != sip.RequestMethodBye {
				t.Fatalf("cleanup request = %s, want BYE", bye.env.Method())
			}
			feed(t, bye, resOK(t, bye))
			testutil.WaitClosed(t, s.Done(), "session closed by cleanup BYE")
		default:
			t.Fatal("no cleanup BYE after re-INVITE timeout")
		}
	})
}

func TestReInviteLifecycle_CanceledLateSuccessAckFailure(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fx := newInviteMemFixture(t, Options{})
		s := reInviteSess(t, fx, reInviteServerTiming)
		failInviteAcks(fx)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		call := callReInvite(ctx, s, memOffer)
		inv := fx.next(t, sip.RequestMethodInvite, "tagB")
		feed(t, inv, reInviteAnswer(t, inv, sip.ResponseStatusRinging, Body{}))
		cancel()
		result := testutil.WaitResult(t, call, "canceled waiter")
		if !errors.Is(result.err, context.Canceled) {
			t.Fatalf("re-INVITE result = %v, want caller cancellation", result.err)
		}
		cnc := fx.next(t, sip.RequestMethodCancel, "tagB")
		feed(t, cnc, resOK(t, cnc))
		feed(t, inv, reInviteAnswer(t, inv, sip.ResponseStatusOK, memAnswer))
		synctest.Wait()
		fx.quiet(t, "before the late 2xx ACK budget expires")
		time.Sleep(reInviteServerTiming.TimeM() + time.Millisecond)
		synctest.Wait()
		select {
		case bye := <-fx.out:
			if bye.env.Method() != sip.RequestMethodBye {
				t.Fatalf("cleanup request = %s, want BYE", bye.env.Method())
			}
			feed(t, bye, resOK(t, bye))
			testutil.WaitClosed(t, s.Done(), "session closed by cleanup BYE")
		default:
			t.Fatal("no cleanup BYE after late 2xx ACK failure")
		}
		synctest.Wait()
		fx.quiet(t, "after the cleanup BYE")
	})
}

func TestReInviteLifecycle_RejectedReplayAfterClose(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		want sip.ResponseStatus
	}{
		{name: "declined", want: sip.ResponseStatusNotAcceptableHere},
		{name: "bodyless", want: sip.ResponseStatusNotAcceptableHere},
		{name: "stale cseq", want: sip.ResponseStatusServerInternalError},
		{name: "no handler", want: sip.ResponseStatusMethodNotAllowed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				opts := Options{InviteServerTiming: reInviteServerTiming}
				if tt.name != "no handler" {
					opts.OnReInvite = func(ctx context.Context, in *IncomingReInvite) {
						if tt.name != "declined" {
							t.Errorf("unexpected handler for %s re-INVITE", tt.name)
							return
						}
						_ = in.Decline(ctx)
					}
				}
				fx := newInviteMemFixture(t, opts)
				s := reInviteSess(t, fx, reInviteServerTiming)
				responses := make(chan *sip.ResponseEnvelope, 8)
				captureReInviteRess(fx, func(ctx context.Context, res *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
					if err := ctx.Err(); err != nil {
						return err
					}
					responses <- res
					return nil
				})
				if tt.name == "stale cseq" {
					info := sessDiagReq(t, s.Dialog().ID(), sip.RequestMethodInfo, 2)
					fx.deliver(t, inReInviteEnvelope(info))
					reInviteFinal(t, responses, sip.ResponseStatusMethodNotAllowed)
				}
				req := inReInvite(t, s, 1)
				if tt.name == "bodyless" {
					req.Body = nil
					req.Headers.Delete("Content-Type")
				}
				deliver := func() { fx.deliver(t, inReInviteEnvelope(req.Clone().(*sip.Request))) }
				deliver()
				reInviteFinal(t, responses, tt.want)
				deliver()
				reInviteFinal(t, responses, tt.want)
				if err := fx.ua.Close(); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				deliver()
				synctest.Wait()
				if len(responses) > 0 {
					t.Errorf("after forced UA close: retransmitted INVITE received status %v", (<-responses).Status())
				}
				key, err := sip.MakeServerTransactionKey(req)
				if err != nil {
					t.Fatalf("sip.MakeServerTransactionKey() error = %v, want nil", err)
				}
				if _, registered := fx.elm.LookupServerTransaction(key); registered {
					t.Error("rejected re-INVITE transaction is still registered after close")
				}
			})
		})
	}
}

func TestReInviteLifecycle_CompletedReplayAfterClose(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fx := newInviteMemFixture(t, Options{})
		sess := reInviteSess(t, fx, reInviteServerTiming)
		call := callReInvite(t.Context(), sess, memOffer)
		inv := fx.next(t, sip.RequestMethodInvite, "tagB")
		res := reInviteAnswer(t, inv, sip.ResponseStatusNotAcceptableHere, Body{})
		feed(t, inv, res)
		fx.next(t, sip.RequestMethodAck, "tagB")
		got := testutil.WaitResult(t, call, "sess.ReInvite")
		if got.err != nil {
			t.Fatalf("Session.DoReInvite() error = %v, want nil", got.err)
		}
		if got.res == nil || got.res.Status() != sip.ResponseStatusNotAcceptableHere {
			t.Fatalf("Session.DoReInvite() response = %v, want the 488", got.res)
		}
		synctest.Wait()

		// The completed transaction still owns its replay boundary: a
		// retransmitted final is absorbed with a fresh hop-by-hop ACK.
		feed(t, inv, res)
		fx.next(t, sip.RequestMethodAck, "tagB")
		synctest.Wait()

		if err := fx.ua.Close(); err != nil {
			t.Fatalf("UserAgent.Close() error = %v, want nil", err)
		}
		synctest.Wait()
		if state := inv.tx.State(); state != sip.TransactionStateTerminated {
			t.Errorf("re-INVITE transaction state after Close = %v, want %v", state, sip.TransactionStateTerminated)
		}
		if _, registered := fx.elm.LookupClientTransaction(inv.tx.Key()); registered {
			t.Error("re-INVITE transaction still registered after Close")
		}

		// A duplicate final arriving after close must find no live
		// transaction: the real inbound response path drops it without
		// any further ACK.
		recv := sip.InterceptInboundResponse(
			slices.Collect(fx.base.InboundResponseInterceptors.All()),
			sip.ResponseReceiverFunc(func(context.Context, *sip.ResponseEnvelope) error { return nil }),
		)
		ingress := sip.ContextWithTransport(sip.ContextWithElement(t.Context(), fx.elm), fx.tp)
		if err := recv.RecvResponse(ingress, res); err != nil {
			t.Errorf("late duplicate 488 after Close: %v", err)
		}
		synctest.Wait()
		fx.quiet(t, "after a duplicate final post-Close")
	})
}
