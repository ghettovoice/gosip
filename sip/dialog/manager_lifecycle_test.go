package dialog_test

import (
	"context"
	"fmt"
	"net/netip"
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
)

// termRec binds a termination handler that captures the committed
// result and counts deliveries.
type termRec struct {
	ch    chan dialog.Termination
	count atomic.Int32
}

func newTermRec(dlg *dialog.Dialog) *termRec {
	r := &termRec{ch: make(chan dialog.Termination, 1)}
	dlg.BindEventHandler(dialog.EventHandlerFunc(func(ev dialog.Event) {
		if ev, ok := ev.(dialog.TerminatedEvent); ok {
			r.count.Add(1)
			select {
			case r.ch <- ev.Termination:
			default:
			}
		}
	}))
	return r
}

// term waits for the captured committed result.
func (r *termRec) term(tb testing.TB) dialog.Termination {
	tb.Helper()
	return testutil.WaitResult(tb, r.ch, "termination event")
}

func TestDialog_Terminate_Integration(t *testing.T) {
	t.Parallel()

	t.Run("local finish", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			fx := newCloseMemPair(t)

			// An unregistered confirmed dialog finishes locally: no BYE
			// is sent and the supplied cause lands on the termination
			// event.
			uac := managedUAC(t, fx.elmA, fx.peer, "call-local@example.test")
			rec := newTermRec(uac)
			cause := errors.New("application hangup")
			if err := uac.Terminate(t.Context(), cause); err != nil {
				t.Fatalf("Dialog.Terminate() on uac error = %v, want nil", err)
			}
			term := rec.term(t)
			if term.Reason != dialog.TerminationReasonExplicit {
				t.Fatalf("termination reason = %v, want %v", term.Reason, dialog.TerminationReasonExplicit)
			}
			if !errors.Is(term.Cause, cause) {
				t.Fatalf("termination cause = %v, want %v", term.Cause, cause)
			}
			if term.Error != nil {
				t.Fatalf("term.Error = %v, want nil", term.Error)
			}

			// A registered early dialog also terminates locally without
			// SIP, and its route retires with the commit.
			invite, _ := newInvite(t)
			res180 := newInviteRes(t, invite, sip.ResponseStatusRinging, "fork-b")
			early, err := dialog.NewUAC(fx.elmA, invite, res180)
			if err != nil {
				t.Fatalf("NewUAC(early) error = %v, want nil", err)
			}
			if err := fx.mng.RegisterDialog(early); err != nil {
				t.Fatalf("Manager.RegisterDialog(early) error = %v, want nil", err)
			}
			if err := early.Terminate(t.Context(), nil); err != nil {
				t.Fatalf("Dialog.Terminate() on early error = %v, want nil", err)
			}
			if _, ok := fx.mng.LookupDialog(early.ID()); ok {
				t.Fatal("Manager.LookupDialog(early) after local finish = (_, true), want (_, false)")
			}

			fx.quiet(t, "after local finishes")
		})
	})

	t.Run("shared BYE", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			fx := newCloseMemPair(t)

			uac := managedUAC(t, fx.elmA, fx.peer, "call-shared-bye@example.test")
			if err := fx.mng.RegisterDialog(uac); err != nil {
				t.Fatalf("Manager.RegisterDialog() error = %v, want nil", err)
			}
			rec := newTermRec(uac)

			// The committed outcome is nil even with a supplied cause,
			// which is recorded on the event instead. Exactly one BYE
			// goes out.
			cause := errors.New("application hangup")
			termErr := make(chan error, 1)
			go func() { termErr <- uac.Terminate(t.Context(), cause) }()

			sent := testutil.WaitResult(t, fx.tpA.requests, "dialog BYE")
			if req := sent.req.Message(); req.Method != sip.RequestMethodBye {
				t.Fatalf("outbound method = %v, want BYE", req.Method)
			}
			fx.reply(t, sent)
			if err := testutil.WaitResult(t, termErr, "uac.Terminate"); err != nil {
				t.Fatalf("Dialog.Terminate() error = %v, want nil", err)
			}
			term := rec.term(t)
			if term.Reason != dialog.TerminationReasonLocalBye {
				t.Fatalf("termination reason = %v, want %v", term.Reason, dialog.TerminationReasonLocalBye)
			}
			if !errors.Is(term.Cause, cause) {
				t.Fatalf("termination cause = %v, want %v", term.Cause, cause)
			}

			// A repeated call returns the committed outcome without
			// another exchange; only the shared transaction's own BYE
			// retransmissions may still be in flight.
			if err := uac.Terminate(t.Context(), nil); err != nil {
				t.Fatalf("Dialog.Terminate() again error = %v, want nil", err)
			}
			fx.quiet(t, "after repeated Terminate", sent.req.Message())
		})
	})

	t.Run("waiter timeout", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			const waiterTimeout = 300 * time.Millisecond

			fx := newCloseMemPair(t)
			uac := managedUAC(t, fx.elmA, fx.peer, "call-waiter@example.test")
			if err := fx.mng.RegisterDialog(uac); err != nil {
				t.Fatalf("Manager.RegisterDialog() error = %v, want nil", err)
			}

			// The BYE goes out while its 200 stays unsent, so the
			// admitted exchange stays in flight past the caller's wait.
			ctxT, cancel := context.WithTimeout(t.Context(), waiterTimeout)
			defer cancel()

			termErr := make(chan error, 1)
			go func() { termErr <- uac.Terminate(ctxT, nil) }()

			sent := testutil.WaitResult(t, fx.tpA.requests, "dialog BYE")
			if req := sent.req.Message(); req.Method != sip.RequestMethodBye {
				t.Fatalf("outbound method = %v, want BYE", req.Method)
			}
			synctest.Wait()
			time.Sleep(waiterTimeout)
			if err := testutil.WaitResult(t, termErr, "timed out Terminate"); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("timed out Terminate() error = %v, want %v", err, context.DeadlineExceeded)
			}

			// The exchange survived the timed-out waiter: the committed
			// result is delivered to the next caller.
			fx.reply(t, sent)
			if err := uac.Terminate(t.Context(), nil); err != nil {
				t.Fatalf("Terminate() after timeout error = %v, want nil", err)
			}
			fx.quiet(t, "after settled waiter", sent.req.Message())
		})
	})

	t.Run("canceled caller", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			fx := newCloseMemPair(t)

			uac := managedUAC(t, fx.elmA, fx.peer, "call-canceled@example.test")
			if err := fx.mng.RegisterDialog(uac); err != nil {
				t.Fatalf("Manager.RegisterDialog() error = %v, want nil", err)
			}

			ctxC, cancel := context.WithCancel(t.Context())
			cancel()

			if err := uac.Terminate(ctxC, nil); !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled Terminate() error = %v, want %v", err, context.Canceled)
			}
			if got := uac.Snapshot().State; got != dialog.StateConfirmed {
				t.Fatalf("dialog state after canceled caller = %v, want %v (nothing started)", got, dialog.StateConfirmed)
			}
			fx.quiet(t, "after canceled caller")

			// Detach the still-live route so the element shutdown drain
			// has nothing left to close.
			if !fx.mng.UnregisterDialog(uac) {
				t.Fatal("Manager.UnregisterDialog(uac) = false, want true")
			}
		})
	})

	t.Run("remote BYE wins", func(t *testing.T) {
		t.Parallel()

		env := managedPair(t)
		peer := newWirePeer(t)

		uas, _ := managedUAS(t, env.elmA, env.addrA, peer, "call-racewin@example.test", sip.TimingConfig{}, false)
		if err := env.mng.RegisterDialog(uas); err != nil {
			t.Fatalf("Manager.RegisterDialog() error = %v, want nil", err)
		}
		rec := newTermRec(uas)

		// Open the UAS BYE gate with the matching initial ACK.
		peer.send(t, wireDiagReq(t, uas.ID(), sip.RequestMethodAck, testInviteSeq, nil), env.addrB)
		testutil.WaitClosed(t, uas.Acknowledged(), "uas.Acknowledged()")

		// The local close starts: the dialog's BYE goes out and the
		// peer holds its answer, so the exchange is still in flight.
		release := make(chan struct{})
		byeCh := make(chan peerMsg, 1)
		go func() {
			got := peer.recvReq(5 * time.Second)
			byeCh <- got
			if got.err == nil {
				<-release
				_ = peer.reply(got.msg.(*sip.Request), got.src)
			}
		}()

		termErr := make(chan error, 1)
		go func() { termErr <- uas.Terminate(t.Context(), nil) }()

		got := testutil.WaitResult(t, byeCh, "dialog BYE on the wire")
		if got.err != nil {
			t.Fatalf("peer BYE read error = %v, want nil", got.err)
		}

		// A held UnregisterDialog cannot detach the closing route.
		if env.mng.UnregisterDialog(uas) {
			t.Fatal("Manager.UnregisterDialog(closing route) = true, want false")
		}

		// The remote BYE still wins the terminal commit.
		peer.send(t, wireDiagReq(t, uas.ID(), sip.RequestMethodBye, 43, nil), env.addrB)
		if res := peer.readFinalRes(t, "call-racewin@example.test"); res.Status != sip.ResponseStatusOK {
			t.Fatalf("remote BYE response status = %v, want %v", res.Status, sip.ResponseStatusOK)
		}
		if err := <-termErr; err != nil {
			t.Fatalf("Dialog.Terminate() error = %v, want nil (committed remote BYE)", err)
		}
		term := rec.term(t)
		if term.Reason != dialog.TerminationReasonRemoteBye {
			t.Fatalf("termination reason = %v, want %v", term.Reason, dialog.TerminationReasonRemoteBye)
		}

		close(release)
	})

	t.Run("UAS gate", func(t *testing.T) {
		t.Parallel()

		t.Run("releases BYE after ACK", func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				fx := newCloseMemPair(t)

				uas, _ := managedUAS(t, fx.elmA, fx.addrA, fx.peer, "call-gate-ack@example.test", sip.TimingConfig{}, false)
				if err := fx.mng.RegisterDialog(uas); err != nil {
					t.Fatalf("Manager.RegisterDialog() error = %v, want nil", err)
				}
				rec := newTermRec(uas)

				// The admitted close exchange parks on the acknowledgment
				// gate: no BYE leaves until the matching initial ACK
				// opens it.
				termErr := make(chan error, 1)
				go func() { termErr <- uas.Terminate(t.Context(), nil) }()

				fx.quiet(t, "before the initial ACK")

				fx.accept(t, wireDiagReq(t, uas.ID(), sip.RequestMethodAck, testInviteSeq, nil))
				testutil.WaitClosed(t, uas.Acknowledged(), "uas.Acknowledged()")

				sent := testutil.WaitResult(t, fx.tpA.requests, "dialog BYE")
				if req := sent.req.Message(); req.Method != sip.RequestMethodBye {
					t.Fatalf("outbound method = %v, want BYE", req.Method)
				}
				fx.reply(t, sent)
				if err := testutil.WaitResult(t, termErr, "uas.Terminate"); err != nil {
					t.Fatalf("Dialog.Terminate() error = %v, want nil", err)
				}
				term := rec.term(t)
				if term.Reason != dialog.TerminationReasonLocalBye {
					t.Fatalf("termination reason = %v, want %v", term.Reason, dialog.TerminationReasonLocalBye)
				}
				fx.quiet(t, "after gated BYE", sent.req.Message())
			})
		})

		t.Run("Timer L evidence", func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				fx := newCloseMemPair(t)
				timing := sip.TimingConfig{T1: 30 * time.Millisecond}

				// The bound INVITE transaction expires by normal Timer L
				// (~1.9s at T1=30ms) without an ACK; its drop from the
				// registry marks the expiry evidence, which pre-binds
				// the timeout outcome but still releases the close's
				// BYE.
				uas, tx := managedUAS(t,
					fx.elmA, fx.addrA, fx.peer,
					"call-gate-timerl@example.test",
					timing,
					true,
				)
				if err := fx.mng.RegisterDialog(uas, dialog.RegisterOptions{InitialServerInviteTransaction: tx}); err != nil {
					t.Fatalf("Manager.RegisterDialog() error = %v, want nil", err)
				}
				rec := newTermRec(uas)

				synctest.Wait()
				time.Sleep(timing.TimeL() - time.Nanosecond)
				synctest.Wait()
				if inviteSrvTx(fx.elmA) == nil {
					t.Fatal("bound INVITE transaction dropped before Timer L expiry")
				}
				time.Sleep(time.Nanosecond)
				synctest.Wait()
				if inviteSrvTx(fx.elmA) != nil {
					t.Fatal("bound INVITE transaction survived Timer L expiry")
				}

				termErr := make(chan error, 1)
				go func() { termErr <- uas.Terminate(t.Context(), nil) }()
				sent := testutil.WaitResult(t, fx.tpA.requests, "dialog BYE")
				if req := sent.req.Message(); req.Method != sip.RequestMethodBye {
					t.Fatalf("outbound method = %v, want BYE", req.Method)
				}
				fx.reply(t, sent)
				if err := testutil.WaitResult(t, termErr, "uas.Terminate"); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("Dialog.Terminate() error = %v, want %v", err, context.DeadlineExceeded)
				}
				if term := rec.term(t); term.Reason != dialog.TerminationReasonTimeout {
					t.Fatalf("termination reason = %v, want %v", term.Reason, dialog.TerminationReasonTimeout)
				}
				fx.quiet(t, "after timed-out close", sent.req.Message())
			})
		})
	})
}

