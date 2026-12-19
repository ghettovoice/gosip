package sip_test

import (
	"context"
	"encoding/json"
	"net/netip"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ghettovoice/timeutil"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/sip"
)

func TestInviteServerTransaction_Start_TimerContext(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		localAddr := netip.MustParseAddrPort("11.11.11.11:5070")
		remoteAddr := netip.MustParseAddrPort("55.55.55.55:5060")
		tp := newPrxStubTransp()
		timing := sip.TimingConfig{Time100: 2 * time.Millisecond}
		req := newInInviteReq(t, "UDP", sip.MagicCookie+".timer-context", localAddr, remoteAddr)
		tx, err := sip.NewInviteServerTransaction(req, tp, sip.ServerTransactionOptions{Timing: timing})
		if err != nil {
			t.Fatalf("NewInviteServerTransaction() error = %v, want nil", err)
		}
		registerTxCleanup(t, tx)

		if err := tx.Start(context.WithValue(t.Context(), testCtxKey{}, "timer")); err != nil {
			t.Fatalf("InviteServerTransaction.Start() error = %v, want nil", err)
		}
		time.Sleep(timing.Time100 + time.Millisecond)
		assertPropagationCtx(t,
			testutil.WaitResult(t, tp.sendResCalls, "timer response send context").ctx,
			tx, tp, "timer",
		)
		if err := tx.Terminate(t.Context(), nil); err != nil {
			t.Fatalf("InviteServerTransaction.Terminate() error = %v, want nil", err)
		}
	})
}

func TestInviteServerTransaction_BindAckHandler_ReplayContext(t *testing.T) {
	t.Parallel()

	locAddr := netip.MustParseAddrPort("11.11.11.11:5070")
	rmtAddr := netip.MustParseAddrPort("55.55.55.55:5060")
	tp := newPrxStubTransp()
	req := newInInviteReq(t, "UDP", "legacy-ack-context", locAddr, rmtAddr)
	tx, err := sip.NewInviteServerTransaction(req, tp)
	if err != nil {
		t.Fatalf("NewInviteServerTransaction() error = %v, want nil", err)
	}
	registerTxCleanup(t, tx)

	if err := tx.Start(t.Context()); err != nil {
		t.Fatalf("InviteServerTransaction.Start() error = %v, want nil", err)
	}

	res := newInRes(t, req, sip.ResponseStatusOK)
	resCtx := context.WithValue(t.Context(), testCtxKey{}, "response")
	if err := tx.SendResponse(resCtx, res); err != nil {
		t.Fatalf("InviteServerTransaction.SendResponse() error = %v, want nil", err)
	}
	assertPropagationCtx(t,
		testutil.WaitResult(t, tp.sendResCalls, "response send context").ctx,
		tx, tp, "response",
	)

	ackCtx := context.WithValue(t.Context(), testCtxKey{}, "ack")
	if err := tx.RecvRequest(ackCtx, newInAckReq(t, req, res)); err != nil {
		t.Fatalf("InviteServerTransaction.RecvRequest(ACK) error = %v, want nil", err)
	}
	ackCtxs := make(chan context.Context, 1)
	tx.BindAckHandler(sip.InboundRequestHandlerFunc(func(ctx context.Context, _ *sip.RequestEnvelope) {
		ackCtxs <- ctx
	}))
	assertPropagationCtx(t,
		testutil.WaitResult(t, ackCtxs, "ACK callback context"),
		tx, tp, "ack",
	)
	if err := tx.Terminate(t.Context(), nil); err != nil {
		t.Fatalf("InviteServerTransaction.Terminate() error = %v, want nil", err)
	}
}

func TestInviteServerTransaction_AutoTrying(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		remote := netip.MustParseAddrPort("55.55.55.55:5060")
		local := netip.MustParseAddrPort("33.33.33.33:5060")
		tp := newStubSrvTransp(false)
		req := newInInviteReq(t, "UDP", sip.MagicCookie+".auto-trying", local, remote)
		tx, err := sip.NewInviteServerTransaction(req, tp)
		if err != nil {
			t.Fatalf("NewInviteServerTransaction() error = %v, want nil", err)
		}
		startSrvTx(t, tx)

		call := tp.waitSendRes(t)
		if call.res.Status() != sip.ResponseStatusTrying {
			t.Fatalf("unexpected auto response status: got %v, want %v", call.res.Status(), sip.ResponseStatusTrying)
		}

		ctx := t.Context()
		if err := tx.Respond(ctx, sip.ResponseStatusRinging); err != nil {
			t.Fatalf("InviteServerTransaction.Respond(ctx, 180, nil) error = %v, want nil", err)
		}

		call = tp.waitSendRes(t)
		if call.res.Status() != sip.ResponseStatusRinging {
			t.Fatalf("unexpected ringing status: got %v, want %v", call.res.Status(), sip.ResponseStatusRinging)
		}

		tp.ensureNoSendRes(t)

		if got, want := tx.State(), sip.TransactionStateProceeding; got != want {
			t.Fatalf("InviteServerTransaction.State() = %q, want %q", got, want)
		}
	})
}

func TestInviteServerTransaction_CompletedTimedOut(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var timing sip.TimingConfig
		remote := netip.MustParseAddrPort("55.55.55.55:5060")
		local := netip.MustParseAddrPort("33.33.33.33:5060")
		tp := newStubSrvTransp(false)
		req := newInInviteReq(t, "UDP", sip.MagicCookie+".timed-out", local, remote)
		tx, err := sip.NewInviteServerTransaction(req, tp, sip.ServerTransactionOptions{Timing: timing})
		if err != nil {
			t.Fatalf("NewInviteServerTransaction() error = %v, want nil", err)
		}
		startSrvTx(t, tx)

		ctx := t.Context()
		if err := tx.Respond(ctx, sip.ResponseStatusBusyHere); err != nil {
			t.Fatalf("InviteServerTransaction.Respond(ctx, 486, nil) error = %v, want nil", err)
		}

		call := tp.waitSendRes(t)
		if call.res.Status() != sip.ResponseStatusBusyHere {
			t.Fatalf("final response mismatch: got %v, want %v", call.res.Status(), sip.ResponseStatusBusyHere)
		}

		if got, want := tx.State(), sip.TransactionStateCompleted; got != want {
			t.Fatalf("InviteServerTransaction.State() = %q, want %q", got, want)
		}

		errCh := make(chan error, 1)
		tx.BindErrorHandler(sip.ErrorHandlerFunc(func(ctx context.Context, err error) {
			select {
			case errCh <- err:
			default:
			}
		}))

		deadline := time.NewTimer(timing.TimeH() + timing.TimeG())
		defer deadline.Stop()

		for i := range 10 {
			select {
			case call := <-tp.sendResChan():
				if call.res.Status() != sip.ResponseStatusBusyHere {
					t.Fatalf("resend response mismatch: got %v, want %v", call.res.Status(), sip.ResponseStatusBusyHere)
				}
			case <-deadline.C:
				t.Fatalf("expected 10 retransmits before timer H, got %d", i)
			}
		}

		waitForTxState(t, tx, sip.TransactionStateTerminated, timing.TimeH()+2*timing.TimeG())

		select {
		case err := <-errCh:
			if !errors.Is(err, sip.ErrTransactionTimedOut) {
				t.Fatalf("transport error mismatch: got %v, want %v", err, sip.ErrTransactionTimedOut)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("expected transport error callback")
		}

		tp.ensureNoSendRes(t)
	})
}

