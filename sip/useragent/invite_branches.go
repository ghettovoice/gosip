package useragent

import (
	"bytes"
	"context"
	"sync/atomic"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
)

// inviteBranchKey identifies one fork branch of an outgoing INVITE
// operation by the concrete send attempt that produced it and the dialog
// identity its response establishes. The same dialog ID observed on a
// different attempt is a different branch.
type inviteBranchKey struct {
	att *inviteAttempt
	id  dialog.ID
}

// inviteBranch is the operation-side record of one dialog branch. Every
// field is written only by the operation's single coordinator goroutine,
// so the record needs no lock of its own; published and dialog-owned
// state keeps its own synchronization.
type inviteBranch struct {
	att *inviteAttempt
	// elm is the attempt's outbound element, retained for the branch's
	// stateless ACK sends. The branch never owns or closes it.
	elm *sip.Element
	// sb gates the at-most-one session attachment around the dialog;
	// it also carries the publishing user agent set by registerBranch.
	sb *sessBranch

	// failed marks a branch abandoned before it could produce a prepared
	// ACK: a failed establishment or setup, a mismatched confirmation, or
	// a terminated dialog. A failed branch never retries work; it may
	// still hold a prepared ACK for replay. Atomic because the send
	// goroutine's attempt-boundary sweep reads it off the coordinator.
	failed atomic.Bool
	// routeFailed marks a branch whose early dialog died with a failed
	// registration: the confirmed 2xx still earns its cleanup ACK on a
	// fresh private dialog — no re-registration, session, or BYE — so
	// it reconstructs instead of dropping like other failed branches.
	// Only the coordinator reads or writes it.
	routeFailed bool
	// negotiated records that the branch's offer/answer decision ran
	// exactly once. usable is that decision's outcome; a false result
	// steers the branch to the cleanup-only path — ACK then one tracked
	// BYE — without a session ever attaching.
	negotiated bool
	usable     bool
	// ackOpts carries the negotiated answer for the prepared ACK,
	// present only for an offerless exchange.
	ackOpts dialog.RequestOptions
	// previewDone marks the branch's single early-media preview
	// capture; preview stores the body the matching final answer must
	// equal — recorded whether or not a callback consumed it, and
	// never borrowed from another fork.
	previewDone bool
	preview     Body
	// prepared is the cached complete ACK, including any branch answer.
	// It survives route retirement and session removal so a duplicate
	// 2xx always replays the identical message.
	prepared *sip.RequestEnvelope
	// sess is the UAC sess staged before the ACK's first wire
	// send, coordinator-only: staging under the send lets a dialog
	// that terminates while the send is in flight still publish with
	// its outcome committed, instead of losing the fork.
	sess *Session
	// res retains the detached first 2xx envelope that created the
	// branch's publication.
	res *sip.ResponseEnvelope
	// acked marks the first successful ACK send — publication or
	// cleanup admission happens exactly once, on that send.
	acked bool
	// cleaned marks the cleanup worker admission: exactly one tracked
	// Dialog.Terminate runs per cleanup branch.
	cleaned bool
}

// diag is the branch's dialog.
func (b *inviteBranch) diag() *dialog.Dialog { return b.sb.dlg }

// attemptElem returns the outbound element the observed attempt ran
// on, or nil for an anomalous event.
func attemptElem(evt inviteAttemptEvent) *sip.Element {
	if evt.att == nil || evt.att.leg == nil || evt.att.leg.obs == nil {
		return nil
	}
	return evt.att.leg.obs.elm
}

// handleRes dispatches one observed response event: detached progress
// for 101–199, early-dialog work for provisionals, and branch
// negotiation, ACK, and publication work for 2xx. Non-2xx finals carry
// no branch work — their outcome belongs to the send side.
func (op *InviteOperation) handleRes(evt inviteAttemptEvent) {
	res := evt.res.Message()
	switch {
	case res.Status.IsProvisional():
		if cb := op.opts.OnProgress; cb != nil && !op.canceled() && !res.Status.Equal(sip.ResponseStatusTrying) {
			// Progress never drives the protocol and never waits: each
			// delivery is a detached clone on its own goroutine.
			go cb(op.opCtx, cloneOpRes(evt.res))
		}
		op.handleProvisional(evt, res)
	case res.Status.IsSuccessful():
		op.handleSuccess(evt, res)
	}
}

