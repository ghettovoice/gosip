package dialogcore

import (
	"context"
	"slices"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
)

// regLease binds a dialog to the manager that currently owns it. It
// stores only the entry token and owner identity — never element data —
// active marks the lease published by its manager, and claimed
// serializes a pending close or force-finish against an explicit
// detach.
type regLease struct {
	token   uint64
	owner   any
	active  bool
	claimed bool
}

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

// RegistrationError reports why dlg cannot be registered: nil, without a
// constructor-bound element, or already terminated. It returns nil for a
// live constructor-built dialog.
func RegistrationError(dlg *Dialog) error {
	if dlg == nil {
		return errors.Error("nil dialog")
	}
	if dlg.elm == nil {
		return errors.Error("uninitialized dialog")
	}

	dlg.mu.Lock()
	defer dlg.mu.Unlock()

	if dlg.termSet || dlg.state == StateTerminated {
		return errors.Error("terminated dialog")
	}
	return nil
}

// AcquireRegistration installs owner as d's registration owner with the
// entry token and the retire hook fired by the first terminal commit. It
// reports false when the dialog is already owned, already terminated, or
// was terminated between the caller's pre-checks and the lease install.
// The lease stays tentative until ActivateRegistration publishes it and
// grants no managed state before that.
func AcquireRegistration(dlg *Dialog, owner any, token uint64, retire func()) bool {
	dlg.mu.Lock()
	defer dlg.mu.Unlock()

	if dlg.reg != nil || dlg.termSet || dlg.state == StateTerminated {
		return false
	}

	dlg.reg = &regLease{token: token, owner: owner}
	dlg.retireHook = retire
	return true
}

// ActivateRegistration publishes the tentative lease owned by
// owner/token; only an active lease grants managed state. It reports
// false when the dialog already terminated — the terminal commit clears
// the lease — or the lease no longer matches.
func ActivateRegistration(dlg *Dialog, owner any, token uint64) bool {
	dlg.mu.Lock()
	defer dlg.mu.Unlock()

	if dlg.termSet || dlg.reg == nil || dlg.reg.owner != owner || dlg.reg.token != token {
		return false
	}

	dlg.reg.active = true
	return true
}

// ClaimRegistration marks the registration claimed by a pending close or
// force-finish. It reports whether the published lease still belongs to
// this owner/token: a dialog detached first — or one still holding only
// a tentative lease — is no longer the manager's to finish, while an
// already claimed lease stays owned.
func ClaimRegistration(dlg *Dialog, owner any, token uint64) bool {
	dlg.mu.Lock()
	defer dlg.mu.Unlock()

	if dlg.reg == nil || dlg.reg.token != token || dlg.reg.owner != owner || !dlg.reg.active {
		return false
	}

	dlg.reg.claimed = true
	dlg.signalCloseStartedLocked()
	return true
}

// ReleaseRegistration detaches the lease when it is unclaimed. It
// reports false when the registration does not match or a pending close
// or force-finish claimed it first — that registration stays routable
// until the terminal commit retires it.
func ReleaseRegistration(dlg *Dialog, owner any, token uint64) bool {
	dlg.mu.Lock()
	defer dlg.mu.Unlock()

	if dlg.reg == nil || dlg.reg.token != token || dlg.reg.owner != owner || dlg.reg.claimed {
		return false
	}

	dlg.reg = nil
	dlg.retireHook = nil
	return true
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

	if dlg.ackPending && !dlg.ackDone {
		dlg.ackDone = true
		close(dlg.ackWait)
	}
}