func TestInviteServerTransaction_Confirmed(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var timing sip.TimingConfig
		remote := netip.MustParseAddrPort("55.55.55.55:5060")
		local := netip.MustParseAddrPort("33.33.33.33:5060")
		tp := newStubSrvTransp(false)
		req := newInInviteReq(t, "UDP", sip.MagicCookie+".confirmed", local, remote)
		tx, err := sip.NewInviteServerTransaction(req, tp, sip.ServerTransactionOptions{Timing: timing})
		if err != nil {
			t.Fatalf("NewInviteServerTransaction() error = %v, want nil", err)
		}
		startSrvTx(t, tx)

		// send 486 final response -> transition to completed
		ctx := t.Context()
		if err := tx.Respond(ctx, sip.ResponseStatusBusyHere); err != nil {
			t.Fatalf("InviteServerTransaction.Respond(ctx, 486, nil) error = %v, want nil", err)
		}

		call := tp.waitSendRes(t)
		if call.res.Status() != sip.ResponseStatusBusyHere {
			t.Fatalf("final response mismatch: got %v, want %v", call.res.Status(), sip.ResponseStatusBusyHere)
		}

		if got, want := tx.State(), sip.TransactionStateCompleted; got != want {
			t.Fatalf("InviteServerTransaction.State() = %q, want %q", got, want)
		}

		// resend 486 final response on INVITE retransmit
		if err := tx.RecvRequest(ctx, req); err != nil {
			t.Fatalf("InviteServerTransaction.RecvRequest(ctx, INVITE) error = %v, want nil", err)
		}

		call = tp.waitSendRes(t)
		if call.res.Status() != sip.ResponseStatusBusyHere {
			t.Fatalf("resend response mismatch: got %v, want %v", call.res.Status(), sip.ResponseStatusBusyHere)
		}

		// resend 486 final response on timer G
		// select used cause timer G can already fired first time (usually when tests running with -race flag)
		select {
		case call := <-tp.sendResChan():
			if call.res.Status() != sip.ResponseStatusBusyHere {
				t.Fatalf("resend response mismatch: got %v, want %v", call.res.Status(), sip.ResponseStatusBusyHere)
			}
		default:
			call := tp.waitSendRes(t)
			if call.res.Status() != sip.ResponseStatusBusyHere {
				t.Fatalf("resend response mismatch: got %v, want %v", call.res.Status(), sip.ResponseStatusBusyHere)
			}
		}

		// receive ACK -> transition to confirmed
		ack := newInAckReq(t, req, tx.LastResponse())
		if err := tx.RecvRequest(ctx, ack); err != nil {
			t.Fatalf("InviteServerTransaction.RecvRequest(ctx, ACK) error = %v, want nil", err)
		}

		switch state := tx.State(); state {
		case sip.TransactionStateConfirmed:
			// expected path when timer I hasn't fired yet
		case sip.TransactionStateTerminated:
			// reliable transports set timer I to 0, so transaction may terminate immediately
		default:
			t.Fatalf("InviteServerTransaction.State() = %q, want %q or %q", state, sip.TransactionStateConfirmed, sip.TransactionStateTerminated)
		}

		// no-op on INVITE, ACK retransmits
		if err := tx.RecvRequest(ctx, req); err != nil {
			t.Fatalf("InviteServerTransaction.RecvRequest(ctx, INVITE) error = %v, want nil", err)
		}

		if err := tx.RecvRequest(ctx, ack); err != nil {
			t.Fatalf("InviteServerTransaction.RecvRequest(ctx, ACK) error = %v, want nil", err)
		}

		waitForTxState(t, tx, sip.TransactionStateTerminated, timing.TimeI()+100*time.Millisecond)

		tp.ensureNoSendRes(t)
	})
}

func TestInviteServerTransaction_ConfirmedRelTransp(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		remote := netip.MustParseAddrPort("55.55.55.55:5060")
		local := netip.MustParseAddrPort("33.33.33.33:5060")
		tp := newStubSrvTransp(true)
		req := newInInviteReq(t, "TCP", sip.MagicCookie+".confirmed", local, remote)
		tx, err := sip.NewInviteServerTransaction(req, tp)
		if err != nil {
			t.Fatalf("NewInviteServerTransaction() error = %v, want nil", err)
		}
		startSrvTx(t, tx)

		// send 486 final response -> transition to completed
		ctx := t.Context()
		if err := tx.Respond(ctx, sip.ResponseStatusBusyHere); err != nil {
			t.Fatalf("InviteServerTransaction.Respond(ctx, 486, nil) error = %v, want nil", err)
		}

		call := tp.waitSendRes(t)
		if call.res.Status() != sip.ResponseStatusBusyHere {
			t.Fatalf("final response mismatch: got %v, want %v", call.res.Status(), sip.ResponseStatusBusyHere)
		}

		if got, want := tx.State(), sip.TransactionStateCompleted; got != want {
			t.Fatalf("InviteServerTransaction.State() = %q, want %q", got, want)
		}

		// resend 486 final response on INVITE retransmit
		if err := tx.RecvRequest(ctx, req); err != nil {
			t.Fatalf("InviteServerTransaction.RecvRequest(ctx, INVITE) error = %v, want nil", err)
		}

		call = tp.waitSendRes(t)
		if call.res.Status() != sip.ResponseStatusBusyHere {
			t.Fatalf("resend response mismatch: got %v, want %v", call.res.Status(), sip.ResponseStatusBusyHere)
		}

		// timer G not started for reliable transport
		tp.ensureNoSendRes(t)

		// receive ACK -> transition to confirmed
		ack := newInAckReq(t, req, tx.LastResponse())
		if err := tx.RecvRequest(ctx, ack); err != nil {
			t.Fatalf("InviteServerTransaction.RecvRequest(ctx, ACK) error = %v, want nil", err)
		}

		// For reliable transport timer I fires with 0 delay (goroutine), so the transaction
		// may already be in terminated state by the time we read it. Accept both states.
		waitForTxState(t, tx, sip.TransactionStateTerminated, 100*time.Millisecond)
		tp.ensureNoSendRes(t)
	})
}

