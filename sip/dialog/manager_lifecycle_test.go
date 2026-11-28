package dialog_test

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
)

// termRec binds a termination handler that captures the committed
// result and counts deliveries.
type termRec struct {
	ch    chan dialog.Termination
	count atomic.Int32
}

func newTermRec(dlg *dialog.Dialog) *termRec {
	r := &termRec{ch: make(chan dialog.Termination, 1)}
	dlg.BindTerminatedHandler(func(term dialog.Termination) {
		r.count.Add(1)
		select {
		case r.ch <- term:
		default:
		}
	})
	return r
}

// term waits for the captured committed result.
func (r *termRec) term(tb testing.TB) dialog.Termination {
	tb.Helper()
	return testutil.WaitResult(tb, r.ch, "termination event")
}

func TestDialog_Terminate(t *testing.T) {
	t.Parallel()

	t.Run("local finish", func(t *testing.T) {
		t.Parallel()

		env := managedPair(t)
		peer := newWirePeer(t)

		// An unregistered confirmed dialog finishes locally: no BYE is
		// sent and the supplied cause lands on the termination event.
		uac := managedUAC(t, env.elmA, peer, "call-local@example.test")
		rec := newTermRec(uac)
		cause := errors.New("application hangup")
		if err := uac.Terminate(t.Context(), cause); err != nil {
			t.Fatalf("uac.Terminate() error = %v, want nil", err)
		}
		term := rec.term(t)
		if term.Reason != dialog.TerminationExplicit {
			t.Fatalf("termination reason = %v, want %v", term.Reason, dialog.TerminationExplicit)
		}
		if !errors.Is(term.Cause, cause) {
			t.Fatalf("termination cause = %v, want %v", term.Cause, cause)
		}
		if term.Err != nil {
			t.Fatalf("termination Err = %v, want nil", term.Err)
		}

		// A registered early dialog also terminates locally without
		// SIP, and its route retires with the commit.
		invite, _ := newInvite(t)
		res180 := newInviteRes(t, invite, sip.ResponseStatusRinging, "fork-b")
		early, err := dialog.NewUAC(env.elmA, invite, res180)
		if err != nil {
			t.Fatalf("dialog.NewUAC(early) error = %v, want nil", err)
		}
		if err := env.mng.RegisterDialog(early); err != nil {
			t.Fatalf("mng.RegisterDialog(early) error = %v, want nil", err)
		}
		if err := early.Terminate(t.Context(), nil); err != nil {
			t.Fatalf("early.Terminate() error = %v, want nil", err)
		}
		if _, ok := env.mng.LookupDialog(early.ID()); ok {
			t.Fatal("mng.LookupDialog(early) after local finish = (_, true), want (_, false)")
		}

		if msg, ok := peer.tryRead(t); ok {
			t.Fatalf("peer received %T after local finishes, want silence", msg)
		}
	})

	t.Run("shared BYE", func(t *testing.T) {
		t.Parallel()

		env := managedPair(t)
		peer := newWirePeer(t)

		uac := managedUAC(t, env.elmA, peer, "call-shared-bye@example.test")
		if err := env.mng.RegisterDialog(uac); err != nil {
			t.Fatalf("mng.RegisterDialog() error = %v, want nil", err)
		}
		rec := newTermRec(uac)

		// The committed outcome is nil even with a supplied cause, which
		// is recorded on the event instead. Exactly one BYE goes out.
		byeCh := make(chan peerMsg, 1)
		go func() {
			got := peer.recvReq(5 * time.Second)
			if got.err == nil {
				got.err = peer.reply(got.msg.(*sip.Request), got.src)
			}
			byeCh <- got
		}()
		cause := errors.New("application hangup")
		if err := uac.Terminate(t.Context(), cause); err != nil {
			t.Fatalf("uac.Terminate() error = %v, want nil", err)
		}
		got := <-byeCh
		if got.err != nil {
			t.Fatalf("peer BYE handling error = %v, want nil", got.err)
		}
		byeReq := got.msg.(*sip.Request)
		if byeReq.Method != sip.RequestMethodBye {
			t.Fatalf("peer request method = %v, want BYE", byeReq.Method)
		}
		term := rec.term(t)
		if term.Reason != dialog.TerminationLocalBye {
			t.Fatalf("termination reason = %v, want %v", term.Reason, dialog.TerminationLocalBye)
		}
		if !errors.Is(term.Cause, cause) {
			t.Fatalf("termination cause = %v, want %v", term.Cause, cause)
		}

		// A repeated call returns the committed outcome without another
		// exchange; only the shared transaction's own BYE retransmissions
		// may still arrive.
		if err := uac.Terminate(t.Context(), nil); err != nil {
			t.Fatalf("uac.Terminate() again error = %v, want nil", err)
		}
		peer.expectOnlyRetransmits(t, byeReq, 200*time.Millisecond)
	})

	t.Run("waiter timeout", func(t *testing.T) {
		t.Parallel()

		env := managedPair(t)
		peer := newWirePeer(t)

		uac := managedUAC(t, env.elmA, peer, "call-waiter@example.test")
		if err := env.mng.RegisterDialog(uac); err != nil {
			t.Fatalf("mng.RegisterDialog() error = %v, want nil", err)
		}

		// The peer reads the BYE but holds its 200 until released, so
		// the admitted exchange stays in flight past the caller's wait.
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

		ctxT, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()

		termErr := make(chan error, 1)
		go func() { termErr <- uac.Terminate(ctxT, nil) }()

		got := testutil.WaitResult(t, byeCh, "dialog BYE on the wire")
		if got.err != nil {
			t.Fatalf("peer BYE read error = %v, want nil", got.err)
		}
		if req := got.msg.(*sip.Request); req.Method != sip.RequestMethodBye {
			t.Fatalf("peer request method = %v, want BYE", req.Method)
		}
		if err := <-termErr; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("timed out Terminate() error = %v, want %v", err, context.DeadlineExceeded)
		}

		// The exchange survived the timed-out waiter: the committed
		// result is delivered to the next caller.
		close(release)
		if err := uac.Terminate(t.Context(), nil); err != nil {
			t.Fatalf("Terminate() after timeout error = %v, want nil", err)
		}
		peer.expectOnlyRetransmits(t, got.msg.(*sip.Request), 200*time.Millisecond)
	})

	t.Run("canceled caller", func(t *testing.T) {
		t.Parallel()

		env := managedPair(t)
		peer := newWirePeer(t)

		uac := managedUAC(t, env.elmA, peer, "call-canceled@example.test")
		if err := env.mng.RegisterDialog(uac); err != nil {
			t.Fatalf("mng.RegisterDialog() error = %v, want nil", err)
		}

		ctxC, cancel := context.WithCancel(t.Context())
		cancel()

		if err := uac.Terminate(ctxC, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled Terminate() error = %v, want %v", err, context.Canceled)
		}
		if got := uac.View().State; got != dialog.StateConfirmed {
			t.Fatalf("dialog state after canceled caller = %v, want %v (nothing started)", got, dialog.StateConfirmed)
		}
		if msg, ok := peer.tryRead(t); ok {
			t.Fatalf("peer received %T after canceled caller, want silence", msg)
		}

		// Detach the still-live route so the element shutdown drain has
		// nothing left to close on the wire.
		if !env.mng.UnregisterDialog(uac) {
			t.Fatal("mng.UnregisterDialog(uac) = false, want true")
		}
	})

	t.Run("remote BYE wins", func(t *testing.T) {
		t.Parallel()

		env := managedPair(t)
		peer := newWirePeer(t)

		uas := managedUAS(t, env.elmA, env.addrA, peer, "call-racewin@example.test", sip.TimingConfig{}, false)
		if err := env.mng.RegisterDialog(uas); err != nil {
			t.Fatalf("mng.RegisterDialog() error = %v, want nil", err)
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
			t.Fatal("mng.UnregisterDialog(closing route) = true, want false")
		}

		// The remote BYE still wins the terminal commit.
		peer.send(t, wireDiagReq(t, uas.ID(), sip.RequestMethodBye, 43, nil), env.addrB)
		if res := peer.readRes(t, "call-racewin@example.test"); res.Status != sip.ResponseStatusOK {
			t.Fatalf("remote BYE response status = %v, want %v", res.Status, sip.ResponseStatusOK)
		}
		if err := <-termErr; err != nil {
			t.Fatalf("uas.Terminate() error = %v, want nil (committed remote BYE)", err)
		}
		term := rec.term(t)
		if term.Reason != dialog.TerminationRemoteBye {
			t.Fatalf("termination reason = %v, want %v", term.Reason, dialog.TerminationRemoteBye)
		}

		close(release)
	})

	t.Run("UAS gate", func(t *testing.T) {
		t.Parallel()

		t.Run("releases BYE after ACK", func(t *testing.T) {
			t.Parallel()

			env := managedPair(t)
			peer := newWirePeer(t)

			uas := managedUAS(t, env.elmA, env.addrA, peer, "call-gate-ack@example.test", sip.TimingConfig{}, false)
			if err := env.mng.RegisterDialog(uas); err != nil {
				t.Fatalf("mng.RegisterDialog() error = %v, want nil", err)
			}
			rec := newTermRec(uas)

			// The admitted close exchange parks on the acknowledgment
			// gate: no BYE leaves until the matching initial ACK opens it.
			byeCh := make(chan peerMsg, 1)
			go func() {
				got := peer.recvReq(5 * time.Second)
				if got.err == nil {
					got.err = peer.reply(got.msg.(*sip.Request), got.src)
				}
				byeCh <- got
			}()

			termErr := make(chan error, 1)
			go func() { termErr <- uas.Terminate(t.Context(), nil) }()

			if msg, ok := peer.tryRead(t); ok {
				t.Fatalf("peer received %T before the ACK, want the close still gated", msg)
			}

			peer.send(t, wireDiagReq(t, uas.ID(), sip.RequestMethodAck, testInviteSeq, nil), env.addrB)
			testutil.WaitClosed(t, uas.Acknowledged(), "uas.Acknowledged()")

			got := testutil.WaitResult(t, byeCh, "dialog BYE on the wire")
			if got.err != nil {
				t.Fatalf("peer BYE handling error = %v, want nil", got.err)
			}
			if err := <-termErr; err != nil {
				t.Fatalf("uas.Terminate() error = %v, want nil", err)
			}
			term := rec.term(t)
			if term.Reason != dialog.TerminationLocalBye {
				t.Fatalf("termination reason = %v, want %v", term.Reason, dialog.TerminationLocalBye)
			}
			peer.expectOnlyRetransmits(t, got.msg.(*sip.Request), 200*time.Millisecond)
		})

		t.Run("Timer L evidence", func(t *testing.T) {
			t.Parallel()

			env := managedPair(t)
			peer := newWirePeer(t)

			// The bound INVITE transaction expires by normal Timer L
			// (~1.9s at T1=30ms) without an ACK; its drop from the
			// registry marks the expiry evidence, which pre-binds the
			// timeout outcome but still releases the close's BYE.
			uas := managedUAS(t,
				env.elmA, env.addrA, peer,
				"call-gate-timerl@example.test",
				sip.TimingConfig{T1: 30 * time.Millisecond},
				true,
			)
			if err := env.mng.RegisterDialog(uas); err != nil {
				t.Fatalf("mng.RegisterDialog() error = %v, want nil", err)
			}

			rec := newTermRec(uas)
			waitFor(t, "INVITE transaction Timer L expiry", func() bool {
				return srvTxFor(env.elmA, sip.RequestMethodInvite) == nil
			})

			byeCh := make(chan peerMsg, 1)
			go func() {
				got := peer.recvReq(5 * time.Second)
				if got.err == nil {
					got.err = peer.reply(got.msg.(*sip.Request), got.src)
				}
				byeCh <- got
			}()

			err := uas.Terminate(t.Context(), nil)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("uas.Terminate() error = %v, want %v", err, context.DeadlineExceeded)
			}
			if got := <-byeCh; got.err != nil {
				t.Fatalf("peer BYE handling error = %v, want nil", got.err)
			}
			term := rec.term(t)
			if term.Reason != dialog.TerminationTimeout {
				t.Fatalf("termination reason = %v, want %v", term.Reason, dialog.TerminationTimeout)
			}
		})
	})
}

