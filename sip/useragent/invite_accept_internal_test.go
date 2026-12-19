package useragent

import (
	"bytes"
	"context"
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/pkg/errclass"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
)

// wireInvite builds the raw inbound INVITE a loopback peer sends to the
// element: its Contact points back at the peer so the dialog's remote
// target resolves.
func wireInvite(tb testing.TB, peer *sessPeer, callID string) *sip.Request {
	tb.Helper()

	inv := sessInvite(tb, callID)
	inv.Headers.Set(header.Contact{{URI: sessPeerURI(peer.addr, "alice")}})
	return inv
}

func TestIncomingInvite_AckTimeout(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name      string
		terminate bool
	}{
		{name: "TimerL"},
		{name: "TerminateRacesTimeout", terminate: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				timing := sip.TimingConfig{T1: 100 * time.Millisecond}
				invCh := make(chan *IncomingInvite, 1)
				fx := newInviteMemFixture(t, Options{
					InviteServerTiming: timing,
					OnInvite:           func(_ context.Context, in *IncomingInvite) { invCh <- in },
				})
				resCh := make(chan *sip.ResponseEnvelope, 16)
				fx.tp.sendRes = func(ctx context.Context, res *sip.ResponseEnvelope, opts ...sip.SendResponseOptions) error {
					return sip.InterceptOutboundResponse(
						slices.Collect(fx.base.OutboundResponseInterceptors.All()),
						sip.ResponseSenderFunc(func(_ context.Context, r *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
							if r.Status().IsSuccessful() {
								resCh <- r
							}
							return nil
						}),
					).SendResponse(ctx, res, opts...)
				}

				inv := sessInvite(t, "ack-timeout@example.test")
				inv.Headers.Set(header.Contact{{URI: sessPeerURI(memPeerAddr, "alice")}})
				fx.deliver(t,
					sip.NewRequestEnvelope(inv).
						SetTransport(sip.UDPMetadata()).
						SetLocalAddr(memLocAddr).
						SetRemoteAddr(memPeerAddr),
				)
				in := testutil.WaitResult(t, invCh, "incoming INVITE")

				sess, err := in.Accept(t.Context())
				if err != nil {
					t.Fatalf("IncomingInvite.Accept() on in error = %v, want nil", err)
				}
				if got := testutil.WaitResult(t, resCh, "accepting response").Status(); got != sip.ResponseStatusOK {
					t.Fatalf("accepting status = %v, want 200", got)
				}

				outcomes := make(chan error, 1)
				sess.BindEventHandler(SessionEventHandlerFunc(func(ev SessionEvent) {
					term, ok := ev.(SessionTerminatedEvent)
					if !ok {
						return
					}
					outcomes <- term.Error
				}))
				termErr := make(chan error, 1)
				if tt.terminate {
					go func() { termErr <- sess.Terminate(t.Context(), nil) }()
				}

				// With no ACK the gate never opens: not a single BYE may
				// leave until the virtual clock crosses Timer L.
				synctest.Wait()
				time.Sleep(timing.TimeL() - time.Nanosecond)
				synctest.Wait()
				fx.quiet(t, "before Timer L")
				time.Sleep(time.Nanosecond)
				synctest.Wait()

				// Timer L releases the close path: the worker starts the
				// best-effort close exchange and the peer sees one BYE.
				bye := fx.next(t, sip.RequestMethodBye, sess.Dialog().ID().RemoteTag)
				feed(t, bye, resOK(t, bye))

				outcome := testutil.WaitResult(t, outcomes, "session outcome")
				if !errors.Is(outcome, ErrInviteAckTimeout) || !IsError(outcome) || !errclass.IsTimeout(outcome) {
					t.Fatalf("session outcome = %v, want timeout-classified %v", outcome, ErrInviteAckTimeout)
				}
				testutil.WaitClosed(t, sess.Done(), "session done")

				if tt.terminate {
					if err := testutil.WaitResult(t, termErr, "parked Terminate"); !errors.Is(err, ErrInviteAckTimeout) {
						t.Fatalf("parked Terminate() error = %v, want %v", err, ErrInviteAckTimeout)
					}
				}
				if err := sess.Terminate(t.Context(), nil); !errors.Is(err, ErrInviteAckTimeout) {
					t.Fatalf("late Terminate() error = %v, want %v", err, ErrInviteAckTimeout)
				}

				// Timer F frees the close exchange; nothing more may be sent.
				time.Sleep(timing.TimeF())
				synctest.Wait()
				fx.quiet(t, "after committed timeout")
			})
		})
	}

	t.Run("ForcedIsNotEvidence", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			timing := sip.TimingConfig{T1: 50 * time.Millisecond}
			fx := newAcceptedUASFixture(t, timing, "ack-timeout-forced@example.test")

			// A registered session bound to the accepted exchange parks
			// its Terminate on the closed ACK gate.
			if err := fx.ua.dlgMng.RegisterDialog(fx.dlg); err != nil {
				t.Fatalf("dialog.Manager.RegisterDialog() error = %v, want nil", err)
			}
			sb := newSessBranch(fx.dlg)
			sb.setOwner(fx.ua)
			sess := newSess(sb, timing)

			fx.in.driveAccepted(fx.res, fx.dlg, nil, false)

			termErr := make(chan error, 1)
			go func() { termErr <- sess.Terminate(t.Context(), nil) }()
			synctest.Wait()

			// Forced transaction termination is not close-gate evidence:
			// a whole Timer L may pass with no BYE admitted, no done,
			// and no committed result.
			if err := fx.in.tx.Terminate(t.Context(), errors.Error("forced transaction termination")); err != nil {
				t.Fatalf("in sip.ServerTransaction.Terminate() error = %v, want nil", err)
			}
			time.Sleep(timing.TimeL())
			synctest.Wait()
			select {
			case <-sess.Done():
				t.Fatal("Session.Done() closed after forced termination, want the gate still closed")
			default:
			}
			if _, ok := dialogcore.TerminalResult(fx.dlg); ok {
				t.Fatal("dialog committed a terminal result without Timer L evidence")
			}

			// The parked close finishes as a gate deadline, never as the
			// sticky ACK timeout.
			time.Sleep(timing.TimeF() + time.Millisecond)
			synctest.Wait()
			outcome := testutil.WaitResult(t, termErr, "sess.Terminate result")
			if !errors.Is(outcome, context.DeadlineExceeded) {
				t.Fatalf("Session.Terminate() error = %v, want %v", outcome, context.DeadlineExceeded)
			}
			if errors.Is(outcome, ErrInviteAckTimeout) {
				t.Fatalf("Session.Terminate() error = %v, must not be %v", outcome, ErrInviteAckTimeout)
			}
			testutil.WaitClosed(t, sess.Done(), "sess.Done()")
		})
	})
}

