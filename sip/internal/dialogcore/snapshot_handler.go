package dialogcore

import (
	"context"
	"sync"

	"github.com/ghettovoice/gosip/sip"
)

// SnapshotHandler receives independent copies of recovery commits.
type SnapshotHandler interface {
	HandleSnapshot(ctx context.Context, snap *Snapshot)
}

// SnapshotHandlerFunc adapts a function to [SnapshotHandler].
type SnapshotHandlerFunc func(context.Context, *Snapshot)

// HandleSnapshot invokes f with the detached snapshot.
func (f SnapshotHandlerFunc) HandleSnapshot(ctx context.Context, snap *Snapshot) {
	f(ctx, snap)
}

// BindSnapshotHandler queues the current stable or terminal snapshot once,
// if available, followed by future commits in order. Delivery is asynchronous.
// Slow handlers can build an unbounded in-memory backlog. Termination lets
// queued snapshots drain asynchronously; process exit can lose them.
// The returned function idempotently discards pending deliveries without
// waiting for an active callback. A nil handler or nil [SnapshotHandlerFunc]
// returns a no-op.
func (d *Dialog) BindSnapshotHandler(h SnapshotHandler) func() {
	return bindDialogSnapshot(d, snapshotCallback(h))
}

func bindDialogSnapshot(d *Dialog, deliver func(snapshotDelivery)) func() {
	d.mu.Lock()
	defer d.mu.Unlock()

	var current snapshotDelivery
	if d.hasSnapLocked() {
		current = d.deliveryLocked()
	}
	return d.snapBinds.bind(deliver, current)
}

// FrozenSnapshotHandler receives detached dialog, original AOR and Contact
// values from one commit. The worker never consults the live session.
type FrozenSnapshotHandler func(context.Context, *Snapshot, *sip.URI, *sip.URI)

type snapshotDelivery struct {
	snap    *Snapshot
	aor     *sip.URI
	contact *sip.URI
}

func (d *Dialog) deliveryLocked() snapshotDelivery {
	return snapshotDelivery{snap: d.committed, aor: d.sessPub.aor, contact: d.snapCnt.committed}
}

func frozenCallback(h FrozenSnapshotHandler) func(snapshotDelivery) {
	return func(v snapshotDelivery) {
		snap := v.snap.clone()
		h(context.Background(), &snap, cloneContact(v.aor), cloneContact(v.contact))
	}
}

// BindFrozenSnapshot subscribes to current and future session commits.
func BindFrozenSnapshot(d *Dialog, h FrozenSnapshotHandler) func() {
	return bindDialogSnapshot(d, frozenCallback(h))
}

// BindFrozen subscribes to future owner commits only.
func (b *SnapshotBindings) BindFrozen(h FrozenSnapshotHandler) func() {
	return b.bind(frozenCallback(h), snapshotDelivery{})
}

// Initial ACK can commit before the INVITE outcome is public. Select
// recipients at commit, but release deliveries only if the session wins
// publication. Private cleanup branches never release their deliveries.
type sessionPublication struct {
	owner   *SnapshotBindings
	aor     *sip.URI
	public  bool
	pending []pendingDelivery
}

type pendingDelivery struct {
	sub   *snapSubscription
	value snapshotDelivery
}

// StageSessionSnapshots attaches the owner without replaying a restored commit.
func StageSessionSnapshots(d *Dialog, owner *SnapshotBindings, aor *sip.URI) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sessPub = sessionPublication{owner: owner, aor: cloneContact(aor)}
}

func (s *sessionPublication) commit(v snapshotDelivery) {
	if s.owner == nil {
		return
	}
	if s.public {
		s.owner.publish(v)
		return
	}
	s.owner.mu.Lock()
	defer s.owner.mu.Unlock()
	for sub := range s.owner.subs {
		s.pending = append(s.pending, pendingDelivery{sub, v})
	}
}

// PublishSessionSnapshots releases initial commits and switches to direct
// enqueue under the same dialog -> bindings lock order as future commits.
func PublishSessionSnapshots(d *Dialog) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := &d.sessPub
	if s.owner == nil || s.public {
		return
	}
	s.public = true
	s.owner.mu.Lock()
	defer s.owner.mu.Unlock()
	for _, p := range s.pending {
		if p.sub.pending != nil {
			s.owner.enqueueLocked(p.sub, p.value)
		}
	}
	s.pending = nil
}

// SnapshotBindings groups subscriptions independently of the owner registry.
// Commit takes the dialog lock then this lock; binding and draining never
// acquire a registry lock or call user code while holding either lock.
type SnapshotBindings struct {
	mu      sync.Mutex
	subs    map[*snapSubscription]struct{}
	retired bool
}

type snapSubscription struct {
	deliver func(snapshotDelivery)
	// An entry exists exactly while its leg has a worker, including
	// during a callback with no further deliveries pending.
	pending map[ID][]snapshotDelivery
}

// Bind subscribes to future commits only.
func (b *SnapshotBindings) Bind(h SnapshotHandler) func() {
	return b.bind(snapshotCallback(h), snapshotDelivery{})
}

func snapshotCallback(h SnapshotHandler) func(snapshotDelivery) {
	if f, ok := h.(SnapshotHandlerFunc); h == nil || (ok && f == nil) {
		return nil
	}
	// A subscription outlives individual SIP exchanges and their contexts.
	return func(v snapshotDelivery) {
		snap := v.snap.clone()
		h.HandleSnapshot(context.Background(), &snap)
	}
}

func (b *SnapshotBindings) bind(deliver func(snapshotDelivery), current snapshotDelivery) func() {
	if deliver == nil {
		return func() {}
	}
	sub := &snapSubscription{
		deliver: deliver,
		pending: make(map[ID][]snapshotDelivery),
	}
	b.mu.Lock()
	if !b.retired {
		if b.subs == nil {
			b.subs = make(map[*snapSubscription]struct{})
		}
		b.subs[sub] = struct{}{}
	}
	if current.snap != nil {
		b.enqueueLocked(sub, current)
	}
	b.mu.Unlock()

	return func() {
		b.mu.Lock()
		delete(b.subs, sub)
		sub.pending = nil
		// A still-private session can retain its recipient token until
		// setup resolves. Do not retain the application handler with it.
		sub.deliver = nil
		b.mu.Unlock()
	}
}

// Retire seals future subscriptions after terminal publication. Unlike
// explicit unbind, it leaves accepted deliveries for the workers to drain.
func (b *SnapshotBindings) Retire() {
	b.mu.Lock()
	b.retired = true
	b.subs = nil
	b.mu.Unlock()
}

func (b *SnapshotBindings) publish(snap snapshotDelivery) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for sub := range b.subs {
		b.enqueueLocked(sub, snap)
	}
}

func (b *SnapshotBindings) enqueueLocked(sub *snapSubscription, value snapshotDelivery) {
	// The commit is immutable. Clone for each callback outside the locks.
	id := value.snap.ID
	queue, running := sub.pending[id]
	sub.pending[id] = append(queue, value)
	if !running {
		go b.drain(sub, id)
	}
}

func (b *SnapshotBindings) drain(sub *snapSubscription, id ID) {
	for {
		b.mu.Lock()
		queue := sub.pending[id]
		if len(queue) == 0 {
			delete(sub.pending, id)
			b.mu.Unlock()
			return
		}
		snap := queue[0]
		queue[0] = snapshotDelivery{}
		sub.pending[id] = queue[1:]
		deliver := sub.deliver
		b.mu.Unlock()

		deliver(snap)
	}
}
