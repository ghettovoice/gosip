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
	"github.com/ghettovoice/gosip/internal/util"
	"github.com/ghettovoice/gosip/sip"
)

func TestReInviteCancel_Inbound(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"pending", "accepted", "wrong element", "retired", "no element"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				type callback struct {
					ctx context.Context
					in  *IncomingReInvite
				}
				calls := make(chan callback, 2)
				release := make(chan struct{})
				defer close(release)
				fx := newInviteMemFixture(t, Options{
					InviteServerTiming: reInviteServerTiming,
					OnReInvite: func(ctx context.Context, in *IncomingReInvite) {
						calls <- callback{ctx, in}
						<-release
					},
				})
				sess := reInviteSess(t, fx, reInviteServerTiming)
				responses := make(chan *sip.ResponseEnvelope, 16)
				var appCtx context.Context
				captureReInviteRess(fx, func(ctx context.Context, res *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
					if err := ctx.Err(); err != nil {
						return err
					}
					if res.Status() == sip.ResponseStatusRequestTerminated && appCtx.Err() == nil {
						t.Error("487 send began before the handler context was canceled")
					}
					if res.Status().IsFinal() {
						responses <- res
					}
					return nil
				})
				wantFinal := func(method sip.RequestMethod, status sip.ResponseStatus) {
					res := reInviteFinal(t, responses, status)
					cseq, _ := res.Headers.CSeq()
					if cseq == nil || cseq.Method != method {
						t.Fatalf("final CSeq = %+v, want method %s", cseq, method)
					}
				}

				inv := inReInviteEnvelope(inReInvite(t, sess, 1))
				fx.deliver(t, inv)
				call := testutil.WaitResult(t, calls, "first OnReInvite")
				cancelReq, err := sip.NewCancelRequestEnvelope(inv)
				if err != nil {
					t.Fatalf("sip.NewCancelRequestEnvelope() error = %v, want nil", err)
				}

				switch scenario {
				case "accepted":
					if err := call.in.Accept(t.Context(), memAnswer); err != nil {
						t.Fatalf("Accept() error = %v, want nil", err)
					}
					wantFinal(sip.RequestMethodInvite, sip.ResponseStatusOK)
					fx.deliver(t, inReInviteEnvelope(sessDiagReq(t, sess.Dialog().ID(), sip.RequestMethodAck, 1)))
					fx.deliver(t, cancelReq)
					wantFinal(sip.RequestMethodCancel, sip.ResponseStatusOK)
				case "pending":
					appCtx = call.ctx
					fx.deliver(t, cancelReq)
					wantFinal(sip.RequestMethodCancel, sip.ResponseStatusOK)
					wantFinal(sip.RequestMethodInvite, sip.ResponseStatusRequestTerminated)
					if err := call.in.Accept(t.Context(), memAnswer); !errors.Is(err, ErrResponseFinal) {
						t.Errorf("Accept() after CANCEL error = %v, want %v", err, ErrResponseFinal)
					}
				case "wrong element", "retired", "no element":
					ctx := t.Context()
					switch scenario {
					case "retired":
						ctx = sip.ContextWithElement(ctx, fx.elm)
						if err := call.in.Decline(t.Context()); err != nil {
							t.Fatalf("IncomingReInvite.Decline() error = %v, want nil", err)
						}
						wantFinal(sip.RequestMethodInvite, sip.ResponseStatusNotAcceptableHere)
						if err := call.in.tx.Terminate(t.Context(), nil); err != nil {
							t.Fatalf("in sip.ServerTransaction.Terminate() error = %v, want nil", err)
						}
						fx.deliver(t, inReInviteEnvelope(inReInvite(t, sess, 2)))
						call = testutil.WaitResult(t, calls, "new OnReInvite")
					case "wrong element":
						ctx = sip.ContextWithElement(ctx, &sip.Element{})
					}

					var (
						passed  *sip.RequestEnvelope
						sameCtx bool
					)
					next := sip.RequestReceiverFunc(func(cbCtx context.Context, req *sip.RequestEnvelope) error {
						sameCtx = cbCtx == ctx
						passed = req
						return nil
					})
					if err := fx.ua.interceptInboundRequest(ctx, next, cancelReq); err != nil {
						t.Fatalf("CANCEL dispatch error = %v, want nil", err)
					}
					if passed != cancelReq || call.ctx.Err() != nil {
						t.Errorf("CANCEL passed to next = %t, pending context error = %v; want true, nil", passed == cancelReq, call.ctx.Err())
					}
					if !sameCtx {
						t.Errorf("next received a changed context, want the original ingress context")
					}
				}

				synctest.Wait()
				if len(responses) != 0 || len(calls) != 0 {
					t.Errorf("unexpected extra finals or handlers: %d responses, %d handlers", len(responses), len(calls))
				}
			})
		})
	}

	t.Run("early bodyless rejection", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			fx := newInviteMemFixture(t, Options{
				InviteServerTiming: reInviteServerTiming,
				OnReInvite: func(context.Context, *IncomingReInvite) {
					t.Error("unexpected OnReInvite for a bodyless re-INVITE")
				},
			})
			sess := reInviteSess(t, fx, reInviteServerTiming)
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

			inv := inReInvite(t, sess, 1)
			inv.Body = nil
			inv.Headers.Delete("Content-Type")
			env := inReInviteEnvelope(inv)
			fx.deliver(t, env)
			reInviteFinal(t, responses, sip.ResponseStatusNotAcceptableHere)

			cancelReq, err := sip.NewCancelRequestEnvelope(env)
			if err != nil {
				t.Fatalf("sip.NewCancelRequestEnvelope() error = %v, want nil", err)
			}
			fx.deliver(t, cancelReq)
			res := reInviteFinal(t, responses, sip.ResponseStatusOK)
			cseq, _ := res.Headers.CSeq()
			if cseq == nil || cseq.Method != sip.RequestMethodCancel {
				t.Fatalf("CANCEL final CSeq = %+v, want method CANCEL", cseq)
			}
			synctest.Wait()
			if len(responses) != 0 {
				t.Errorf("unexpected INVITE final replacement after CANCEL: %d responses", len(responses))
			}
		})
	})

	t.Run("cancel before responder attach", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			calls := make(chan *IncomingReInvite, 2)
			fx := newInviteMemFixture(t, Options{
				InviteServerTiming: reInviteServerTiming,
				OnReInvite:         func(_ context.Context, in *IncomingReInvite) { calls <- in },
			})
			sess := reInviteSess(t, fx, reInviteServerTiming)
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

			entered := make(chan struct{})
			release := make(chan struct{})
			var unblock sync.Once
			defer unblock.Do(func() { close(release) })
			unbind := fx.elm.UseComponent(sip.ServerTransactionHandlerFunc(func(_ context.Context, tx sip.ServerTransaction) {
				if tx.Key().Method != string(sip.RequestMethodInvite) {
					return
				}
				tx.BindStartHandler(sip.TransactionStartHandlerFunc(func(context.Context) {
					close(entered)
					<-release
				}))
			}))
			defer unbind()

			inv := inReInviteEnvelope(inReInvite(t, sess, 1))
			deliverErr := make(chan error, 1)
			go func() {
				recv := sip.InterceptInboundRequest(
					slices.Collect(util.SeqFilter(
						fx.base.InboundRequestInterceptors.All(),
						func(i sip.InboundRequestInterceptor) bool { return i != nil },
					)),
					sip.RequestReceiverFunc(func(context.Context, *sip.RequestEnvelope) error { return nil }),
				)
				ctx := sip.ContextWithElement(t.Context(), fx.elm)
				ctx = sip.ContextWithTransport(ctx, fx.tp)
				// The blocked transaction start parks this delivery until the
				// test releases it; the error cannot be reported inline.
				deliverErr <- recv.RecvRequest(ctx, inv)
			}()
			select {
			case <-entered:
			case <-time.After(wireAttemptTimeout):
				t.Fatal("re-INVITE transaction never started")
			}

			cancelReq, err := sip.NewCancelRequestEnvelope(inv)
			if err != nil {
				t.Fatalf("sip.NewCancelRequestEnvelope() error = %v, want nil", err)
			}
			fx.deliver(t, cancelReq)
			res := reInviteFinal(t, responses, sip.ResponseStatusOK)
			cseq, _ := res.Headers.CSeq()
			if cseq == nil || cseq.Method != sip.RequestMethodCancel {
				t.Fatalf("CANCEL final CSeq = %+v, want method CANCEL", cseq)
			}
			unblock.Do(func() { close(release) })

			res = reInviteFinal(t, responses, sip.ResponseStatusRequestTerminated)
			cseq, _ = res.Headers.CSeq()
			if cseq == nil || cseq.Method != sip.RequestMethodInvite {
				t.Fatalf("487 final CSeq = %+v, want method INVITE", cseq)
			}
			synctest.Wait()
			if len(calls) != 0 {
				t.Errorf("OnReInvite ran %d times for a pre-canceled offer, want none", len(calls))
			}
			if err := <-deliverErr; err != nil {
				t.Errorf("re-INVITE RecvRequest() error = %v, want nil", err)
			}
		})
	})
}