func TestInviteServerTransaction_Accepted(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var timing sip.TimingConfig
		remote := netip.MustParseAddrPort("55.55.55.55:5060")
		local := netip.MustParseAddrPort("33.33.33.33:5060")
		tp := newStubSrvTransp(false)
		req := newInInviteReq(t, "UDP", sip.MagicCookie+".accepted", local, remote)
		tx, err := sip.NewInviteServerTransaction(req, tp, sip.ServerTransactionOptions{Timing: timing})
		if err != nil {
			t.Fatalf("NewInviteServerTransaction(INVITE, tp, opts) error = %v, want nil", err)
		}
		startSrvTx(t, tx)

		// send 200 final response -> transition to accepted
		ctx := t.Context()
		if err := tx.Respond(ctx, sip.ResponseStatusOK); err != nil {
			t.Fatalf("InviteServerTransaction.Respond(ctx, 200, nil) error = %v, want nil", err)
		}

		call := tp.waitSendRes(t)
		if call.res.Status() != sip.ResponseStatusOK {
			t.Fatalf("final response mismatch: got %v, want %v", call.res.Status(), sip.ResponseStatusOK)
		}

		if got, want := tx.State(), sip.TransactionStateAccepted; got != want {
			t.Fatalf("InviteServerTransaction.State() = %q, want %q", got, want)
		}

		// no-op on INVITE retransmit
		if err := tx.RecvRequest(ctx, req); err != nil {
			t.Fatalf("InviteServerTransaction.RecvRequest(ctx, INVITE) error = %v, want nil", err)
		}

		tp.ensureNoSendRes(t)

		// resend 2xx from TU
		if err := tx.Respond(ctx, sip.ResponseStatusOK); err != nil {
			t.Fatalf("InviteServerTransaction.Respond(ctx, 200, nil) error = %v, want nil", err)
		}

		call = tp.waitSendRes(t)
		if call.res.Status() != sip.ResponseStatusOK {
			t.Fatalf("resend response mismatch: got %v, want %v", call.res.Status(), sip.ResponseStatusOK)
		}

		// RFC3261 2xx ACK does not match transaction
		if err := tx.RecvRequest(ctx, newInAckReq(t, req, tx.LastResponse())); err == nil {
			t.Fatal("InviteServerTransaction.RecvRequest(ctx, ACK) error = nil, want error")
		}

		waitForTxState(t, tx, sip.TransactionStateTerminated, timing.TimeL()+100*time.Millisecond)
		tp.ensureNoSendRes(t)
	})
}

func TestInviteServerTransaction_AcceptedRFC2543(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var timing sip.TimingConfig
		remote := netip.MustParseAddrPort("55.55.55.55:5060")
		local := netip.MustParseAddrPort("33.33.33.33:5060")
		tp := newStubSrvTransp(false)
		req := newInInviteReq(t, "UDP", "rfc2543.accepted", local, remote)
		tx, err := sip.NewInviteServerTransaction(req, tp, sip.ServerTransactionOptions{Timing: timing})
		if err != nil {
			t.Fatalf("NewInviteServerTransaction(INVITE, tp, opts) error = %v, want nil", err)
		}
		startSrvTx(t, tx)

		// send 200 final response -> transition to accepted
		ctx := t.Context()
		if err := tx.Respond(ctx, sip.ResponseStatusOK); err != nil {
			t.Fatalf("InviteServerTransaction.Respond(ctx, 200, nil) error = %v, want nil", err)
		}

		call := tp.waitSendRes(t)
		if call.res.Status() != sip.ResponseStatusOK {
			t.Fatalf("final response mismatch: got %v, want %v", call.res.Status(), sip.ResponseStatusOK)
		}

		if got, want := tx.State(), sip.TransactionStateAccepted; got != want {
			t.Fatalf("InviteServerTransaction.State() = %q, want %q", got, want)
		}

		// no-op on INVITE retransmit
		if err := tx.RecvRequest(ctx, req); err != nil {
			t.Fatalf("InviteServerTransaction.RecvRequest(ctx, INVITE) error = %v, want nil", err)
		}

		tp.ensureNoSendRes(t)

		// resend 2xx from TU
		if err := tx.Respond(ctx, sip.ResponseStatusOK); err != nil {
			t.Fatalf("InviteServerTransaction.Respond(ctx, 200, nil) error = %v, want nil", err)
		}

		call = tp.waitSendRes(t)
		if call.res.Status() != sip.ResponseStatusOK {
			t.Fatalf("resend response mismatch: got %v, want %v", call.res.Status(), sip.ResponseStatusOK)
		}

		ackCh := make(chan *sip.RequestEnvelope, 1)
		tx.BindAckHandler(sip.InboundRequestHandlerFunc(func(ctx context.Context, ack *sip.RequestEnvelope) {
			select {
			case ackCh <- ack:
			default:
			}
		}))

		// RFC3261 2xx ACK must match transaction
		if err := tx.RecvRequest(ctx, newInAckReq(t, req, tx.LastResponse())); err != nil {
			t.Fatalf("InviteServerTransaction.RecvRequest(ctx, ACK) error = %v, want nil", err)
		}

		select {
		case ack := <-ackCh:
			if ack.Method() != sip.RequestMethodAck {
				t.Fatalf("ACK method mismatch: got %v, want %v", ack.Method(), sip.RequestMethodAck)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("expected ACK callback")
		}

		waitForTxState(t, tx, sip.TransactionStateTerminated, timing.TimeL()+100*time.Millisecond)
		tp.ensureNoSendRes(t)
	})
}

func TestInviteServerTransaction_AcceptedTranspErr(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var timing sip.TimingConfig
		remote := netip.MustParseAddrPort("55.55.55.55:5060")
		local := netip.MustParseAddrPort("33.33.33.33:5060")
		tp := newStubSrvTransp(false)
		sendErr := errors.New("transport test error")
		tp.setSendResHook(func(_ sendResCall, idx int) error {
			if idx >= 1 {
				return sendErr
			}
			return nil
		})
		req := newInInviteReq(t, "UDP", sip.MagicCookie+".accepted-transp-err", local, remote)
		tx, err := sip.NewInviteServerTransaction(req, tp, sip.ServerTransactionOptions{Timing: timing})
		if err != nil {
			t.Fatalf("NewInviteServerTransaction(INVITE, tp, opts) error = %v, want nil", err)
		}
		startSrvTx(t, tx)

		ctx := t.Context()
		if err := tx.Respond(ctx, sip.ResponseStatusOK); err != nil {
			t.Fatalf("InviteServerTransaction.Respond(ctx, 200, nil) error = %v, want nil", err)
		}

		call := tp.waitSendRes(t)
		if call.res.Status() != sip.ResponseStatusOK {
			t.Fatalf("final response mismatch: got %v, want %v", call.res.Status(), sip.ResponseStatusOK)
		}

		if got, want := tx.State(), sip.TransactionStateAccepted; got != want {
			t.Fatalf("InviteServerTransaction.State() = %q, want %q", got, want)
		}

		errCh := make(chan error, 1)
		tx.BindErrorHandler(sip.ErrorHandlerFunc(func(ctx context.Context, err error) {
			select {
			case errCh <- err:
			default:
			}
		}))

		if err := tx.Respond(ctx, sip.ResponseStatusOK); err != nil {
			t.Fatalf("InviteServerTransaction.Respond(ctx, 200, nil) error = %v, want nil", err)
		}

		select {
		case err := <-errCh:
			if !errors.Is(err, sendErr) {
				t.Fatalf("transport error mismatch: got %v, want %v", err, sendErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("expected transport error callback")
		}

		if got, want := tx.State(), sip.TransactionStateAccepted; got != want {
			t.Fatalf("InviteServerTransaction.State() = %q, want %q", got, want)
		}

		waitForTxState(t, tx, sip.TransactionStateTerminated, timing.TimeL()+100*time.Millisecond)
		tp.ensureNoSendRes(t)
	})
}

