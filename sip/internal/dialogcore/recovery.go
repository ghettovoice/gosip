package dialogcore

import (
	"math"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/util"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

// RestoreDialog reconstructs a detached dialog without replaying its history.
func RestoreDialog(attempts RequestAttemptProducer, snap *Snapshot) (*Dialog, error) {
	if util.IsNil(attempts) {
		return nil, errors.Wrap(newInvalidSnapErr("nil request attempt producer"))
	}
	if err := validateSnap(snap); err != nil {
		return nil, errors.Wrap(err)
	}

	// Parties, routes and target are immutable within a dialog. A refresh
	// replaces the target, leaving the original commit intact.
	v := snap.clone()
	d := &Dialog{
		id:           v.ID,
		role:         v.Role,
		attProd:      attempts,
		loc:          v.Local,
		rmt:          v.Remote,
		cseqNum:      v.InitialInviteCSeq,
		state:        v.State,
		trgt:         v.RemoteTarget,
		routes:       v.RouteSet,
		locCSeq:      v.LocalCSeq,
		rmtCSeq:      v.RemoteCSeq,
		committed:    &v,
		done:         make(chan struct{}),
		closeStarted: make(chan struct{}),
		ackedCh:      make(chan struct{}),
		gateCh:       make(chan struct{}),
		ackDone:      v.Acknowledged,
		sendGate:     make(chan struct{}, 1),
		reInviteAcks: make(map[uint]chan struct{}),
	}
	if d.role == RoleUAS {
		close(d.ackedCh)
		d.openGateLocked()
	}
	return d, nil
}

func validateSnap(s *Snapshot) error {
	if !s.Restorable() {
		return errors.Wrap(newInvalidSnapErr("expected a stable confirmed commit"))
	}
	if _, err := singleCallID(make(sip.Headers).Set(header.CallID(s.ID.CallID))); err != nil {
		return errors.Wrap(newInvalidSnapErr("invalid Call-ID"))
	}
	if !validSnapParty(s.Local, s.ID.LocalTag) || !validSnapParty(s.Remote, s.ID.RemoteTag) {
		return errors.Wrap(newInvalidSnapErr("invalid party or mismatched tag"))
	}
	if !s.RemoteTarget.IsValid() {
		return errors.Wrap(newInvalidSnapErr("invalid remote target"))
	}
	for i, hop := range s.RouteSet {
		if u, ok := hop.URI.(*sip.URI); !ok || u == nil || !hop.IsValid() {
			return errors.Wrap(newInvalidSnapErr("invalid route hop %d", i))
		}
	}

	// Only the INVITE originator's counter has a mandatory baseline.
	// An exhausted counter remains valid; allocation must not wrap it.
	origin := s.LocalCSeq
	if s.Role == RoleUAS {
		origin = s.RemoteCSeq
	}
	if s.InitialInviteCSeq > math.MaxInt32 || origin < s.InitialInviteCSeq ||
		s.LocalCSeq > math.MaxUint32 || s.RemoteCSeq > math.MaxUint32 {
		return errors.Wrap(newInvalidSnapErr("inconsistent CSeq counters"))
	}
	// Reserve one revision for each remaining local or remote CSeq transition
	// plus the terminal commit. The current counters determine the headroom,
	// so a high revision remains restorable when fewer transitions remain.
	remaining := (math.MaxUint32 - uint64(s.LocalCSeq)) + (math.MaxUint32 - uint64(s.RemoteCSeq))
	if s.Revision > math.MaxUint64-remaining-1 {
		return errors.Wrap(newInvalidSnapErr("insufficient revision space"))
	}
	return nil
}

func validSnapParty(party header.NameAddr, wantTag string) bool {
	tag, present, err := tagParam(party.Params)
	return err == nil && present && tag == wantTag && !util.IsNil(party.URI) && party.IsValid()
}