// capSrvTransp captures every response the INVITE server transaction hands the
// transport; it is the focused [sip.ServerTransport] double the acceptance
// schedule test needs.
type capSrvTransp struct {
	ress chan *sip.ResponseEnvelope
}

func (tp *capSrvTransp) Metadata() sip.TransportMetadata { return sip.UDPMetadata() }

func (tp *capSrvTransp) SendResponse(_ context.Context, res *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
	tp.ress <- res
	return nil
}

// nextRetx asserts one captured response is available when want is
// true, or that none is when want is false.
func nextRetx(tb testing.TB, tp *capSrvTransp, what string, want bool) {
	tb.Helper()

	select {
	case res := <-tp.ress:
		if !want {
			tb.Fatalf("%s: unexpected retransmission with status %v", what, res.Message().Status)
		}
		if st := res.Message().Status; !st.Equal(sip.ResponseStatusOK) {
			tb.Fatalf("%s: retransmitted status = %v, want %v", what, st, sip.ResponseStatusOK)
		}
	default:
		if want {
			tb.Fatalf("%s: no retransmission captured, want the accepted 200", what)
		}
	}
}

// acceptedUASFixture bundles a virtual-clock acceptance test setup.
type acceptedUASFixture struct {
	ua  *UserAgent
	in  *IncomingInvite
	dlg *dialog.Dialog
	res *sip.ResponseEnvelope
	tp  *capSrvTransp
}

// newAcceptedUASFixture builds everything a virtual-clock acceptance
// test drives without sockets: a user agent configured with timing, a
// real started INVITE server transaction that already accepted a 200
// through a capture transport, and the confirmed UAS dialog bound to
// it for ACK and Timer L evidence.
func newAcceptedUASFixture(tb testing.TB, timing sip.TimingConfig, callID string) acceptedUASFixture {
	tb.Helper()

	ua, err := New(sessAOR(tb), Options{InviteServerTiming: timing})
	if err != nil {
		tb.Fatalf("New() error = %v, want nil", err)
	}
	tb.Cleanup(func() { _ = ua.Close() })
	elm := &sip.Element{}

	inv := sessInvite(tb, callID)
	invEnv := sip.NewRequestEnvelope(inv).
		SetTransport(sip.UDPMetadata()).
		SetLocalAddr(netip.MustParseAddrPort("127.0.0.1:5060")).
		SetRemoteAddr(netip.MustParseAddrPort("127.0.0.1:5061"))
	tp := &capSrvTransp{ress: make(chan *sip.ResponseEnvelope, 16)}
	tx, err := sip.NewInviteServerTransaction(invEnv, tp, sip.ServerTransactionOptions{Timing: timing})
	if err != nil {
		tb.Fatalf("sip.NewInviteServerTransaction() error = %v, want nil", err)
	}
	if err := tx.Start(tb.Context()); err != nil {
		tb.Fatalf("sip.InviteServerTransaction.Start() error = %v, want nil", err)
	}

	res, err := invEnv.NewResponse(sip.ResponseStatusOK, sip.ResponseOptions{
		LocalTag: "bob",
		Headers: sip.Headers{
			"Contact": {
				header.Contact{{URI: &sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("bob.example.test")}}},
			},
		},
	})
	if err != nil {
		tb.Fatalf("sip.RequestEnvelope.NewResponse(200) error = %v, want nil", err)
	}
	if err := tx.SendResponse(tb.Context(), res); err != nil {
		tb.Fatalf("sip.InviteServerTransaction.SendResponse(200) error = %v, want nil", err)
	}
	select {
	case got := <-tp.ress:
		if st := got.Message().Status; !st.Equal(sip.ResponseStatusOK) {
			tb.Fatalf("initial status = %v, want %v", st, sip.ResponseStatusOK)
		}
	default:
		tb.Fatal("initial accepted 200 never reached the transport")
	}

	dlg, err := dialog.NewUAS(elm, inv, res.Message())
	if err != nil {
		tb.Fatalf("dialog.NewUAS() error = %v, want nil", err)
	}
	dialogcore.BindUASInvite(dlg, tx, NewInviteAckTimeoutError())

	return acceptedUASFixture{
		ua:  ua,
		in:  &IncomingInvite{ua: ua, tx: tx, ctx: tb.Context()},
		dlg: dlg,
		res: res,
		tp:  tp,
	}
}