func TestInviteServerTransaction_RoundTripSnapshot(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var timing sip.TimingConfig
		remote := netip.MustParseAddrPort("55.55.55.55:5060")
		local := netip.MustParseAddrPort("33.33.33.33:5060")
		origTP := newStubSrvTransp(false)
		req := newInInviteReq(t, "UDP", sip.MagicCookie+".snapshot", local, remote)
		tx, err := sip.NewInviteServerTransaction(req, origTP, sip.ServerTransactionOptions{Timing: timing})
		if err != nil {
			t.Fatalf("NewInviteServerTransaction(INVITE, tp, opts) error = %v, want nil", err)
		}
		startSrvTx(t, tx)

		ctx := t.Context()
		if err := tx.Respond(ctx, sip.ResponseStatusBusyHere); err != nil {
			t.Fatalf("InviteServerTransaction.Respond(ctx, 486, nil) error = %v, want nil", err)
		}

		snap := mustSrvTxSnap(t, tx)
		if snap == nil {
			t.Fatal("mustSrvTxSnap(t, tx) = nil, want snapshot")
		}

		call := origTP.waitSendRes(t)
		if call.res.Status() == sip.ResponseStatusTrying {
			call = origTP.waitSendRes(t)
		}

		if call.res.Status() != sip.ResponseStatusBusyHere {
			t.Fatalf("final response mismatch: got %v, want %v", call.res.Status(), sip.ResponseStatusBusyHere)
		}

		restoredTP := newStubSrvTransp(origTP.reliable)
		restored, err := sip.RestoreInviteServerTransaction(snap, restoredTP, sip.ServerTransactionOptions{Timing: timing})
		if err != nil {
			t.Fatalf("RestoreInviteServerTransaction(snap, tp, opts) error = %v, want nil", err)
		}

		startSrvTx(t, restored)

		if got, want := restored.State(), sip.TransactionStateCompleted; got != want {
			t.Fatalf("InviteServerTransaction.State() on restored = %q, want %q", got, want)
		}

		if got, want := restored.Key(), tx.Key(); got != want {
			t.Fatalf("InviteServerTransaction.Key() on restored = %v, want %v", got, want)
		}

		if res := restored.LastResponse(); res.Status() != sip.ResponseStatusBusyHere {
			t.Fatalf("restored InviteServerTransaction.LastResponse().Status() = %v, want %v", res.Status(), sip.ResponseStatusBusyHere)
		}

		retransmit := restoredTP.waitSendRes(t)
		if retransmit.res.Status() != sip.ResponseStatusBusyHere {
			t.Fatalf("timer G resend mismatch: got %v, want %v", retransmit.res.Status(), sip.ResponseStatusBusyHere)
		}

		waitForTxState(t, restored, sip.TransactionStateTerminated, timing.TimeH()+200*time.Millisecond)
	})
}

func TestInviteServerTransaction_Terminate_FromProceeding(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		remote := netip.MustParseAddrPort("55.55.55.55:5060")
		local := netip.MustParseAddrPort("33.33.33.33:5060")
		tp := newStubSrvTransp(false)
		req := newInInviteReq(t, "UDP", sip.MagicCookie+".terminate-proceeding", local, remote)
		tx, err := sip.NewInviteServerTransaction(req, tp)
		if err != nil {
			t.Fatalf("NewInviteServerTransaction() error = %v, want nil", err)
		}
		startSrvTx(t, tx)

		tp.drainSendRess()

		if got := tx.State(); got != sip.TransactionStateProceeding {
			t.Fatalf("State() = %q, want %q", got, sip.TransactionStateProceeding)
		}

		stateCh := make(chan sip.TransactionState, 1)
		tx.BindStateHandler(sip.TransactionStateHandlerFunc(func(_ context.Context, _, to sip.TransactionState) {
			if to == sip.TransactionStateTerminated {
				stateCh <- to
			}
		}))

		ctx := t.Context()
		if err := tx.Terminate(ctx, errors.New("test error")); err != nil {
			t.Fatalf("InviteServerTransaction.Terminate() error = %v, want nil", err)
		}

		select {
		case <-stateCh:
		case <-time.After(5 * time.Second):
			t.Fatal("BindStateHandler callback timeout")
		}

		if got := tx.State(); got != sip.TransactionStateTerminated {
			t.Fatalf("InviteServerTransaction.State() = %q, want %q", got, sip.TransactionStateTerminated)
		}

		tp.ensureNoSendRes(t)
	})
}

func TestInviteServerTransaction_Terminate_FromAccepted(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		remote := netip.MustParseAddrPort("55.55.55.55:5060")
		local := netip.MustParseAddrPort("33.33.33.33:5060")
		tp := newStubSrvTransp(false)
		req := newInInviteReq(t, "UDP", sip.MagicCookie+".terminate-accepted", local, remote)
		tx, err := sip.NewInviteServerTransaction(req, tp)
		if err != nil {
			t.Fatalf("NewInviteServerTransaction() error = %v, want nil", err)
		}
		startSrvTx(t, tx)

		ctx := t.Context()
		if err := tx.Respond(ctx, sip.ResponseStatusOK); err != nil {
			t.Fatalf("InviteServerTransaction.Respond(ctx, 200, nil) error = %v, want nil", err)
		}

		tp.drainSendRess()

		if got := tx.State(); got != sip.TransactionStateAccepted {
			t.Fatalf("InviteServerTransaction.State() = %q, want %q", got, sip.TransactionStateAccepted)
		}

		if err := tx.Terminate(ctx, errors.New("test error")); err != nil {
			t.Fatalf("InviteServerTransaction.Terminate() error = %v, want nil", err)
		}

		if got := tx.State(); got != sip.TransactionStateTerminated {
			t.Fatalf("InviteServerTransaction.State() = %q, want %q", got, sip.TransactionStateTerminated)
		}

		tp.ensureNoSendRes(t)
	})
}

func TestInviteServerTransaction_Terminate_FromCompleted(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		remote := netip.MustParseAddrPort("55.55.55.55:5060")
		local := netip.MustParseAddrPort("33.33.33.33:5060")
		tp := newStubSrvTransp(false)
		req := newInInviteReq(t, "UDP", sip.MagicCookie+".terminate-completed", local, remote)
		tx, err := sip.NewInviteServerTransaction(req, tp)
		if err != nil {
			t.Fatalf("NewInviteServerTransaction() error = %v, want nil", err)
		}
		startSrvTx(t, tx)

		ctx := t.Context()
		if err := tx.Respond(ctx, sip.ResponseStatusBusyHere); err != nil {
			t.Fatalf("InviteServerTransaction.Respond(ctx, 486, nil) error = %v, want nil", err)
		}

		tp.drainSendRess()

		if got := tx.State(); got != sip.TransactionStateCompleted {
			t.Fatalf("InviteServerTransaction.State() = %q, want %q", got, sip.TransactionStateCompleted)
		}

		if err := tx.Terminate(ctx, errors.New("test error")); err != nil {
			t.Fatalf("InviteServerTransaction.Terminate() error = %v, want nil", err)
		}

		if got := tx.State(); got != sip.TransactionStateTerminated {
			t.Fatalf("InviteServerTransaction.State() = %q, want %q", got, sip.TransactionStateTerminated)
		}

		tp.ensureNoSendRes(t)
	})
}

