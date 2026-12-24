package dialogcore

import (
	"context"
	"slices"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
)

// inviteWatch records one bound initial INVITE server transaction and
// the callbacks that watch it for ACK and Timer L evidence. unbind
// detaches every callback and always runs outside d.mu.
type inviteWatch struct {
	tx      sip.ServerTransaction
	unbinds []func()
}

// unbind detaches the transaction callbacks held by the watch.
func (w *inviteWatch) unbind() {
	for _, unbind := range w.unbinds {
		unbind()
	}
}

// SetTiming overrides the timing configuration the dialog's close
// exchange uses for its gate and send budgets.
func SetTiming(dlg *Dialog, timing sip.TimingConfig) {
	dlg.mu.Lock()
	defer dlg.mu.Unlock()

	dlg.timing = timing
	dlg.timingSet = true
}

// SetUACAckPending marks a registered UAC dialog whose initial ACK has
// not been sent yet: a later close waits for [MarkUACAckSent] up to the
// gate budget before falling back to a local finish.
func SetUACAckPending(dlg *Dialog) {
	dlg.mu.Lock()
	defer dlg.mu.Unlock()

	dlg.ackPending = true
	if dlg.ackWait == nil {
		dlg.ackWait = make(chan struct{})
	}
}

// MarkUACAckSent reports that the initial ACK left the endpoint,
// releasing a close exchange waiting on the UAC ACK gate.
func MarkUACAckSent(dlg *Dialog) {
	dlg.mu.Lock()
	defer dlg.mu.Unlock()

	if dlg.role != RoleUAC || dlg.state != StateConfirmed || dlg.ackDone {
		return
	}
	dlg.ackDone = true
	if dlg.ackPending {
		close(dlg.ackWait)
	}
	dlg.commitSnapLocked()
}

// initialAckLocked distinguishes initial ACK evidence from a BYE gate
// opened by Timer L without receiving an ACK.
func (d *Dialog) initialAckLocked() bool {
	// A restored UAS has acknowledgment evidence but no retained request.
	return d.ackDone || d.role == RoleUAS && d.recvAck != nil
}

// BindUASInvite binds the UAS dialog to its initial INVITE server
// transaction so the ACK observation and normal Timer L expiry reach the
// dialog's BYE gate. ackTimeoutCause pre-binds the cause a Timer L
// timeout commits; [context.DeadlineExceeded] is used when it is nil.
// Binding and the post-bind recheck close the missed-event window for a
// transaction that reached Terminated before the handlers existed.
func BindUASInvite(dlg *Dialog, tx sip.ServerTransaction, ackTimeoutCause error) {
	bindUASInvite(dlg, tx, errors.Wrap(ackTimeoutCause))
}

// bindUASInvite installs the watchers and returns a rollback that
// removes only the watch this call installed. It returns nil when no
// watch was installed — an absent or terminated dialog, or a
// transaction already bound. The rollback never removes another
// caller's watch and never runs under dlg.mu.
func bindUASInvite(dlg *Dialog, tx sip.ServerTransaction, ackTimeoutCause error) (rollback func()) {
	if tx == nil {
		return nil
	}

	dlg.mu.Lock()
	if dlg.termSet || dlg.role != RoleUAS {
		dlg.mu.Unlock()
		return nil
	}
	dlg.mu.Unlock()

	// The binds deliver already-queued items synchronously, and those
	// handlers take dlg.mu — they must run outside the dialog lock.
	unbinds := bindInviteWatchers(dlg, tx)

	dlg.mu.Lock()
	var watch *inviteWatch
	if !dlg.termSet {
		seen := false
		for _, w := range dlg.invWatches {
			if w.tx == tx {
				seen = true
				break
			}
		}
		if !seen {
			watch = &inviteWatch{tx: tx, unbinds: unbinds}
			dlg.invWatches = append(dlg.invWatches, watch)
		}
	}
	if ackTimeoutCause != nil && !dlg.termSet {
		dlg.ackCause = ackTimeoutCause
	}
	dlg.mu.Unlock()
	if watch == nil {
		// Terminated mid-bind, or a racing call bound this transaction:
		// undo the redundant watchers.
		for _, unbind := range unbinds {
			unbind()
		}
		return nil
	}

	// A transaction that reached Terminated between Start and the binds
	// fired its last transition before the state handler existed; recheck
	// once after publishing them.
	if tx.State() == sip.TransactionStateTerminated && srvTxAcceptedExpired(tx) {
		dlg.recordGateTimeout()
	}

	return func() {
		dlg.mu.Lock()
		i := slices.Index(dlg.invWatches, watch)
		if i >= 0 {
			dlg.invWatches = slices.Delete(dlg.invWatches, i, i+1)
		}
		dlg.mu.Unlock()
		if i >= 0 {
			watch.unbind()
		}
	}
}

