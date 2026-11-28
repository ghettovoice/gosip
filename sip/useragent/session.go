package useragent

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/shared"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
)

// sessState is the session's private lifecycle marker, held above the
// dialog's own dialog FSM, which the session never mirrors: active while
// the session is usable, closing once a local termination is admitted,
// and closed once the dialog's terminal result committed — including a
// remote termination that never passed through Terminate.
type sessState uint8

const (
	sessActive sessState = iota + 1
	sessClosing
	sessClosed
)

// Session is one established session bound to a single confirmed dialog
// branch. The branch's dialog carries the wire semantics — the shared
// BYE exchange, the acknowledgment gate, and the committed
// termination result — while the session adds the lifecycle
// surface: the bound dialog accessor, the sticky Done signal, the
// terminating call, and once-only termination subscriptions.
type Session struct {
	// branch is the session's owning dialog branch. Every candidate
	// branch holds only its own mutex during attachment, so the
	// ownership claim is an atomic compare-and-swap: exactly one branch
	// can ever install itself.
	branch atomic.Pointer[sessBranch]

	// mu serializes the lifecycle state, the committed outcome, and the
	// termination subscriptions under one lock, so a bind and a terminal
	// commit can never interleave into both an enqueue and a replay.
	// done closes inside the same critical section as the outcome commit
	// and the internal association's retirement — a closed Done already
	// guarantees the registry drop — while subscriber callbacks always
	// dispatch detached and outside the lock.
	mu       sync.Mutex
	state    sessState
	outcome  error
	done     chan struct{}
	termSubs shared.CallbackManager[func(error)]
}

// newSess attaches a fresh session to b's confirmed dialog branch,
// overrides the dialog's close-exchange budgets with timing, registers
// the association in the branch owner's internal session registry, and
// starts the internal termination observer. A session that cannot
// attach — the branch already owns a session, was sealed by a failed
// setup, or its dialog terminated — is returned unattached and never
// transitions.
func newSess(b *sessBranch, timing sip.TimingConfig) *Session {
	// The active state is set at construction, before attachSess
	// publishes the session into the branch — every reader after that
	// point observes it under s.mu. An unattached session keeps the
	// state but never transitions: its branch is nil, so Terminate
	// reports closed and finish is unreachable.
	s := &Session{state: sessActive, done: make(chan struct{})}
	if !b.attachSess(s) {
		return s
	}
	dialogcore.SetTiming(b.dlg, timing)
	if ua := b.ownerUA(); ua != nil {
		ua.sessReg.add(s)
	}
	go s.watch()
	return s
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

	s.mu.Lock()
	if s.state == sessActive && (ctx == nil || ctx.Err() == nil) {
		// An admitted local termination moves the open session to
		// closing; a caller already canceled admits nothing.
		s.state = sessClosing
	}
	s.mu.Unlock()

	err := dlg.Terminate(ctx, cause)
	if term, ok := dialogcore.TerminalResult(dlg); ok {
		// The dialog committed — possibly to a remote or forced result
		// this call never drove. Reconcile the committed outcome through
		// the session so the caller and the subscribers observe the same
		// sticky result.
		outcome := sessOutcome(term)
		if s.finish(outcome) {
			return outcome
		}
		return s.result()
	}
	return errors.Wrap(err)
}

// BindTerminatedHandler binds fn to the session's terminal commit.
// Subscribers receive the committed outcome exactly once, delivered on
// their own goroutine after Done closed; a bind made after the commit
// replays the identical outcome instead of joining the subscriber set.
// The returned unbind is idempotent and removes a pending subscription;
// an already dispatched callback still runs to completion.
func (s *Session) BindTerminatedHandler(fn func(error)) (unbind func()) {
	if fn == nil {
		return func() {}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == sessClosed {
		go fn(s.outcome)
		return func() {}
	}
	return s.termSubs.Add(fn)
}

// finish commits the session's terminal outcome once: it moves the
// session to closed, retires the branch owner's internal association,
// closes Done, and snapshots the subscribers — all inside the session
// lock — then dispatches one detached delivery per bound subscriber.
// It reports whether this call committed; a second commit attempt never
// replaces the stored outcome.
func (s *Session) finish(outcome error) bool {
	s.mu.Lock()
	if s.state != sessActive && s.state != sessClosing {
		s.mu.Unlock()
		return false
	}
	s.state = sessClosed
	s.outcome = outcome
	if b := s.branch.Load(); b != nil {
		if ua := b.ownerUA(); ua != nil {
			ua.sessReg.remove(s)
		}
	}
	close(s.done)
	subs := slices.Collect(s.termSubs.All())
	s.termSubs = shared.CallbackManager[func(error)]{}
	s.mu.Unlock()

	for _, fn := range subs {
		go fn(outcome)
	}
	return true
}

// result returns the committed outcome after the terminal transition.
func (s *Session) result() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.outcome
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
	<-branch.dlg.Done()
	term, _ := dialogcore.TerminalResult(branch.dlg)
	s.finish(sessOutcome(term))
}

// sessOutcome reduces the dialog's committed termination to the session
// outcome exposed by Terminate and the termination subscriptions: a
// clean end reports nil — the application cause stays on the dialog
// termination event — and a failed dialog BYE exchange is classified as
// [ErrSessionByeFailed]. Every other committed error passes through
// unchanged.
func sessOutcome(term dialogcore.Termination) error {
	switch {
	case term.Err == nil:
		return nil
	case term.Reason == dialogcore.TerminationLocalBye:
		return NewSessionByeFailedError(term.Err)
	default:
		return term.Err
	}
}
