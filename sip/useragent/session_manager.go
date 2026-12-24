package useragent

import (
	"context"
	"slices"
	"sync"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
)

// sessBranch associates one constructed dialog branch with the single session
// it may admit once confirmed. The branch never owns the dialog route:
// registration, routing, and retirement stay with the owning [dialog.Manager];
// the branch only gates session attachment. An early branch carries no session,
// and a sealed branch — abandoned by a failed setup — admits none.
type sessBranch struct {
	// dlg is the branch dialog bound at construction.
	dlg *dialog.Dialog

	mu     sync.Mutex
	sess   *Session
	sealed bool
	// owner is the user agent that published the branch through
	// registerBranch; the attached session uses it to reach the agent's
	// internal session registry for its terminal cleanup.
	owner *UserAgent
	// origAOR is immutable once the branch admits a session.
	origAOR *sip.URI
}

// newSessBranch wraps d in the session-attachment gate used by branch
// registration.
func newSessBranch(dlg *dialog.Dialog) *sessBranch {
	return &sessBranch{dlg: dlg}
}

// ownerUA returns the user agent that published the branch, or nil when
// the branch was never published.
func (b *sessBranch) ownerUA() *UserAgent {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.owner
}

// setOwner binds the branch to the publishing user agent: the attached
// session uses it to reach the agent's internal session registry for its
// terminal cleanup. The assignment is idempotent — an early-promoted
// branch already carries the owner its provisional registration set, and
// a direct first-2xx acceptance sets it before the session attaches so
// the session never misses the registry.
func (b *sessBranch) setOwner(ua *UserAgent) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.owner = ua
	if b.origAOR == nil && ua != nil && ua.aor != nil {
		b.origAOR, _ = ua.aor.Clone().(*sip.URI)
	}
}

// attachSess admits s as the branch's session and reports whether the
// attachment landed. It may run before the dialog route is published —
// the gate is branch state, not manager state — but never after another
// session attached, after the branch was sealed by failed setup, or
// after the dialog committed its terminal result. A session already
// owned by another branch is rejected as well: the ownership claim is an
// atomic compare-and-swap on the session side, since every candidate
// branch serializes only on its own mutex.
func (b *sessBranch) attachSess(sess *Session) bool {
	if sess == nil {
		return false
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	if b.sealed || b.sess != nil {
		return false
	}
	if _, terminated := dialogcore.TerminalResult(b.dlg); terminated {
		return false
	}
	// The branch-side checks passed; claim the session last so a failed
	// candidate leaves it unowned.
	if !sess.branch.CompareAndSwap(nil, b) {
		return false
	}
	b.sess = sess
	return true
}

// sealUnattached prevents attachment only if the branch has not
// already passed ownership of its dialog to a session.
func (b *sessBranch) sealUnattached() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sess != nil {
		return false
	}
	b.sealed = true
	return true
}

// seal closes the branch against any later session attachment. It runs
// when setup abandons the branch before its route is published.
func (b *sessBranch) seal() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sealed = true
}

// DialogHandler is a synchronous setup handler for a public dialog branch.
type DialogHandler interface {
	HandleDialog(ctx context.Context, dlg *dialog.Dialog)
}

// DialogHandlerFunc adapts a function to [DialogHandler].
type DialogHandlerFunc func(context.Context, *dialog.Dialog)

func (f DialogHandlerFunc) HandleDialog(ctx context.Context, dlg *dialog.Dialog) { f(ctx, dlg) }

// BindDialogHandler registers handler as a synchronous branch-setup handler:
// [UserAgent.registerBranch] invokes every bound handler — in bind order —
// on each public branch while the dialog's notification delivery is held,
// before its manager route becomes visible. A handler may bind dialog
// observers (a confirmation or termination observer, for example): their
// committed lifecycle events replay once the setup hold releases, so a
// dialog confirmed before registration still delivers its confirmation to
// an observer bound during setup.
//
// Handlers run synchronously outside the user-agent, manager, dialog, and
// transaction locks; a blocked handler holds the branch setup open. The
// returned unbind detaches handler and is idempotent. A nil handler or nil
// [DialogHandlerFunc] returns a no-op.
func (ua *UserAgent) BindDialogHandler(hnd DialogHandler) (unbind func()) {
	if hnd == nil {
		return func() {}
	}
	if f, ok := hnd.(DialogHandlerFunc); ok && f == nil {
		return func() {}
	}
	return ua.dlgSubs.Add(hnd)
}

// LookupDialog returns the live, publicly registered dialog for id, including
// early dialogs. Before startup only restored dialogs are visible. It performs
// no I/O and reports a miss after lifecycle sealing or for cleanup-only routes.
func (ua *UserAgent) LookupDialog(id dialog.ID) (*dialog.Dialog, bool) {
	if ua == nil {
		return nil, false
	}

	ua.mu.Lock()
	closed, started := ua.closed, ua.started
	mng := ua.dlgMng
	ua.mu.Unlock()

	if closed || mng == nil {
		return nil, false
	}

	dlg, ok := mng.LookupDialog(id)
	if !ok || !dialogcore.IsAppVisible(dlg) {
		return nil, false
	}
	if !started && dialogcore.SendReadinessOf(dlg) != &ua.restoreReady {
		return nil, false
	}
	return dlg, true
}