func TestManager_AutoRetire_Integration(t *testing.T) {
	t.Parallel()

	env := managedPair(t)
	peer := newWirePeer(t)

	// A remote BYE retires the route while the dialog still gets its
	// 200 through the transaction created at the receiving element.
	uas, _ := managedUAS(t, env.elmA, env.addrA, peer, "call-retire@example.test", sip.TimingConfig{}, false)
	if err := env.mng.RegisterDialog(uas); err != nil {
		t.Fatalf("Manager.RegisterDialog() error = %v, want nil", err)
	}

	id := uas.ID()
	peer.send(t, wireDiagReq(t, id, sip.RequestMethodBye, 43, nil), env.addrB)
	if res := peer.readFinalRes(t, "call-retire@example.test"); res.Status != sip.ResponseStatusOK {
		t.Fatalf("BYE response status = %v, want %v", res.Status, sip.ResponseStatusOK)
	}
	testutil.WaitClosed(t, uas.Done(), "uas.Done()")
	if _, ok := env.mng.LookupDialog(id); ok {
		t.Fatal("Manager.LookupDialog(terminated) = (_, true), want (_, false): route must retire")
	}

	// Racing detach and terminate calls each settle with one consistent
	// end: the dialog commits exactly once and its entry is gone either
	// way. The peer answers every outbound BYE.
	go peer.serve(t.Context())
	var wg sync.WaitGroup
	races := make([]*dialog.Dialog, 0, 4)
	for i := range 4 {
		dlg := managedUAC(t, env.elmA, peer, fmt.Sprintf("call-race-%d@example.test", i))
		if err := env.mng.RegisterDialog(dlg); err != nil {
			t.Fatalf("Manager.RegisterDialog(%d) error = %v, want nil", i, err)
		}

		races = append(races, dlg)

		wg.Add(2)
		go func() {
			defer wg.Done()
			env.mng.UnregisterDialog(dlg)
		}()
		go func() {
			defer wg.Done()
			if err := dlg.Terminate(t.Context(), nil); err != nil {
				t.Errorf("Dialog.Terminate() error = %v, want nil", err)
			}
		}()
	}
	wg.Wait()

	for i, dlg := range races {
		testutil.WaitClosed(t, dlg.Done(), fmt.Sprintf("dialog %d Done()", i))
		if _, ok := env.mng.LookupDialog(dlg.ID()); ok {
			t.Errorf("Manager.LookupDialog(dialog %d) after race = (_, true), want (_, false)", i)
		}
		rec := newTermRec(dlg)
		term := rec.term(t)
		switch term.Reason {
		case dialog.TerminationReasonExplicit, dialog.TerminationReasonLocalBye:
		default:
			t.Errorf("dialog %d termination reason = %v, want explicit or local BYE", i, term.Reason)
		}
		if got := rec.count.Load(); got != 1 {
			t.Errorf("dialog %d termination events = %d, want 1", i, got)
		}
	}
}