func TestInviteServerTransaction_Terminate_FromConfirmed(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		remote := netip.MustParseAddrPort("55.55.55.55:5060")
		local := netip.MustParseAddrPort("33.33.33.33:5060")
		tp := newStubSrvTransp(false)
		req := newInInviteReq(t, "UDP", sip.MagicCookie+".terminate-confirmed", local, remote)
		tx, err := sip.NewInviteServerTransaction(req, tp)
		if err != nil {
			t.Fatalf("NewInviteServerTransaction() error = %v, want nil", err)
		}
		startSrvTx(t, tx)

		ctx := t.Context()
		if err := tx.Respond(ctx, sip.ResponseStatusBusyHere); err != nil {
			t.Fatalf("InviteServerTransaction.Respond(ctx, 486, nil) error = %v, want nil", err)
		}

		tp.drainSendRess()

		ack := newInAckReq(t, req, tx.LastResponse())
		if err := tx.RecvRequest(ctx, ack); err != nil {
			t.Fatalf("InviteServerTransaction.RecvRequest(ACK) error = %v, want nil", err)
		}

		if got := tx.State(); got != sip.TransactionStateConfirmed {
			t.Fatalf("InviteServerTransaction.State() = %q, want %q", got, sip.TransactionStateConfirmed)
		}

		if err := tx.Terminate(ctx, errors.New("test error")); err != nil {
			t.Fatalf("InviteServerTransaction.Terminate() error = %v, want nil", err)
		}

		if got := tx.State(); got != sip.TransactionStateTerminated {
			t.Fatalf("InviteServerTransaction.State() = %q, want %q", got, sip.TransactionStateTerminated)
		}

		tp.ensureNoSendRes(t)
	})
}

func TestInviteServerTransaction_Terminate_Idempotent(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		remote := netip.MustParseAddrPort("55.55.55.55:5060")
		local := netip.MustParseAddrPort("33.33.33.33:5060")
		tp := newStubSrvTransp(false)
		req := newInInviteReq(t, "UDP", sip.MagicCookie+".terminate-idempotent", local, remote)

		tx, err := sip.NewInviteServerTransaction(req, tp)
		if err != nil {
			t.Fatalf("NewInviteServerTransaction() error = %v, want nil", err)
		}
		startSrvTx(t, tx)

		tp.drainSendRess()

		ctx := t.Context()

		if err := tx.Terminate(ctx, errors.New("test error")); err != nil {
			t.Fatalf("InviteServerTransaction.Terminate() error = %v, want nil", err)
		}

		if err := tx.Terminate(ctx, errors.New("test error")); err != nil {
			t.Fatalf("InviteServerTransaction.Terminate() error = %v, want nil", err)
		}

		if got := tx.State(); got != sip.TransactionStateTerminated {
			t.Fatalf("InviteServerTransaction.State() = %q, want %q", got, sip.TransactionStateTerminated)
		}
	})
}

func TestInviteServerTransaction_SendResponse_BeforeStart(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		remote := netip.MustParseAddrPort("55.55.55.55:5060")
		local := netip.MustParseAddrPort("11.11.11.11:5070")
		tp := newStubSrvTransp(false)
		req := newInInviteReq(t, "UDP", sip.MagicCookie+".respond-before-start", local, remote)
		tx, err := sip.NewInviteServerTransaction(req, tp)
		if err != nil {
			t.Fatalf("NewInviteServerTransaction() error = %v, want nil", err)
		}

		res := newInRes(t, req, sip.ResponseStatusTrying)
		if err := tx.SendResponse(ctx, res); !errors.Is(err, sip.ErrTransactionActionNotAllowed) {
			t.Fatalf("InviteServerTransaction.SendResponse() error = %v, want %v", err, sip.ErrTransactionActionNotAllowed)
		}
		if err := tx.Respond(ctx, sip.ResponseStatusRinging); !errors.Is(err, sip.ErrTransactionActionNotAllowed) {
			t.Fatalf("InviteServerTransaction.Respond() error = %v, want %v", err, sip.ErrTransactionActionNotAllowed)
		}
		tp.ensureNoSendRes(t)

		startSrvTx(t, tx)
		if err := tx.SendResponse(ctx, newInRes(t, req, sip.ResponseStatusRinging)); err != nil {
			t.Fatalf("InviteServerTransaction.SendResponse() error = %v, want nil", err)
		}
		if call := tp.waitSendRes(t); call.res.Status() != sip.ResponseStatusRinging {
			t.Fatalf("sent response status = %v, want %v", call.res.Status(), sip.ResponseStatusRinging)
		}
	})
}

func TestInviteServerTransaction_RecvRequest_WaitsForStart(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		remote := netip.MustParseAddrPort("55.55.55.55:5060")
		local := netip.MustParseAddrPort("11.11.11.11:5070")
		tp := newStubSrvTransp(false)
		req := newInInviteReq(t, "UDP", sip.MagicCookie+".prepared-recv", local, remote)
		tx, err := sip.NewInviteServerTransaction(req, tp)
		if err != nil {
			t.Fatalf("NewInviteServerTransaction() error = %v, want nil", err)
		}

		otherReq := newInInviteReq(t, "UDP", sip.MagicCookie+".prepared-other", local, remote)
		if err := tx.RecvRequest(ctx, otherReq); !errors.Is(err, sip.ErrMessageNotMatched) {
			t.Fatalf("InviteServerTransaction.RecvRequest(unmatched) error = %v, want %v", err, sip.ErrMessageNotMatched)
		}

		errCh := make(chan error, 1)
		go func() { errCh <- tx.RecvRequest(ctx, req.Clone().(*sip.RequestEnvelope)) }()

		time.Sleep(100 * time.Millisecond)
		select {
		case err := <-errCh:
			t.Fatalf("InviteServerTransaction.RecvRequest() = %v before Start, want blocked", err)
		default:
		}

		startSrvTx(t, tx)
		if err := <-errCh; err != nil {
			t.Fatalf("InviteServerTransaction.RecvRequest() error = %v, want nil", err)
		}
	})
}

