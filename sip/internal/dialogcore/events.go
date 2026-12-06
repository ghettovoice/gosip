package dialogcore

import (
	"context"

	"github.com/ghettovoice/gosip/internal/shared"
	"github.com/ghettovoice/gosip/sip"
)

// TerminationReason identifies how a [Dialog] ended.
type TerminationReason uint8

const (
	// TerminationExplicit marks a dialog ended by explicit local
	// termination without a completed wire exchange: an early or
	// unregistered dialog close, an acknowledgment wait that expired
	// without Timer L evidence, or a force-finish.
	TerminationExplicit TerminationReason = iota + 1
	// TerminationRemoteBye marks a dialog ended by a remote BYE request.
	TerminationRemoteBye
	// TerminationLocalBye marks a dialog ended by its own BYE exchange.
	TerminationLocalBye
	// TerminationTimeout marks a dialog ended after the initial INVITE
	// server transaction's Timer L expired normally without an ACK.
	TerminationTimeout
	// TerminationManagerClosed marks a dialog force-finished by manager
	// teardown without any SIP exchange.
	TerminationManagerClosed
)

// Termination is the committed terminal result of a [Dialog]. Reason
// classifies how the dialog ended, Cause carries the application-supplied
// cause recorded separately from the outcome, and Err is the outcome
// error returned to terminating callers — nil for a clean end.
type Termination struct {
	Reason TerminationReason
	Cause  error
	Err    error
}

// stickyTopic records one committed lifecycle event and its subscribers.
// Deliveries are queued on the owning dialog and replayed once to binds
// made after the commit, all under the dialog mutex.
type stickyTopic[T any] struct {
	committed bool
	payload   T
	subs      shared.CallbackManager[func(T)]
}

// queuedDelivery is one serialized observer delivery on the dialog
// queue. terminal marks deliveries of the committed terminal result —
// including its replays — which a failed staging scope must keep: the
// terminal commit is irrevocable, so its notification can never be
// discarded.
type queuedDelivery struct {
	run      func()
	terminal bool
}

// commitTopicLocked commits topic to payload once and queues one delivery
// to every current subscriber after the dialog's previously queued
// deliveries. clone detaches the payload per subscriber; it may be nil
// for values that are already immutable. terminal marks the queued
// delivery as terminal-event work a failed setup discard keeps. It must
// be called with dlg.mu held.
func commitTopicLocked[T any](dlg *Dialog, topic *stickyTopic[T], payload T, clone func(T) T, terminal bool) {
	if topic.committed {
		return
	}

	topic.committed = true
	topic.payload = payload
	dlg.queueLocked(func() {
		for cb := range topic.subs.All() {
			if clone != nil {
				cb(clone(payload))
			} else {
				cb(payload)
			}
		}
	}, terminal)
}

// queueLocked appends one delivery to the dialog queue and must be called
// with d.mu held.
func (d *Dialog) queueLocked(fn func(), terminal bool) {
	d.pending = append(d.pending, queuedDelivery{run: fn, terminal: terminal})
}

// maybeDrainLocked starts the serialized delivery drain when the queue
// holds work, no setup hold is active, and no drain is running. It must
// be called with d.mu held; the drain itself runs outside the lock so
// observers never block the committing FSM action or wire progress.
func (d *Dialog) maybeDrainLocked() {
	if d.holds > 0 || d.draining || len(d.pending) == 0 {
		return
	}

	d.draining = true
	go d.drain()
}

// drain delivers queued notifications one at a time in commit order. A
// blocked observer stalls only this dialog's later deliveries; signals
// and state commits never wait on it.
func (d *Dialog) drain() {
	for {
		d.mu.Lock()
		if d.holds > 0 || len(d.pending) == 0 {
			d.draining = false
			d.mu.Unlock()
			return
		}

		delivery := d.pending[0]
		d.pending[0] = queuedDelivery{}
		d.pending = d.pending[1:]
		d.mu.Unlock()

		delivery.run()
	}
}