// TestIncomingInvite_AcceptRetxSchedule drives the acceptance worker on
// a real INVITE server transaction inside a virtual clock: the 2xx
// schedule starts at TimeA, doubles, caps at T2, and a matching ACK
// stops it permanently — nothing else may be sent across a whole
// Timer L span.
func TestIncomingInvite_AcceptRetxSchedule(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		timing := sip.TimingConfig{T1: 100 * time.Millisecond, T2: 250 * time.Millisecond}
		fx := newAcceptedUASFixture(t, timing, "retx-schedule@example.test")
		fx.in.driveAccepted(fx.res, fx.dlg, nil, false)

		// The worker arms TimeA first: nothing may leave the transport
		// before it elapses.
		synctest.Wait()
		time.Sleep(timing.TimeA() - time.Millisecond)
		synctest.Wait()
		nextRetx(t, fx.tp, "before TimeA", false)

		// The schedule sends at TimeA, doubles, then caps at T2.
		for i, wait := range []time.Duration{
			time.Millisecond,
			2 * timing.TimeA(),
			timing.T2,
		} {
			time.Sleep(wait)
			synctest.Wait()
			nextRetx(t, fx.tp, fmt.Sprintf("retransmission %d", i), true)
		}

		// A non-matching ACK is refused as [dialogcore.ErrMismatch] and leaves the
		// schedule running: another copy lands after a full T2.
		wrong := sessDiagReq(t, fx.dlg.ID(), sip.RequestMethodAck, sessInviteSeq+7)
		if err := fx.dlg.RecvRequest(t.Context(), sip.NewRequestEnvelope(wrong)); !errors.Is(err, dialogcore.ErrMismatch) {
			t.Fatalf("dialog.Dialog.RecvRequest(wrong ACK) error = %v, want %v", err, dialogcore.ErrMismatch)
		}
		time.Sleep(timing.T2)
		synctest.Wait()
		nextRetx(t, fx.tp, "after wrong ACK", true)

		// A matching ACK recorded directly on the dialog stops the
		// schedule and lets the worker exit: Shutdown drains it without
		// any virtual-time advance.
		ack := sessDiagReq(t, fx.dlg.ID(), sip.RequestMethodAck, sessInviteSeq)
		if err := fx.dlg.RecvRequest(t.Context(), sip.NewRequestEnvelope(ack)); err != nil {
			t.Fatalf("dialog.Dialog.RecvRequest(ACK) error = %v, want nil", err)
		}
		testutil.WaitClosed(t, fx.dlg.Acknowledged(), "fx.dlg.Acknowledged()")
		mark := time.Now()
		if err := fx.ua.Shutdown(t.Context()); err != nil {
			t.Fatalf("UserAgent.Shutdown() error = %v, want nil", err)
		}
		if el := time.Since(mark); el != 0 {
			t.Fatalf("UserAgent.Shutdown() consumed %v of virtual time, want a prompt drain", el)
		}

		// Across a whole Timer L span nothing more may be sent.
		time.Sleep(timing.TimeL())
		synctest.Wait()
		nextRetx(t, fx.tp, "after ACK", false)

		dialogcore.Finish(fx.dlg, dialogcore.TerminationReasonExplicit, nil, nil)
	})
}

// TestIncomingInvite_AcceptOnClosedExchange_Integration pins the rejected-accept
// surface: a second acceptance after the final committed reports the
// committed-final refusal without touching the session.
func TestIncomingInvite_AcceptOnClosedExchange_Integration(t *testing.T) {
	t.Parallel()

	invCh := make(chan *IncomingInvite, 1)
	ua, err := New(sessAOR(t), Options{
		OnInvite: func(_ context.Context, in *IncomingInvite) { invCh <- in },
	})
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}
	_, addrA := startLoopbackUA(t, ua)
	peer := newSessPeer(t)

	inv := wireInvite(t, peer, "accept-twice@example.test")
	peer.send(t, inv, addrA)
	in := testutil.WaitResult(t, invCh, "incoming invite")

	sess, err := in.Accept(t.Context())
	if err != nil {
		t.Fatalf("IncomingInvite.Accept() on in error = %v, want nil", err)
	}
	res := peer.readRes(t, "accept-twice@example.test")
	if res.Status != sip.ResponseStatusOK {
		t.Fatalf("final status = %v, want %v", res.Status, sip.ResponseStatusOK)
	}
	if sess == nil {
		t.Fatal("IncomingInvite.Accept() on in session = nil, want a session")
	}
	// A direct first-2xx acceptance binds the branch owner before the
	// session attaches, so the internal session registry already tracks
	// it before the route is published.
	if !ua.sessReg.has(sess) {
		t.Fatal("ua.sessReg missing the session after a direct first-2xx Accept")
	}
	if _, err := in.Accept(t.Context()); !errors.Is(err, ErrResponseFinal) {
		t.Fatalf("second IncomingInvite.Accept() on in error = %v, want %v", err, ErrResponseFinal)
	}
}

