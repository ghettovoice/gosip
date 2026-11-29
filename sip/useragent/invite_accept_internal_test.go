package useragent

import (
	"context"
	"fmt"
	"net/netip"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/internal/testutil/siptest"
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

// recvSessReq waits for the next inbound request carrying callID or
// fails the test.
func recvSessReq(tb testing.TB, peer *sessPeer, callID string) peerReq {
	tb.Helper()

	got := peer.recvReq(callID)
	if got.err != nil {
		tb.Fatalf("peer.recvReq() error = %v, want nil", got.err)
	}
	return got
}

func TestIncomingInvite_AckTimeout(t *testing.T) {
	t.Parallel()

	t.Run("TimerL", func(t *testing.T) {
		t.Parallel()

		invCh := make(chan *IncomingInvite, 1)
		ua, err := New(Options{
			AOR:      sessAOR(t),
			OnInvite: func(_ context.Context, in *IncomingInvite) { invCh <- in },
			// Shorten the accepted-transaction timing so Timer L
			// expires within the test budget.
			InviteServerTiming: sip.TimingConfig{T1: 20 * time.Millisecond},
		})
		if err != nil {
			t.Fatalf("useragent.New() error = %v, want nil", err)
		}
		elmA, addrA := siptest.NewLoopbackUDPElement(t, sip.UDPMetadata())
		elmA.UseComponent(ua)
		peer := newSessPeer(t)

		inv := wireInvite(t, peer, "ack-timeout@example.test")
		peer.send(t, inv, addrA)
		in := testutil.WaitResult(t, invCh, "incoming invite")

		sess, err := in.Accept(t.Context())
		if err != nil {
			t.Fatalf("in.Accept() error = %v, want nil", err)
		}
		res := peer.readRes(t, "ack-timeout@example.test")
		if res.Status != sip.ResponseStatusOK {
			t.Fatalf("final status = %v, want %v", res.Status, sip.ResponseStatusOK)
		}

		// With no ACK the gate never opens: not a single BYE may leave
		// until the shared close path observes the normal Timer L expiry.
		outcomes := make(chan error, 1)
		sess.BindTerminatedHandler(func(err error) { outcomes <- err })

		// The captured INVITE transaction reaches Timer L: the worker
		// starts the best-effort close exchange and the peer sees one
		// BYE.
		got := recvSessReq(t, peer, "ack-timeout@example.test")
		if mtd := got.req.Method; mtd != sip.RequestMethodBye {
			t.Fatalf("timeout close request = %v, want %v", mtd, sip.RequestMethodBye)
		}
		if err := peer.respond(got.req, got.src, sip.ResponseStatusOK); err != nil {
			t.Fatalf("peer.respond() error = %v, want nil", err)
		}

		outcome := testutil.WaitResult(t, outcomes, "session outcome")
		if !errors.Is(outcome, ErrInviteAckTimeout) {
			t.Fatalf("session outcome = %v, want %v", outcome, ErrInviteAckTimeout)
		}
		if !IsError(outcome) || !errclass.IsTimeout(outcome) {
			t.Fatalf("session outcome classes = %v, want a timeout-classified useragent error", outcome)
		}
		testutil.WaitClosed(t, sess.Done(), "sess.Done()")

		// A late Terminate returns the committed sticky outcome and
		// sends nothing — the gate committed its single BYE already.
		if err := sess.Terminate(t.Context(), nil); !errors.Is(err, ErrInviteAckTimeout) {
			t.Fatalf("late sess.Terminate() error = %v, want %v", err, ErrInviteAckTimeout)
		}

		// The timer budget already elapsed; nothing beyond lawful
		// retransmissions of the shared exchange may be sent.
		assertSameTxReqs(t, got.req, peer.collectReqs(500*time.Millisecond))
	})

	t.Run("TerminateRacesTimeout", func(t *testing.T) {
		t.Parallel()

		invCh := make(chan *IncomingInvite, 1)
		ua, err := New(Options{
			AOR:                sessAOR(t),
			OnInvite:           func(_ context.Context, in *IncomingInvite) { invCh <- in },
			InviteServerTiming: sip.TimingConfig{T1: 20 * time.Millisecond},
		})
		if err != nil {
			t.Fatalf("useragent.New() error = %v, want nil", err)
		}
		elmA, addrA := siptest.NewLoopbackUDPElement(t, sip.UDPMetadata())
		elmA.UseComponent(ua)
		peer := newSessPeer(t)

		inv := wireInvite(t, peer, "ack-timeout-race@example.test")
		peer.send(t, inv, addrA)
		in := testutil.WaitResult(t, invCh, "incoming invite")

		sess, err := in.Accept(t.Context())
		if err != nil {
			t.Fatalf("in.Accept() error = %v, want nil", err)
		}
		res := peer.readRes(t, "ack-timeout-race@example.test")
		if res.Status != sip.ResponseStatusOK {
			t.Fatalf("final status = %v, want %v", res.Status, sip.ResponseStatusOK)
		}

		// A local Terminate already parked on the closed gate joins the
		// timeout exchange instead of starting a second one.
		termErr := make(chan error, 1)
		go func() { termErr <- sess.Terminate(t.Context(), nil) }()

		// Only one BYE arrives when Timer L releases the gate, and the
		// timeout reason wins over the parked close.
		got := recvSessReq(t, peer, "ack-timeout-race@example.test")
		if mtd := got.req.Method; mtd != sip.RequestMethodBye {
			t.Fatalf("timeout close request = %v, want %v", mtd, sip.RequestMethodBye)
		}
		if err := peer.respond(got.req, got.src, sip.ResponseStatusOK); err != nil {
			t.Fatalf("peer.respond() error = %v, want nil", err)
		}
		if err := <-termErr; !errors.Is(err, ErrInviteAckTimeout) {
			t.Fatalf("sess.Terminate() error = %v, want %v", err, ErrInviteAckTimeout)
		}
		testutil.WaitClosed(t, sess.Done(), "sess.Done()")
	})

	t.Run("ForcedIsNotEvidence", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			timing := sip.TimingConfig{T1: 50 * time.Millisecond}
			fx := newAcceptedUASFixture(t, timing, "ack-timeout-forced@example.test")

			// A registered session bound to the accepted exchange parks
			// its Terminate on the closed ACK gate.
			if err := fx.ua.dlgMng.RegisterDialog(fx.dlg); err != nil {
				t.Fatalf("fx.ua.dlgMng.RegisterDialog() error = %v, want nil", err)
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
				t.Fatalf("in.tx.Terminate() error = %v, want nil", err)
			}
			time.Sleep(timing.TimeL())
			synctest.Wait()
			select {
			case <-sess.Done():
				t.Fatal("sess.Done() closed after forced termination, want the gate still closed")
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
				t.Fatalf("sess.Terminate() error = %v, want %v", outcome, context.DeadlineExceeded)
			}
			if errors.Is(outcome, ErrInviteAckTimeout) {
				t.Fatalf("sess.Terminate() error = %v, must not be %v", outcome, ErrInviteAckTimeout)
			}
			testutil.WaitClosed(t, sess.Done(), "sess.Done()")
		})
	})
}

