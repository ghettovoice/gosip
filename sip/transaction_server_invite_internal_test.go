package sip

import (
	"context"
	"testing"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
)

type stubSrvTransp struct{}

func (stubSrvTransp) Metadata() TransportMetadata { return UDPMetadata() }
func (stubSrvTransp) SendResponse(context.Context, *ResponseEnvelope, ...SendResponseOptions) error {
	return nil
}

func (stubSrvTransp) Respond(context.Context, *RequestEnvelope, ResponseStatus, ...RespondOptions) error {
	return nil
}

// TestInviteServerTransaction_AcceptedExpired covers the sticky marker
// recording normal Timer L expiry in Accepted: only a timer-driven
// Accepted -> Terminated transition sets it, while an explicit or
// error-driven termination never does.
func TestInviteServerTransaction_AcceptedExpired(t *testing.T) {
	t.Parallel()

	timing := TimingConfig{T1: 2 * time.Millisecond}

	newAcceptedTx := func(t *testing.T, branch string) *InviteServerTransaction {
		t.Helper()

		req := newInternalInviteReq(branch)
		tx, err := NewInviteServerTransaction(req, stubSrvTransp{}, ServerTransactionOptions{Timing: timing})
		if err != nil {
			t.Fatalf("NewInviteServerTransaction() error = %v, want nil", err)
		}
		if err := tx.Start(t.Context()); err != nil {
			t.Fatalf("InviteServerTransaction.Start() error = %v, want nil", err)
		}
		res, err := req.NewResponse(ResponseStatusOK)
		if err != nil {
			t.Fatalf("RequestEnvelope.NewResponse() error = %v, want nil", err)
		}
		if err := tx.SendResponse(t.Context(), res); err != nil {
			t.Fatalf("InviteServerTransaction.SendResponse(200) error = %v, want nil", err)
		}
		if got := tx.State(); got != TransactionStateAccepted {
			t.Fatalf("InviteServerTransaction.State() = %v, want %v", got, TransactionStateAccepted)
		}
		return tx
	}

	waitTerminated := func(t *testing.T, tx *InviteServerTransaction) {
		t.Helper()

		select {
		case <-tx.terminated:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for transaction termination")
		}
	}

	t.Run("timer L expiry sets marker", func(t *testing.T) {
		t.Parallel()

		tx := newAcceptedTx(t, MagicCookie+".accept-expired-timer")
		if tx.AcceptedExpired() {
			t.Fatal("InviteServerTransaction.AcceptedExpired() = true before Timer L, want false")
		}
		waitTerminated(t, tx)
		if !tx.AcceptedExpired() {
			t.Fatal("InviteServerTransaction.AcceptedExpired() = false after Timer L, want true")
		}
	})

	t.Run("explicit termination leaves marker unset", func(t *testing.T) {
		t.Parallel()

		tx := newAcceptedTx(t, MagicCookie+".accept-expired-explicit")
		if err := tx.Terminate(t.Context(), errors.ErrorWrap("test cause")); err != nil {
			t.Fatalf("InviteServerTransaction.Terminate() error = %v, want nil", err)
		}
		waitTerminated(t, tx)
		if tx.AcceptedExpired() {
			t.Fatal("InviteServerTransaction.AcceptedExpired() = true after explicit termination, want false")
		}
	})

	t.Run("pre-accept termination leaves marker unset", func(t *testing.T) {
		t.Parallel()

		req := newInternalInviteReq(MagicCookie + ".accept-expired-early")
		tx, err := NewInviteServerTransaction(req, stubSrvTransp{}, ServerTransactionOptions{Timing: timing})
		if err != nil {
			t.Fatalf("NewInviteServerTransaction() error = %v, want nil", err)
		}
		if err := tx.Start(t.Context()); err != nil {
			t.Fatalf("InviteServerTransaction.Start() error = %v, want nil", err)
		}
		if err := tx.Terminate(t.Context(), errors.ErrorWrap("test cause")); err != nil {
			t.Fatalf("InviteServerTransaction.Terminate() error = %v, want nil", err)
		}
		waitTerminated(t, tx)
		if tx.AcceptedExpired() {
			t.Fatal("InviteServerTransaction.AcceptedExpired() = true for a never-accepted transaction, want false")
		}
	})
}
