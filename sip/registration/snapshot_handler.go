package registration

import "slices"

// SnapshotHandler receives detached copies of committed registration state.
type SnapshotHandler interface {
	HandleSnapshot(snap Snapshot)
}

// SnapshotHandlerFunc adapts a function to SnapshotHandler.
type SnapshotHandlerFunc func(Snapshot)

// HandleSnapshot calls f(snap).
func (f SnapshotHandlerFunc) HandleSnapshot(snap Snapshot) { f(snap) }

type snapSubscription struct {
	hnd      SnapshotHandler
	replay   Snapshot
	pending  Snapshot
	draining bool
}

func (sub *snapSubscription) clearLocked() {
	sub.hnd = nil
	sub.replay = Snapshot{}
	sub.pending = Snapshot{}
}

// BindSnapshotHandler asynchronously replays the latest safe commit, if any,
// then delivers subsequent latest commits. Delivery is latest-only rather
// than a complete FIFO: while a callback is blocked, newer commits replace
// any unclaimed pending commit, so intermediate revisions may be skipped.
// Each subscription runs independently, outside the registration lock.
//
// The returned unbind function is idempotent. Unbind and Stop discard queued
// work without waiting for a callback already claimed. Nil handlers and nil
// SnapshotHandlerFunc values return a no-op unbind function.
func (r *Registration) BindSnapshotHandler(h SnapshotHandler) func() {
	noop := func() {}
	if r == nil || r.snd == nil || h == nil {
		return noop
	}
	if fn, ok := h.(SnapshotHandlerFunc); ok && fn == nil {
		return noop
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.stopped {
		return noop
	}

	sub := &snapSubscription{hnd: h}
	r.snapSubs = append(r.snapSubs, sub)
	if r.lastSnap.Revision != 0 {
		sub.replay = r.lastSnap
		sub.draining = true
		go r.drainSnaps(sub)
	}

	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()

		if i := slices.Index(r.snapSubs, sub); i >= 0 {
			sub.clearLocked()
			r.snapSubs = slices.Delete(r.snapSubs, i, i+1)
		}
	}
}

// Committed values are immutable. Share them until delivery so a blocked
// observer doesn't require a private copy of every queued binding slice.
func (r *Registration) enqueueSnapLocked(sub *snapSubscription) {
	sub.pending = r.lastSnap
	if !sub.draining {
		sub.draining = true
		go r.drainSnaps(sub)
	}
}

func (r *Registration) drainSnaps(sub *snapSubscription) {
	for {
		r.mu.Lock()

		var snap Snapshot
		switch {
		case sub.replay.Revision != 0:
			snap = sub.replay
			sub.replay = Snapshot{}
		case sub.pending.Revision != 0:
			snap = sub.pending
			sub.pending = Snapshot{}
		default:
			sub.draining = false
			r.mu.Unlock()
			return
		}

		h := sub.hnd
		r.mu.Unlock()

		h.HandleSnapshot(cloneSnap(snap))
	}
}