func TestRestoreInviteServerTransaction_ExpiredTimerH(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var timing sip.TimingConfig
		ctx := t.Context()
		remote := netip.MustParseAddrPort("55.55.55.55:5060")
		local := netip.MustParseAddrPort("11.11.11.11:5070")
		tp := newStubSrvTransp(false)
		req := newInInviteReq(t, "UDP", sip.MagicCookie+".restore-timer-h", local, remote)
		tx, err := sip.NewInviteServerTransaction(req, tp)
		if err != nil {
			t.Fatalf("NewInviteServerTransaction() error = %v, want nil", err)
		}
		startSrvTx(t, tx)

		if err := tx.SendResponse(ctx, newInRes(t, req, sip.ResponseStatusBusyHere)); err != nil {
			t.Fatalf("InviteServerTransaction.SendResponse(486) error = %v, want nil", err)
		}
		tp.waitSendRes(t)
		if got := tx.State(); got != sip.TransactionStateCompleted {
			t.Fatalf("InviteServerTransaction.State() = %q, want %q", got, sip.TransactionStateCompleted)
		}

		snap := mustSrvTxSnap(t, tx)
		if snap == nil || snap.TimerG == nil || snap.TimerH == nil {
			t.Fatalf("mustSrvTxSnap(t, tx) = %+v, want running timers G and H", snap)
		}

		time.Sleep(timing.TimeH() + 100*time.Millisecond)

		restoredTP := newStubSrvTransp(false)
		restored, err := sip.RestoreInviteServerTransaction(snap, restoredTP)
		if err != nil {
			t.Fatalf("RestoreInviteServerTransaction() error = %v, want nil", err)
		}
		if got := restored.State(); got != sip.TransactionStateCompleted {
			t.Fatalf("InviteServerTransaction.State() on restored = %q, want %q", got, sip.TransactionStateCompleted)
		}

		time.Sleep(timing.TimeH())
		restoredTP.ensureNoSendRes(t)

		startSrvTx(t, restored)

		restoredTP.ensureNoSendRes(t)
		waitForTxState(t, restored, sip.TransactionStateTerminated, 100*time.Millisecond)
	})
}

func TestRestoreInviteServerTransaction_InvalidSnapshot(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		remote := netip.MustParseAddrPort("55.55.55.55:5060")
		local := netip.MustParseAddrPort("11.11.11.11:5070")
		tp := newStubSrvTransp(false)
		req := newInInviteReq(t, "UDP", sip.MagicCookie+".restore-invalid-srv", local, remote)
		tx, err := sip.NewInviteServerTransaction(req, tp)
		if err != nil {
			t.Fatalf("NewInviteServerTransaction() error = %v, want nil", err)
		}
		startSrvTx(t, tx)

		base := mustSrvTxSnap(t, tx)
		if base == nil {
			t.Fatal("mustSrvTxSnap(t, tx) = nil, want snapshot")
		}

		tests := []struct {
			name   string
			mutate func(snap *sip.ServerTransactionSnapshot)
		}{
			{
				"type mismatch",
				func(snap *sip.ServerTransactionSnapshot) {
					snap.Type = sip.TransactionTypeServerNonInvite
				},
			},
			{
				"invalid state",
				func(snap *sip.ServerTransactionSnapshot) {
					snap.State = 0
				},
			},
			{
				"wrong state for type",
				func(snap *sip.ServerTransactionSnapshot) {
					snap.State = sip.TransactionStateCalling
				},
			},
			{
				"key mismatch",
				func(snap *sip.ServerTransactionSnapshot) {
					snap.Key.Branch = "z9hG4bK.other"
				},
			},
			{
				"foreign active timer",
				func(snap *sip.ServerTransactionSnapshot) {
					snap.TimerJ = snap.Timer1xx
				},
			},
			{
				"malformed stopped foreign timer",
				func(snap *sip.ServerTransactionSnapshot) {
					snap.TimerJ = &timeutil.TimerSnapshot{State: timeutil.TimerStateStopped}
				},
			},
			{
				"active timer in wrong state",
				func(snap *sip.ServerTransactionSnapshot) {
					snap.State = sip.TransactionStateAccepted
					snap.LastResponse = newInRes(t, snap.Request, sip.ResponseStatusOK)
				},
			},
		}

		for _, tt := range tests {
			snap := *base
			tt.mutate(&snap)

			restoredTP := newStubSrvTransp(false)
			if _, err := sip.RestoreInviteServerTransaction(&snap, restoredTP); err == nil {
				t.Fatalf("RestoreInviteServerTransaction(%s) error = nil, want error", tt.name)
			}
			restoredTP.ensureNoSendRes(t)
		}
	})
}

func TestInviteServerTransaction_SendResponse_ProvisionalSuppressesTimer100(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		remote := netip.MustParseAddrPort("55.55.55.55:5060")
		local := netip.MustParseAddrPort("11.11.11.11:5070")
		tp := newStubSrvTransp(false)
		req := newInInviteReq(t, "UDP", sip.MagicCookie+".provisional-1xx", local, remote)
		tx, err := sip.NewInviteServerTransaction(req, tp)
		if err != nil {
			t.Fatalf("NewInviteServerTransaction() error = %v, want nil", err)
		}

		recvCh := make(chan error, 1)
		go func() { recvCh <- tx.RecvRequest(ctx, req.Clone().(*sip.RequestEnvelope)) }()

		time.Sleep(100 * time.Millisecond)
		select {
		case err := <-recvCh:
			t.Fatalf("InviteServerTransaction.RecvRequest() = %v before Start, want blocked", err)
		default:
		}

		startSrvTx(t, tx)
		if err := <-recvCh; err != nil {
			t.Fatalf("InviteServerTransaction.RecvRequest() error = %v, want nil", err)
		}

		if err := tx.SendResponse(ctx, newInRes(t, req, sip.ResponseStatusRinging)); err != nil {
			t.Fatalf("InviteServerTransaction.SendResponse(180) error = %v, want nil", err)
		}
		if call := tp.waitSendRes(t); call.res.Status() != sip.ResponseStatusRinging {
			t.Fatalf("sent response status = %v, want %v", call.res.Status(), sip.ResponseStatusRinging)
		}
		if snap := mustSrvTxSnap(t, tx); snap.Timer1xx != nil {
			t.Fatalf("snapshot Timer1xx = %+v after provisional response, want nil", snap.Timer1xx)
		}

		time.Sleep(10 * time.Second)
		tp.ensureNoSendRes(t)
	})
}

func TestInviteServerTransaction_ReplaysLastSuccessfulProvisional(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		tp := newStubSrvTransp(false)
		sendErr := errors.New("transport test error")
		failed := false
		tp.setSendResHook(func(call sendResCall, _ int) error {
			if call.res.Status() == sip.ResponseStatusSessionProgress && !failed {
				failed = true
				return sendErr
			}
			return nil
		})
		req := newInInviteReq(t, "UDP", sip.MagicCookie+".replay-provisional",
			netip.MustParseAddrPort("11.11.11.11:5070"), netip.MustParseAddrPort("55.55.55.55:5060"))
		tx, err := sip.NewInviteServerTransaction(req, tp)
		if err != nil {
			t.Fatalf("NewInviteServerTransaction() error = %v, want nil", err)
		}
		registerTxCleanup(t, tx)
		startSrvTx(t, tx)

		if err := tx.Respond(ctx, sip.ResponseStatusRinging); err != nil {
			t.Fatalf("InviteServerTransaction.Respond(180) error = %v, want nil", err)
		}
		if got := tp.waitSendRes(t).res.Status(); got != sip.ResponseStatusRinging {
			t.Fatalf("first response status = %v, want 180", got)
		}
		errCh := make(chan error, 1)
		tx.BindErrorHandler(sip.ErrorHandlerFunc(func(_ context.Context, err error) { errCh <- errors.Wrap(err) }))
		if err := tx.Respond(ctx, sip.ResponseStatusSessionProgress); err != nil {
			t.Fatalf("InviteServerTransaction.Respond(183) error = %v, want nil", err)
		}
		if got := testutil.WaitResult(t, errCh, "provisional transport error"); !errors.Is(got, sendErr) {
			t.Fatalf("transport error = %v, want %v", got, sendErr)
		}
		if err := tx.RecvRequest(ctx, tx.Request()); err != nil {
			t.Fatalf("InviteServerTransaction.RecvRequest(duplicate INVITE) error = %v, want nil", err)
		}
		if got := tp.waitSendRes(t).res.Status(); got != sip.ResponseStatusRinging {
			t.Fatalf("response to duplicate INVITE = %v, want 180", got)
		}
	})
}