func TestManager_CloseBarrier_Integration(t *testing.T) {
	t.Parallel()

	env := managedPair(t)
	peer := newWirePeer(t)

	// Outbound spies on both elements give the silence checks below a
	// concrete signal: a forced close must put no request or response
	// on either transport.
	spyA, spyB := &outReqSpy{}, &outReqSpy{}
	spyA.mount(env.elmA)
	spyB.mount(env.elmB)
	var sends atomic.Int32
	countRes := sip.OutboundResponseInterceptorFunc(func(
		ctx context.Context,
		next sip.ResponseSender,
		res *sip.ResponseEnvelope,
		opts ...sip.SendResponseOptions,
	) error {
		sends.Add(1)
		return errors.Wrap(next.SendResponse(ctx, res, opts...))
	})
	env.elmA.UseComponent(sip.StdMessageInterceptor{OutboundResponseInterceptor: countRes})
	env.elmB.UseComponent(sip.StdMessageInterceptor{OutboundResponseInterceptor: countRes})

	// Force-finish every dialog still owned by the manager without SIP:
	// confirmed dialogs on both elements and an early one.
	dlgs := make([]*dialog.Dialog, 0, 4)
	for i := range 3 {
		elm := env.elmA
		if i == 2 {
			elm = env.elmB
		}
		d := managedUAC(t, elm, peer, fmt.Sprintf("call-close-%d@example.test", i))
		if err := env.mng.RegisterDialog(d); err != nil {
			t.Fatalf("Manager.RegisterDialog(%d) error = %v, want nil", i, err)
		}
		dlgs = append(dlgs, d)
	}

	invite, _ := newInvite(t)
	res180 := newInviteRes(t, invite, sip.ResponseStatusRinging, "early-tag")
	early, err := dialog.NewUAC(env.elmA, invite, res180)
	if err != nil {
		t.Fatalf("NewUAC(early) error = %v, want nil", err)
	}
	if err := env.mng.RegisterDialog(early); err != nil {
		t.Fatalf("Manager.RegisterDialog(early) error = %v, want nil", err)
	}
	dlgs = append(dlgs, early)

	// A lifecycle subscriber parked inside its callback cannot hold
	// back forced teardown or route retirement.
	block := make(chan struct{})
	dlgs[0].BindEventHandler(dialog.EventHandlerFunc(func(ev dialog.Event) {
		if _, ok := ev.(dialog.TerminatedEvent); ok {
			<-block
		}
	}))

	if err := env.mng.Close(); err != nil {
		t.Fatalf("Manager.Close() error = %v, want nil", err)
	}
	for i, dlg := range dlgs {
		testutil.WaitClosed(t, dlg.Done(), fmt.Sprintf("dialog %d Done()", i))
		if _, ok := env.mng.LookupDialog(dlg.ID()); ok {
			t.Errorf("Manager.LookupDialog(dialog %d) after Close = (_, true), want (_, false)", i)
		}
	}
	close(block)
	for i, dlg := range dlgs {
		rec := newTermRec(dlg)
		term := rec.term(t)
		if term.Reason != dialog.TerminationReasonManagerClosed {
			t.Errorf("dialog %d termination reason = %v, want %v", i, term.Reason, dialog.TerminationReasonManagerClosed)
		}
	}

	// Forced close sent nothing: no new BYE, CANCEL, or final response
	// left either element's transports.
	if mtds := spyA.methods(); len(mtds) != 0 {
		t.Fatalf("A outbound requests after Close = %v, want none", mtds)
	}
	if mtds := spyB.methods(); len(mtds) != 0 {
		t.Fatalf("B outbound requests after Close = %v, want none", mtds)
	}
	if got := sends.Load(); got != 0 {
		t.Fatalf("outbound responses after Close = %d, want none", got)
	}

	// Admission is sealed but the close is idempotent and the elements
	// stay usable: a foreign request still falls through and gets the
	// element's own rejection.
	fresh := managedUAC(t, env.elmA, peer, "call-fresh@example.test")
	if err := env.mng.RegisterDialog(fresh); !errors.Is(err, dialog.ErrManagerClosed) {
		t.Fatalf("Manager.RegisterDialog() after Close error = %v, want %v", err, dialog.ErrManagerClosed)
	}
	if err := env.mng.Close(); err != nil {
		t.Fatalf("Manager.Close() again error = %v, want nil", err)
	}
	peer.send(t, wireDiagReq(t, fresh.ID(), sip.RequestMethodBye, 43, nil), env.addrB)
	if res := peer.readFinalRes(t, "call-fresh@example.test"); res.Status != sip.ResponseStatusServiceUnavailable {
		t.Fatalf("foreign BYE status after Close = %v, want %v (elements stay usable)",
			res.Status,
			sip.ResponseStatusServiceUnavailable,
		)
	}
	if got := sends.Load(); got != 1 {
		t.Fatalf("outbound responses after the foreign BYE = %d, want 1 (the 503 alone)", got)
	}

	// Racing detach and forced close on a live manager settle one way
	// per entry: whichever claims it first owns that entry's end, and
	// no route survives either outcome.
	mng2 := &dialog.Manager{}
	env.elmA.UseComponent(mng2)
	races := make([]*dialog.Dialog, 0, 4)
	barrier := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 4 {
		d := managedUAC(t, env.elmA, peer, fmt.Sprintf("call-barrier-%d@example.test", i))
		if err := mng2.RegisterDialog(d); err != nil {
			t.Fatalf("Manager.RegisterDialog(%d) error = %v, want nil", i, err)
		}
		races = append(races, d)
		wg.Go(func() {
			<-barrier
			mng2.UnregisterDialog(d)
		})
	}
	wg.Go(func() {
		<-barrier
		_ = mng2.Close()
	})
	close(barrier)
	wg.Wait()

	for i, dlg := range races {
		if _, ok := mng2.LookupDialog(dlg.ID()); ok {
			t.Errorf("Manager.LookupDialog(dialog %d) after race = (_, true), want (_, false)", i)
		}

		select {
		case <-dlg.Done():
			rec := newTermRec(dlg)
			if term := rec.term(t); term.Reason != dialog.TerminationReasonManagerClosed {
				t.Errorf("dialog %d termination reason = %v, want %v", i, term.Reason, dialog.TerminationReasonManagerClosed)
			}
		default:
			// Detach claimed the entry first: the live dialog ends
			// locally on its own Terminate.
			if err := dlg.Terminate(t.Context(), nil); err != nil {
				t.Errorf("dialog %d Terminate() after detach error = %v, want nil", i, err)
			}
		}
	}
}