// capSrvTransp captures every response the INVITE server transaction
// hands the transport; it is the focused [sip.ServerTransport] double
// the acceptance schedule test needs.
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

	ua, err := New(Options{AOR: sessAOR(tb), InviteServerTiming: timing})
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
		tb.Fatalf("tx.Start() error = %v, want nil", err)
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
		tb.Fatalf("invEnv.NewResponse(200) error = %v, want nil", err)
	}
	if err := tx.SendResponse(tb.Context(), res); err != nil {
		tb.Fatalf("tx.SendResponse(200) error = %v, want nil", err)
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

		// A matching ACK recorded directly on the dialog stops the
		// schedule and lets the worker exit: Shutdown drains it without
		// any virtual-time advance.
		ack := sessDiagReq(t, fx.dlg.ID(), sip.RequestMethodAck, sessInviteSeq)
		if err := fx.dlg.RecvRequest(t.Context(), sip.NewRequestEnvelope(ack)); err != nil {
			t.Fatalf("fx.dlg.RecvRequest(ACK) error = %v, want nil", err)
		}
		testutil.WaitClosed(t, fx.dlg.Acknowledged(), "fx.dlg.Acknowledged()")
		mark := time.Now()
		if err := fx.ua.Shutdown(t.Context()); err != nil {
			t.Fatalf("fx.ua.Shutdown() error = %v, want nil", err)
		}
		if el := time.Since(mark); el != 0 {
			t.Fatalf("fx.ua.Shutdown() consumed %v of virtual time, want a prompt drain", el)
		}

		// Across a whole Timer L span nothing more may be sent.
		time.Sleep(timing.TimeL())
		synctest.Wait()
		nextRetx(t, fx.tp, "after ACK", false)

		dialogcore.Finish(fx.dlg, dialogcore.TerminationExplicit, nil, nil)
	})
}