// handleProvisional processes a 101–199 response: a tagged candidate
// establishes an early branch through the shared setup path once, a
// repeat only revalidates correlation, and a valid first 183 preview is
// captured for the ordered notification queue.
func (op *InviteOperation) handleProvisional(evt inviteAttemptEvent, res *sip.Response) {
	id, err := dialogcore.IDFromResponse(res)
	if err != nil {
		return
	}

	key := inviteBranchKey{att: evt.att, id: id}
	branch := op.branch(key)
	if branch == nil {
		elm := attemptElem(evt)
		dlg, err := dialog.NewUAC(elm, evt.req.Message(), res)
		if err != nil {
			// A provisional that cannot establish a dialog — malformed,
			// or without a usable Contact — never becomes a branch.
			return
		}

		branch = &inviteBranch{att: evt.att, elm: elm, sb: newSessBranch(dlg, elm)}
		op.setBranch(key, branch)
		dialogcore.SetTiming(dlg, op.timing)
		// A provisional arriving after the cancellation commit still
		// makes the branch routable for cleanup, but the setup hold and
		// its handlers belong to branches that may still publish.
		if err := op.ua.registerBranch(op.opCtx, branch.sb, !op.canceled()); err != nil {
			// The registration rollback finishes the dialog itself on
			// every path that owns it; the idempotent finish covers the
			// early returns that skip the rollback. A final arriving
			// later reconstructs the branch for its cleanup ACK.
			branch.routeFailed = true
			branch.failed.Store(true)
			dialogcore.Finish(branch.diag(), dialogcore.TerminationReasonExplicit, errors.Wrap(err), errors.Wrap(err))
			return
		}
	} else if !branch.failed.Load() {
		// A subsequent provisional on the same fork commits nothing;
		// Confirm only revalidates that it still belongs to the branch.
		_, _ = branch.diag().Confirm(res)
	}

	op.maybePreview(branch, res)
}

// maybePreview captures the branch's single early-media preview — the
// first valid 183 Session Progress carrying a usable body on an offered
// exchange without a Require 100rel tag, on a dialog that is still
// early — and, when a callback subscribed, queues its detached copy for
// delivery. Every other provisional leaves the preview mark alone.
func (op *InviteOperation) maybePreview(branch *inviteBranch, res *sip.Response) {
	if branch == nil || branch.failed.Load() || branch.previewDone || op.canceled() {
		return
	}
	if !op.offered || !res.Status.Equal(sip.ResponseStatusSessionProgress) {
		return
	}

	dlg := branch.diag()
	if dlg.Snapshot().State != dialog.StateEarly {
		// A 183 arriving after confirmation never starts a preview.
		return
	}

	body, err := msgBody(res.Body, res.Headers)
	if err != nil || len(body.Data) == 0 || requiresTag(res.Headers, "100rel") {
		return
	}

	branch.previewDone = true
	branch.preview = body
	// The stored preview is a wire fact: the final answer compares
	// against it whether or not a callback subscribed. The callback's
	// copy is detached so it can never corrupt that record.
	if cb := op.opts.OnEarlyMedia; cb != nil {
		preview := Body{Data: bytes.Clone(body.Data), ContentType: body.ContentType}
		op.notify.push(func() { cb(op.opCtx, dlg, preview) })
	}
}