// LookupSession returns the live, published session for dialog id. An early
// dialog or an INVITE exchange whose session is still being established has
// no published session. Restored sessions are visible before startup.
// It performs no I/O and reports a miss after lifecycle sealing.
func (ua *UserAgent) LookupSession(id dialog.ID) (*Session, bool) {
	dlg, ok := ua.LookupDialog(id)
	if !ok {
		return nil, false
	}

	sess := ua.sessReg.lookup(dlg)
	if sess == nil {
		return nil, false
	}

	select {
	case <-dlg.Done():
		return nil, false
	default:
		return sess, true
	}
}

// registerBranch runs the user-agent branch setup and publishes the branch's
// dialog in the private manager.
//
// For a public branch (notify true) the agent first checks admission — a sealed
// or never-initialized agent reports [ErrClosed] — then snapshots the bound
// setup handlers and runs them, in bind order, inside
// [dialogcore.WithBranchSetup] together with the route registration: the route
// stays invisible and no queued lifecycle notification drains while a handler
// is still running, and a setup failure discards the notifications queued
// during the aborted setup. A cleanup-only branch (notify false) skips the
// admission check and the setup handlers; only the route registers.
//
// A failed setup abandons the branch: the branch is sealed against a late
// session attachment, and its dialog is finished locally with
// [dialogcore.Finish] — no BYE is sent and no abandoned notification is
// delivered — unless the dialog is still the route this manager resolved for
// its ID, in which case the live route owns its own terminal path. Registration
// failures propagate [dialog.ErrInvalidRegistration],
// [dialog.ErrDuplicateRegistration], or [dialog.ErrManagerClosed].
func (ua *UserAgent) registerBranch(ctx context.Context, branch *sessBranch, notify bool) error {
	if branch == nil || branch.dlg == nil {
		return errors.Wrap(NewInvalidRequestError("missing session branch"))
	}

	dlg := branch.dlg
	// Publish the owning agent first: a session attaching between
	// registration and the owner's assignment would otherwise never
	// reach the internal session registry.
	branch.setOwner(ua)

	if notify {
		if ua.dlgMng == nil || ua.isClosed() {
			return errors.Wrap(NewClosedError())
		}
	} else if ua.dlgMng == nil {
		return errors.Wrap(NewClosedError())
	}

	// The setup-handler snapshot is taken outside every lock: handlers
	// run inside the dialog's notification hold, so subscription
	// delivery — including confirmation replay for a dialog committed
	// before setup — can neither interleave with handler execution nor
	// drain before the route is visible.
	var setup []DialogHandler
	if notify {
		setup = slices.Collect(ua.dlgSubs.All())
	}

	err := dialogcore.WithBranchSetup(dlg, func() error {
		for _, h := range setup {
			h.HandleDialog(ctx, dlg)
		}
		if err := ua.dlgMng.RegisterDialog(dlg); err != nil {
			return errors.Wrap(err)
		}
		if notify {
			dialogcore.MarkAppVisible(dlg)
		}
		return nil
	})
	if err == nil {
		return nil
	}

	// The branch is abandoned before its route became visible: seal it
	// against a late attachment and finish the dialog locally without
	// wire work — unless the manager still resolves this same dialog for
	// its ID, which would mean an existing route owns its lifecycle.
	// Callers must only ever register freshly constructed dialogs here:
	// an ErrDuplicateRegistration cannot distinguish an ID collision in
	// this manager from a dialog owned by a foreign manager, and the
	// Finish below would silently terminate and retire a live route in
	// that other manager.
	branch.seal()
	if got, routed := ua.dlgMng.LookupDialog(dlg.ID()); !routed || got != dlg {
		dialogcore.Finish(dlg, dialogcore.TerminationReasonExplicit, errors.Wrap(err), errors.Wrap(err))
	}
	return errors.Wrap(err)
}

// sessRegistry is the user agent's internal set of live session
// associations: newSess adds each attachment, and Session.finish
// removes it on the terminal transition — inside the session lock and
// before Done closes — without ever waiting for public termination
// callbacks.
type sessRegistry struct {
	snaps     dialogcore.SnapshotBindings
	mu        sync.Mutex
	set       map[*Session]struct{}
	published map[*dialog.Dialog]*Session
}

// publish indexes a session by its exact dialog instance, unless it already retired.
func (r *sessRegistry) publish(sess *Session) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if _, ok := r.set[sess]; !ok {
		return
	}
	if r.published == nil {
		r.published = make(map[*dialog.Dialog]*Session)
	}
	r.published[sess.Dialog()] = sess
}

func (r *sessRegistry) lookup(dlg *dialog.Dialog) *Session {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.published[dlg]
}

// add inserts s into the registry.
func (r *sessRegistry) add(sess *Session) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.set == nil {
		r.set = make(map[*Session]struct{})
	}
	r.set[sess] = struct{}{}
}

// remove drops s from the registry; removing an absent session is a
// no-op.
func (r *sessRegistry) remove(sess *Session) {
	r.mu.Lock()
	defer r.mu.Unlock()

	delete(r.set, sess)
	if dlg := sess.Dialog(); r.published[dlg] == sess {
		delete(r.published, dlg)
	}
}

// has reports whether s is a live association.
func (r *sessRegistry) has(sess *Session) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	_, ok := r.set[sess]
	return ok
}

// snapshot returns a detached slice of the live associations: the
// graceful drain closes the set it observed at the seal, while a
// session admitted just after the snapshot is still owned by the
// manager sweep that follows it.
func (r *sessRegistry) snapshot() []*Session {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := make([]*Session, 0, len(r.set))
	for s := range r.set {
		out = append(out, s)
	}
	return out
}
