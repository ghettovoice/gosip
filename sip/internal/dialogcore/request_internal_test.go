package dialogcore

import (
	"context"
	"iter"
	"testing"
	"testing/synctest"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
)

func TestSnapshot_OverlappingExchanges(t *testing.T) {
	t.Parallel()
	t.Run("overlapping validation", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, testSnapshotValidation)
	})
	t.Run("initial evidence waits for last release", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			dlg := newReInviteUAC(t)
			first, last := BeginExchange(dlg), BeginExchange(dlg)
			MarkUACAckSent(dlg)
			first()
			first()
			if got, err := dlg.Snapshot(); got != nil || !errors.Is(err, ErrSnapshotUnstable) {
				t.Fatalf("Dialog.Snapshot() before last release = (%+v, %v), want (nil, ErrSnapshotUnstable)", got, err)
			}
			last()
			if got, err := dlg.Snapshot(); err != nil || !got.Restorable() {
				t.Fatalf("Dialog.Snapshot() after last release = (%+v, %v), want restorable snapshot", got, err)
			}
		})
	})
	t.Run("terminal supersedes admission", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			dlg := newReInviteUAC(t)
			MarkUACAckSent(dlg)
			release := BeginExchange(dlg)
			Finish(dlg, TerminationReasonRemoteBye, nil, nil)
			term, err := dlg.Snapshot()
			if err != nil || term.State != StateTerminated {
				t.Fatalf("Dialog.Snapshot() during termination = (%+v, %v), want terminal commit", term, err)
			}
			release()
			if got, err := dlg.Snapshot(); err != nil || got.Revision != term.Revision {
				t.Fatalf("Dialog.Snapshot() after release = (%+v, %v), want revision %d", got, err, term.Revision)
			}
		})
	})
}

// waitResTx is a terminated client transaction stub that replays its
// queued final response and terminal state synchronously to each bound
// handler, so the response and termination paths race in waitInDiagRes.
// Every other interface member delegates to the nil embedded interface.
type waitResTx struct {
	sip.ClientTransaction
	ctx context.Context
	res *sip.ResponseEnvelope
}

func (tx waitResTx) State() sip.TransactionState         { return sip.TransactionStateTerminated }
func (tx waitResTx) LastError() error                    { return nil }
func (tx waitResTx) LastResponse() *sip.ResponseEnvelope { return tx.res }

func (tx waitResTx) BindResponseHandler(fn sip.InboundResponseHandler) func() {
	fn.HandleInboundResponse(tx.ctx, tx.res)
	return func() {}
}

func (tx waitResTx) BindStateHandler(fn sip.TransactionStateHandler) func() {
	fn.HandleTransactionState(tx.ctx, sip.TransactionStateCompleted, sip.TransactionStateTerminated)
	return func() {}
}

// TestWaitInDiagRes_PrefersFinalResponse pins that a transaction that
// already holds a final response reports it even when its termination
// notification wins the select: termination is only an error path when
// no final response was recorded.
func TestWaitInDiagRes_PrefersFinalResponse(t *testing.T) {
	t.Parallel()

	dlg := newStagedUAS()
	tx := waitResTx{
		ctx: t.Context(),
		res: sip.NewResponseEnvelope(&sip.Response{Status: sip.ResponseStatusOK}),
	}

	// The response-ready and termination-ready cases both fire before
	// the wait's select; repetitions keep a losing select observable.
	for range 32 {
		got, err := dlg.waitInDiagRes(t.Context(), tx, func() {})
		if err != nil {
			t.Fatalf("Dialog.waitInDiagRes() error = %v, want nil", err)
		}
		if got == nil || got.Status() != sip.ResponseStatusOK {
			t.Fatalf("Dialog.waitInDiagRes() = %v, want %v", got, sip.ResponseStatusOK)
		}
	}
}

// emptyAttemptProducer is a request attempt producer whose production
// succeeds with a nil sequence, meaning no candidates.
type emptyAttemptProducer struct{}

func (emptyAttemptProducer) ProduceRequestAttempts(context.Context, *sip.RequestEnvelope, ...sip.LookupMessageAddrsOptions) (iter.Seq[*sip.RequestAttempt], error) {
	return nil, nil
}

func TestDoRequest_NilAttemptSequence(t *testing.T) {
	t.Parallel()

	dlg := newReInviteUAC(t)
	dlg.attProd = emptyAttemptProducer{}

	res, err := dlg.DoRequest(t.Context(), sip.RequestMethodInfo)
	if res != nil {
		t.Errorf("Dialog.DoRequest() response = %v, want nil", res)
	}
	if err == nil {
		t.Fatal("Dialog.DoRequest() error = nil, want a no-candidates error")
	}
	if errors.Is(err, ErrInvalidState) {
		t.Fatalf("Dialog.DoRequest() error = %v, want no invalid-state error", err)
	}

	// The first send released the shared gate: a second ordinary send
	// is admitted and reports the same outcome instead of deadlocking.
	res2, err2 := dlg.DoRequest(t.Context(), sip.RequestMethodInfo)
	if res2 != nil {
		t.Errorf("second Dialog.DoRequest() response = %v, want nil", res2)
	}
	if err2 == nil {
		t.Fatal("second Dialog.DoRequest() error = nil, want a no-candidates error")
	}
}