// TestIncomingInvite_AcceptOnClosedExchange pins the rejected-accept
// surface: a second acceptance after the final committed reports the
// committed-final refusal without touching the session.
func TestIncomingInvite_AcceptOnClosedExchange(t *testing.T) {
	t.Parallel()

	invCh := make(chan *IncomingInvite, 1)
	ua, err := New(Options{
		AOR:      sessAOR(t),
		OnInvite: func(_ context.Context, in *IncomingInvite) { invCh <- in },
	})
	if err != nil {
		t.Fatalf("useragent.New() error = %v, want nil", err)
	}
	elmA, addrA := siptest.NewLoopbackUDPElement(t, sip.UDPMetadata())
	elmA.UseComponent(ua)
	peer := newSessPeer(t)

	inv := wireInvite(t, peer, "accept-twice@example.test")
	peer.send(t, inv, addrA)
	in := testutil.WaitResult(t, invCh, "incoming invite")

	sess, err := in.Accept(t.Context())
	if err != nil {
		t.Fatalf("in.Accept() error = %v, want nil", err)
	}
	res := peer.readRes(t, "accept-twice@example.test")
	if res.Status != sip.ResponseStatusOK {
		t.Fatalf("final status = %v, want %v", res.Status, sip.ResponseStatusOK)
	}
	if sess == nil {
		t.Fatal("in.Accept() session = nil, want a session")
	}
	// A direct first-2xx acceptance binds the branch owner before the
	// session attaches, so the internal session registry already tracks
	// it before the route is published.
	if !ua.sessReg.has(sess) {
		t.Fatal("ua.sessReg missing the session after a direct first-2xx Accept")
	}
	if _, err := in.Accept(t.Context()); !errors.Is(err, ErrResponseFinal) {
		t.Fatalf("second in.Accept() error = %v, want %v", err, ErrResponseFinal)
	}
}

func TestIncomingInvite_AcceptDuringEarlySetup(t *testing.T) {
	t.Parallel()

	invCh := make(chan *IncomingInvite, 1)
	ua, err := New(Options{
		AOR:      sessAOR(t),
		OnInvite: func(_ context.Context, in *IncomingInvite) { invCh <- in },
	})
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}
	elm, addr := siptest.NewLoopbackUDPElement(t, sip.UDPMetadata())
	// Force-close the live session before the element's graceful cleanup.
	t.Cleanup(func() { _ = ua.Close() })
	elm.UseComponent(ua)
	peer := newSessPeer(t)

	setup := make(chan *dialog.Dialog, 1)
	hold := make(chan struct{})
	openSetup := sync.OnceFunc(func() { close(hold) })
	t.Cleanup(openSetup)
	var setups atomic.Int32
	ua.BindDialogHandler(func(_ context.Context, d *dialog.Dialog) {
		if setups.Add(1) == 1 {
			setup <- d
			<-hold
		}
	})

	const callID = "accept-during-early-setup@example.test"
	peer.send(t, wireInvite(t, peer, callID), addr)
	in := testutil.WaitResult(t, invCh, "incoming INVITE")
	ringCh := make(chan error, 1)
	go func() { ringCh <- errors.Wrap(in.Ringing(t.Context())) }()
	dlg := testutil.WaitResult(t, setup, "early dialog setup")

	type result struct {
		sess *Session
		err  error
	}
	acceptCh := make(chan result, 1)
	go func() {
		sess, err := in.Accept(t.Context())
		acceptCh <- result{sess: sess, err: errors.Wrap(err)}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	for !in.finalDecided() {
		if ctx.Err() != nil {
			t.Fatal("timed out waiting for Accept to reserve the final response")
		}
		runtime.Gosched()
	}
	openSetup()

	if err := testutil.WaitResult(t, ringCh, "Ringing result"); !errors.Is(err, ErrResponseFinal) {
		t.Fatalf("Ringing() error = %v, want ErrResponseFinal", err)
	}
	got := testutil.WaitResult(t, acceptCh, "Accept result")
	if got.err != nil || got.sess == nil {
		t.Fatalf("Accept() session = %p, error = %v; want non-nil, nil", got.sess, got.err)
	}
	if got.sess.Dialog() != dlg {
		t.Fatalf("Accept() session dialog = %p, want early dialog %p", got.sess.Dialog(), dlg)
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
		t.Fatalf("LookupDialog() = %p, %t; want %p, true", got, ok, dlg)
	}
	for {
		res := peer.readRes(t, callID)
		if res.Status.Equal(sip.ResponseStatusTrying) {
			continue
		}
		if !res.Status.Equal(sip.ResponseStatusOK) {
			t.Fatalf("first non-Trying response = %v, want 200", res.Status)
		}
		break
	}
}

