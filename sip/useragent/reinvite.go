package useragent

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
)

// reInviteSlot is one admitted re-INVITE negotiation. Its zero remoteSeq
// marks local initiation; the nonzero-sized struct keeps every allocation
// pointer-unique, so a finish or release can never clear a replacement.
type reInviteSlot struct {
	remoteSeq uint
}

// reInviteHold is one remote exchange's ACK admission boundary.
type reInviteHold struct {
	// acked is set only for a successful final's dialog ACK tracker; nil
	// while not yet tracked or when rejecting the offer.
	acked <-chan struct{}
}

// reInviteState is the session's re-INVITE admission gate: a single
// negotiation slot with pointer identity, plus an independent set of
// remote boundary holds keyed by the inbound offer's CSeq. A remote
// final releases the slot but not the hold — the hold covers its ACK
// boundary so local initiation cannot slip through while the peer's
// re-INVITE exchange is still unacknowledged. The holds are keyed but
// never sorted or deduplicated here: the upstream dialog already
// validates strictly increasing remote numbers, so the same seq can
// belong to only one live exchange. The zero value is ready for use.
type reInviteState struct {
	mu            sync.Mutex
	pending       *reInviteSlot
	remoteHolds   map[uint]*reInviteHold
	highestRemote uint
	sealed        bool
	closing       <-chan struct{} // immutable once the session is published
}

// closedLocked observes dialog close admission even before the session
// watcher gets scheduled to clear the gate.
func (s *reInviteState) closedLocked() bool {
	select {
	case <-s.closing:
		return true
	default:
		return s.sealed
	}
}

// beginLocal reserves the negotiation slot for a locally initiated
// re-INVITE. It reports [ErrReInvitePending] when a slot or any remote
// boundary hold is live, and [ErrClosed] after sealing.
func (s *reInviteState) beginLocal() (*reInviteSlot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closedLocked() {
		return nil, errors.Wrap(NewClosedError())
	}
	if s.pending != nil {
		return nil, errors.Wrap(newReInvitePendingErr())
	}
	for _, hold := range s.remoteHolds {
		select {
		case <-hold.acked:
			// ACK dispatch is the admission boundary, not the replay worker's cleanup.
		default:
			return nil, errors.Wrap(newReInvitePendingErr())
		}
	}
	slot := &reInviteSlot{}
	s.pending = slot
	return slot, nil
}

// beginRemote admits an inbound re-INVITE offer whose CSeq was already
// validated upstream. Against a local slot it reports 491 Request
// Pending, against an inbound slot 500 Server Internal Error, and after
// sealing 481. Remote boundary holds never gate inbound admission. The
// zero status means admitted.
func (s *reInviteState) beginRemote(seq uint) (*reInviteSlot, sip.ResponseStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closedLocked() {
		return nil, sip.ResponseStatusCallTransactionDoesNotExist
	}
	if seq <= s.highestRemote {
		return nil, sip.ResponseStatusServerInternalError
	}
	s.highestRemote = seq
	if s.pending != nil {
		if s.pending.remoteSeq == 0 {
			return nil, sip.ResponseStatusRequestPending
		}
		return nil, sip.ResponseStatusServerInternalError
	}
	slot := &reInviteSlot{remoteSeq: seq}
	s.pending = slot
	return slot, 0
}

// remoteWatermark reports the highest valid remote offer CSeq seen so far.
func (s *reInviteState) remoteWatermark() uint {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.highestRemote
}

// finish releases the negotiation slot, but only when the caller still
// owns it: a stale finish cannot clear the replacement admitted after
// its own release.
func (s *reInviteState) finish(slot *reInviteSlot) {
	s.mu.Lock()
	if s.pending == slot {
		s.pending = nil
	}
	s.mu.Unlock()
}

// holdRemoteBoundary installs a local-initiation barrier for one exact
// admitted inbound offer, keyed by its CSeq. The caller installs the
// hold before finishing the inbound slot, so the ACK boundary of the
// final response is covered without a gap. Dispatching the matching ACK
// releases local admission before replay cleanup, while rejected finals
// wait for release. The release deletes only its own registration: a
// duplicate hold for a live number is a noop that can never drop the
// current owner. After sealing every hold is a noop.
func (s *reInviteState) holdRemoteBoundary(seq uint) (trackAck func(<-chan struct{}), release func()) {
	s.mu.Lock()
	if s.closedLocked() {
		s.mu.Unlock()
		return func(<-chan struct{}) {}, func() {}
	}
	if s.remoteHolds == nil {
		s.remoteHolds = make(map[uint]*reInviteHold)
	}
	if _, dup := s.remoteHolds[seq]; dup {
		s.mu.Unlock()
		return func(<-chan struct{}) {}, func() {}
	}
	hold := &reInviteHold{}
	s.remoteHolds[seq] = hold
	s.mu.Unlock()

	trackAck = func(acked <-chan struct{}) {
		s.mu.Lock()
		if s.remoteHolds[seq] == hold {
			hold.acked = acked
		}
		s.mu.Unlock()
	}
	release = func() {
		s.mu.Lock()
		if s.remoteHolds[seq] == hold {
			delete(s.remoteHolds, seq)
		}
		s.mu.Unlock()
	}
	return trackAck, release
}

// seal closes the gate with the session: every later admission or hold
// is rejected, and live state is dropped — terminal observers have the
// session's Done signal instead.
func (s *reInviteState) seal() {
	s.mu.Lock()
	s.sealed = true
	s.pending = nil
	s.remoteHolds = nil
	s.mu.Unlock()
}

// IncomingReInvite is one inbound re-INVITE offer admitted on an
// established session, delivered to the [Options.OnReInvite] handler.
// Decide with [IncomingReInvite.Accept] or [IncomingReInvite.Decline]
// before returning from the handler. If the handler returns without a
// decision or its context expires, the stack declines the offer.
type IncomingReInvite struct {
	sess   *Session
	offer  Body
	req    *sip.RequestEnvelope
	tx     sip.ServerTransaction
	slot   *reInviteSlot
	seq    uint
	target *sip.URI

	ctx        context.Context //nolint:containedctx // the responder owns the bounded application decision scope
	cancel     context.CancelFunc
	wireCtx    context.Context //nolint:containedctx // independent of the application decision scope
	endWire    context.CancelFunc
	replayCtx  context.Context //nolint:containedctx // replay stops on dialog close, but a first final can still leave
	stopReplay context.CancelFunc
	finished   chan struct{}
	stop       chan context.Context
	final      atomic.Bool
	decided    chan struct{}
}

// Session returns the session the re-INVITE arrived on.
func (in *IncomingReInvite) Session() *Session { return in.sess }

// Request returns a detached copy of the inbound re-INVITE. Changes to the
// returned envelope do not affect the responder's stored request.
func (in *IncomingReInvite) Request() *sip.RequestEnvelope {
	return in.req.Clone().(*sip.RequestEnvelope) //nolint:forcetypeassert // Clone preserves the concrete type
}

// Offer returns a detached copy of the peer's offer, so a mutating
// reader cannot affect later reads or the stored body.
func (in *IncomingReInvite) Offer() Body {
	return Body{Data: bytes.Clone(in.offer.Data), ContentType: in.offer.ContentType}
}