// bindInviteWatchers installs the transaction callbacks feeding the
// dialog's ACK record and Timer L evidence. It must run WITHOUT dlg.mu
// held: each bind replays already-queued items synchronously and those
// handlers take dlg.mu. It returns the unbind functions released by the
// terminal commit.
func bindInviteWatchers(dlg *Dialog, tx sip.ServerTransaction) []func() {
	var unbinds []func()
	if itx, ok := tx.(interface {
		BindAckHandler(fn sip.InboundRequestHandler) (unbind func())
	}); ok {
		unbinds = append(unbinds, itx.BindAckHandler(sip.InboundRequestHandlerFunc(func(_ context.Context, req *sip.RequestEnvelope) {
			if dlg.MatchAck(req.Message()) {
				dlg.mu.Lock()
				dlg.recordAckLocked(req)
				dlg.maybeDrainLocked()
				dlg.mu.Unlock()
			}
		})))
	}
	unbinds = append(unbinds, tx.BindStateHandler(sip.TransactionStateHandlerFunc(func(_ context.Context, _, to sip.TransactionState) {
		if to == sip.TransactionStateTerminated && srvTxAcceptedExpired(tx) {
			dlg.recordGateTimeout()
		}
	})))
	return unbinds
}

// srvTxAcceptedExpired reports whether tx is the built-in INVITE server
// transaction that terminated by normal Timer L expiry. Forced or error
// termination never sets the marker, and custom transaction
// implementations are left to the explicit timeout path.
func srvTxAcceptedExpired(tx sip.ServerTransaction) bool {
	if itx, ok := tx.(interface{ AcceptedExpired() bool }); ok {
		return itx.AcceptedExpired()
	}
	return false
}

// Terminate ends the dialog through the shared close exchange. It is
// concurrency-safe and idempotent: the first caller to need a wire close
// admits exactly one exchange, later callers share its committed result,
// and an early or unregistered dialog terminates locally without sending
// anything. A registered confirmed dialog sends one bounded BYE through
// the shared send gate — after the UAS acknowledgment gate opens — while
// a remote BYE or force-finish can still win the terminal commit.
//
// The call returns the committed outcome error once the terminal result
// exists: nil for a clean end, even with a non-nil application cause,
// which is stored on the termination event instead. A caller whose ctx
// expires stops waiting alone and reports the context error; a caller
// already canceled before admission starts no exchange.
func (d *Dialog) Terminate(ctx context.Context, cause error) error {
	return errors.Wrap(d.terminate(ctx, errors.Wrap(cause), nil, 0))
}

// TerminateRegistered ends the dialog only while its published
// registration still belongs to owner/token — the delayed teardown a
// manager runs for an entry it observed. A detached, replaced, or
// foreign-owned registration reports nothing and starts no close, so a
// stale drain can neither terminate nor wait on a dialog its manager
// already released.
func TerminateRegistered(ctx context.Context, dlg *Dialog, owner any, token uint64) {
	_ = dlg.terminate(ctx, nil, owner, token)
}

// terminate runs the shared close exchange semantics described by
// [Dialog.Terminate]. A non-nil owner scopes the call to the published
// registration it identifies: the local finish then records
// [TerminationReasonManagerClosed] and a mismatched lease skips the dialog
// entirely.
//
//nolint:contextcheck // the shared exchange context must outlive any single caller's context
func (d *Dialog) terminate(ctx context.Context, cause error, owner any, token uint64) error {
	done := ctx.Done()

	d.mu.Lock()
	if d.termSet {
		term := d.term
		d.mu.Unlock()
		return errors.Wrap(term.Error)
	}

	confirmed := d.state == StateConfirmed
	registered := d.reg != nil && d.reg.active

	if owner != nil && (!registered || d.reg.owner != owner || d.reg.tkn != token) {
		// The manager's entry was detached or replaced after the drain
		// snapshot; the dialog is no longer this owner's to finish.
		d.mu.Unlock()
		return nil
	}

	switch {
	case owner == nil && !d.sendReadiness.Ready():
		d.mu.Unlock()
		return errors.Wrap(newInvalidStateErr("endpoint not started"))
	case !confirmed || !registered || !d.sendReadiness.Ready():
		// Early or unregistered dialogs close locally without SIP; an
		// owner-scoped call records the manager-closed reason.
		reason := TerminationReasonExplicit
		if owner != nil {
			reason = TerminationReasonManagerClosed
		}
		cleanup := d.finishLocked(reason, errors.Wrap(cause), nil)
		d.maybeDrainLocked()
		d.mu.Unlock()
		// termSet was false under this same lock, so cleanup is
		// guaranteed non-nil.
		cleanup()
		return nil
	case ctx.Err() != nil:
		// A caller canceled before admission starts no exchange.
		err := ctx.Err()
		d.mu.Unlock()
		return errors.Wrap(err)
	case !d.reg.claimed:
		// An unclaimed lease admits the one shared exchange; a lease
		// already claimed by a manager force-finish would instead make
		// this caller only share its pending result. The exchange
		// context must outlive this caller; Finish cancels it on the
		// terminal commit.
		closeCtx, closeCancel := context.WithCancel(context.Background())
		d.reg.claimed = true
		d.signalCloseStartedLocked()
		d.closeCancel = closeCancel
		release := d.beginExchangeLocked()
		go func() {
			defer release()
			d.runClose(closeCtx, errors.Wrap(cause))
		}()
	}
	d.mu.Unlock()

	select {
	case <-d.done:
		term, _ := TerminalResult(d)
		return errors.Wrap(term.Error)
	case <-done:
		if term, ok := TerminalResult(d); ok {
			return errors.Wrap(term.Error)
		}
		return errors.Wrap(ctx.Err())
	}
}

