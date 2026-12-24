package useragent

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/shared"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
)

// sessState distinguishes an active session from its committed terminal
// result.
type sessState uint8

const (
	sessStateActive sessState = iota + 1
	sessStateClosed
)

// Session is one established session bound to a single confirmed dialog
// branch. The branch's dialog carries the wire semantics — the shared
// BYE exchange, the acknowledgment gate, and the committed
// termination result — while the session adds the lifecycle
// surface: the bound dialog accessor, the sticky Done signal, the
// terminating call, and once-only event subscriptions.
type Session struct {
	// branch is the session's owning dialog branch. Every candidate
	// branch holds only its own mutex during attachment, so the
	// ownership claim is an atomic compare-and-swap: exactly one branch
	// can ever install itself.
	branch atomic.Pointer[sessBranch]

	// mu serializes the lifecycle state, the committed outcome, and the
	// event subscriptions under one lock, so a bind and a terminal
	// commit can never interleave into both an enqueue and a replay.
	// done closes inside the same critical section as the outcome commit
	// and the internal association's retirement — a closed Done already
	// guarantees the registry drop — while subscriber callbacks always
	// dispatch detached and outside the lock.
	mu        sync.Mutex
	state     sessState
	outcome   error
	published bool
	done      chan struct{}
	evtSubs   shared.CallbackManager[SessionEventHandler]

	// reInvite is sealed as soon as dialog close starts.
	// Its lock is leaf: no gate code ever calls back
	// into the session.
	reInvite reInviteState
}

// newSess attaches a fresh session to b's confirmed dialog branch,
// overrides the dialog's close-exchange budgets with timing, registers
// the association in the branch owner's internal session registry, and
// starts the internal termination observer. A session that cannot
// attach — the branch already owns a session, was sealed by a failed
// setup, or its dialog terminated — is returned unattached and never
// transitions.
func newSess(b *sessBranch, timing sip.TimingConfig) *Session {
	s := attachSess(b, timing)
	if s.branch.Load() != nil {
		go s.watch()
	}
	return s
}

// attachSess leaves watcher startup to the caller so restore can roll
// back a private association without racing terminal cleanup.
func attachSess(b *sessBranch, timing sip.TimingConfig) *Session {
	// The active state is set at construction, before attachSess
	// publishes the session into the branch — every reader after that
	// point observes it under s.mu. An unattached session keeps the
	// state but never transitions: its branch is nil, so Terminate
	// reports closed and finish is unreachable.
	s := &Session{
		state: sessStateActive, done: make(chan struct{}),
		reInvite: reInviteState{closing: dialogcore.CloseStarted(b.dlg)},
	}
	if !b.attachSess(s) {
		return s
	}
	dialogcore.SetTiming(b.dlg, timing)
	if ua := b.ownerUA(); ua != nil {
		dialogcore.StageSessionSnapshots(b.dlg, &ua.sessReg.snaps, b.origAOR)
		if ua.opts.OnReInvite != nil {
			dialogcore.BindReInvite(b.dlg, ua.opts.InviteServerTiming, s.recvReInvite)
		}
		ua.sessReg.add(s)
	}
	return s
}

// publish makes an attached active session available to the user agent's
// lookup exactly once and reports whether this call published it.
func (s *Session) publish() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.published {
		return false
	}
	if b := s.branch.Load(); b != nil {
		if ua := b.ownerUA(); ua != nil {
			active := s.state == sessStateActive
			if active {
				ua.sessReg.publish(s)
			}
			// A BYE racing the initial ACK may have already retired the
			// live association. The public handle still owns its final commit.
			dialogcore.PublishSessionSnapshots(b.dlg)
			s.published = true
			return active
		}
	}
	return false
}

// Dialog returns the session's bound dialog, or nil when the session
// never attached to a branch.
func (s *Session) Dialog() *dialog.Dialog {
	if b := s.branch.Load(); b != nil {
		return b.dlg
	}
	return nil
}

// Done returns a channel closed once the session's terminal outcome is
// committed — by a local close exchange, a remote BYE, or a forced
// finish — regardless of how the commit was reached. The signal is
// sticky and precedes every subscriber delivery; it does not wait for
// public callbacks.
func (s *Session) Done() <-chan struct{} { return s.done }

// sendReady preserves terminal results even if startup never committed.
func (b *sessBranch) sendReady() bool {
	return dialogcore.SendReadinessOf(b.dlg).Ready() || b.dlg.State() == dialog.StateTerminated
}

// Terminate ends the session through the dialog's shared close exchange:
// the supplied cause is forwarded to the dialog termination event, while
// the call itself returns the committed outcome — nil for a clean end.
// Concurrent and repeated calls share exactly one wire BYE and one
// committed result; a caller whose ctx expires stops waiting alone and
// reports its context error, which never becomes the session outcome.
// A failed dialog BYE is classified as [ErrSessionByeFailed].
func (s *Session) Terminate(ctx context.Context, cause error) error {
	branch := s.branch.Load()
	if branch == nil {
		return errors.Wrap(NewClosedError())
	}
	dlg := branch.dlg

	if !branch.sendReady() {
		return errors.Wrap(NewNotStartedError())
	}
	err := dlg.Terminate(ctx, errors.Wrap(cause))
	if term, ok := dialogcore.TerminalResult(dlg); ok {
		// The dialog committed — possibly to a remote or forced result
		// this call never drove. Reconcile the committed outcome through
		// the session so the caller and the subscribers observe the same
		// sticky result.
		outcome := sessOutcome(term)
		if s.finish(errors.Wrap(outcome)) { //nolint:contextcheck // session termination is lifecycle-owned and has no caller context
			return errors.Wrap(outcome)
		}
		return errors.Wrap(s.result())
	}
	return errors.Wrap(err)
}