// earlySetupRoute wraps a Record-Route header so the moment the
// accepting response build clones it is observable: newRes copies the
// request Record-Route only after the final response is committed.
type earlySetupRoute struct {
	sip.Header
	cloned func()
}

// Clone signals the hook and defers to the wrapped header.
func (h earlySetupRoute) Clone() sip.Header {
	h.cloned()
	return h.Header.Clone()
}

func TestIncomingInvite_AcceptDuringEarlySetup(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		invCh := make(chan *IncomingInvite, 1)
		fx := newInviteMemFixture(t, Options{
			OnInvite: func(_ context.Context, in *IncomingInvite) { invCh <- in },
		})
		ua := fx.ua

		setup := make(chan *dialog.Dialog, 1)
		hold := make(chan struct{})
		openSetup := sync.OnceFunc(func() { close(hold) })
		t.Cleanup(openSetup)
		var setups atomic.Int32
		ua.BindDialogHandler(DialogHandlerFunc(func(_ context.Context, d *dialog.Dialog) {
			if setups.Add(1) == 1 {
				setup <- d
				<-hold
			}
		}))

		// Every non-Trying send attempt lands in the capture: the
		// accepting 200 proves the final went out.
		sendStarted := make(chan struct{})
		signalSend := sync.OnceFunc(func() { close(sendStarted) })
		sendRelease := make(chan struct{})
		releaseSend := sync.OnceFunc(func() { close(sendRelease) })
		t.Cleanup(releaseSend)
		resCh := make(chan *sip.ResponseEnvelope, 16)
		fx.tp.sendRes = func(ctx context.Context, res *sip.ResponseEnvelope, opts ...sip.SendResponseOptions) error {
			return sip.InterceptOutboundResponse(
				slices.Collect(fx.base.OutboundResponseInterceptors.All()),
				sip.ResponseSenderFunc(func(_ context.Context, r *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
					if r.Status() == sip.ResponseStatusOK {
						signalSend()
						<-sendRelease
					}
					if !r.Status().Equal(sip.ResponseStatusTrying) {
						resCh <- r
					}
					return nil
				}),
			).SendResponse(ctx, res, opts...)
		}

		const callID = "accept-during-early-setup@example.test"
		fx.deliver(t,
			sip.NewRequestEnvelope(wireInvite(t, &sessPeer{addr: memPeerAddr}, callID)).
				SetTransport(sip.UDPMetadata()).
				SetLocalAddr(memLocAddr).
				SetRemoteAddr(memPeerAddr),
		)
		in := testutil.WaitResult(t, invCh, "incoming INVITE")
		ringCh := make(chan error, 1)
		go func() { ringCh <- errors.Wrap(in.Ringing(t.Context())) }()
		dlg := testutil.WaitResult(t, setup, "early dialog setup")

		// The accepting 200's build clones the request Record-Route
		// headers after the final is committed, so the clone hook proves
		// the reservation without parking on estMu — a mutex wait is not
		// durably blocking under synctest. The early dialog's Ringing
		// response was already built before the setup handler parked, so
		// only the accept path can observe this clone.
		finalRes := make(chan struct{})
		in.req.WithMessage(func(r *sip.Request) {
			r.Headers.Set(earlySetupRoute{
				Header: header.RecordRoute{{URI: &sip.URI{
					Addr:   sip.MakeHostAddr("route.example.test"),
					Params: make(sip.Values).Set("lr", ""),
				}}},
				cloned: sync.OnceFunc(func() { close(finalRes) }),
			})
		})

		type result struct {
			sess *Session
			err  error
		}
		acceptCh := make(chan result, 1)
		go func() {
			sess, err := in.Accept(t.Context())
			acceptCh <- result{sess: sess, err: errors.Wrap(err)}
		}()

		// The Accept reserves its final while the dialog setup handler is
		// still held: the reservation must not wait on the staged dialog.
		testutil.WaitClosed(t, finalRes, "accepting response build")
		if !in.finalDecided() {
			t.Fatal("IncomingInvite.Accept() on in did not reserve the final response")
		}
		openSetup()

		if err := testutil.WaitResult(t, ringCh, "Ringing result"); !errors.Is(err, ErrResponseFinal) {
			t.Fatalf("IncomingInvite.Ringing() on in error = %v, want ErrResponseFinal", err)
		}
		testutil.WaitClosed(t, sendStarted, "accepting response send")
		if got, ok := ua.LookupSession(dlg.ID()); got != nil || ok {
			t.Errorf("UserAgent.LookupSession(during 2xx send) = %p, %t, want nil, false", got, ok)
		}
		releaseSend()
		got := testutil.WaitResult(t, acceptCh, "Accept result")
		if got.err != nil || got.sess == nil {
			t.Fatalf("IncomingInvite.Accept() on in session = %p, error = %v; want non-nil, nil", got.sess, got.err)
		}
		if got.sess.Dialog() != dlg {
			t.Fatalf("IncomingInvite.Accept() on in session dialog = %p, want early dialog %p", got.sess.Dialog(), dlg)
		}
		if sess, ok := ua.LookupSession(dlg.ID()); sess != got.sess || !ok {
			t.Errorf("UserAgent.LookupSession(after Accept) = %p, %t, want %p, true", sess, ok, got.sess)
		}
		if got := setups.Load(); got != 1 {
			t.Fatalf("dialog setups = %d, want 1", got)
		}
		in.estMu.Lock()
		branch := in.branch
		in.estMu.Unlock()
		if branch == nil || branch.dlg != dlg {
			t.Fatalf("provisional cleanup detached the accepted branch: %p", branch)
		}
		if got, ok := ua.dlgMng.LookupDialog(dlg.ID()); !ok || got != dlg {
			t.Fatalf("dialog.Manager.LookupDialog() = %p, %t; want %p, true", got, ok, dlg)
		}
		res := testutil.WaitResult(t, resCh, "accepting response")
		if res.Status() != sip.ResponseStatusOK {
			t.Fatalf("first non-Trying response = %v, want 200", res.Status())
		}
	})
}

