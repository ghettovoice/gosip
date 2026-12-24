package useragent

import (
	"context"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
)

const sessSnapVer = 1

// SessionSnapshot wraps one dialog commit with the original address of
// record and the last local Contact advertised on this leg, if known.
// Version describes the wrapper; Dialog supplies the revision and time.
type SessionSnapshot struct {
	Version uint            `json:"version"`
	AOR     *sip.URI        `json:"aor"`
	Contact *sip.URI        `json:"contact,omitempty"`
	Dialog  dialog.Snapshot `json:"dialog"`
}

// SessionSnapshotHandler receives independent session recovery commits.
type SessionSnapshotHandler interface {
	HandleSessionSnapshot(ctx context.Context, snap *SessionSnapshot)
}

// SessionSnapshotHandlerFunc adapts a function to [SessionSnapshotHandler].
type SessionSnapshotHandlerFunc func(context.Context, *SessionSnapshot)

// HandleSessionSnapshot invokes f with the detached session snapshot.
func (f SessionSnapshotHandlerFunc) HandleSessionSnapshot(ctx context.Context, snap *SessionSnapshot) {
	f(ctx, snap)
}

func sessionSnapshotCallback(h SessionSnapshotHandler) dialogcore.FrozenSnapshotHandler {
	if f, ok := h.(SessionSnapshotHandlerFunc); h == nil || (ok && f == nil) {
		return nil
	}
	return func(ctx context.Context, snap *dialog.Snapshot, aor, cnt *sip.URI) {
		h.HandleSessionSnapshot(ctx, newSessSnap(snap, aor, cnt))
	}
}

// BindSnapshotHandler queues the current stable or final snapshot once,
// followed by future commits. During an exchange it waits for a new commit.
// Delivery is asynchronous and ordered; a slow handler can accumulate an
// unbounded backlog. Unbind idempotently drops pending deliveries without
// waiting for a running callback. A nil handler or function is a no-op.
func (s *Session) BindSnapshotHandler(h SessionSnapshotHandler) func() {
	callback := sessionSnapshotCallback(h)
	s.mu.Lock()
	pub := s.published
	s.mu.Unlock()
	b := s.branch.Load()
	if !pub || callback == nil || b == nil || b.origAOR == nil {
		return func() {}
	}
	return dialogcore.BindFrozenSnapshot(b.dlg, callback)
}

// BindSessionSnapshotHandler subscribes to future commits of public sessions
// without replay on binding or restore. Each leg has an independent queue
// with the same delivery and unbind semantics as [Session.BindSnapshotHandler].
// Shutdown lets accepted deliveries drain without waiting for callbacks.
func (ua *UserAgent) BindSessionSnapshotHandler(h SessionSnapshotHandler) func() {
	cb := sessionSnapshotCallback(h)
	if cb == nil {
		return func() {}
	}
	return ua.sessReg.snaps.BindFrozen(cb)
}

// Snapshot returns a detached stable or terminal session commit. An
// unacknowledged or busy dialog returns [dialog.ErrSnapshotUnstable].
func (s *Session) Snapshot() (*SessionSnapshot, error) {
	b := s.branch.Load()
	if b == nil || b.origAOR == nil {
		return nil, errors.Wrap(NewClosedError())
	}
	snap, cnt, err := dialogcore.SnapshotWithFrozenContact(b.dlg)
	if err != nil {
		return nil, errors.Wrap(err)
	}
	aor, _ := b.origAOR.Clone().(*sip.URI)
	return newSessSnap(snap, aor, cnt), nil
}

func newSessSnap(snap *dialog.Snapshot, aor, cnt *sip.URI) *SessionSnapshot {
	return &SessionSnapshot{
		Version: sessSnapVer,
		AOR:     aor,
		Contact: cnt,
		Dialog:  *snap,
	}
}

// Use the sent message, not the endpoint's current effective Contact.
func stageAdvertisedContact(dlg *dialog.Dialog, hdrs sip.Headers) {
	if cnt, err := dialogcore.PeerContact(hdrs); err == nil && cnt != nil {
		dialogcore.StageFrozenContact(dlg, cnt)
	}
}