func TestManager_AutoRetire(t *testing.T) {
	t.Parallel()

	env := managedPair(t)
	peer := newWirePeer(t)

	// A remote BYE retires the route while the dialog still gets its
	// 200 through the transaction created at the receiving element.
	uas := managedUAS(t, env.elmA, env.addrA, peer, "call-retire@example.test", sip.TimingConfig{}, false)
	if err := env.mng.RegisterDialog(uas); err != nil {
		t.Fatalf("mng.RegisterDialog() error = %v, want nil", err)
	}

	id := uas.ID()
	peer.send(t, wireDiagReq(t, id, sip.RequestMethodBye, 43, nil), env.addrB)
	if res := peer.readRes(t, "call-retire@example.test"); res.Status != sip.ResponseStatusOK {
		t.Fatalf("BYE response status = %v, want %v", res.Status, sip.ResponseStatusOK)
	}
	testutil.WaitClosed(t, uas.Done(), "uas.Done()")
	if _, ok := env.mng.LookupDialog(id); ok {
		t.Fatal("mng.LookupDialog(terminated) = (_, true), want (_, false): route must retire")
	}

	// Racing detach and terminate calls each settle with one consistent
	// end: the dialog commits exactly once and its entry is gone either
	// way. The peer answers every outbound BYE.
	go peer.serve(3 * time.Second)
	var wg sync.WaitGroup
	races := make([]*dialog.Dialog, 0, 4)
	for i := range 4 {
		dlg := managedUAC(t, env.elmA, peer, fmt.Sprintf("call-race-%d@example.test", i))
		if err := env.mng.RegisterDialog(dlg); err != nil {
			t.Fatalf("mng.RegisterDialog(%d) error = %v, want nil", i, err)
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
				t.Errorf("dlg.Terminate() error = %v, want nil", err)
			}
		}()
	}
	wg.Wait()

	for i, dlg := range races {
		testutil.WaitClosed(t, dlg.Done(), fmt.Sprintf("dialog %d Done()", i))
		if _, ok := env.mng.LookupDialog(dlg.ID()); ok {
			t.Errorf("mng.LookupDialog(dialog %d) after race = (_, true), want (_, false)", i)
		}
		rec := newTermRec(dlg)
		term := rec.term(t)
		switch term.Reason {
		case dialog.TerminationExplicit, dialog.TerminationLocalBye:
		default:
			t.Errorf("dialog %d termination reason = %v, want explicit or local BYE", i, term.Reason)
		}
		if got := rec.count.Load(); got != 1 {
			t.Errorf("dialog %d termination events = %d, want 1", i, got)
		}
	}
}