func TestIncomingInvite_ProvisionalRollbackPreservesExposedBranch_Integration(t *testing.T) {
	t.Parallel()

	invCh := make(chan *IncomingInvite, 1)
	ua, err := New(sessAOR(t), Options{OnInvite: func(_ context.Context, in *IncomingInvite) { invCh <- in }})
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}
	elm, addr := startLoopbackUA(t, ua)
	peer := newSessPeer(t)

	const callID = "provisional-rollback@example.test"
	sendErr := errors.New("Ringing send failed")
	elm.UseComponent(sip.OutboundResponseInterceptorFunc(func(
		ctx context.Context, next sip.ResponseSender, res *sip.ResponseEnvelope, opts ...sip.SendResponseOptions,
	) error {
		if res.Message().Status.Equal(sip.ResponseStatusRinging) {
			return errors.Wrap(sendErr)
		}
		return errors.Wrap(next.SendResponse(ctx, res, opts...))
	}))
	peer.send(t, wireInvite(t, peer, callID), addr)
	in := testutil.WaitResult(t, invCh, "incoming INVITE")
	res, err := in.newRes(sip.ResponseStatusRinging, dialog.RequestOptions{}, nil)
	if err != nil {
		t.Fatalf("IncomingInvite.newRes(180) on in error = %v, want nil", err)
	}

	// The creator has finished setup but not entered the send slot.
	branch, err := in.ensureEarly(res)
	if err != nil || branch == nil {
		t.Fatalf("IncomingInvite.ensureEarly() on in branch = %p, error = %v; want non-nil, nil", branch, err)
	}
	if err := in.Progress(t.Context()); err != nil {
		t.Fatalf("IncomingInvite.Progress() on in error = %v, want nil", err)
	}
	// A second provisional has exposed the route before the creator
	// attempts rollback. That route now belongs to the exchange.
	if err := in.Ringing(t.Context()); !errors.Is(err, sendErr) {
		t.Fatalf("IncomingInvite.Ringing() on in error = %v, want %v", err, sendErr)
	}
	if got, ok := ua.dlgMng.LookupDialog(branch.dlg.ID()); !ok || got != branch.dlg {
		t.Fatalf("dialog.Manager.LookupDialog() after rollback = %p, %t; want exposed dialog %p", got, ok, branch.dlg)
	}
	sess, err := in.Accept(t.Context())
	if err != nil || sess == nil || sess.Dialog() != branch.dlg {
		t.Fatalf("IncomingInvite.Accept() on in session = %p, error = %v; want session on the exposed branch", sess, err)
	}
}

func TestIncomingInvite_QueuedProvisionalReestablishesRoute_Integration(t *testing.T) {
	t.Parallel()

	invCh := make(chan *IncomingInvite, 1)
	ua, err := New(sessAOR(t), Options{OnInvite: func(_ context.Context, in *IncomingInvite) { invCh <- in }})
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}
	elm, addr := startLoopbackUA(t, ua)
	peer := newSessPeer(t)
	elm.UseComponent(sip.OutboundResponseInterceptorFunc(func(
		ctx context.Context, next sip.ResponseSender, res *sip.ResponseEnvelope, opts ...sip.SendResponseOptions,
	) error {
		if res.Message().Status.Equal(sip.ResponseStatusRinging) {
			return errors.ErrorWrap("Ringing send failed")
		}
		return errors.Wrap(next.SendResponse(ctx, res, opts...))
	}))

	peer.send(t, wireInvite(t, peer, "queued-provisional@example.test"), addr)
	in := testutil.WaitResult(t, invCh, "incoming INVITE")
	res, err := in.newRes(sip.ResponseStatusSessionProgress, dialog.RequestOptions{}, nil)
	if err != nil {
		t.Fatalf("IncomingInvite.newRes(183) on in error = %v, want nil", err)
	}
	selected, err := in.ensureEarly(res)
	if err != nil {
		t.Fatalf("IncomingInvite.ensureEarly() on in error = %v, want nil", err)
	}
	// Another call obtains the send slot first and fails before the
	// queued 183 gets to use the branch it selected.
	if err := in.Ringing(t.Context()); err == nil {
		t.Fatal("IncomingInvite.Ringing() on in error = nil, want injected failure")
	}
	testutil.WaitClosed(t, selected.dlg.Done(), "retired unsent dialog")

	admitted, err := in.lockEarlySend(res, selected)
	if err != nil {
		t.Fatalf("IncomingInvite.lockEarlySend() on in error = %v, want a re-established route", err)
	}
	in.sendMu.Unlock()
	if admitted == selected {
		t.Fatal("send admitted on the retired branch")
	}
	if got, ok := ua.dlgMng.LookupDialog(selected.dlg.ID()); !ok || got != admitted.dlg {
		t.Fatalf("dialog.Manager.LookupDialog() = %p, %t; want admitted dialog %p", got, ok, admitted.dlg)
	}
}