func TestIncomingInvite_ProvisionalRollbackPreservesExposedBranch(t *testing.T) {
	t.Parallel()

	invCh := make(chan *IncomingInvite, 1)
	ua, err := New(Options{AOR: sessAOR(t), OnInvite: func(_ context.Context, in *IncomingInvite) { invCh <- in }})
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}
	elm, addr := siptest.NewLoopbackUDPElement(t, sip.UDPMetadata())
	t.Cleanup(func() { _ = ua.Close() })
	elm.UseComponent(ua)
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
		t.Fatalf("newRes(180) error = %v, want nil", err)
	}

	// The creator has finished setup but not entered the send slot.
	branch, err := in.ensureEarly(res)
	if err != nil || branch == nil {
		t.Fatalf("ensureEarly() branch = %p, error = %v; want non-nil, nil", branch, err)
	}
	if err := in.Progress(t.Context()); err != nil {
		t.Fatalf("Progress() error = %v, want nil", err)
	}
	// A second provisional has exposed the route before the creator
	// attempts rollback. That route now belongs to the exchange.
	if err := in.Ringing(t.Context()); !errors.Is(err, sendErr) {
		t.Fatalf("Ringing() error = %v, want %v", err, sendErr)
	}
	if got, ok := ua.dlgMng.LookupDialog(branch.dlg.ID()); !ok || got != branch.dlg {
		t.Fatalf("LookupDialog after rollback = %p, %t; want exposed dialog %p", got, ok, branch.dlg)
	}
	sess, err := in.Accept(t.Context())
	if err != nil || sess == nil || sess.Dialog() != branch.dlg {
		t.Fatalf("Accept() session = %p, error = %v; want session on the exposed branch", sess, err)
	}
}

func TestIncomingInvite_QueuedProvisionalReestablishesRoute(t *testing.T) {
	t.Parallel()

	invCh := make(chan *IncomingInvite, 1)
	ua, err := New(Options{AOR: sessAOR(t), OnInvite: func(_ context.Context, in *IncomingInvite) { invCh <- in }})
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}
	elm, addr := siptest.NewLoopbackUDPElement(t, sip.UDPMetadata())
	t.Cleanup(func() { _ = ua.Close() })
	elm.UseComponent(ua)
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
		t.Fatalf("newRes(183) error = %v, want nil", err)
	}
	selected, err := in.ensureEarly(res)
	if err != nil {
		t.Fatalf("ensureEarly() error = %v, want nil", err)
	}
	// Another call obtains the send slot first and fails before the
	// queued 183 gets to use the branch it selected.
	if err := in.Ringing(t.Context()); err == nil {
		t.Fatal("Ringing() error = nil, want injected failure")
	}
	testutil.WaitClosed(t, selected.dlg.Done(), "retired unsent dialog")

	admitted, err := in.lockEarlySend(res, selected)
	if err != nil {
		t.Fatalf("lockEarlySend() error = %v, want a re-established route", err)
	}
	in.sendMu.Unlock()
	if admitted == selected {
		t.Fatal("send admitted on the retired branch")
	}
	if got, ok := ua.dlgMng.LookupDialog(selected.dlg.ID()); !ok || got != admitted.dlg {
		t.Fatalf("LookupDialog() = %p, %t; want admitted dialog %p", got, ok, admitted.dlg)
	}
}