// BindConfirmedHandler binds fn to the dialog's confirmation event. The
// handler receives the committed dialog snapshot once: subscribers bound
// before the transition are invoked in commit order, and a bind made
// after the event committed receives one replay of the same snapshot.
// The returned unbind stops later deliveries for this handler.
func (d *Dialog) BindConfirmedHandler(fn func(Snapshot)) (unbind func()) {
	if fn == nil {
		return func() {}
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if d.confirmedEv.committed {
		snap := d.confirmedEv.payload.clone()
		d.queueLocked(func() { fn(snap) }, false)
		d.maybeDrainLocked()
		return func() {}
	}
	return d.confirmedEv.subs.Add(fn)
}

// BindAcknowledgedHandler binds fn to the dialog's first-ACK event on a
// UAS dialog. Subscribers receive a detached clone of the first matching
// ACK envelope; a bind made after the event committed receives one replay
// of it. The returned unbind stops later deliveries for this handler.
func (d *Dialog) BindAcknowledgedHandler(fn func(*sip.RequestEnvelope)) (unbind func()) {
	if fn == nil {
		return func() {}
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if d.ackedEv.committed {
		env := d.ackedEv.payload.Clone().(*sip.RequestEnvelope) //nolint:forcetypeassert // the concrete type is fixed by construction
		d.queueLocked(func() { fn(env) }, false)
		d.maybeDrainLocked()
		return func() {}
	}
	return d.ackedEv.subs.Add(fn)
}

// BindTerminatedHandler binds fn to the dialog's termination event.
// Subscribers receive the committed [Termination] exactly once; a bind
// made after termination replayed the identical committed result. The
// returned unbind stops later deliveries for this handler.
func (d *Dialog) BindTerminatedHandler(fn func(Termination)) (unbind func()) {
	if fn == nil {
		return func() {}
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if d.termEv.committed {
		term := d.termEv.payload
		d.queueLocked(func() { fn(term) }, true)
		d.maybeDrainLocked()
		return func() {}
	}
	return d.termEv.subs.Add(fn)
}

// Acknowledged returns a channel closed when the UAS dialog records its
// first matching ACK. The signal is sticky: receivers observe a
// previously recorded ACK as an already-closed channel.
func (d *Dialog) Acknowledged() <-chan struct{} { return d.ackedCh }

// ReceivedAck returns a detached clone of the first matching ACK the UAS
// dialog recorded, or nil before any ACK arrives.
func (d *Dialog) ReceivedAck() *sip.RequestEnvelope {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.recvAck == nil {
		return nil
	}
	return d.recvAck.Clone().(*sip.RequestEnvelope) //nolint:forcetypeassert // the concrete type is fixed by construction
}

// Done returns a channel closed when the dialog's terminal result is
// committed. The signal is sticky and does not wait for observer
// deliveries.
func (d *Dialog) Done() <-chan struct{} { return d.done }

// CloseStarted is a sticky signal for local close admission or a
// terminal commit, independent of public event delivery.
func CloseStarted(d *Dialog) <-chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closeStarted == nil {
		d.closeStarted = make(chan struct{})
		if d.termSet || d.reg != nil && d.reg.claimed {
			d.signalCloseStartedLocked()
		}
	}
	return d.closeStarted
}

func (d *Dialog) signalCloseStartedLocked() {
	if d.closeStarted != nil {
		select {
		case <-d.closeStarted:
		default:
			close(d.closeStarted)
		}
	}
}

// TerminalResult returns the dialog's committed terminal result and
// whether termination has been committed. It never blocks.
func TerminalResult(dlg *Dialog) (Termination, bool) {
	dlg.mu.Lock()
	defer dlg.mu.Unlock()
	return dlg.term, dlg.termSet
}

// WithBranchSetup runs install while holding back delivery of the
// dialog's queued event notifications, including subscription replay.
// State transitions and sticky protocol signals still commit; a
// successful install releases every queued delivery in commit order,
// while a failed install discards the notifications queued since the
// hold was taken — except committed terminal deliveries, which must
// still reach their subscribers — so an abandoned setup cannot notify
// half-installed subscribers. Holds nest; only the outermost release
// drains the queue.
func WithBranchSetup(dlg *Dialog, install func() error) error {
	dlg.mu.Lock()
	mark := len(dlg.pending)
	dlg.holds++
	dlg.mu.Unlock()

	err := install()

	dlg.mu.Lock()
	defer dlg.mu.Unlock()

	dlg.holds--
	dlg.releaseHoldLocked()
	if err != nil {
		dlg.discardPendingLocked(mark)
	}
	dlg.maybeDrainLocked()
	return err
}

// releaseHoldLocked lets a close exchange parked on the staging boundary
// re-evaluate the BYE gate once the outermost staging scope ended. It
// must be called with d.mu held and d.holds already decremented.
func (d *Dialog) releaseHoldLocked() {
	if d.holds == 0 && d.holdCh != nil {
		close(d.holdCh)
		d.holdCh = nil
	}
}

// discardPendingLocked drops the deliveries queued since position mark,
// keeping any committed terminal deliveries and their replays: the
// terminal commit is irrevocable, so its notification survives a failed
// staging discard. It must be called with d.mu held.
func (d *Dialog) discardPendingLocked(mark int) {
	if len(d.pending) <= mark {
		return
	}
	kept := d.pending[:mark]
	for _, delivery := range d.pending[mark:] {
		if delivery.terminal {
			kept = append(kept, delivery)
		}
	}
	clear(d.pending[len(kept):])
	d.pending = kept
}

// discardStagedLocked un-commits the confirmation and acknowledgment
// notifications staged during a confirmation scope so a failed staged
// send delivers neither: it drops every still-queued confirmation and
// ACK delivery, including replays queued before the scope's own hold —
// but never a committed terminal delivery — and clears both payloads.
// The detached ACK copy goes with them: a discarded acceptance must not
// leave answer material for a later consumer. The subscriber managers
// stay installed: unbind closures handed out earlier can still be
// running, so the managers must not be swapped out from under them. It
// must be called with d.mu held.
func (d *Dialog) discardStagedLocked() {
	d.discardPendingLocked(0)
	d.confirmedEv.committed = false
	d.confirmedEv.payload = Snapshot{}
	d.ackedEv.committed = false
	d.ackedEv.payload = nil
	d.recvAck = nil
}

// recordAckLocked records the first matching ACK envelope on a confirmed
// UAS dialog: it stores a detached copy, closes the sticky acknowledged
// signal, opens the BYE gate, and commits the acknowledged event. It
// must be called with d.mu held; a later or non-matching ACK is a no-op.
func (d *Dialog) recordAckLocked(req *sip.RequestEnvelope) {
	if d.termSet || d.role != RoleUAS || d.state != StateConfirmed || d.recvAck != nil {
		return
	}

	d.recvAck = req.Clone().(*sip.RequestEnvelope) //nolint:forcetypeassert // the concrete type is fixed by construction
	if d.ackedCh != nil {
		close(d.ackedCh)
	}

	d.openGateLocked()
	commitTopicLocked(d, &d.ackedEv, req, func(env *sip.RequestEnvelope) *sip.RequestEnvelope {
		return env.Clone().(*sip.RequestEnvelope) //nolint:forcetypeassert // the concrete type is fixed by construction
	}, false)
}

// openGateLocked opens the BYE gate once: either a matching ACK arrived
// or the bound initial INVITE transaction recorded normal Timer L expiry.
// It must be called with d.mu held.
func (d *Dialog) openGateLocked() {
	if d.gateOpen || d.gateCh == nil {
		return
	}

	d.gateOpen = true
	close(d.gateCh)
}

// recordGateTimeout records the Timer L evidence that opens the BYE gate
// without an ACK and captures the preferred terminal result for a later
// waiting close. It never commits termination itself.
func (d *Dialog) recordGateTimeout() {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.termSet {
		return
	}

	if d.recvAck == nil && d.gateRes == nil {
		cause := d.ackCause
		if cause == nil {
			cause = context.DeadlineExceeded
		}
		d.gateRes = &Termination{Reason: TerminationTimeout, Cause: cause, Err: cause}
	}
	d.openGateLocked()
}

// Finish commits the dialog's terminal result exactly once and reports
// whether this call committed it. A gate-recorded Timer L timeout takes
// precedence over an ordinary local close reason. The commit closes the
// done signal, cancels the admitted close exchange, drops the
// registration reference through the retire hook, unbinds transaction
// watchers, and queues the termination event — all outside-lock work
// runs after the state mutation, never under dlg.mu.
func Finish(dlg *Dialog, reason TerminationReason, cause, outcome error) bool {
	dlg.mu.Lock()
	cleanup := dlg.finishLocked(reason, cause, outcome)
	if cleanup != nil {
		dlg.maybeDrainLocked()
	}
	dlg.mu.Unlock()

	if cleanup == nil {
		return false
	}
	cleanup()
	return true
}

// finishLocked performs the terminal state mutation and queues the
// termination event while dlg.mu is held. It returns nil when the
// terminal result was already committed; otherwise it returns the
// cleanup — close-exchange cancel, watcher unbinds, and the retire hook —
// which the caller must run after releasing dlg.mu. It never drains.
func (d *Dialog) finishLocked(reason TerminationReason, cause, outcome error) (cleanup func()) {
	if d.termSet {
		return nil
	}

	if d.gateRes != nil && (reason == TerminationExplicit || reason == TerminationLocalBye) {
		rec := *d.gateRes
		reason, cause, outcome = rec.Reason, rec.Cause, rec.Err
	}
	d.termSet = true
	d.signalCloseStartedLocked()
	d.state = StateTerminated
	d.term = Termination{Reason: reason, Cause: cause, Err: outcome}
	if d.done != nil {
		close(d.done)
	}
	cancel := d.closeCancel
	d.closeCancel = nil
	watches := d.invWatches
	d.invWatches = nil
	// The terminal commit detaches the registration lease itself — the
	// retire hook below removes the manager's route — so no tentative or
	// published registration survives it and re-registration is
	// impossible once termSet landed above.
	d.reg = nil
	retire := d.retireHook
	d.retireHook = nil
	// Managed re-INVITE state dies with the dialog; ACK waiters are
	// dropped, never closed — teardown observers have the done signal.
	d.reInvite = nil
	d.reInviteAcks = nil
	commitTopicLocked(d, &d.termEv, d.term, nil, true)
	return termCleanup(cancel, watches, retire)
}

// termCleanup builds the terminal commit's outside-lock cleanup: it
// cancels the admitted close exchange, unbinds the released transaction
// watchers, and runs the registration retire hook. The returned function
// must run only after the dialog mutex is released.
func termCleanup(cancel context.CancelFunc, watches []*inviteWatch, retire func()) func() {
	return func() {
		if cancel != nil {
			cancel()
		}
		for _, watch := range watches {
			watch.unbind()
		}
		if retire != nil {
			retire()
		}
	}
}