// TestIncomingInvite_ImmediateBye parks the accepting 200 send return
// inside the transport hook — the captured response is already out — and
// drives a remote ACK plus an immediate BYE through synchronous ingress.
// The BYE is answered statefully and commits the dialog before Accept
// returns; lifecycle deliveries stay ordered behind the staged send.
func TestIncomingInvite_ImmediateBye(t *testing.T) {
	t.Parallel()

	run := func(t *testing.T, blockObserver bool) {
		t.Helper()
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			invCh := make(chan *IncomingInvite, 1)
			fx := newInviteMemFixture(t, Options{
				OnInvite: func(_ context.Context, in *IncomingInvite) {
					invCh <- in
				},
			})

			// Record the dialog lifecycle deliveries in commit order. The
			// blocked variant parks the confirmed delivery: protocol work
			// must still finish around it.
			events := make(chan string, 4)
			dlgCh := make(chan *dialog.Dialog, 1)
			observerHold := make(chan struct{})
			openObserver := sync.OnceFunc(func() { close(observerHold) })
			defer openObserver()
			fx.ua.BindDialogHandler(DialogHandlerFunc(func(_ context.Context, d *dialog.Dialog) {
				d.BindEventHandler(dialog.EventHandlerFunc(func(ev dialog.Event) {
					switch ev.(type) {
					case dialog.ConfirmedEvent:
						events <- "confirmed"
						if blockObserver {
							<-observerHold
						}
					case dialog.AcknowledgedEvent:
						events <- "acknowledged"
					case dialog.TerminatedEvent:
						events <- "terminated"
					}
				}))
				dlgCh <- d
			}))

			// Hold the first accepting 200 inside the send hook: the
			// captured response is already out while the accept path is
			// still staged.
			resCh := make(chan *sip.ResponseEnvelope, 4)
			held := make(chan struct{})
			release := make(chan struct{})
			openSend := sync.OnceFunc(func() { close(release) })
			defer openSend()
			var first sync.Once
			fx.tp.sendRes = func(ctx context.Context, res *sip.ResponseEnvelope, opts ...sip.SendResponseOptions) error {
				return sip.InterceptOutboundResponse(
					slices.Collect(fx.base.OutboundResponseInterceptors.All()),
					sip.ResponseSenderFunc(func(_ context.Context, r *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
						if r.Status().IsFinal() {
							resCh <- r
						}
						if r.Status() == sip.ResponseStatusOK {
							if cseq, _ := r.Headers().CSeq(); cseq != nil && cseq.Method.Equal(sip.RequestMethodInvite) {
								first.Do(func() { close(held); <-release })
							}
						}
						return nil
					}),
				).SendResponse(ctx, res, opts...)
			}

			inv := sessInvite(t, "immediate-bye@example.test")
			inv.Headers.Set(header.Contact{{URI: sessPeerURI(memPeerAddr, "alice")}})
			deliver := func(req *sip.RequestEnvelope) {
				fx.deliver(t,
					req.SetTransport(sip.UDPMetadata()).
						SetLocalAddr(memLocAddr).
						SetRemoteAddr(memPeerAddr),
				)
			}
			deliver(sip.NewRequestEnvelope(inv))
			in := testutil.WaitResult(t, invCh, "incoming INVITE")

			type acceptResult struct {
				sess *Session
				err  error
			}
			acceptCh := make(chan acceptResult, 1)
			go func() {
				sess, err := in.Accept(ctx)
				acceptCh <- acceptResult{sess: sess, err: err}
			}()

			// The 200 is captured while its send return is still held.
			res := testutil.WaitResult(t, resCh, "accepting final")
			if res.Status() != sip.ResponseStatusOK {
				t.Fatalf("accepting final status = %v, want %v", res.Status(), sip.ResponseStatusOK)
			}
			testutil.WaitClosed(t, held, "held accepting send")
			dlg := testutil.WaitResult(t, dlgCh, "accepted dialog")

			// ACK and then an immediate remote BYE arrive while the
			// staged send is held; the BYE is still answered statefully.
			deliver(sip.NewRequestEnvelope(sessDiagReq(t, dlg.ID(), sip.RequestMethodAck, sessInviteSeq)))
			testutil.WaitClosed(t, dlg.Acknowledged(), "ACK observed during staged send")
			deliver(sip.NewRequestEnvelope(sessDiagReq(t, dlg.ID(), sip.RequestMethodBye, sessInviteSeq+1)))
			byeRes := testutil.WaitResult(t, resCh, "remote BYE answer")
			if byeRes.Status() != sip.ResponseStatusOK {
				t.Fatalf("remote BYE status = %v, want %v", byeRes.Status(), sip.ResponseStatusOK)
			}
			if cseq, _ := byeRes.Headers().CSeq(); cseq == nil || !cseq.Method.Equal(sip.RequestMethodBye) {
				t.Fatalf("BYE response CSeq = %v, want BYE", cseq)
			}
			testutil.WaitClosed(t, dlg.Done(), "dialog termination commit after remote BYE")

			// No lifecycle delivery may run while the confirming send is
			// still staged.
			synctest.Wait()
			select {
			case ev := <-events:
				t.Fatalf("lifecycle delivery %q during staged send, want none", ev)
			default:
			}

			openSend()
			got := testutil.WaitResult(t, acceptCh, "Accept result")
			if got.err != nil {
				t.Fatalf("IncomingInvite.Accept() on in error = %v, want nil", got.err)
			}
			if got.sess == nil {
				t.Fatal("IncomingInvite.Accept() on in session = nil, want a session")
			}

			// The remote BYE already committed: Done is closed on return
			// and a late termination binding replays the committed
			// outcome.
			select {
			case <-got.sess.Done():
			default:
				t.Fatal("session Done() open after Accept returned, want closed")
			}
			termCh := make(chan error, 1)
			got.sess.BindEventHandler(SessionEventHandlerFunc(func(ev SessionEvent) {
				term, ok := ev.(SessionTerminatedEvent)
				if !ok {
					return
				}
				termCh <- term.Error
			}))
			if err := testutil.WaitResult(t, termCh, "termination replay"); err != nil {
				t.Fatalf("termination outcome = %v, want nil", err)
			}

			// The committed order is Confirmed, Acknowledged, Terminated.
			if ev := testutil.WaitResult(t, events, "confirmed event"); ev != "confirmed" {
				t.Fatalf("first lifecycle event = %q, want confirmed", ev)
			}
			if blockObserver {
				// The parked confirmed delivery stalls the rest of the
				// queue only; the protocol results already committed
				// above.
				synctest.Wait()
				select {
				case ev := <-events:
					t.Fatalf("unexpected lifecycle delivery %q behind blocked observer", ev)
				default:
				}
				openObserver()
			}
			if ev := testutil.WaitResult(t, events, "acknowledged event"); ev != "acknowledged" {
				t.Fatalf("second lifecycle event = %q, want acknowledged", ev)
			}
			if ev := testutil.WaitResult(t, events, "terminated event"); ev != "terminated" {
				t.Fatalf("third lifecycle event = %q, want terminated", ev)
			}
			synctest.Wait()
			fx.quiet(t, "after staged close")
		})
	}

	t.Run("BufferedLifecycle", func(t *testing.T) {
		t.Parallel()
		run(t, false)
	})
	t.Run("BlockedObserver", func(t *testing.T) {
		t.Parallel()
		run(t, true)
	})
}