// handleSuccess processes a 2xx response: a repeat only replays the
// prepared ACK, while a first 2xx negotiates once, confirms or
// constructs the branch, registers its route, and prepares then sends
// the cached ACK. Publication or cleanup admission happens exactly once
// after a successful send.
func (op *InviteOperation) handleSuccess(evt inviteAttemptEvent, res *sip.Response) {
	id, err := dialogcore.IDFromResponse(res)
	if err != nil {
		return
	}

	key := inviteBranchKey{att: evt.att, id: id}
	branch := op.branch(key)
	if branch != nil && branch.prepared != nil {
		// A duplicate 2xx on an ACKed — or ACK-prepared — fork replays
		// only the cached ACK, even after the branch's session was
		// removed or its route retired.
		op.sendAck(branch)
		return
	}

	routeFailed := branch != nil && branch.routeFailed
	if branch != nil && branch.failed.Load() && !routeFailed {
		return
	}
	if branch == nil || routeFailed {
		branch = op.newBranch(key, evt, res)
		if branch == nil {
			return
		}
		// A first-2xx branch confirms at construction; timing and the
		// ACK-pending mark precede registration and negotiation. A
		// routeFailed reconstruction needs the same fresh dialog: the
		// early one was terminated by the registration rollback.
		dlg := branch.diag()
		dialogcore.SetTiming(dlg, op.timing)
		dialogcore.SetUACAckPending(dlg)
		op.negotiate(branch, res)
		if !op.prepareAck(branch, evt, res) {
			return
		}
		if routeFailed {
			// The route failure already decided this fork: the
			// prepared ACK still leaves and replays, but nothing
			// re-registers, attaches a session, or opens a BYE on a
			// route the manager never published.
			branch.usable = false
		} else if err := op.ua.registerBranch(op.opCtx, branch.sb, branch.usable && !op.canceled()); err != nil {
			// A branch whose route never published still ACKs — the
			// cached message leaves and replays — but it can neither
			// publish a session nor open a BYE exchange, so unusable
			// steers it to the local finish.
			branch.usable = false
		}
	} else {
		op.negotiate(branch, res)
		if !op.confirm(branch, res) {
			return
		}
		if !op.prepareAck(branch, evt, res) {
			return
		}
	}

	branch.res = evt.res
	op.sendAck(branch)
}

// newBranch constructs the dialog branch for a 2xx that never saw an early
// response: [dialog.NewUAC] on the attempt's element produces a directly
// confirmed dialog. It reports nil for a non-establishing 2xx.
func (op *InviteOperation) newBranch(key inviteBranchKey, evt inviteAttemptEvent, res *sip.Response) *inviteBranch {
	elm := attemptElem(evt)
	dlg, err := dialog.NewUAC(elm, evt.req.Message(), res)
	if err != nil {
		return nil
	}

	branch := &inviteBranch{att: evt.att, elm: elm, sb: newSessBranch(dlg, elm)}
	op.setBranch(key, branch)
	return branch
}

// confirm promotes an existing early branch to confirmed: the
// ACK-pending mark and timing precede the state transition, and the
// same dialog instance is promoted — never rebound. A confirmed dialog
// reports true without further work.
func (op *InviteOperation) confirm(branch *inviteBranch, res *sip.Response) bool {
	dlg := branch.diag()
	if dlg.Snapshot().State == dialog.StateEarly {
		dialogcore.SetTiming(dlg, op.timing)
		dialogcore.SetUACAckPending(dlg)
		if _, err := dlg.Confirm(res); err != nil {
			// The response cannot confirm this branch — a mismatch or a
			// dialog already terminated. Nothing can be ACKed, so the
			// branch is finished locally.
			branch.failed.Store(true)
			err = errors.Wrap(err)
			dialogcore.Finish(dlg, dialogcore.TerminationReasonExplicit, err, err)
			return false
		}
	}
	return true
}

// negotiate runs the branch's one offer/answer decision and stores its
// usability outcome. For an offered exchange the 2xx body is the remote
// answer — matched against the branch's own preview when one exists and
// validated by the negotiator once; for an offerless exchange it is the
// remote offer answered through the negotiator, whose answer rides the
// ACK even when the returned error marks the branch unusable.
func (op *InviteOperation) negotiate(branch *inviteBranch, res *sip.Response) {
	// One decision per branch, and none after the wire scope ended or a
	// forced teardown landed. A canceled offered exchange skips the
	// application answer validation entirely, while an offerless one
	// still answers the remote offer for the cleanup ACK.
	if branch.negotiated || op.forcedCleanup() || op.wireCtx.Err() != nil ||
		(op.offered && op.canceled()) {
		return
	}
	branch.negotiated = true
	branch.usable = true

	body, err := msgBody(res.Body, res.Headers)
	if err != nil {
		branch.usable = false
		return
	}
	if len(body.Data) == 0 {
		// A bodyless final cannot satisfy a stored preview.
		branch.usable = !branch.previewDone
		return
	}

	if !op.offered {
		if op.neg == nil {
			// The exchange carried no offer and no negotiator can
			// answer the remote one: the fork follows the unusable
			// path — ACK then cleanup — rather than publishing a
			// session whose offer was never answered.
			branch.usable = false
			return
		}
		// After the cancellation commit the application context is
		// done, so the remote offer is answered under the bounded
		// wire-cleanup scope solely to carry it on the ACK.
		ctx := op.opCtx
		if op.canceled() {
			ctx = op.wireCtx
		}
		ans, err := op.neg.MakeAnswer(ctx, branch.diag().ID(), body)
		opts, normErr := normalizeBody(ans)
		if normErr != nil || len(opts.Body) == 0 {
			// An answer that cannot ride the ACK — empty or
			// unbuildable — leaves nothing the fork can publish with.
			branch.usable = false
			return
		}
		branch.ackOpts = opts
		branch.usable = err == nil
		return
	}
	if branch.previewDone && !sameAnswer(branch.preview, body) {
		branch.usable = false
		return
	}

	if op.neg != nil {
		if err := op.neg.OnAnswer(op.opCtx, branch.diag().ID(), body); err != nil {
			branch.usable = false
		}
	}
}