func TestManager_Shutdown(t *testing.T) {
	t.Parallel()

	t.Run("graceful drain", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			fx := newCloseMemPair(t)
			tmrTiming := sip.TimingConfig{T1: 30 * time.Millisecond}

			// Five registered routes cover every drain path: two
			// confirmed UAC dialogs whose shared BYEs go out at once
			// (one crossed by a remote BYE mid-drain), two confirmed UAS
			// dialogs gated on the initial-ACK evidence (one released by
			// a matching ACK, one by normal Timer L expiry of its bound
			// INVITE transaction), and an early branch that must end
			// locally with no wire traffic.
			uac := managedUAC(t, fx.elmA, fx.peer, "call-drain-uac@example.test")
			uasAck, _ := managedUAS(t,
				fx.elmA, fx.addrA, fx.peer,
				"call-drain-uas@example.test",
				sip.TimingConfig{},
				false,
			)
			uasTmr, tmrTx := managedUAS(t,
				fx.elmA, fx.addrA, fx.peer,
				"call-drain-timerl@example.test",
				tmrTiming,
				true,
			)
			crossed := managedUAC(t, fx.elmA, fx.peer, "call-drain-cross@example.test")
			invite, _ := newInvite(t)

			early, err := dialog.NewUAC(fx.elmA, invite, newInviteRes(t, invite, sip.ResponseStatusRinging, "early-tag"))
			if err != nil {
				t.Fatalf("NewUAC(early) error = %v, want nil", err)
			}

			for i, d := range []*dialog.Dialog{uac, uasAck, crossed, early} {
				if err := fx.mng.RegisterDialog(d); err != nil {
					t.Fatalf("Manager.RegisterDialog(%d) error = %v, want nil", i, err)
				}
			}
			if err := fx.mng.RegisterDialog(uasTmr, dialog.RegisterOptions{InitialServerInviteTransaction: tmrTx}); err != nil {
				t.Fatalf("Manager.RegisterDialog(uasTmr) error = %v, want nil", err)
			}

			recUAC := newTermRec(uac)
			recUASAck := newTermRec(uasAck)
			recUASTmr := newTermRec(uasTmr)
			recCross := newTermRec(crossed)
			recEarly := newTermRec(early)

			shutErr := make(chan error, 1)
			go func() { shutErr <- fx.mng.Shutdown(t.Context()) }()

			// The early branch ends locally: its route retires with the
			// commit and no BYE, CANCEL, or INVITE response leaves.
			testutil.WaitClosed(t, early.Done(), "early.Done()")
			if term := recEarly.term(t); term.Reason != dialog.TerminationReasonManagerClosed {
				t.Fatalf("early termination reason = %v, want %v", term.Reason, dialog.TerminationReasonManagerClosed)
			}

			// The two confirmed UAC routes send their shared BYEs at
			// once; their final responses stay unsent until told.
			byes := make(map[string]closeMemSend)
			for len(byes) < 2 {
				sent := testutil.WaitResult(t, fx.tpA.requests, "shutdown BYE")
				cid, _ := sent.req.Headers().CallID()
				if _, seen := byes[string(cid)]; !seen {
					byes[string(cid)] = sent
				}
			}
			byeUAC, okUAC := byes["call-drain-uac@example.test"]
			byeCross, okCross := byes["call-drain-cross@example.test"]
			if !okUAC {
				t.Fatal("no BYE for call-drain-uac@example.test among the first sends")
			}
			if !okCross {
				t.Fatal("no BYE for call-drain-cross@example.test among the first sends")
			}

			// No virtual time has advanced, so not even the held BYEs
			// retransmitted: the gated UAS gate and the retired early
			// route must have sent nothing at all.
			synctest.Wait()
			for _, sent := range fx.drainRequests() {
				cid, _ := sent.req.Headers().CallID()
				switch string(cid) {
				case "call-drain-uas@example.test":
					t.Fatal("unacknowledged UAS route sent BYE before its gate opened")
				case testCallID:
					t.Fatal("early route sent a request during shutdown, want a local finish")
				}
			}

			// Registration admission is sealed while the drain runs; the
			// rejected dialog is still usable on its own.
			fresh := managedUAC(t, fx.elmA, fx.peer, "call-drain-late@example.test")
			if err := fx.mng.RegisterDialog(fresh); !errors.Is(err, dialog.ErrManagerClosed) {
				t.Fatalf("Manager.RegisterDialog() during drain error = %v, want %v", err, dialog.ErrManagerClosed)
			}
			// The rejected dialog was never registered, so its close
			// finishes locally with no BYE exchange.
			if err := fresh.Terminate(t.Context(), nil); err != nil {
				t.Fatalf("Dialog.Terminate() on fresh error = %v, want nil", err)
			}

			// Confirmed routes keep serving inbound requests during the
			// drain: a crossed remote BYE is answered statefully and
			// wins the terminal commit over the in-flight local
			// exchange.
			fx.accept(t, wireDiagReq(t, crossed.ID(), sip.RequestMethodBye, testInviteSeq+1, nil))
			if res := testutil.WaitResult(t, fx.tpB.responses, "crossed BYE answer"); res.Status() != sip.ResponseStatusOK {
				t.Fatalf("crossed BYE response status = %v, want %v", res.Status(), sip.ResponseStatusOK)
			}
			testutil.WaitClosed(t, crossed.Done(), "crossed.Done()")
			if term := recCross.term(t); term.Reason != dialog.TerminationReasonRemoteBye {
				t.Fatalf("crossed termination reason = %v, want %v", term.Reason, dialog.TerminationReasonRemoteBye)
			}
			// Answer the stranded local BYE so its client transaction
			// settles instead of timing out.
			fx.reply(t, byeCross)

			// Normal Timer L expiry of the bound INVITE transaction
			// opens the second UAS gate; its deferred BYE goes out and
			// is answered.
			synctest.Wait()
			time.Sleep(tmrTiming.TimeL())
			synctest.Wait()
			var byeTmr closeMemSend
			for {
				sent := testutil.WaitResult(t, fx.tpA.requests, "Timer L BYE")
				cid, _ := sent.req.Headers().CallID()
				if string(cid) == "call-drain-timerl@example.test" {
					byeTmr = sent
					break
				}
			}
			fx.reply(t, byeTmr)
			testutil.WaitClosed(t, uasTmr.Done(), "uasTmr.Done()")
			if term := recUASTmr.term(t); term.Reason != dialog.TerminationReasonTimeout {
				t.Fatalf("Timer L UAS termination reason = %v, want %v", term.Reason, dialog.TerminationReasonTimeout)
			}

			// A matching initial ACK opens the first UAS gate the same
			// way.
			fx.accept(t, wireDiagReq(t, uasAck.ID(), sip.RequestMethodAck, testInviteSeq, nil))
			testutil.WaitClosed(t, uasAck.Acknowledged(), "uasAck.Acknowledged()")
			var byeAck closeMemSend
			for {
				sent := testutil.WaitResult(t, fx.tpA.requests, "gated UAS BYE")
				cid, _ := sent.req.Headers().CallID()
				if string(cid) == "call-drain-uas@example.test" {
					byeAck = sent
					break
				}
			}
			fx.reply(t, byeAck)

			// Releasing the last held answer lets the drain settle.
			fx.reply(t, byeUAC)
			if err := testutil.WaitResult(t, shutErr, "mng.Shutdown"); err != nil {
				t.Fatalf("Manager.Shutdown() error = %v, want nil", err)
			}

			for name, dlg := range map[string]*dialog.Dialog{
				"uac":     uac,
				"uasAck":  uasAck,
				"uasTmr":  uasTmr,
				"crossed": crossed,
				"early":   early,
			} {
				testutil.WaitClosed(t, dlg.Done(), name+".Done()")
				if _, ok := fx.mng.LookupDialog(dlg.ID()); ok {
					t.Errorf("Manager.LookupDialog(%s) after drain = (_, true), want (_, false)", name)
				}
			}
			for name, term := range map[string]dialog.Termination{
				"uac":    recUAC.term(t),
				"uasAck": recUASAck.term(t),
			} {
				if term.Reason != dialog.TerminationReasonLocalBye {
					t.Errorf("%s termination reason = %v, want %v", name, term.Reason, dialog.TerminationReasonLocalBye)
				}
			}

			// Repeated Shutdown and a following forced Close are no-ops
			// that send nothing: every BYE exchange already absorbed
			// its 200.
			if err := fx.mng.Shutdown(t.Context()); err != nil {
				t.Fatalf("Manager.Shutdown() again error = %v, want nil", err)
			}
			if err := fx.mng.Close(); err != nil {
				t.Fatalf("Manager.Close() after drain error = %v, want nil", err)
			}
			fx.quiet(t, "after drain",
				byeUAC.req.Message(),
				byeCross.req.Message(),
				byeTmr.req.Message(),
				byeAck.req.Message(),
			)
		})
	})

	t.Run("deadline forces finish", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			fx := newCloseMemPair(t)

			// A confirmed UAC whose BYE answer stays unsent past the
			// deadline, and a confirmed UAS whose gate never opens.
			uac := managedUAC(t, fx.elmA, fx.peer, "call-hold-uac@example.test")
			uasHeld, _ := managedUAS(t, fx.elmA, fx.addrA, fx.peer, "call-hold-uas@example.test", sip.TimingConfig{}, false)
			for i, d := range []*dialog.Dialog{uac, uasHeld} {
				if err := fx.mng.RegisterDialog(d); err != nil {
					t.Fatalf("Manager.RegisterDialog(%d) error = %v, want nil", i, err)
				}
			}
			recUAC := newTermRec(uac)
			recHeld := newTermRec(uasHeld)

			ctxD, cancel := context.WithTimeout(t.Context(), 600*time.Millisecond)
			defer cancel()
			shutErr := make(chan error, 1)
			go func() { shutErr <- fx.mng.Shutdown(ctxD) }()

			// The UAC BYE went out; the unsent answer and the
			// never-open UAS gate outlast the caller budget, so the
			// drain finishes both routes locally and cancels the
			// pending wire work.
			sent := testutil.WaitResult(t, fx.tpA.requests, "dialog BYE")
			if req := sent.req.Message(); req.Method != sip.RequestMethodBye {
				t.Fatalf("outbound method = %v, want BYE", req.Method)
			}
			synctest.Wait()
			time.Sleep(600 * time.Millisecond)
			if err := testutil.WaitResult(t, shutErr, "mng.Shutdown"); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Manager.Shutdown() error = %v, want %v", err, context.DeadlineExceeded)
			}

			for name, dlg := range map[string]*dialog.Dialog{"uac": uac, "uasHeld": uasHeld} {
				testutil.WaitClosed(t, dlg.Done(), name+".Done()")
				if _, ok := fx.mng.LookupDialog(dlg.ID()); ok {
					t.Errorf("Manager.LookupDialog(%s) after forced drain = (_, true), want (_, false)", name)
				}
			}
			for name, term := range map[string]dialog.Termination{
				"uac":     recUAC.term(t),
				"uasHeld": recHeld.term(t),
			} {
				if term.Reason != dialog.TerminationReasonManagerClosed {
					t.Errorf("%s termination reason = %v, want %v", name, term.Reason, dialog.TerminationReasonManagerClosed)
				}
			}

			// The gated UAS never sent a premature BYE; only the
			// stranded UAC exchange's own retransmissions remain
			// lawful.
			synctest.Wait()
			for _, s := range fx.drainRequests() {
				req := s.req.Message()
				if cid, _ := req.Headers.CallID(); string(cid) == "call-hold-uas@example.test" {
					t.Fatal("unacknowledged UAS route sent a BYE during the forced drain")
				}
				if !sameReq(req, sent.req.Message()) {
					t.Fatalf("outbound %v after forced drain, want only the stranded BYE's retransmissions", req.Method)
				}
			}

			// Repeated Shutdown reports the settled drain; Close sends
			// nothing either way.
			if err := fx.mng.Shutdown(t.Context()); err != nil {
				t.Fatalf("Manager.Shutdown() again error = %v, want nil", err)
			}
			if err := fx.mng.Close(); err != nil {
				t.Fatalf("Manager.Close() after forced drain error = %v, want nil", err)
			}
			fx.quiet(t, "after forced drain", sent.req.Message())
		})
	})

	t.Run("racing close", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			fx := newCloseMemPair(t)

			uac := managedUAC(t, fx.elmA, fx.peer, "call-race-close@example.test")
			if err := fx.mng.RegisterDialog(uac); err != nil {
				t.Fatalf("Manager.RegisterDialog() error = %v, want nil", err)
			}
			rec := newTermRec(uac)

			// Graceful drain and forced close race on one barrier:
			// whichever claims the entry owns its end, but no answer
			// ever arrives, so the forced finish always wins the commit
			// either way.
			barrier := make(chan struct{})
			var wg sync.WaitGroup
			shutErr := make(chan error, 1)
			wg.Go(func() {
				<-barrier
				shutErr <- fx.mng.Shutdown(t.Context())
			})
			wg.Go(func() {
				<-barrier
				_ = fx.mng.Close()
			})
			close(barrier)
			wg.Wait()

			if err := <-shutErr; err != nil {
				t.Fatalf("Manager.Shutdown() error = %v, want nil", err)
			}
			testutil.WaitClosed(t, uac.Done(), "uac.Done()")
			if _, ok := fx.mng.LookupDialog(uac.ID()); ok {
				t.Fatal("Manager.LookupDialog() after the race = (_, true), want (_, false)")
			}
			if term := rec.term(t); term.Reason != dialog.TerminationReasonManagerClosed {
				t.Fatalf("termination reason = %v, want %v", term.Reason, dialog.TerminationReasonManagerClosed)
			}

			// At most the one admitted BYE exchange may have escaped
			// before the forced finish canceled the wire work; any later
			// arrival of it is a lawful same-transaction retransmission.
			synctest.Wait()
			var first *sip.Request
			for _, sent := range fx.drainRequests() {
				req := sent.req.Message()
				cid, _ := req.Headers.CallID()
				if string(cid) != "call-race-close@example.test" || req.Method != sip.RequestMethodBye {
					t.Fatalf("outbound %v for %s after the race, want only the uac BYE", req.Method, cid)
				}
				if first != nil && !sameReq(req, first) {
					t.Fatal("more than one BYE exchange escaped the race")
				}
				first = req
			}
		})
	})

	t.Run("empty", func(t *testing.T) {
		t.Parallel()

		mng := &dialog.Manager{}
		if err := mng.Shutdown(t.Context()); err != nil {
			t.Fatalf("Manager.Shutdown() on an empty manager error = %v, want nil", err)
		}
	})
}