// TestIncomingInvite_FailedFirstPreview injects a send failure on the
// first provisional answer and checks that the failed preview commits
// nothing: the early branch is revoked, a retransmitted INVITE replays no
// preview, and a different answer is still allowed.
func TestIncomingInvite_FailedFirstPreview(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		answerAlt := Body{Data: []byte("v=0 alternate"), ContentType: "application/sdp"}
		gotIn := make(chan *IncomingInvite, 1)
		fx := newInviteMemFixture(t, Options{
			OnInvite: func(_ context.Context, in *IncomingInvite) { gotIn <- in },
		})
		dlgCh := make(chan *dialog.Dialog, 2)
		fx.ua.BindDialogHandler(DialogHandlerFunc(func(_ context.Context, d *dialog.Dialog) { dlgCh <- d }))

		// Capture every non-Trying response; inject one transport
		// failure on the first 183 send.
		resCh := make(chan *sip.ResponseEnvelope, 8)
		var failOnce atomic.Bool
		injected := errors.New("injected send failure")
		fx.tp.sendRes = func(ctx context.Context, res *sip.ResponseEnvelope, opts ...sip.SendResponseOptions) error {
			return sip.InterceptOutboundResponse(
				slices.Collect(fx.base.OutboundResponseInterceptors.All()),
				sip.ResponseSenderFunc(func(_ context.Context, r *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
					if r.Status() == sip.ResponseStatusSessionProgress && failOnce.CompareAndSwap(false, true) {
						return injected
					}
					if r.Status() != sip.ResponseStatusTrying {
						resCh <- r
					}
					return nil
				}),
			).SendResponse(ctx, res, opts...)
		}

		inv := sessInvite(t, "failed-preview@example.test")
		inv.Headers.Set(header.Contact{{URI: sessPeerURI(memPeerAddr, "alice")}})
		ct, err := sip.ParseHeader("Content-Type: " + memOffer.ContentType)
		if err != nil {
			t.Fatalf("sip.ParseHeader() error = %v, want nil", err)
		}
		inv.Headers.Set(ct)
		inv.Body = memOffer.Data
		inviteEnv := sip.NewRequestEnvelope(inv).
			SetTransport(sip.UDPMetadata()).
			SetLocalAddr(memLocAddr).
			SetRemoteAddr(memPeerAddr)
		fx.deliver(t, inviteEnv)
		in := testutil.WaitResult(t, gotIn, "incoming INVITE")

		if err := in.Progress(ctx, ProgressOptions{Body: memAnswer}); !errors.Is(err, injected) {
			t.Fatalf("IncomingInvite.Progress() on in error = %v, want %v", err, injected)
		}
		failed := testutil.WaitResult(t, dlgCh, "failed early dialog")
		testutil.WaitClosed(t, failed.Done(), "failed early dialog termination")

		// A retransmitted INVITE is still admitted but must not expose
		// the failed preview.
		fx.deliver(t, inviteEnv.Clone().(*sip.RequestEnvelope))
		synctest.Wait()
		select {
		case r := <-resCh:
			t.Fatalf("retransmitted INVITE replayed %v, want no preview", r.Status())
		default:
		}

		// The failed send committed no preview, so a different answer is
		// still allowed.
		if err := in.Progress(ctx, ProgressOptions{Body: answerAlt}); err != nil {
			t.Fatalf("IncomingInvite.Progress() on in error = %v, want nil", err)
		}
		res := testutil.WaitResult(t, resCh, "second preview")
		if got := res.Status(); got != sip.ResponseStatusSessionProgress {
			t.Fatalf("provisional status = %v, want %v", got, sip.ResponseStatusSessionProgress)
		}
		if !bytes.Equal(res.Message().Body, answerAlt.Data) {
			t.Fatalf("183 body = %q, want %q", res.Message().Body, answerAlt.Data)
		}
		early := testutil.WaitResult(t, dlgCh, "second early dialog")
		if early == failed || early.ID() != failed.ID() {
			t.Fatalf("second early dialog = %p (%v), want a new dialog with ID %v", early, early.ID(), failed.ID())
		}
		sess, err := in.Accept(ctx)
		if err != nil || sess == nil {
			t.Fatalf("Accept() session = %p, error = %v; want non-nil, nil", sess, err)
		}
		if sess.Dialog() != early {
			t.Fatalf("Accept() session dialog = %p, want %p", sess.Dialog(), early)
		}
		final := testutil.WaitResult(t, resCh, "accepting final")
		if msg := final.Message(); msg.Status != sip.ResponseStatusOK || !bytes.Equal(msg.Body, answerAlt.Data) {
			t.Fatalf("final response = %v with %q, want 200 with %q", msg.Status, msg.Body, answerAlt.Data)
		}
		fx.deliver(t,
			sip.NewRequestEnvelope(sessDiagReq(t, early.ID(), sip.RequestMethodAck, sessInviteSeq)).
				SetTransport(sip.UDPMetadata()).
				SetLocalAddr(memLocAddr).
				SetRemoteAddr(memPeerAddr),
		)
		testutil.WaitClosed(t, early.Acknowledged(), "early ACK")
		synctest.Wait()
		fx.quiet(t, "after preview re-establish")
	})
}