// runClose is the shared termination exchange: gate wait, one bounded
// BYE through the shared send gate, then the terminal commit. Its
// context and cause belong to the exchange, not to any single caller,
// and Finish cancels the context on the commit. It never holds dialog
// or registry locks across I/O.
func (d *Dialog) runClose(ctx context.Context, cause error) {
	d.mu.Lock()
	timing := d.timing
	gate := d.closeGateLocked()
	d.mu.Unlock()

	if gate != nil {
		if !d.waitGate(ctx, timing, errors.Wrap(cause)) {
			return
		}
	}

	sendCtx, cancel := context.WithTimeout(ctx, timing.TimeF())
	res, err := d.sendClose(sendCtx, sip.RequestMethodBye)
	cancel()

	if err == nil {
		switch {
		case res == nil:
			err = errors.Error("dialog BYE produced no response")
		case !res.Status().IsSuccessful():
			err = errors.Errorf("dialog BYE rejected: %v", res.Status())
		}
	}
	// A committed remote or forced finish already owns the result;
	// Finish reports false there, so the outcome only commits when this
	// exchange still owns the close.
	Finish(d, TerminationReasonLocalBye, errors.Wrap(cause), errors.Wrap(err))
}

// closeGateLocked reports the channel this close exchange must wait on
// before its BYE may start: a UAS dialog waits for the matching ACK or
// Timer L evidence, but a staged confirmation scope defers every local
// BYE behind the scope boundary first — the parked close re-evaluates
// the real gate when the outermost hold releases. An ACK-pending UAC
// waits for the initial ACK send. It must be called with d.mu held.
func (d *Dialog) closeGateLocked() <-chan struct{} {
	switch {
	case d.role == RoleUAS && d.holds > 0:
		// A staged UAS confirmation parks local closes on the staging
		// boundary: after the commit the real gate decides, and a failed
		// confirmation cancels the exchange instead.
		if d.holdCh == nil {
			d.holdCh = make(chan struct{})
		}
		return d.holdCh
	case d.role == RoleUAS && d.recvAck == nil && !d.gateOpen:
		return d.gateCh
	case d.role == RoleUAC && d.ackPending && !d.ackDone:
		return d.ackWait
	}
	return nil
}

// waitGate blocks until the gate permits the BYE or the budget expires.
// The wait channel is re-evaluated on every release because a close
// parked on a staging boundary must hand the wait to the real gate once
// the scope ends: a committed confirmation may still need the ACK or
// Timer L evidence, while a failed one cancels the exchange through the
// shared context. Budget expiry commits an explicit local finish with
// context.DeadlineExceeded and no BYE, and a canceled shared context
// means another commit already owns the result.
func (d *Dialog) waitGate(ctx context.Context, timing sip.TimingConfig, cause error) bool {
	tmr := time.NewTimer(timing.TimeL() + timing.TimeF())
	defer tmr.Stop()

	for {
		d.mu.Lock()
		gate := d.closeGateLocked()
		d.mu.Unlock()
		if gate == nil {
			return true
		}

		select {
		case <-gate:
			continue
		case <-ctx.Done():
			return false
		case <-tmr.C:
			Finish(d, TerminationReasonExplicit, errors.Wrap(cause), errors.Wrap(context.DeadlineExceeded))
			return false
		}
	}
}