// BindUASInvite binds the UAS dialog to its initial INVITE server
// transaction so the ACK observation and normal Timer L expiry reach the
// dialog's BYE gate. ackTimeoutCause pre-binds the cause a Timer L
// timeout commits; [context.DeadlineExceeded] is used when it is nil.
// Binding and the post-bind recheck close the missed-event window for a
// transaction that reached Terminated before the handlers existed.
func BindUASInvite(dlg *Dialog, tx sip.ServerTransaction, ackTimeoutCause error) {
	bindUASInvite(dlg, tx, ackTimeoutCause)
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

// BindRegisteredUASInvite resolves the dialog's captured initial INVITE
// server transaction through its bound element and installs the
// watchers; the transaction's timing is adopted for the close budgets
// when no explicit override exists. It is a no-op for a UAC dialog or
// when the transaction is absent or already bound. The returned
// rollback removes the watch installed by this call; it is nil when
// none was installed.
func BindRegisteredUASInvite(dlg *Dialog) (rollback func()) {
	if dlg.role != RoleUAS || !dlg.srvKey.IsValid() {
		return nil
	}

	tx, ok := dlg.elm.LoadServerTransaction(dlg.srvKey)
	if !ok {
		return nil
	}

	rb := bindUASInvite(dlg, tx, nil)
	if snap, ok := tx.(sip.ServerTransactionSnapshotter); ok {
		if s, err := snap.Snapshot(); err == nil && s != nil {
			dlg.mu.Lock()
			if !dlg.timingSet {
				dlg.timing = s.Timing
			}
			dlg.mu.Unlock()
		}
	}
	return rb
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
	return d.terminate(ctx, cause, nil, 0)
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
// [TerminationManagerClosed] and a mismatched lease skips the dialog
// entirely.
//
//nolint:contextcheck // the shared exchange context must outlive any single caller's context
func (d *Dialog) terminate(ctx context.Context, cause error, owner any, token uint64) error {
	if ctx == nil {
		ctx = context.Background()
	}

	d.mu.Lock()
	if d.termSet {
		term := d.term
		d.mu.Unlock()
		return term.Err
	}

	confirmed := d.state == StateConfirmed
	registered := d.reg != nil && d.reg.active

	if owner != nil && (!registered || d.reg.owner != owner || d.reg.token != token) {
		// The manager's entry was detached or replaced after the drain
		// snapshot; the dialog is no longer this owner's to finish.
		d.mu.Unlock()
		return nil
	}

	switch {
	case !confirmed || !registered:
		// Early or unregistered dialogs close locally without SIP; an
		// owner-scoped call records the manager-closed reason.
		reason := TerminationExplicit
		if owner != nil {
			reason = TerminationManagerClosed
		}
		cleanup := d.finishLocked(reason, cause, nil)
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
		go d.runClose(closeCtx, cause)
	}
	d.mu.Unlock()

	select {
	case <-d.done:
		term, _ := TerminalResult(d)
		return term.Err
	case <-ctx.Done():
		if term, ok := TerminalResult(d); ok {
			return term.Err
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
		if !d.waitGate(ctx, timing, cause) {
			return
		}
	}

	sendCtx, cancel := context.WithTimeout(ctx, timing.TimeF())
	res, err := d.sendClose(sendCtx, sip.RequestMethodBye)
	cancel()

	if err == nil {
		switch {
		case res == nil:
			err = errors.ErrorfWrap("dialog BYE produced no response")
		case !res.Status().IsSuccessful():
			err = errors.ErrorfWrap("dialog BYE rejected: %v", res.Status())
		}
	}
	// A committed remote or forced finish already owns the result;
	// Finish reports false there, so the outcome only commits when this
	// exchange still owns the close.
	Finish(d, TerminationLocalBye, cause, err)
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
			Finish(d, TerminationExplicit, cause, context.DeadlineExceeded)
			return false
		}
	}
}

// sendInDiag sends one ordinary managed in-dialog request through the
// shared first-send gate: local CSeq allocation and the first wire send
// are serialized per dialog, and the gate is released once the first
// transport send returns, including on send errors. Admission runs
// inside the gate and before any CSeq is consumed: an unregistered,
// unconfirmed, closing, or terminated dialog rejects the send with no
// wire traffic and no sequence number, and a UAC dialog awaiting its
// initial ACK rejects ordinary sends as well. The admitted close
// exchange's own request is the one send allowed while closing and goes
// through [sendClose].
//
// It reports ErrInvalidState on a detached or non-sendable dialog and
// ErrTerminated after the terminal commit.
func (d *Dialog) sendInDiag(ctx context.Context, method sip.RequestMethod, opts ...RequestOptions) (*sip.ResponseEnvelope, error) {
	return d.dispatchInDiag(ctx, method, true, opts...)
}

// sendClose sends the admitted close exchange's own request — the one
// send allowed while the dialog is closing. It still requires a live
// registration and shares the first-send gate with ordinary sends.
func (d *Dialog) sendClose(ctx context.Context, method sip.RequestMethod) (*sip.ResponseEnvelope, error) {
	return d.dispatchInDiag(ctx, method, false)
}

// dispatchInDiag sends one in-dialog request through the dialog's
// outbound element under the shared first-send gate. Admission runs
// inside the gate and before any CSeq is allocated; ordinary sends
// additionally require a live confirmed dialog that is not closing and
// not awaiting its initial ACK. Retries apply only to attempts that
// created no transaction; once a transaction exists, an ambiguous send
// is never retried and no 503-driven resend happens. The call then
// waits for the transaction's detached final response, honoring the
// caller's context and the dialog's own terminal commit.
//
// It reports ErrInvalidState on a detached or non-sendable dialog and
// ErrTerminated after the terminal commit.
//
//nolint:contextcheck // a nil caller context normalizes to a background wait
func (d *Dialog) dispatchInDiag(ctx context.Context, method sip.RequestMethod, ordinary bool, opts ...RequestOptions) (*sip.ResponseEnvelope, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	select {
	case d.sendGate <- struct{}{}:
	case <-d.done:
		return nil, errors.Wrap(newTerminatedErr())
	case <-ctx.Done():
		return nil, errors.Wrap(ctx.Err())
	}
	releaseGate := func() { <-d.sendGate }

	d.mu.Lock()
	timing := d.timing
	var serr error
	switch {
	case d.termSet:
		// Terminal commit wins over every other admission outcome, so a
		// send racing the gate acquire against done always reports the
		// same error class.
		serr = errors.Wrap(newTerminatedErr())
	case d.reg == nil || !d.reg.active:
		serr = errors.Wrap(newInvalidStateErr("dialog is not registered"))
	case ordinary && d.state != StateConfirmed:
		serr = errors.Wrap(newInvalidStateErr("dialog is not confirmed"))
	case ordinary && d.holds > 0:
		// A staged UAS confirmation owns the dialog until its accepting
		// send commits: no managed request may start inside it.
		serr = errors.Wrap(newInvalidStateErr("dialog is staging its confirmation"))
	case ordinary && d.reg.claimed:
		serr = errors.Wrap(newInvalidStateErr("dialog is closing"))
	case ordinary && d.ackPending && !d.ackDone:
		serr = errors.Wrap(newInvalidStateErr("dialog is awaiting its initial ACK"))
	}
	d.mu.Unlock()
	if serr != nil {
		releaseGate()
		return nil, serr
	}

	req, err := d.NewRequest(method, opts...)
	if err != nil {
		releaseGate()
		return nil, errors.Wrap(err)
	}

	tx, err := d.startInDiagTx(ctx, req, timing)
	releaseGate()
	if err != nil {
		return nil, errors.Wrap(err)
	}
	return d.waitInDiagRes(ctx, tx)
}

// startInDiagTx produces the request attempts and starts the first
// usable client transaction. Retries apply only to attempts that created
// no transaction; once a transaction exists, an ambiguous send is never
// retried and no 503-driven resend happens.
func (d *Dialog) startInDiagTx(ctx context.Context, req *sip.RequestEnvelope, timing sip.TimingConfig) (sip.ClientTransaction, error) {
	attempts, err := d.elm.ProduceRequestAttempts(ctx, req)
	if err != nil {
		return nil, errors.Wrap(err)
	}

	var tx sip.ClientTransaction
	for att := range attempts {
		if att.IsRFC2543Fallback() {
			continue
		}
		var serr error
		tx, serr = att.DoStateful(ctx, sip.ClientTransactionOptions{Timing: timing})
		if tx != nil {
			err = serr
			break
		}
		err = serr
	}
	if tx == nil {
		if err == nil {
			err = errors.ErrorfWrap("dialog %v send produced no transaction", req.Message().Method)
		}
		return nil, errors.Wrap(err)
	}
	if err != nil {
		// The transaction exists, so the first send outcome is
		// ambiguous: report it without any retry.
		return nil, errors.Wrap(err)
	}
	return tx, nil
}

// waitInDiagRes waits for the transaction's detached final response,
// honoring the caller's context and the dialog's own terminal commit.
func (d *Dialog) waitInDiagRes(ctx context.Context, tx sip.ClientTransaction) (*sip.ResponseEnvelope, error) {
	resCh := make(chan *sip.ResponseEnvelope, 1)
	txDone := make(chan struct{}, 1)
	unbindRes := tx.BindResponseHandler(sip.InboundResponseHandlerFunc(func(_ context.Context, res *sip.ResponseEnvelope) {
		if !res.Status().IsFinal() {
			return
		}
		select {
		case resCh <- res.Clone().(*sip.ResponseEnvelope): //nolint:forcetypeassert // the concrete type is fixed by construction
		default:
		}
	}))
	unbindState := tx.BindStateHandler(sip.TransactionStateHandlerFunc(func(_ context.Context, _, to sip.TransactionState) {
		if to != sip.TransactionStateTerminated {
			return
		}
		select {
		case txDone <- struct{}{}:
		default:
		}
	}))
	defer func() {
		unbindRes()
		unbindState()
	}()

	// Recheck what the transaction may have settled between Start and
	// the binds: a response delivered during Start predates the handler.
	if last := tx.LastResponse(); last != nil && last.Status().IsFinal() {
		select {
		case resCh <- last:
		default:
		}
	} else if tx.State() == sip.TransactionStateTerminated {
		select {
		case txDone <- struct{}{}:
		default:
		}
	}

	select {
	case res := <-resCh:
		return res, nil
	case <-txDone:
		// Termination is an error only when no final response was
		// recorded: a completed exchange that raced its own teardown
		// still reports its detached last response.
		if last := tx.LastResponse(); last != nil && last.Status().IsFinal() {
			return last, nil
		}
		return nil, errors.Wrap(txErr(tx))
	case <-d.done:
		return nil, errors.Wrap(newTerminatedErr())
	case <-ctx.Done():
		return nil, errors.Wrap(ctx.Err())
	}
}

// txErr reduces a terminated client transaction to its last error, or a
// generic timeout when the transaction recorded none.
func txErr(tx sip.ClientTransaction) error {
	if err := tx.LastError(); err != nil {
		return errors.Wrap(err)
	}
	return errors.ErrorfWrap("dialog request transaction terminated without a final response")
}