func TestIncomingInvite_AcceptContentTypeWithoutData(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name        string
		contentType string
		wantErr     bool
	}{
		{"invalid", "not a media type", true},
		{"valid", "application/sdp", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				gotIn := make(chan *IncomingInvite, 1)
				fx := newInviteMemFixture(t, Options{
					OnInvite: func(_ context.Context, in *IncomingInvite) { gotIn <- in },
				})
				finals := make(chan *sip.ResponseEnvelope, 4)
				captureReInviteRess(fx, sip.ResponseSenderFunc(func(_ context.Context, res *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
					if res.Status().IsFinal() {
						finals <- res
					}
					return nil
				}))

				inv := sessInvite(t, "typed-empty-accept@example.test")
				inv.Headers.Set(header.Contact{{URI: sessPeerURI(memPeerAddr, "alice")}})
				fx.deliver(t, sip.NewRequestEnvelope(inv).
					SetTransport(sip.UDPMetadata()).
					SetLocalAddr(memLocAddr).
					SetRemoteAddr(memPeerAddr))
				in := testutil.WaitResult(t, gotIn, "incoming INVITE")

				sess, err := in.Accept(t.Context(), AcceptOptions{Body: Body{ContentType: tt.contentType}})
				if tt.wantErr {
					if sess != nil || !errors.Is(err, ErrInvalidRequest) {
						t.Fatalf("IncomingInvite.Accept() = (%v, %v), want (nil, %v)", sess, err, ErrInvalidRequest)
					}
					// The final slot stays open: a plain accept still succeeds.
					if _, err := in.Accept(t.Context()); err != nil {
						t.Fatalf("IncomingInvite.Accept() after rejected typed body error = %v, want nil", err)
					}
					return
				}

				if sess == nil || err != nil {
					t.Fatalf("IncomingInvite.Accept() = (%v, %v), want session, nil", sess, err)
				}
				res := testutil.WaitResult(t, finals, "accepting final").Message()
				if res.Status != sip.ResponseStatusOK {
					t.Fatalf("accepting final status = %v, want %v", res.Status, sip.ResponseStatusOK)
				}
				if len(res.Body) != 0 {
					t.Errorf("accepting final body length = %d, want 0", len(res.Body))
				}
				ct, ok := res.Headers.ContentType()
				if !ok || ct.RenderValue() != "application/sdp" {
					t.Errorf("accepting final ContentType = %v, %t; want application/sdp, true", ct, ok)
				}
			})
		})
	}
}