// barrierInviteSrvTx wraps a real INVITE server transaction so the test
// can suspend registration inside the ACK-handler bind and observe the
// rollback unbind.
type barrierInviteSrvTx struct {
	*sip.InviteServerTransaction
	once    sync.Once
	entered chan struct{}
	release chan struct{}
	open    func() // closes release exactly once
	unbinds atomic.Int32
}

// BindAckHandler signals that the bind started, blocks until the test
// releases it, and wraps the returned unbind to count its invocations.
// Only the first call suspends.
func (tx *barrierInviteSrvTx) BindAckHandler(fn sip.InboundRequestHandler) (unbind func()) {
	tx.once.Do(func() {
		close(tx.entered)
		<-tx.release
	})
	inner := tx.InviteServerTransaction.BindAckHandler(fn)
	return func() {
		tx.unbinds.Add(1)
		inner()
	}
}

// rollbackStubSrvTransp is a minimal [sip.ServerTransport] for a transaction
// that never sends responses in this test.
type rollbackStubSrvTransp struct{}

func (rollbackStubSrvTransp) Metadata() sip.TransportMetadata { return sip.UDPMetadata() }

func (rollbackStubSrvTransp) SendResponse(context.Context, *sip.ResponseEnvelope, ...sip.SendResponseOptions) error {
	return nil
}

