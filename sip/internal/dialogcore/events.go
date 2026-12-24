package dialogcore

import (
	"context"
	"slices"
	"sync/atomic"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
)

// Event is a committed dialog lifecycle notification. Its concrete type
// is ConfirmedEvent, AcknowledgedEvent, or TerminatedEvent.
type Event interface{ clone() Event }

// EventHandler observes a dialog's committed lifecycle events.
type EventHandler interface {
	HandleEvent(evt Event)
}

// EventHandlerFunc adapts a function to [EventHandler].
type EventHandlerFunc func(Event)

func (f EventHandlerFunc) HandleEvent(evt Event) { f(evt) }

// ConfirmedEvent reports an unversioned observation at confirmation, not a recovery commit.
type ConfirmedEvent struct{ Snapshot Snapshot }

func (e ConfirmedEvent) clone() Event {
	return ConfirmedEvent{Snapshot: e.Snapshot.clone()}
}

// AcknowledgedEvent reports the first matching initial ACK on a UAS dialog.
type AcknowledgedEvent struct{ Ack *sip.RequestEnvelope }

func (e AcknowledgedEvent) clone() Event {
	return AcknowledgedEvent{Ack: e.Ack.Clone().(*sip.RequestEnvelope)} //nolint:forcetypeassert // the concrete type is fixed by construction
}

// TerminatedEvent reports the dialog's committed terminal result.
type TerminatedEvent struct{ Termination Termination }

func (e TerminatedEvent) clone() Event { return e }

// TerminationReason identifies how a [Dialog] ended.
type TerminationReason uint8

const (
	// TerminationReasonExplicit marks a dialog ended by explicit local
	// termination without a completed wire exchange: an early or
	// unregistered dialog close, an acknowledgment wait that expired
	// without Timer L evidence, or a force-finish.
	TerminationReasonExplicit TerminationReason = iota + 1
	// TerminationReasonRemoteBye marks a dialog ended by a remote BYE request.
	TerminationReasonRemoteBye
	// TerminationReasonLocalBye marks a dialog ended by its own BYE exchange.
	TerminationReasonLocalBye
	// TerminationReasonTimeout marks a dialog ended after the initial INVITE
	// server transaction's Timer L expired normally without an ACK.
	TerminationReasonTimeout
	// TerminationReasonManagerClosed marks a dialog force-finished by manager
	// teardown without any SIP exchange.
	TerminationReasonManagerClosed
)

func (r TerminationReason) String() string {
	switch r {
	case TerminationReasonExplicit:
		return "explicit"
	case TerminationReasonRemoteBye:
		return "remote_bye"
	case TerminationReasonLocalBye:
		return "local_bye"
	case TerminationReasonTimeout:
		return "timeout"
	case TerminationReasonManagerClosed:
		return "manager_closed"
	default:
		return "unknown"
	}
}

// Termination is the committed terminal result of a [Dialog]. Reason
// classifies how the dialog ended, Cause carries the application-supplied
// cause recorded separately from the outcome, and Err is the outcome
// error returned to terminating callers — nil for a clean end.
type Termination struct {
	Reason TerminationReason
	Cause  error
	Error  error
}

type evtSubscription struct {
	hnd      EventHandler
	canceled atomic.Bool
}

func (s *evtSubscription) deliver(evt Event) {
	if !s.canceled.Load() {
		s.hnd.HandleEvent(evt.clone())
	}
}