func TestReInviteCancel_Outbound(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"before send", "at registration", "provisional enables CANCEL", "final before provisional"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				timing := sip.TimingConfig{T1: 50 * time.Millisecond}
				fx := newInviteMemFixture(t, Options{})
				sess := reInviteSess(t, fx, timing)
				synctest.Wait()
				capture := fx.tp.send
				fx.tp.send = func(ctx context.Context, req *sip.RequestEnvelope) error {
					if err := ctx.Err(); err != nil {
						return err
					}
					return capture(ctx, req)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if scenario == "before send" {
					before := sess.Dialog().Snapshot().LocalCSeq
					cancel()
					if _, err := sess.DoReInvite(ctx, memOffer); !errors.Is(err, context.Canceled) {
						t.Errorf("Session.DoReInvite() error = %v, want %v", err, context.Canceled)
					}
					synctest.Wait()
					fx.quiet(t, "canceled before send")
					if got := sess.Dialog().Snapshot().LocalCSeq; got != before {
						t.Errorf("local CSeq = %d, want %d", got, before)
					}
					return
				}
				if scenario == "at registration" {
					registered := make(chan sip.ClientTransaction, 1)
					t.Cleanup(fx.elm.UseComponent(sip.ClientTransactionHandlerFunc(func(_ context.Context, tx sip.ClientTransaction) {
						cancel()
						registered <- tx
					})))
					if _, err := sess.DoReInvite(ctx, memOffer); !errors.Is(err, ErrCanceled) {
						t.Fatalf("Session.DoReInvite() error = %v, want %v", err, ErrCanceled)
					}
					tx := testutil.WaitResult(t, registered, "registered INVITE")
					synctest.Wait()
					fx.quiet(t, "canceled before Start")
					if _, loaded := fx.elm.LookupClientTransaction(tx.Key()); tx.Started() || loaded ||
						tx.State() != sip.TransactionStateTerminated {
						t.Fatalf("canceled transaction started = %t, registered = %t, state = %v; want false, false, terminated",
							tx.Started(), loaded, tx.State())
					}
					return
				}

				call := callReInvite(ctx, sess, memOffer)
				inv := nextStrict(t, fx, sip.RequestMethodInvite, "tagB")
				cancel()
				if got := testutil.WaitResult(t, call, "canceled caller"); got.res != nil || !errors.Is(got.err, context.Canceled) {
					t.Fatalf("Session.DoReInvite() = (%v, %v), want (nil, context.Canceled)", got.res, got.err)
				}
				synctest.Wait()
				fx.quiet(t, "Calling after cancellation")
				if scenario == "final before provisional" {
					feed(t, inv, reInviteAnswer(t, inv, sip.ResponseStatusNotAcceptableHere, Body{}))
					nextStrict(t, fx, sip.RequestMethodAck, "tagB")
					drainExcept(t, fx)
					return
				}

				// An actual Timer A send must still work after caller
				// cancellation, while CANCEL is waiting for Proceeding.
				time.Sleep(timing.TimeA())
				synctest.Wait()
				if len(fx.out) == 0 {
					t.Fatalf("no Timer A retransmission after cancel; INVITE state = %v, error = %v", inv.tx.State(), inv.tx.LastError())
				}
				retry := nextStrict(t, fx, sip.RequestMethodInvite, "tagB")
				if retry.tx != inv.tx {
					t.Fatal("Timer A did not use the original INVITE transaction")
				}
				fx.quiet(t, "still Calling after Timer A")
				feed(t, inv, reInviteAnswer(t, inv, sip.ResponseStatusRinging, Body{}))
				cnc := nextStrict(t, fx, sip.RequestMethodCancel, "tagB")
				want, got := inv.env.Message(), cnc.env.Message()
				invSeq, _ := want.Headers.CSeq()
				cncSeq, _ := got.Headers.CSeq()
				invVia, _ := want.Headers.FirstVia()
				cncVia, _ := got.Headers.FirstVia()
				invBranch, _ := invVia.Branch()
				cncBranch, _ := cncVia.Branch()
				if cncSeq.Method != sip.RequestMethodCancel || cncSeq.SeqNum != invSeq.SeqNum ||
					cncBranch != invBranch || !got.URI.Equal(want.URI) {
					t.Fatalf("CANCEL CSeq/branch/URI = %+v/%q/%v, want %d CANCEL/%q/%v",
						cncSeq, cncBranch, got.URI, invSeq.SeqNum, invBranch, want.URI)
				}
				if cnc.tx == nil || cnc.tx == inv.tx {
					t.Fatal("CANCEL did not start its own transaction")
				}

				feed(t, inv, reInviteAnswer(t, inv, sip.ResponseStatusRequestTerminated, Body{}))
				nextStrict(t, fx, sip.RequestMethodAck, "tagB", cnc)
				// The INVITE worker exits on the 487, but an unanswered
				// CANCEL must retransmit on its own still-live scope.
				time.Sleep(timing.TimeE())
				synctest.Wait()
				if len(fx.out) == 0 {
					t.Fatalf("no Timer E retransmission after INVITE completed; CANCEL error = %v", cnc.tx.LastError())
				}
				if retry := nextStrict(t, fx, sip.RequestMethodCancel, "tagB"); retry.tx != cnc.tx {
					t.Fatal("CANCEL retransmission used a second transaction")
				}
				feed(t, cnc, resOK(t, cnc))
				synctest.Wait()
				fx.quiet(t, "completed CANCEL and 487")

				again := callReInvite(t.Context(), sess, memOffer)
				next := nextStrict(t, fx, sip.RequestMethodInvite, "tagB")
				feed(t, next, reInviteAnswer(t, next, sip.ResponseStatusOK, memAnswer))
				nextStrict(t, fx, sip.RequestMethodAck, "tagB")
				if result := testutil.WaitResult(t, again, "reused session"); result.err != nil ||
					result.res == nil || result.res.Status() != sip.ResponseStatusOK {
					t.Fatalf("next Session.DoReInvite() = %+v, want success", result)
				}
				drainExcept(t, fx)
			})
		})
	}
}