// newBarrierBoundUAS builds a confirmed UAS dialog on a bare element
// whose INVITE server transaction suspends its first ACK-handler bind,
// so a test can act while RegisterDialog holds the tentative lease.
// The returned btx.open releases the barrier exactly once and is
// already scheduled for cleanup.
func newBarrierBoundUAS(tb testing.TB) (*dialog.Dialog, *barrierInviteSrvTx) {
	tb.Helper()

	elm := &sip.Element{}
	tb.Cleanup(func() { _ = elm.Close() })

	invite, _ := newInvite(tb)
	res := newInviteRes(tb, invite, sip.ResponseStatusOK, "bob")
	dlg, err := dialog.NewUAS(elm, invite, res)
	if err != nil {
		tb.Fatalf("NewUAS() error = %v, want nil", err)
	}

	invEnv := sip.NewRequestEnvelope(invite).
		SetTransport(sip.UDPMetadata()).
		SetLocalAddr(netip.MustParseAddrPort("127.0.0.1:5060")).
		SetRemoteAddr(netip.MustParseAddrPort("127.0.0.1:5061"))
	tx, err := sip.NewInviteServerTransaction(invEnv, rollbackStubSrvTransp{})
	if err != nil {
		tb.Fatalf("sip.NewInviteServerTransaction() error = %v, want nil", err)
	}
	btx := &barrierInviteSrvTx{
		InviteServerTransaction: tx,
		entered:                 make(chan struct{}),
		release:                 make(chan struct{}),
	}
	btx.open = sync.OnceFunc(func() { close(btx.release) })
	tb.Cleanup(btx.open)
	if err := elm.RegisterServerTransaction(tb.Context(), btx); err != nil {
		tb.Fatalf("sip.Element.RegisterServerTransaction() error = %v, want nil", err)
	}
	if err := tx.Start(tb.Context()); err != nil {
		tb.Fatalf("sip.InviteServerTransaction.Start() error = %v, want nil", err)
	}
	tb.Cleanup(func() {
		_ = tx.Terminate(context.WithoutCancel(tb.Context()), errors.Error("test done"))
	})
	return dlg, btx
}