// isTermEvt identifies notifications that must survive staging rollback.
func isTermEvt(evt Event) bool {
	_, ok := evt.(TerminatedEvent)
	return ok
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

// commitEvtLocked appends a committed event and queues delivery to the
// subscribers present at commit. Binds after commit get a targeted replay
// instead, even if the original delivery has not drained yet. It must be
// called with d.mu held.
func (d *Dialog) commitEvtLocked(evt Event) {
	d.evts = append(d.evts, evt)
	subs := slices.Collect(d.evtSubs.All())
	if len(subs) == 0 {
		return
	}
	d.queueLocked(func() {
		for _, sub := range subs {
			sub.deliver(evt)
		}
	}, isTermEvt(evt))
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

// BindEventHandler queues one replay of each already committed event in
// commit order, followed by future events. The handler runs outside the
// dialog lock on the serialized delivery queue without blocking protocol
// processing. Each handler receives detached confirmation and ACK data.
// The returned unbind is idempotent, stops pending deliveries, and does
// not wait for an in-flight callback. A nil handler or nil [EventHandlerFunc]
// returns a no-op.
func (d *Dialog) BindEventHandler(hnd EventHandler) (unbind func()) {
	if hnd == nil {
		return func() {}
	}
	if f, ok := hnd.(EventHandlerFunc); ok && f == nil {
		return func() {}
	}

	sub := &evtSubscription{hnd: hnd}

	d.mu.Lock()
	defer d.mu.Unlock()

	var remove func()
	if !d.termSet {
		remove = d.evtSubs.Add(sub)
	}
	for _, ev := range d.evts {
		d.queueLocked(func() { sub.deliver(ev) }, isTermEvt(ev))
	}
	d.maybeDrainLocked()
	return func() {
		sub.canceled.Store(true)
		if remove != nil {
			remove()
		}
	}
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
func CloseStarted(dlg *Dialog) <-chan struct{} {
	dlg.mu.Lock()
	defer dlg.mu.Unlock()

	if dlg.closeStarted == nil {
		dlg.closeStarted = make(chan struct{})
		if dlg.termSet || dlg.reg != nil && dlg.reg.claimed {
			dlg.signalCloseStartedLocked()
		}
	}
	return dlg.closeStarted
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
	dirty := dlg.dirty
	dlg.holds++
	dlg.mu.Unlock()

	err := install()

	dlg.mu.Lock()
	defer dlg.mu.Unlock()

	dlg.holds--
	if err != nil {
		dlg.discardPendingLocked(mark)
		if !dlg.termSet {
			dlg.dirty = dirty
		}
	}
	dlg.releaseHoldLocked()
	dlg.maybeDrainLocked()
	return errors.Wrap(err)
}

// releaseHoldLocked lets a close exchange parked on the staging boundary
// re-evaluate the BYE gate once the outermost staging scope ended. It
// must be called with d.mu held and d.holds already decremented.
func (d *Dialog) releaseHoldLocked() {
	d.flushSnapLocked()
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
	d.evts = slices.DeleteFunc(d.evts, func(ev Event) bool { return !isTermEvt(ev) })
	d.recvAck = nil
}

// recordAckLocked records the first matching ACK envelope on a confirmed
// UAS dialog: it stores a detached copy, closes the sticky acknowledged
// signal, opens the BYE gate, and commits the acknowledged event. It
// must be called with d.mu held; a later or non-matching ACK is a no-op.
func (d *Dialog) recordAckLocked(req *sip.RequestEnvelope) {
	if d.termSet || d.role != RoleUAS || d.state != StateConfirmed || d.initialAckLocked() {
		return
	}

	d.recvAck = req.Clone().(*sip.RequestEnvelope) //nolint:forcetypeassert // the concrete type is fixed by construction
	if d.ackedCh != nil {
		close(d.ackedCh)
	}

	d.openGateLocked()
	d.commitSnapLocked()
	d.commitEvtLocked(AcknowledgedEvent{Ack: d.recvAck})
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

	if !d.initialAckLocked() && d.gateRes == nil {
		cause := d.ackCause
		if cause == nil {
			cause = context.DeadlineExceeded
		}
		d.gateRes = &Termination{
			Reason: TerminationReasonTimeout,
			Cause:  cause,
			Error:  cause,
		}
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
	cleanup := dlg.finishLocked(reason, errors.Wrap(cause), errors.Wrap(outcome))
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

	if d.gateRes != nil && (reason == TerminationReasonExplicit || reason == TerminationReasonLocalBye) {
		rec := *d.gateRes
		reason, cause, outcome = rec.Reason, rec.Cause, rec.Error
	}
	d.termSet = true
	d.signalCloseStartedLocked()
	d.state = StateTerminated
	d.term = Termination{Reason: reason, Cause: cause, Error: outcome}
	// Select snapshot recipients before retiring either the lease or the
	// object bindings. Already queued deliveries drain independently.
	d.commitSnapLocked()
	d.snapBinds.Retire()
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
	d.commitEvtLocked(TerminatedEvent{Termination: d.term})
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