func TestManager_CloseBarrier(t *testing.T) {
	t.Parallel()

	env := managedPair(t)
	peer := newWirePeer(t)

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
			t.Fatalf("mng.RegisterDialog(%d) error = %v, want nil", i, err)
		}
		dlgs = append(dlgs, d)
	}

	invite, _ := newInvite(t)
	res180 := newInviteRes(t, invite, sip.ResponseStatusRinging, "early-tag")
	early, err := dialog.NewUAC(env.elmA, invite, res180)
	if err != nil {
		t.Fatalf("dialog.NewUAC(early) error = %v, want nil", err)
	}
	if err := env.mng.RegisterDialog(early); err != nil {
		t.Fatalf("mng.RegisterDialog(early) error = %v, want nil", err)
	}
	dlgs = append(dlgs, early)

	// A lifecycle subscriber parked inside its callback cannot hold
	// back forced teardown or route retirement.
	block := make(chan struct{})
	dlgs[0].BindTerminatedHandler(func(dialog.Termination) { <-block })

	if err := env.mng.Close(); err != nil {
		t.Fatalf("mng.Close() error = %v, want nil", err)
	}
	for i, dlg := range dlgs {
		testutil.WaitClosed(t, dlg.Done(), fmt.Sprintf("dialog %d Done()", i))
		if _, ok := env.mng.LookupDialog(dlg.ID()); ok {
			t.Errorf("mng.LookupDialog(dialog %d) after Close = (_, true), want (_, false)", i)
		}
	}
	close(block)
	for i, dlg := range dlgs {
		rec := newTermRec(dlg)
		term := rec.term(t)
		if term.Reason != dialog.TerminationManagerClosed {
			t.Errorf("dialog %d termination reason = %v, want %v", i, term.Reason, dialog.TerminationManagerClosed)
		}
	}

	// Forced close sent nothing: no new BYE, CANCEL, or final response
	// reaches the peer.
	if msg, ok := peer.tryRead(t); ok {
		t.Fatalf("peer received %T after Close, want wire silence", msg)
	}

	// Admission is sealed but the close is idempotent and the elements
	// stay usable: a foreign request still falls through and gets the
	// element's own rejection.
	fresh := managedUAC(t, env.elmA, peer, "call-fresh@example.test")
	if err := env.mng.RegisterDialog(fresh); !errors.Is(err, dialog.ErrManagerClosed) {
		t.Fatalf("mng.RegisterDialog() after Close error = %v, want %v", err, dialog.ErrManagerClosed)
	}
	if err := env.mng.Close(); err != nil {
		t.Fatalf("mng.Close() again error = %v, want nil", err)
	}
	peer.send(t, wireDiagReq(t, fresh.ID(), sip.RequestMethodBye, 43, nil), env.addrB)
	if res := peer.readRes(t, "call-fresh@example.test"); res.Status != sip.ResponseStatusServiceUnavailable {
		t.Fatalf("foreign BYE status after Close = %v, want %v (elements stay usable)",
			res.Status,
			sip.ResponseStatusServiceUnavailable,
		)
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
			t.Fatalf("mng2.RegisterDialog(%d) error = %v, want nil", i, err)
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
			t.Errorf("mng2.LookupDialog(dialog %d) after race = (_, true), want (_, false)", i)
		}

		select {
		case <-dlg.Done():
			rec := newTermRec(dlg)
			if term := rec.term(t); term.Reason != dialog.TerminationManagerClosed {
				t.Errorf("dialog %d termination reason = %v, want %v", i, term.Reason, dialog.TerminationManagerClosed)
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

// recvCallReq returns the first inbound peer request carrying callID,
// skipping requests for other calls — the drain may interleave several
// dialogs' BYE retransmissions with the awaited first send.
func recvCallReq(tb testing.TB, peer *wirePeer, callID string) peerMsg {
	tb.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for {
		got := peer.recvReq(time.Until(deadline))
		if got.err != nil {
			tb.Fatalf("peer request read error = %v, want a %s request", got.err, callID)
		}
		req := got.msg.(*sip.Request)
		if cid, ok := req.Headers.CallID(); ok && string(cid) == callID {
			return got
		}
	}
}

// collectCallReqs drains the peer's request queue for dur and returns the
// first request seen per Call-ID; later arrivals of the same exchange
// are lawful same-transaction retransmissions and are folded away.
func collectCallReqs(tb testing.TB, peer *wirePeer, dur time.Duration) map[string]peerMsg {
	tb.Helper()

	byCall := make(map[string]peerMsg)
	deadline := time.Now().Add(dur)
	for {
		got := peer.recvReq(time.Until(deadline))
		if got.err != nil {
			return byCall
		}
		req := got.msg.(*sip.Request)
		cid, _ := req.Headers.CallID()
		if _, seen := byCall[string(cid)]; !seen {
			byCall[string(cid)] = got
		}
	}
}

// expectDrainQuiet drains the peer's queues for dur: the only lawful
// inbound requests are retransmissions of the first sends listed —
// anything else fails the test.
func expectDrainQuiet(tb testing.TB, peer *wirePeer, firsts []*sip.Request, dur time.Duration) {
	tb.Helper()

	tmr := time.NewTimer(dur)
	defer tmr.Stop()

	for {
		select {
		case got := <-peer.reqCh:
			req := got.msg.(*sip.Request)
			if !slices.ContainsFunc(firsts, func(first *sip.Request) bool {
				return sameReq(req, first)
			}) {
				tb.Fatalf("peer received %v after shutdown, want only known BYE retransmissions", req.Method)
			}
		case got := <-peer.resCh:
			tb.Fatalf("peer received response %v after shutdown, want silence", got.msg.(*sip.Response).Status)
		case <-tmr.C:
			return
		}
	}
}

func TestManager_Shutdown(t *testing.T) {
	t.Parallel()

	t.Run("graceful drain", func(t *testing.T) {
		t.Parallel()

		env := managedPair(t)
		peer := newWirePeer(t)

		// Five registered routes cover every drain path: two confirmed
		// UAC dialogs whose shared BYEs go out at once (one crossed by a
		// remote BYE mid-drain), two confirmed UAS dialogs gated on the
		// initial-ACK evidence (one released by a matching ACK, one by
		// normal Timer L expiry of its bound INVITE transaction), and an
		// early branch that must end locally with no wire traffic.
		uac := managedUAC(t, env.elmA, peer, "call-drain-uac@example.test")
		uasAck := managedUAS(t,
			env.elmA, env.addrA, peer,
			"call-drain-uas@example.test",
			sip.TimingConfig{},
			false,
		)
		uasTmr := managedUAS(t,
			env.elmA, env.addrA, peer,
			"call-drain-timerl@example.test",
			sip.TimingConfig{T1: 30 * time.Millisecond},
			true,
		)
		crossed := managedUAC(t, env.elmA, peer, "call-drain-cross@example.test")
		invite, _ := newInvite(t)

		early, err := dialog.NewUAC(env.elmA, invite, newInviteRes(t, invite, sip.ResponseStatusRinging, "early-tag"))
		if err != nil {
			t.Fatalf("dialog.NewUAC(early) error = %v, want nil", err)
		}

		for i, d := range []*dialog.Dialog{uac, uasAck, uasTmr, crossed, early} {
			if err := env.mng.RegisterDialog(d); err != nil {
				t.Fatalf("mng.RegisterDialog(%d) error = %v, want nil", i, err)
			}
		}

		recUAC := newTermRec(uac)
		recUASAck := newTermRec(uasAck)
		recUASTmr := newTermRec(uasTmr)
		recCross := newTermRec(crossed)
		recEarly := newTermRec(early)

		shutErr := make(chan error, 1)
		go func() { shutErr <- env.mng.Shutdown(t.Context()) }()

		// The early branch ends locally: its route retires with the
		// commit and no BYE, CANCEL, or INVITE response reaches the peer.
		testutil.WaitClosed(t, early.Done(), "early.Done()")
		if term := recEarly.term(t); term.Reason != dialog.TerminationManagerClosed {
			t.Fatalf("early termination reason = %v, want %v", term.Reason, dialog.TerminationManagerClosed)
		}

		// The two confirmed UAC routes send their shared BYEs at once;
		// the peer holds both final responses until told.
		byes := make(map[string]peerMsg)
		waitFor(t, "two outbound BYEs", func() bool {
			for {
				got := peer.next(peer.reqCh, 10*time.Millisecond)
				if got.err != nil {
					break
				}

				req := got.msg.(*sip.Request)
				cid, _ := req.Headers.CallID()
				if _, seen := byes[string(cid)]; !seen {
					byes[string(cid)] = got
				}
			}

			_, ok1 := byes["call-drain-uac@example.test"]
			_, ok2 := byes["call-drain-cross@example.test"]
			return ok1 && ok2
		})

		byeUAC := byes["call-drain-uac@example.test"]
		byeCross := byes["call-drain-cross@example.test"]

		// A window of silence for the gated UAS gate and the retired
		// early route: the held UAC exchanges may retransmit, but the
		// unacknowledged UAS dialog must not BYE before its ACK, and the
		// early branch sends nothing at all.
		for callID := range collectCallReqs(t, peer, 250*time.Millisecond) {
			switch callID {
			case "call-drain-uas@example.test":
				t.Fatal("unacknowledged UAS route sent BYE before its gate opened")
			case testCallID:
				t.Fatal("early route sent a request during shutdown, want a local finish")
			}
		}

		// Registration admission is sealed while the drain runs; the
		// rejected dialog is still usable on its own.
		fresh := managedUAC(t, env.elmA, peer, "call-drain-late@example.test")
		if err := env.mng.RegisterDialog(fresh); !errors.Is(err, dialog.ErrManagerClosed) {
			t.Fatalf("mng.RegisterDialog() during drain error = %v, want %v", err, dialog.ErrManagerClosed)
		}
		if err := fresh.Terminate(t.Context(), nil); err != nil {
			t.Fatalf("fresh.Terminate() error = %v, want nil", err)
		}

		// Confirmed routes keep serving inbound requests during the
		// drain: a crossed remote BYE is answered statefully and wins the
		// terminal commit over the in-flight local exchange.
		peer.send(t, wireDiagReq(t, crossed.ID(), sip.RequestMethodBye, testInviteSeq+1, nil), env.addrB)
		if res := peer.readRes(t, "call-drain-cross@example.test"); res.Status != sip.ResponseStatusOK {
			t.Fatalf("crossed BYE response status = %v, want %v", res.Status, sip.ResponseStatusOK)
		}
		testutil.WaitClosed(t, crossed.Done(), "crossed.Done()")
		if term := recCross.term(t); term.Reason != dialog.TerminationRemoteBye {
			t.Fatalf("crossed termination reason = %v, want %v", term.Reason, dialog.TerminationRemoteBye)
		}
		// Release the stranded BYE answer so its client transaction
		// settles instead of timing out.
		if err := peer.reply(byeCross.msg.(*sip.Request), byeCross.src); err != nil {
			t.Fatalf("peer reply error = %v, want nil", err)
		}

		// Normal Timer L expiry of the bound INVITE transaction opens the
		// second UAS gate; its deferred BYE goes out and is answered.
		waitFor(t, "INVITE transaction Timer L expiry", func() bool {
			return srvTxFor(env.elmA, sip.RequestMethodInvite) == nil
		})
		got := recvCallReq(t, peer, "call-drain-timerl@example.test")
		byeTmr := got.msg.(*sip.Request)
		if err := peer.reply(byeTmr, got.src); err != nil {
			t.Fatalf("peer reply error = %v, want nil", err)
		}
		testutil.WaitClosed(t, uasTmr.Done(), "uasTmr.Done()")
		if term := recUASTmr.term(t); term.Reason != dialog.TerminationTimeout {
			t.Fatalf("Timer L UAS termination reason = %v, want %v", term.Reason, dialog.TerminationTimeout)
		}

		// A matching initial ACK opens the first UAS gate the same way.
		peer.send(t, wireDiagReq(t, uasAck.ID(), sip.RequestMethodAck, testInviteSeq, nil), env.addrB)
		testutil.WaitClosed(t, uasAck.Acknowledged(), "uasAck.Acknowledged()")
		got = recvCallReq(t, peer, "call-drain-uas@example.test")
		if err := peer.reply(got.msg.(*sip.Request), got.src); err != nil {
			t.Fatalf("peer reply error = %v, want nil", err)
		}

		// Releasing the last held answer lets the drain settle.
		if err := peer.reply(byeUAC.msg.(*sip.Request), byeUAC.src); err != nil {
			t.Fatalf("peer reply error = %v, want nil", err)
		}
		if err := <-shutErr; err != nil {
			t.Fatalf("mng.Shutdown() error = %v, want nil", err)
		}

		for name, dlg := range map[string]*dialog.Dialog{
			"uac":     uac,
			"uasAck":  uasAck,
			"uasTmr":  uasTmr,
			"crossed": crossed,
			"early":   early,
		} {
			testutil.WaitClosed(t, dlg.Done(), name+".Done()")
			if _, ok := env.mng.LookupDialog(dlg.ID()); ok {
				t.Errorf("mng.LookupDialog(%s) after drain = (_, true), want (_, false)", name)
			}
		}
		for name, term := range map[string]dialog.Termination{
			"uac":    recUAC.term(t),
			"uasAck": recUASAck.term(t),
		} {
			if term.Reason != dialog.TerminationLocalBye {
				t.Errorf("%s termination reason = %v, want %v", name, term.Reason, dialog.TerminationLocalBye)
			}
		}

		// Repeated Shutdown and a following forced Close are no-ops that
		// send nothing: every BYE exchange already absorbed its 200.
		if err := env.mng.Shutdown(t.Context()); err != nil {
			t.Fatalf("mng.Shutdown() again error = %v, want nil", err)
		}
		if err := env.mng.Close(); err != nil {
			t.Fatalf("mng.Close() after drain error = %v, want nil", err)
		}
		expectDrainQuiet(t, peer, []*sip.Request{
			byeUAC.msg.(*sip.Request),
			byeCross.msg.(*sip.Request),
			byeTmr,
			got.msg.(*sip.Request),
		}, 300*time.Millisecond)
	})

	t.Run("deadline forces finish", func(t *testing.T) {
		t.Parallel()

		env := managedPair(t)
		peer := newWirePeer(t)

		// A confirmed UAC whose BYE answer the peer holds past the
		// deadline, and a confirmed UAS whose gate never opens.
		uac := managedUAC(t, env.elmA, peer, "call-hold-uac@example.test")
		uasHeld := managedUAS(t, env.elmA, env.addrA, peer, "call-hold-uas@example.test", sip.TimingConfig{}, false)
		for i, d := range []*dialog.Dialog{uac, uasHeld} {
			if err := env.mng.RegisterDialog(d); err != nil {
				t.Fatalf("mng.RegisterDialog(%d) error = %v, want nil", i, err)
			}
		}
		recUAC := newTermRec(uac)
		recHeld := newTermRec(uasHeld)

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

		ctxD, cancel := context.WithTimeout(t.Context(), 600*time.Millisecond)
		defer cancel()
		shutErr := make(chan error, 1)
		go func() { shutErr <- env.mng.Shutdown(ctxD) }()

		// The UAC BYE went out; the held answer and the never-open UAS
		// gate outlast the caller budget, so the drain finishes both
		// routes locally and cancels the pending wire work.
		got := testutil.WaitResult(t, byeCh, "dialog BYE on the wire")
		if got.err != nil {
			t.Fatalf("peer BYE read error = %v, want nil", got.err)
		}
		if err := <-shutErr; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("mng.Shutdown() error = %v, want %v", err, context.DeadlineExceeded)
		}

		for name, dlg := range map[string]*dialog.Dialog{"uac": uac, "uasHeld": uasHeld} {
			testutil.WaitClosed(t, dlg.Done(), name+".Done()")
			if _, ok := env.mng.LookupDialog(dlg.ID()); ok {
				t.Errorf("mng.LookupDialog(%s) after forced drain = (_, true), want (_, false)", name)
			}
		}
		for name, term := range map[string]dialog.Termination{
			"uac":     recUAC.term(t),
			"uasHeld": recHeld.term(t),
		} {
			if term.Reason != dialog.TerminationManagerClosed {
				t.Errorf("%s termination reason = %v, want %v", name, term.Reason, dialog.TerminationManagerClosed)
			}
		}

		// The gated UAS never sent a premature BYE; only the stranded
		// UAC exchange's own retransmissions remain lawful until the
		// held answer frees it.
		close(release)
		if _, ok := collectCallReqs(t, peer, 300*time.Millisecond)["call-hold-uas@example.test"]; ok {
			t.Fatal("unacknowledged UAS route sent a BYE during the forced drain")
		}

		// Repeated Shutdown reports the settled drain; Close sends
		// nothing either way.
		if err := env.mng.Shutdown(t.Context()); err != nil {
			t.Fatalf("mng.Shutdown() again error = %v, want nil", err)
		}
		if err := env.mng.Close(); err != nil {
			t.Fatalf("mng.Close() after forced drain error = %v, want nil", err)
		}
		expectDrainQuiet(t, peer, []*sip.Request{got.msg.(*sip.Request)}, 200*time.Millisecond)
	})

	t.Run("racing close", func(t *testing.T) {
		t.Parallel()

		env := managedPair(t)
		peer := newWirePeer(t)

		uac := managedUAC(t, env.elmA, peer, "call-race-close@example.test")
		if err := env.mng.RegisterDialog(uac); err != nil {
			t.Fatalf("mng.RegisterDialog() error = %v, want nil", err)
		}
		rec := newTermRec(uac)

		// Graceful drain and forced close race on one barrier: whichever
		// claims the entry owns its end, but the peer never answers, so
		// the forced finish always wins the commit either way.
		barrier := make(chan struct{})
		var wg sync.WaitGroup
		shutErr := make(chan error, 1)
		wg.Go(func() {
			<-barrier
			shutErr <- env.mng.Shutdown(t.Context())
		})
		wg.Go(func() {
			<-barrier
			_ = env.mng.Close()
		})
		close(barrier)
		wg.Wait()

		if err := <-shutErr; err != nil {
			t.Fatalf("mng.Shutdown() error = %v, want nil", err)
		}
		testutil.WaitClosed(t, uac.Done(), "uac.Done()")
		if _, ok := env.mng.LookupDialog(uac.ID()); ok {
			t.Fatal("mng.LookupDialog() after the race = (_, true), want (_, false)")
		}
		if term := rec.term(t); term.Reason != dialog.TerminationManagerClosed {
			t.Fatalf("termination reason = %v, want %v", term.Reason, dialog.TerminationManagerClosed)
		}

		// At most the one admitted BYE exchange may have escaped before
		// the forced finish canceled the wire work.
		for callID := range collectCallReqs(t, peer, 300*time.Millisecond) {
			if callID != "call-race-close@example.test" {
				t.Fatalf("peer saw a request for %s during the race, want only the uac call", callID)
			}
		}
	})

	t.Run("empty", func(t *testing.T) {
		t.Parallel()

		mng := &dialog.Manager{}
		if err := mng.Shutdown(t.Context()); err != nil {
			t.Fatalf("mng.Shutdown() on an empty manager error = %v, want nil", err)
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

// rollbackStubSrvTransp is a minimal [sip.ServerTransport] for a
// transaction that never sends responses in this test.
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
		tb.Fatalf("dialog.NewUAS() error = %v, want nil", err)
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
		tb.Fatalf("elm.RegisterServerTransaction() error = %v, want nil", err)
	}
	if err := tx.Start(tb.Context()); err != nil {
		tb.Fatalf("tx.Start() error = %v, want nil", err)
	}
	tb.Cleanup(func() {
		_ = tx.Terminate(context.WithoutCancel(tb.Context()), errors.Error("test done"))
	})
	return dlg, btx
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
	go func() { regRes <- mng.RegisterDialog(dlg) }()

	// The registration is suspended inside the ACK bind; closing the
	// manager must finish independently of it.
	testutil.WaitClosed(t, btx.entered, "registration to reach the ACK bind")
	if err := mng.Close(); err != nil {
		t.Fatalf("mng.Close() error = %v, want nil", err)
	}
	btx.open()

	if err := testutil.WaitResult(t, regRes, "RegisterDialog result"); !errors.Is(err, dialog.ErrManagerClosed) {
		t.Fatalf("mng.RegisterDialog() error = %v, want %v", err, dialog.ErrManagerClosed)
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
	if err := mng2.RegisterDialog(dlg); err != nil {
		t.Fatalf("mng2.RegisterDialog() error = %v, want nil", err)
	}
	if got, ok := mng2.LookupDialog(dlg.ID()); !ok || got != dlg {
		t.Fatalf("mng2.LookupDialog() = %v, %v, want the registered dialog, true", got, ok)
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
	go func() { regRes <- mng.RegisterDialog(dlg) }()
	testutil.WaitClosed(t, btx.entered, "registration to reach the ACK bind")

	// The tentative lease is not a registration: managed sends still
	// report invalid state and a local terminate completes without
	// entering the BYE gate.
	if _, err := dlg.Request(t.Context(), sip.RequestMethodOptions); !errors.Is(err, dialog.ErrInvalidState) {
		t.Fatalf("dlg.Request() error = %v, want %v", err, dialog.ErrInvalidState)
	}
	termRes := make(chan error, 1)
	go func() { termRes <- dlg.Terminate(t.Context(), nil) }()
	if err := testutil.WaitResult(t, termRes, "Terminate result"); err != nil {
		t.Fatalf("dlg.Terminate() error = %v, want nil", err)
	}

	btx.open()
	if err := testutil.WaitResult(t, regRes, "RegisterDialog result"); !errors.Is(err, dialog.ErrInvalidRegistration) {
		t.Fatalf("mng.RegisterDialog() error = %v, want %v", err, dialog.ErrInvalidRegistration)
	}
	if got := btx.unbinds.Load(); got != 1 {
		t.Fatalf("ACK watcher unbind calls = %d, want 1", got)
	}
	if _, ok := mng.LookupDialog(dlg.ID()); ok {
		t.Fatal("mng.LookupDialog() = (_, true), want the route never visible")
	}
}