// TestManager_RegisterDialog_RejectsWrongInitialInvite covers a supplied
// initial INVITE transaction that cannot belong to the dialog: an initial
// server transaction offered for a UAC, or one whose key differs from the
// UAS dialog's captured initial INVITE key. Registration rejects both
// before any lease, publish, or transaction watcher.
func TestManager_RegisterDialog_RejectsWrongInitialInvite(t *testing.T) {
	t.Parallel()

	assertRejected := func(t *testing.T, dlg *dialog.Dialog, btx *barrierInviteSrvTx) {
		t.Helper()

		mng := &dialog.Manager{}
		t.Cleanup(func() { _ = mng.Close() })
		err := mng.RegisterDialog(dlg, dialog.RegisterOptions{InitialServerInviteTransaction: btx})
		if !errors.Is(err, dialog.ErrInvalidRegistration) {
			t.Fatalf("Manager.RegisterDialog() error = %v, want %v", err, dialog.ErrInvalidRegistration)
		}
		if got, ok := mng.LookupDialog(dlg.ID()); got != nil || ok {
			t.Fatalf("Manager.LookupDialog() = %v, %v, want nil, false", got, ok)
		}
		select {
		case <-btx.entered:
			t.Fatal("registration attempted a forbidden ACK bind")
		default:
		}
	}

	t.Run("initial server transaction for a UAC", func(t *testing.T) {
		t.Parallel()

		_, btx := newBarrierBoundUAS(t)
		// Open the barrier up front: a forbidden bind must fail the
		// test through the entered signal, not deadlock registration.
		btx.open()

		invite, _ := newInvite(t)
		uac, err := dialog.NewUAC(newElem(t), invite, newInviteRes(t, invite, sip.ResponseStatusOK, "bob"))
		if err != nil {
			t.Fatalf("NewUAC() error = %v, want nil", err)
		}
		assertRejected(t, uac, btx)
	})

	t.Run("transaction of a different initial INVITE", func(t *testing.T) {
		t.Parallel()

		_, btx := newBarrierBoundUAS(t)
		btx.open()

		// A UAS established by another initial INVITE — different branch
		// and Call-ID — captures a key the supplied transaction cannot
		// match.
		callerURI := &sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("alice.example.test")}
		calleeURI := &sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("example.test")}
		inv, err := sip.NewRequest(sip.RequestMethodInvite, calleeURI, callerURI, calleeURI, sip.RequestOptions{
			CallID:   "call-other@example.test",
			LocalTag: "alice",
			SeqNum:   testInviteSeq,
		})
		if err != nil {
			t.Fatalf("sip.NewRequest(INVITE) error = %v, want nil", err)
		}
		inv.Headers.Set(header.Contact{{URI: callerURI}})
		uas, err := dialog.NewUAS(newElem(t), inv, newInviteRes(t, inv, sip.ResponseStatusOK, "bob"))
		if err != nil {
			t.Fatalf("NewUAS() error = %v, want nil", err)
		}
		assertRejected(t, uas, btx)
	})
}

// incomparableServerTx wraps a server transaction in a non-comparable
// value type: the observer dedup compares transaction interface
// identity, so a non-comparable dynamic value must be rejected at
// registration rather than panic under the dialog lock.
type incomparableServerTx struct {
	*barrierInviteSrvTx
	_ []byte
}

// TestManager_RegisterDialog_RejectsIncomparableInitialInvite covers a
// supplied initial INVITE transaction whose dynamic value is not
// comparable: registration rejects it before any lease, publish, or
// watcher, while a pointer wrapper around the same transaction is
// comparable and registers successfully — proving the failed validation
// did not reserve the ownership lease.
func TestManager_RegisterDialog_RejectsIncomparableInitialInvite(t *testing.T) {
	t.Parallel()

	dlg, btx := newBarrierBoundUAS(t)
	// Open the barrier up front: a forbidden bind must fail through the
	// entered signal, and the successful registration must not deadlock.
	btx.open()

	mng := &dialog.Manager{}
	t.Cleanup(func() { _ = mng.Close() })

	err := mng.RegisterDialog(dlg, dialog.RegisterOptions{
		InitialServerInviteTransaction: incomparableServerTx{barrierInviteSrvTx: btx},
	})
	if !errors.Is(err, dialog.ErrInvalidRegistration) {
		t.Fatalf("Manager.RegisterDialog(non-comparable tx) error = %v, want %v", err, dialog.ErrInvalidRegistration)
	}
	if got, ok := mng.LookupDialog(dlg.ID()); got != nil || ok {
		t.Fatalf("Manager.LookupDialog() after rejection = %v, %v, want nil, false", got, ok)
	}
	select {
	case <-btx.entered:
		t.Fatal("rejected registration attempted a forbidden ACK bind")
	default:
	}

	// A pointer wrapper around the same transaction is comparable and
	// succeeds on the exact dialog the rejection left unregistered.
	if err := mng.RegisterDialog(dlg, dialog.RegisterOptions{
		InitialServerInviteTransaction: &incomparableServerTx{barrierInviteSrvTx: btx},
	}); err != nil {
		t.Fatalf("Manager.RegisterDialog(comparable tx) error = %v, want nil", err)
	}
	if got, ok := mng.LookupDialog(dlg.ID()); !ok || got != dlg {
		t.Fatalf("Manager.LookupDialog() = %v, %v, want %v, true", got, ok, dlg)
	}
}