func TestInviteServerTransaction_SnapshotNotifications(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var timing sip.TimingConfig
		ctx := t.Context()
		remote := netip.MustParseAddrPort("55.55.55.55:5060")
		local := netip.MustParseAddrPort("33.33.33.33:5060")
		tp := newStubSrvTransp(false)
		req := newInInviteReq(t, "UDP", sip.MagicCookie+".snap-ntf", local, remote)
		tx, err := sip.NewInviteServerTransaction(req, tp, sip.ServerTransactionOptions{Timing: timing})
		if err != nil {
			t.Fatalf("NewInviteServerTransaction() error = %v, want nil", err)
		}

		rec := &srvTxSnapRecorder{}

		// reentrant Snapshot/Started calls from a handler must not deadlock
		var snapErr error
		var startedFlag bool
		tx.BindSnapshotHandler(sip.ServerTransactionSnapshotHandlerFunc(func(hdlrCtx context.Context, snap *sip.ServerTransactionSnapshot) {
			rec.handler()(hdlrCtx, snap)
			_, snapErr = tx.Snapshot()
			startedFlag = tx.Started()
		}))

		if got := rec.len(); got != 0 {
			t.Fatalf("snapshot notifications before Start = %d, want 0", got)
		}

		// respond before the 1xx timer can send an automatic 100 Trying
		startSrvTx(t, tx)

		if got := rec.len(); got != 1 {
			t.Fatalf("snapshot notifications after Start = %d, want 1", got)
		}
		if snapErr != nil {
			t.Fatalf("reentrant InviteServerTransaction.Snapshot() error = %v, want nil", snapErr)
		}
		if !startedFlag {
			t.Fatal("reentrant InviteServerTransaction.Started() = false, want true")
		}
		if ev := rec.at(0); ev.State != sip.TransactionStateProceeding ||
			ev.Timer1xx == nil || ev.LastResponse != nil {
			t.Fatalf("first snapshot = %+v, want Proceeding with timer 1xx", ev)
		}

		if err := tx.Respond(ctx, sip.ResponseStatusBusyHere); err != nil {
			t.Fatalf("InviteServerTransaction.Respond(ctx, 486) error = %v, want nil", err)
		}
		if got := rec.len(); got != 2 {
			t.Fatalf("snapshot notifications after 486 = %d, want 2", got)
		}
		if ev := rec.at(1); ev.State != sip.TransactionStateCompleted ||
			ev.LastResponse == nil || ev.LastResponse.Status() != sip.ResponseStatusBusyHere ||
			ev.TimerG == nil || ev.TimerH == nil || ev.Timer1xx != nil {
			t.Fatalf("second snapshot = %+v, want Completed with 486 and timers G/H", ev)
		}
		tp.drainSendRess()

		if err := tx.RecvRequest(ctx, newInAckReq(t, req, tx.LastResponse())); err != nil {
			t.Fatalf("InviteServerTransaction.RecvRequest(ctx, ACK) error = %v, want nil", err)
		}
		if got := rec.len(); got != 3 {
			t.Fatalf("snapshot notifications after ACK = %d, want 3", got)
		}
		if ev := rec.at(2); ev.State != sip.TransactionStateConfirmed ||
			ev.TimerI == nil || ev.TimerG != nil || ev.TimerH != nil {
			t.Fatalf("third snapshot = %+v, want Confirmed with timer I", ev)
		}

		waitForTxState(t, tx, sip.TransactionStateTerminated, timing.TimeI()+200*time.Millisecond)
		if got := rec.len(); got != 4 {
			t.Fatalf("snapshot notifications after timer I = %d, want 4", got)
		}
		if ev := rec.at(3); ev.State != sip.TransactionStateTerminated ||
			ev.TimerG != nil || ev.TimerH != nil || ev.TimerI != nil || ev.Timer1xx != nil {
			t.Fatalf("terminal snapshot = %+v, want Terminated with all timers cleaned", ev)
		}

		// every published snapshot must be restorable
		for i := range rec.len() {
			if _, err := sip.RestoreInviteServerTransaction(rec.at(i), newStubSrvTransp(false)); err != nil {
				t.Fatalf("RestoreInviteServerTransaction(snapshot[%d]) error = %v, want nil", i, err)
			}
		}
	})
}

func TestInviteServerTransaction_SnapshotNotification_TimerG(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var timing sip.TimingConfig
		ctx := t.Context()
		remote := netip.MustParseAddrPort("55.55.55.55:5060")
		local := netip.MustParseAddrPort("33.33.33.33:5060")
		tp := newStubSrvTransp(false)
		req := newInInviteReq(t, "UDP", sip.MagicCookie+".snap-tmr-g", local, remote)
		tx, err := sip.NewInviteServerTransaction(req, tp, sip.ServerTransactionOptions{Timing: timing})
		if err != nil {
			t.Fatalf("NewInviteServerTransaction() error = %v, want nil", err)
		}
		startSrvTx(t, tx)

		if err := tx.Respond(ctx, sip.ResponseStatusBusyHere); err != nil {
			t.Fatalf("InviteServerTransaction.Respond(ctx, 486) error = %v, want nil", err)
		}
		tp.drainSendRess()

		rec := &srvTxSnapRecorder{}
		tx.BindSnapshotHandler(rec.handler())

		time.Sleep(timing.TimeG() + 10*time.Millisecond)
		if call := tp.waitSendRes(t); call.res.Status() != sip.ResponseStatusBusyHere {
			t.Fatalf("timer G resend status = %v, want %v", call.res.Status(), sip.ResponseStatusBusyHere)
		}

		if got := rec.len(); got != 1 {
			t.Fatalf("snapshot notifications after timer G = %d, want 1", got)
		}
		ev := rec.at(0)
		if ev.State != sip.TransactionStateCompleted {
			t.Fatalf("snapshot state after timer G = %q, want %q", ev.State, sip.TransactionStateCompleted)
		}
		if ev.TimerG == nil || ev.TimerG.State != timeutil.TimerStateRunning ||
			ev.TimerG.Duration != 2*timing.TimeG() {
			t.Fatalf("snapshot TimerG = %+v, want running with duration %v", ev.TimerG, 2*timing.TimeG())
		}
	})
}