// prepareAck builds and caches the branch's complete ACK — including
// any negotiated answer — before its first send. A built ACK is
// retained for replay until the response window closes; a branch that
// cannot produce one is finished locally. Only a wire send failure
// leaves the prepared ACK for replay.
func (op *InviteOperation) prepareAck(branch *inviteBranch, evt inviteAttemptEvent, res *sip.Response) bool {
	if branch.prepared != nil {
		return true
	}

	ack, err := branch.diag().NewAck(evt.req.Message(), res, branch.ackOpts)
	if err != nil {
		branch.failed.Store(true)
		err = errors.Wrap(err)
		dialogcore.Finish(branch.diag(), dialogcore.TerminationReasonExplicit, err, err)
		return false
	}

	branch.prepared = ack
	return true
}

// sendAck dispatches a fresh copy of the branch's cached ACK
// statelessly through its attempt's element on the wire-cleanup
// context, so an ACK admitted before a forced teardown is still
// cancellable, while one admitted after never starts. Only a
// successful send marks the dialog ACK-sent and admits publication or
// the cleanup worker; a transient failure keeps the prepared ACK for
// the next duplicate 2xx without renegotiating.
func (op *InviteOperation) sendAck(branch *inviteBranch) {
	if op.forcedCleanup() || op.wireCtx.Err() != nil {
		return
	}
	// The UAC session stages before the wire send: a dialog that
	// terminates while the send is in flight keeps an attachable
	// session, and a failed send retains it for the next replay.
	if !branch.acked && branch.usable && !op.canceled() && branch.sess == nil {
		sess := newSess(branch.sb, op.timing)
		if sess.Dialog() == nil {
			branch.usable = false
		} else {
			branch.sess = sess
		}
	}

	ack, _ := branch.prepared.Clone().(*sip.RequestEnvelope)
	if err := branch.elm.SendRequestStateless(op.wireCtx, ack); err != nil {
		return
	}

	dlg := branch.diag()
	dialogcore.MarkUACAckSent(dlg)
	if branch.acked {
		return
	}

	branch.acked = true
	if branch.usable && !op.canceled() {
		op.publish(branch)
	} else {
		op.startCleanup(branch)
	}
}

// publish commits the branch's session: the handle and the detached 2xx
// enter operation state before the ordered queue delivers OnSession, so
// First, Sessions, and Wait never wait on the callback. The decision
// races the cancellation commit under one operation lock — whoever wins
// decides the branch's fate: a published session stays app-owned, a
// canceled one takes the cleanup path with its route already registered.
func (op *InviteOperation) publish(branch *inviteBranch) {
	sess := branch.sess
	if sess == nil {
		// Unreachable for a usable branch ACKed on a live wire scope —
		// staging precedes the send — but defended as a cleanup
		// admission.
		op.startCleanup(branch)
		return
	}
	// A dialog that already committed — a remote BYE racing the ACK
	// send — still publishes: reconcile the staged session's terminal
	// state before the handle enters operation state, so Done is
	// already observable to the application.
	if term, ok := dialogcore.TerminalResult(sess.Dialog()); ok {
		sess.finish(errors.Wrap(sessOutcome(term)))
	}

	op.mu.Lock()
	if op.canceledLocked() {
		op.mu.Unlock()
		op.startCleanup(branch)
		return
	}
	first := len(op.sessions) == 0
	if first {
		op.firstRes = cloneOpRes(branch.res)
	}
	op.sessions = append(op.sessions, sess)
	sess.publish()
	op.mu.Unlock()

	if first {
		close(op.firstCh)
	}
	if cb := op.opts.OnSession; cb != nil {
		op.notify.push(func() { cb(op.opCtx, sess) })
	}
}