// TestManager_RegisterDialog_InitialInviteOmitted covers a confirmed UAS
// dialog registered without [dialog.RegisterOptions] while its genuine
// initial INVITE server transaction lives on the same endpoint: the
// manager must not infer it. A matching ingress ACK still opens the BYE
// gate, while normal Timer L expiry of the unsupplied transaction is not
// evidence — a close with no ACK finishes locally with no BYE.
func TestManager_RegisterDialog_InitialInviteOmitted(t *testing.T) {
	t.Parallel()

	t.Run("matching ingress ACK opens the gate", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			fx := newCloseMemPair(t)

			uas, _ := managedUAS(t,
				fx.elmA, fx.addrA, fx.peer,
				"call-omit-ack@example.test",
				sip.TimingConfig{T1: 30 * time.Millisecond},
				true,
			)
			if err := fx.mng.RegisterDialog(uas); err != nil {
				t.Fatalf("Manager.RegisterDialog() error = %v, want nil", err)
			}
			rec := newTermRec(uas)

			// Drain the captured establishing 200 before checking local
			// sends.
		drain1:
			for {
				select {
				case <-fx.tpA.responses:
				default:
					break drain1
				}
			}

			termErr := make(chan error, 1)
			go func() { termErr <- uas.Terminate(t.Context(), nil) }()

			fx.quiet(t, "before the initial ACK")

			fx.accept(t, wireDiagReq(t, uas.ID(), sip.RequestMethodAck, testInviteSeq, nil))
			testutil.WaitClosed(t, uas.Acknowledged(), "uas.Acknowledged()")

			sent := testutil.WaitResult(t, fx.tpA.requests, "dialog BYE")
			if req := sent.req.Message(); req.Method != sip.RequestMethodBye {
				t.Fatalf("outbound method = %v, want BYE", req.Method)
			}
			fx.reply(t, sent)
			if err := testutil.WaitResult(t, termErr, "uas.Terminate"); err != nil {
				t.Fatalf("Dialog.Terminate() error = %v, want nil", err)
			}
			if term := rec.term(t); term.Reason != dialog.TerminationReasonLocalBye {
				t.Fatalf("termination reason = %v, want %v", term.Reason, dialog.TerminationReasonLocalBye)
			}
			fx.quiet(t, "after gated BYE", sent.req.Message())
		})
	})

	t.Run("unsupplied transaction expiry is not evidence", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			fx := newCloseMemPair(t)
			timing := sip.TimingConfig{T1: 30 * time.Millisecond}

			uas, _ := managedUAS(t,
				fx.elmA, fx.addrA, fx.peer,
				"call-omit-timerl@example.test",
				timing,
				true,
			)
			if err := fx.mng.RegisterDialog(uas); err != nil {
				t.Fatalf("Manager.RegisterDialog() error = %v, want nil", err)
			}

			// The genuine transaction expires by normal Timer L without
			// an ACK, exactly as in the Timer L evidence subtest — but
			// it was never supplied, so nothing may observe it.
			synctest.Wait()
			time.Sleep(timing.TimeL() - time.Nanosecond)
			synctest.Wait()
			if inviteSrvTx(fx.elmA) == nil {
				t.Fatal("initial INVITE transaction dropped before Timer L expiry")
			}
			time.Sleep(time.Nanosecond)
			synctest.Wait()
			if inviteSrvTx(fx.elmA) != nil {
				t.Fatal("initial INVITE transaction survived Timer L expiry")
			}

			// Drain the captured establishing 200 and its
			// retransmissions before checking local sends.
		drain2:
			for {
				select {
				case <-fx.tpA.responses:
				default:
					break drain2
				}
			}

			termErr := make(chan error, 1)
			go func() { termErr <- uas.Terminate(t.Context(), nil) }()

			// Advance well past the close budget — the dialog keeps the
			// default timing because no transaction timing was adopted;
			// the finish must be local, without any BYE on the wire.
			time.Sleep(2 * time.Minute)
			synctest.Wait()
			if err := testutil.WaitResult(t, termErr, "uas.Terminate"); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Dialog.Terminate() error = %v, want %v", err, context.DeadlineExceeded)
			}
			for _, sent := range fx.drainRequests() {
				if req := sent.req.Message(); req.Method == sip.RequestMethodBye {
					t.Fatal("dialog sent BYE without ACK or Timer L evidence, want a local finish")
				}
			}
		})
	})
}

// TestManager_RegisterDialog_RollsBackInviteWatchersOnClose covers a
// manager that closes while RegisterDialog is suspended inside the
// transaction bind: the registration fails closed, the installed watch
// is rolled back exactly once, and the dialog stays live and
// re-registerable under another manager.
func TestManager_RegisterDialog_RollsBackInviteWatchersOnClose(t *testing.T) {
	t.Parallel()

	dlg, btx := newBarrierBoundUAS(t)

	var mng dialog.Manager
	regRes := make(chan error, 1)
	go func() { regRes <- mng.RegisterDialog(dlg, dialog.RegisterOptions{InitialServerInviteTransaction: btx}) }()

	// The registration is suspended inside the ACK bind; closing the
	// manager must finish independently of it.
	testutil.WaitClosed(t, btx.entered, "registration to reach the ACK bind")
	if err := mng.Close(); err != nil {
		t.Fatalf("Manager.Close() error = %v, want nil", err)
	}
	btx.open()

	if err := testutil.WaitResult(t, regRes, "RegisterDialog result"); !errors.Is(err, dialog.ErrManagerClosed) {
		t.Fatalf("Manager.RegisterDialog() error = %v, want %v", err, dialog.ErrManagerClosed)
	}
	if got := btx.unbinds.Load(); got != 1 {
		t.Fatalf("ACK watcher unbind calls = %d, want 1", got)
	}
	select {
	case <-dlg.Done():
		t.Fatal("dialog terminated by the failed registration")
	default:
	}

	mng2 := &dialog.Manager{}
	t.Cleanup(func() { _ = mng2.Close() })
	if err := mng2.RegisterDialog(dlg, dialog.RegisterOptions{InitialServerInviteTransaction: btx}); err != nil {
		t.Fatalf("Manager.RegisterDialog() on mng2 error = %v, want nil", err)
	}
	if got, ok := mng2.LookupDialog(dlg.ID()); !ok || got != dlg {
		t.Fatalf("Manager.LookupDialog() on mng2 = %v, %v, want the registered dialog, true", got, ok)
	}
}

// TestManager_RegisterDialog_TentativeLeaseStaysInactive covers the
// registration window before publication: the tentative lease never
// grants managed state, so a managed request still reports
// [ErrInvalidState] and Terminate finishes locally instead of entering
// the BYE gate. When the suspended bind resumes, activation is
// rejected on the terminated dialog and no route ever becomes visible.
func TestManager_RegisterDialog_TentativeLeaseStaysInactive(t *testing.T) {
	t.Parallel()

	dlg, btx := newBarrierBoundUAS(t)

	var mng dialog.Manager
	regRes := make(chan error, 1)
	go func() { regRes <- mng.RegisterDialog(dlg, dialog.RegisterOptions{InitialServerInviteTransaction: btx}) }()
	testutil.WaitClosed(t, btx.entered, "registration to reach the ACK bind")

	// The tentative lease is not a registration: managed sends still
	// report invalid state and a local terminate completes without
	// entering the BYE gate.
	if _, err := dlg.DoRequest(t.Context(), sip.RequestMethodOptions); !errors.Is(err, dialog.ErrInvalidState) {
		t.Fatalf("Dialog.DoRequest() error = %v, want %v", err, dialog.ErrInvalidState)
	}
	termRes := make(chan error, 1)
	go func() { termRes <- dlg.Terminate(t.Context(), nil) }()
	if err := testutil.WaitResult(t, termRes, "Terminate result"); err != nil {
		t.Fatalf("Dialog.Terminate() error = %v, want nil", err)
	}

	btx.open()
	if err := testutil.WaitResult(t, regRes, "RegisterDialog result"); !errors.Is(err, dialog.ErrInvalidRegistration) {
		t.Fatalf("Manager.RegisterDialog() error = %v, want %v", err, dialog.ErrInvalidRegistration)
	}
	if got := btx.unbinds.Load(); got != 1 {
		t.Fatalf("ACK watcher unbind calls = %d, want 1", got)
	}
	if _, ok := mng.LookupDialog(dlg.ID()); ok {
		t.Fatal("Manager.LookupDialog() = (_, true), want the route never visible")
	}
}