func TestInviteServerTransaction_SnapshotHandler_CloneIsolation(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		remote := netip.MustParseAddrPort("55.55.55.55:5060")
		local := netip.MustParseAddrPort("33.33.33.33:5060")
		tp := newStubSrvTransp(false)
		req := newInInviteReq(t, "UDP", sip.MagicCookie+".snap-iso", local, remote)
		tx, err := sip.NewInviteServerTransaction(req, tp)
		if err != nil {
			t.Fatalf("NewInviteServerTransaction() error = %v, want nil", err)
		}

		// observer 1 mutates every notification it receives: state, timers,
		// and nested request/response messages
		tx.BindSnapshotHandler(sip.ServerTransactionSnapshotHandlerFunc(func(_ context.Context, snap *sip.ServerTransactionSnapshot) {
			snap.State = sip.TransactionStateTerminated
			if snap.Timer1xx != nil {
				snap.Timer1xx.State = timeutil.TimerStateStopped
				snap.Timer1xx.Duration = 0
			}
			if snap.TimerG != nil {
				snap.TimerG.State = timeutil.TimerStateStopped
				snap.TimerG.Duration = 0
			}
			snap.Request.WithMessage(func(r *sip.Request) {
				r.Method = sip.RequestMethodAck
				r.Headers.Delete("Call-ID")
			})
			if snap.LastResponse != nil {
				snap.LastResponse.WithMessage(func(r *sip.Response) {
					r.Status = sip.ResponseStatusOK
				})
			}
		}))
		second := &srvTxSnapRecorder{}
		tx.BindSnapshotHandler(second.handler())

		startSrvTx(t, tx)
		if err := tx.Respond(ctx, sip.ResponseStatusBusyHere); err != nil {
			t.Fatalf("InviteServerTransaction.Respond(ctx, 486) error = %v, want nil", err)
		}
		tp.drainSendRess()

		if got := second.len(); got != 2 {
			t.Fatalf("observer 2 notifications = %d, want 2", got)
		}
		if ev := second.at(0); ev.State != sip.TransactionStateProceeding ||
			ev.Timer1xx == nil || ev.Timer1xx.State != timeutil.TimerStateRunning ||
			ev.Request.Method() != sip.RequestMethodInvite {
			t.Fatalf("observer 2 snapshot[0] = %+v, want Proceeding with running timer 1xx and INVITE request", ev)
		}
		if ev := second.at(1); ev.State != sip.TransactionStateCompleted ||
			ev.LastResponse == nil || ev.LastResponse.Status() != sip.ResponseStatusBusyHere ||
			ev.TimerG == nil || ev.TimerG.State != timeutil.TimerStateRunning {
			t.Fatalf("observer 2 snapshot[1] = %+v, want Completed with 486 and running timer G", ev)
		}

		// the stored stable snapshot must not be affected either
		stable := mustSrvTxSnap(t, tx)
		if stable.State != sip.TransactionStateCompleted ||
			stable.LastResponse == nil || stable.LastResponse.Status() != sip.ResponseStatusBusyHere ||
			stable.Request.Method() != sip.RequestMethodInvite {
			t.Fatalf("stored snapshot = %+v, want Completed with 486 and INVITE request", stable)
		}
	})
}

func TestInviteServerTransaction_SnapshotHandler_Unbind(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		remote := netip.MustParseAddrPort("55.55.55.55:5060")
		local := netip.MustParseAddrPort("33.33.33.33:5060")
		tp := newStubSrvTransp(false)
		req := newInInviteReq(t, "UDP", sip.MagicCookie+".snap-unbind", local, remote)
		tx, err := sip.NewInviteServerTransaction(req, tp)
		if err != nil {
			t.Fatalf("NewInviteServerTransaction() error = %v, want nil", err)
		}

		// nil handler returns a no-op unbind
		tx.BindSnapshotHandler(nil)()

		first := &srvTxSnapRecorder{}
		unbindFirst := tx.BindSnapshotHandler(first.handler())

		startSrvTx(t, tx)

		// late binding receives future publications only (no replay)
		late := &srvTxSnapRecorder{}
		unbindLate := tx.BindSnapshotHandler(late.handler())
		if got := late.len(); got != 0 {
			t.Fatalf("late-bound notifications = %d, want 0", got)
		}

		if err := tx.Respond(ctx, sip.ResponseStatusBusyHere); err != nil {
			t.Fatalf("InviteServerTransaction.Respond(ctx, 486) error = %v, want nil", err)
		}
		if got := first.len(); got != 2 {
			t.Fatalf("observer 1 notifications = %d, want 2", got)
		}
		if got := late.len(); got != 1 {
			t.Fatalf("late-bound notifications = %d, want 1", got)
		}

		// unbind is idempotent
		unbindLate()
		unbindLate()
		if err := tx.Terminate(ctx, errors.ErrorWrap("test cleanup")); err != nil {
			t.Fatalf("InviteServerTransaction.Terminate() error = %v, want nil", err)
		}
		if got := late.len(); got != 1 {
			t.Fatalf("unbound notifications = %d, want 1", got)
		}
		if got := first.len(); got != 3 {
			t.Fatalf("observer 1 notifications = %d, want 3", got)
		}

		unbindFirst()
	})
}

func TestInviteServerTransaction_SnapshotNotification_TerminateNoop(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		remote := netip.MustParseAddrPort("55.55.55.55:5060")
		local := netip.MustParseAddrPort("33.33.33.33:5060")
		tp := newStubSrvTransp(false)
		req := newInInviteReq(t, "UDP", sip.MagicCookie+".snap-term-noop", local, remote)
		tx, err := sip.NewInviteServerTransaction(req, tp)
		if err != nil {
			t.Fatalf("NewInviteServerTransaction() error = %v, want nil", err)
		}

		// an observer that terminates on every publication: terminating an
		// already-terminated transaction must be an observation no-op,
		// otherwise the terminal publication loops forever
		rec := &srvTxSnapRecorder{}
		var calls atomic.Int32
		tx.BindSnapshotHandler(sip.ServerTransactionSnapshotHandlerFunc(func(hdlrCtx context.Context, snap *sip.ServerTransactionSnapshot) {
			rec.handler()(hdlrCtx, snap)
			if calls.Add(1) >= 3 {
				t.Error("snapshot handler called more than twice: no-op Terminate must not republish")
				return
			}
			if err := tx.Terminate(hdlrCtx, errors.ErrorWrap("terminate from observer")); err != nil {
				t.Errorf("InviteServerTransaction.Terminate() in handler error = %v, want nil", err)
			}
		}))

		startSrvTx(t, tx)

		want := []sip.TransactionState{sip.TransactionStateProceeding, sip.TransactionStateTerminated}
		if got := rec.states(); !slices.Equal(got, want) {
			t.Fatalf("snapshot states = %v, want %v", got, want)
		}

		before, err := json.Marshal(mustSrvTxSnap(t, tx))
		if err != nil {
			t.Fatalf("json.Marshal(snapshot) error = %v, want nil", err)
		}

		// repeated external Terminate adds no event and no new stable snapshot
		for range 2 {
			if err := tx.Terminate(ctx, errors.ErrorWrap("again")); err != nil {
				t.Fatalf("InviteServerTransaction.Terminate() error = %v, want nil", err)
			}
		}
		if got := rec.len(); got != 2 {
			t.Fatalf("snapshot notifications after repeated Terminate = %d, want 2", got)
		}
		after, err := json.Marshal(mustSrvTxSnap(t, tx))
		if err != nil {
			t.Fatalf("json.Marshal(snapshot) error = %v, want nil", err)
		}
		if !slices.Equal(before, after) {
			t.Fatal("stored snapshot changed after no-op Terminate")
		}
	})
}