// startCleanup admits exactly one tracked worker running the branch
// dialog's bounded Terminate. It never blocks response observation,
// sibling processing, or waiters: the worker carries its own uncanceled
// context so an operation-ending cancellation cannot veto the wire
// cleanup it already admitted. The forced teardown commits local
// finishes instead: an admission after it lands never opens a new BYE
// exchange.
func (op *InviteOperation) startCleanup(branch *inviteBranch) {
	if branch.cleaned {
		return
	}

	branch.cleaned = true
	d := branch.diag()
	if op.forcedCleanup() || op.wireCtx.Err() != nil {
		dialogcore.Finish(d, dialogcore.TerminationReasonExplicit, nil, nil)
		return
	}

	op.cleanupWG.Go(func() {
		_ = d.Terminate(context.WithoutCancel(op.opCtx), nil)
	})
}

// retireEarly finishes every still-early branch bound to att — the
// attempt boundary for branches that never confirmed. Only early
// dialogs are touched: confirmed branches belong to their session or
// cleanup path, and failed ones already hold a terminal result.
func (op *InviteOperation) retireEarly(att *inviteAttempt) {
	for _, b := range op.branchesSnap() {
		if b.att != att || b.failed.Load() {
			continue
		}
		if d := b.diag(); d.Snapshot().State == dialog.StateEarly {
			dialogcore.Finish(d, dialogcore.TerminationReasonExplicit, nil, nil)
		}
	}
}

// sweepBranches finishes every branch the closing observation window
// strands: early dialogs and prepared branches whose ACK never left —
// exhausted retries end through the internal finish path, never a
// graceful exchange. Published sessions and admitted cleanup workers
// keep their own lifecycles. The coordinator inserts every branch and
// runs this once after the last event, so the map is released under
// the same lock before the finishes run.
func (op *InviteOperation) sweepBranches() {
	op.mu.Lock()
	branches := op.branches
	op.branches = nil
	op.mu.Unlock()

	for _, b := range branches {
		d := b.diag()
		switch {
		case d.Snapshot().State == dialog.StateEarly:
			dialogcore.Finish(d, dialogcore.TerminationReasonExplicit, nil, nil)
		case b.prepared != nil && !b.acked:
			dialogcore.Finish(d, dialogcore.TerminationReasonExplicit, nil, nil)
		}
	}
}

// branch returns the recorded branch for key, or nil.
func (op *InviteOperation) branch(key inviteBranchKey) *inviteBranch {
	op.mu.Lock()
	defer op.mu.Unlock()
	return op.branches[key]
}

// setBranch stores the branch under key.
func (op *InviteOperation) setBranch(key inviteBranchKey, branch *inviteBranch) {
	op.mu.Lock()
	op.branches[key] = branch
	op.mu.Unlock()
}

// branchesSnap returns a detached slice of the recorded branches.
func (op *InviteOperation) branchesSnap() []*inviteBranch {
	op.mu.Lock()
	defer op.mu.Unlock()

	out := make([]*inviteBranch, 0, len(op.branches))
	for _, b := range op.branches {
		out = append(out, b)
	}
	return out
}

// canceled reports whether the cancellation commit already happened —
// an explicit Cancel or the operation context's end. A canceled
// operation still ACKs prepared branches but publishes no new progress,
// preview, or session.
func (op *InviteOperation) canceled() bool {
	op.mu.Lock()
	defer op.mu.Unlock()
	return op.canceledLocked()
}

// canceledLocked is the mu-held form of canceled: the commit flags and
// the publication decision share the lock, so a racing Cancel, forced
// teardown, and publish always observe exactly one winner. The forced
// commit can precede the operation context's end — the wire-cleanup
// context dies first on Close — so the flags, not the ctx, gate it.
func (op *InviteOperation) canceledLocked() bool {
	return op.canceling || op.forced || op.opCtx.Err() != nil
}
