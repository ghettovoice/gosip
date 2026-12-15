package registration

import (
	"slices"
	"time"
)

// EventKind identifies a registration binding state transition.
type EventKind uint8

const (
	// EventKindReplay reports the current state of an existing binding to a new subscriber.
	EventKindReplay EventKind = iota + 1
	// EventKindConfirmed reports a confirmed positive registration, refresh, or replacement.
	EventKindConfirmed
	// EventKindExchangeFailed reports an exchange error, missing response, rejection, or unconfirmed 2xx.
	EventKindExchangeFailed
	// EventKindExpired reports that a confirmed binding passed its expiration time.
	EventKindExpired
	// EventKindRemoved reports a confirmed explicit binding removal.
	EventKindRemoved
)

// Event carries one detached binding state snapshot.
//
// Binding is the stable handle that produced the event. Snapshot is copied for
// each subscriber; mutating it does not mutate registration state or another
// subscriber's payload.
type Event struct {
	Kind     EventKind
	Binding  *Binding
	Snapshot BindingSnapshot
}

// EventHandler receives registration binding events.
type EventHandler interface {
	HandleEvent(evt Event)
}

// EventHandlerFunc adapts a function to EventHandler.
type EventHandlerFunc func(Event)

// HandleEvent calls f(event).
func (f EventHandlerFunc) HandleEvent(evt Event) { f(evt) }

type evtSubscript struct {
	handler  EventHandler // nil means unbound
	pending  []Event
	draining bool
}

// enqueueEvtLocked appends event and starts the subscriber's only drain when
// necessary. The caller holds r.mu.
func (r *Registration) enqueueEvtLocked(sub *evtSubscript, evt Event) {
	sub.pending = append(sub.pending, evt)
	if sub.draining || sub.handler == nil {
		return
	}
	sub.draining = true
	go r.drainEvts(sub)
}

// drainEvts delivers one subscriber's FIFO events without holding r.mu.
func (r *Registration) drainEvts(sub *evtSubscript) {
	for {
		r.mu.Lock()
		if sub.handler == nil || len(sub.pending) == 0 {
			if len(sub.pending) == 0 {
				sub.pending = nil
			}
			sub.draining = false
			r.mu.Unlock()
			return
		}
		evt := sub.pending[0]
		sub.pending[0] = Event{}
		sub.pending = sub.pending[1:]
		if len(sub.pending) == 0 {
			sub.pending = nil
		}
		handler := sub.handler
		r.mu.Unlock()

		handler.HandleEvent(evt)
	}
}

// publishBindEvtLocked publishes one detached snapshot to every current
// subscriber. The caller holds r.mu.
func (r *Registration) publishBindEvtLocked(kind EventKind, bnd *Binding) {
	if len(r.subscripts) == 0 {
		return
	}
	now := time.Now()
	for _, sub := range r.subscripts {
		r.enqueueEvtLocked(sub, Event{
			Kind:     kind,
			Binding:  bnd,
			Snapshot: bnd.snapLocked(now),
		})
	}
}

// clearSubscriptLocked invalidates every subscription and drops the
// registry. Already claimed callbacks may finish; no callback is invoked or
// awaited while the caller holds r.mu.
func (r *Registration) clearSubscriptLocked() {
	for _, sub := range r.subscripts {
		sub.handler = nil
		sub.pending = nil
	}
	clear(r.subscripts)
	r.subscripts = nil
}

// BindEventHandler subscribes handler to binding state events.
//
// The subscriber first receives one [EventKindReplay] for each currently admitted
// binding in admission order, followed by future events in commit order. Each
// event is claimed individually and delivered outside the registration lock;
// events for one subscriber retain FIFO order. Unbinding is idempotent and
// discards pending, not-yet-claimed work. A callback already claimed by the
// drain may still finish after unbind because delivery cannot be revoked once
// started. Stop or manager Close invalidates subscriptions without waiting for
// application callbacks. Nil handlers and nil EventHandlerFunc values return a
// no-op unbind function.
func (r *Registration) BindEventHandler(hnd EventHandler) (unbind func()) {
	noop := func() {}
	if hnd == nil {
		return noop
	}
	if fn, ok := hnd.(EventHandlerFunc); ok && fn == nil {
		return noop
	}
	if r == nil || r.snd == nil {
		return noop
	}

	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return noop
	}
	now := time.Now()
	for _, bnd := range r.binds {
		bnd.expireIfDueLocked(now)
	}
	sub := new(evtSubscript)
	sub.handler = hnd
	r.subscripts = append(r.subscripts, sub)
	for _, bnd := range r.binds {
		r.enqueueEvtLocked(sub, Event{
			Kind:     EventKindReplay,
			Binding:  bnd,
			Snapshot: bnd.snapLocked(now),
		})
	}
	r.mu.Unlock()

	return func() {
		r.mu.Lock()
		sub.handler = nil
		sub.pending = nil
		for i, existing := range r.subscripts {
			if existing == sub {
				r.subscripts = slices.Delete(r.subscripts, i, i+1)
				break
			}
		}
		r.mu.Unlock()
	}
}