// SessionEvent is an observation of a committed session event.
// Its only current concrete type is [SessionTerminatedEvent].
type SessionEvent interface {
	sessEvt()
}

// SessionTerminatedEvent reports the session's committed termination outcome.
type SessionTerminatedEvent struct {
	// Error is the committed outcome, nil for a clean end.
	Error error
}

func (SessionTerminatedEvent) sessEvt() {}

// SessionEventHandler observes committed events on a session.
type SessionEventHandler interface {
	HandleSessionEvent(evt SessionEvent)
}

// SessionEventHandlerFunc adapts a function to [SessionEventHandler].
type SessionEventHandlerFunc func(SessionEvent)

func (f SessionEventHandlerFunc) HandleSessionEvent(evt SessionEvent) { f(evt) }

// BindEventHandler binds handler to session events. The [SessionTerminatedEvent]
// is delivered exactly once on its own goroutine after [Session.Done] closes;
// a bind made after the commit replays the identical outcome instead of joining
// the subscriber set.
// The returned unbind is idempotent and removes a pending subscription;
// an already dispatched callback still runs to completion. A nil handler or
// nil [SessionEventHandlerFunc] returns a no-op.
func (s *Session) BindEventHandler(handler SessionEventHandler) (unbind func()) {
	if handler == nil {
		return func() {}
	}
	if f, ok := handler.(SessionEventHandlerFunc); ok && f == nil {
		return func() {}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.state == sessStateClosed {
		go handler.HandleSessionEvent(SessionTerminatedEvent{Error: s.outcome})
		return func() {}
	}
	return s.evtSubs.Add(handler)
}

// finish commits the session's terminal outcome once: it moves the
// session to closed, retires the branch owner's internal association,
// closes Done, and snapshots the subscribers — all inside the session
// lock — then dispatches one detached delivery per bound subscriber.
// It reports whether this call committed; a second commit attempt never
// replaces the stored outcome.
func (s *Session) finish(outcome error) bool {
	s.mu.Lock()
	if s.state != sessStateActive {
		s.mu.Unlock()
		return false
	}
	// The admission gate seals before the closure is published, so no
	// new negotiation can start once termination is observable.
	s.reInvite.seal()
	s.state = sessStateClosed
	s.outcome = outcome
	b := s.branch.Load()
	var ua *UserAgent
	if b != nil {
		ua = b.ownerUA()
		if ua != nil {
			ua.sessReg.remove(s)
		}
	}
	close(s.done)
	published := s.published
	subs := slices.Collect(s.evtSubs.All())
	s.evtSubs = shared.CallbackManager[SessionEventHandler]{}
	s.mu.Unlock()

	evt := SessionTerminatedEvent{Error: outcome}
	for _, h := range subs {
		go h.HandleSessionEvent(evt)
	}
	if ua != nil {
		ctx := context.Background()
		lvl := slog.LevelDebug
		if published {
			lvl = slog.LevelInfo
		}
		if logger := ua.opts.Logger; logger.Enabled(ctx, lvl) {
			term, _ := dialogcore.TerminalResult(b.dlg)
			logger.Log(ctx, lvl, "user agent session terminated",
				slog.Any("dialog", b.dlg),
				slog.String("reason", term.Reason.String()),
				slog.Bool("failed", outcome != nil),
			)
		}
	}
	return true
}

// result returns the committed outcome after the terminal transition.
func (s *Session) result() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return errors.Wrap(s.outcome)
}

// watch is the session's internal termination observer: it converts the
// dialog's terminal commit — however it was reached — into the session's
// own terminal transition. Public termination callbacks play no part, so
// a blocked observer can never delay the internal cleanup.
func (s *Session) watch() {
	branch := s.branch.Load()
	if branch == nil {
		return
	}
	<-s.reInvite.closing
	s.reInvite.seal()
	<-branch.dlg.Done()
	term, _ := dialogcore.TerminalResult(branch.dlg)
	s.finish(errors.Wrap(sessOutcome(term)))
}

// sessOutcome reduces the dialog's committed termination to the session
// outcome exposed by Terminate and the event subscriptions: a
// clean end reports nil — the application cause stays on the dialog
// termination event — and a failed dialog BYE exchange is classified as
// [ErrSessionByeFailed]. Every other committed error passes through
// unchanged.
func sessOutcome(term dialogcore.Termination) error {
	switch {
	case term.Error == nil:
		return nil
	case term.Reason == dialogcore.TerminationReasonLocalBye:
		return errors.Wrap(NewSessionByeFailedError(term.Error))
	default:
		return term.Error
	}
}
