package dialogcore

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

const snapVer = 1

// Snapshot holds detached dialog state. Version zero denotes an observation
// rather than a recovery commit. Time is the UTC commit time, not the read time.
// A zero LocalCSeq or RemoteCSeq means that counter is uninitialized.
type Snapshot struct {
	Version           uint              `json:"version"`
	Revision          uint64            `json:"revision"`
	Time              time.Time         `json:"time"`
	ID                ID                `json:"id"`
	Role              Role              `json:"role"`
	State             State             `json:"state"`
	Local             header.NameAddr   `json:"local"`
	Remote            header.NameAddr   `json:"remote"`
	LocalCSeq         uint              `json:"local_cseq"`
	RemoteCSeq        uint              `json:"remote_cseq"`
	RemoteTarget      *sip.URI          `json:"remote_target"`
	RouteSet          []header.RouteHop `json:"route_set"`
	InitialInviteCSeq uint              `json:"initial_invite_cseq"`
	Acknowledged      bool              `json:"acknowledged"`
	TerminationReason TerminationReason `json:"termination_reason"`
}

// Restorable reports whether the commit has a potentially restorable shape.
// It does not validate stored SIP data or establish freshness.
func (v *Snapshot) Restorable() bool {
	return v != nil && v.Version == snapVer && v.Revision != 0 && !v.Time.IsZero() &&
		v.State == StateConfirmed && v.Acknowledged && v.TerminationReason == 0 &&
		(v.Role == RoleUAC || v.Role == RoleUAS) && v.InitialInviteCSeq != 0 && v.RemoteTarget != nil
}

// UnmarshalJSON rejects incomplete recovery commits before callers can
// mistake JSON zero values for captured state. Explicit zero counters and a
// nil route set remain valid; null is invalid for every other required field
// except the nullable remote target.
func (v *Snapshot) UnmarshalJSON(data []byte) error {
	type wire Snapshot
	var next wire
	if err := json.Unmarshal(data, &next); err != nil {
		return errors.Wrap(newInvalidSnapErr("invalid snapshot JSON"))
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return errors.Wrap(err)
	}
	for _, key := range []string{
		"version", "revision", "time", "id", "role", "state", "local", "remote",
		"local_cseq", "remote_cseq", "remote_target", "route_set", "initial_invite_cseq",
		"acknowledged", "termination_reason",
	} {
		raw, ok := fields[key]
		if !ok || (string(raw) == "null" && key != "route_set" && key != "remote_target") {
			return errors.Wrap(newInvalidSnapErr("missing or null %s", key))
		}
	}
	*v = Snapshot(next)
	return nil
}

// Snapshot returns an independent copy of the current stable or terminal
// commit. Early, unacknowledged or busy dialogs return [ErrSnapshotUnstable]
// rather than an older commit. Terminal snapshots are not restorable.
func (d *Dialog) Snapshot() (*Snapshot, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return errors.Wrap2(d.snapshotLocked())
}

func (d *Dialog) snapshotLocked() (*Snapshot, error) {
	if !d.hasSnapLocked() {
		return nil, errors.Wrap(newSnapUnstableErr())
	}
	v := d.committed.clone()
	return &v, nil
}

// Both pointers refer to private immutable copies. Staging never mutates
// the advertisement associated with a previously published revision.
type snapContact struct {
	staged    *sip.URI
	committed *sip.URI
}

// RestoreFrozenContact seeds the saved commit and subsequent revisions of
// a private restored dialog without generating a new commit.
func RestoreFrozenContact(dlg *Dialog, cnt *sip.URI) {
	dlg.mu.Lock()
	defer dlg.mu.Unlock()

	saved := cloneContact(cnt)
	dlg.snapCnt = snapContact{staged: saved, committed: saved}
}

// StageFrozenContact records a successful local advertisement for the next
// commit. A nil contact clears the local metadata.
func StageFrozenContact(dlg *Dialog, cnt *sip.URI) {
	dlg.mu.Lock()
	defer dlg.mu.Unlock()

	if !dlg.termSet {
		dlg.snapCnt.staged = cloneContact(cnt)
	}
}

// SnapshotWithFrozenContact detaches both halves of a session capture under
// the same lock, without adding session metadata to the public dialog state.
func SnapshotWithFrozenContact(dlg *Dialog) (*Snapshot, *sip.URI, error) {
	dlg.mu.Lock()
	defer dlg.mu.Unlock()
	snap, err := dlg.snapshotLocked()
	if err != nil {
		return nil, nil, errors.Wrap(err)
	}
	return snap, cloneContact(dlg.snapCnt.committed), nil
}

func cloneContact(contact *sip.URI) *sip.URI {
	if contact == nil {
		return nil
	}
	out, _ := contact.Clone().(*sip.URI)
	return out
}

func (d *Dialog) hasSnapLocked() bool {
	return d.committed != nil && d.committed.State == d.state && d.snapReadyLocked() &&
		(d.termSet || d.committed.Restorable())
}

func (d *Dialog) snapReadyLocked() bool {
	if d.termSet {
		return d.state == StateTerminated
	}
	return d.busy == 0 && d.state == StateConfirmed && d.initialAckLocked() &&
		d.holds == 0 && (d.reg == nil || !d.reg.claimed) && len(d.reInviteAcks) == 0
}

// BeginExchange blocks recovery until the returned release runs. Ownership
// follows protocol completion, not the caller waiting for its result.
func BeginExchange(d *Dialog) (release func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.beginExchangeLocked()
}

func (d *Dialog) beginExchangeLocked() func() {
	d.busy++
	return sync.OnceFunc(func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.busy--
		if d.busy == 0 {
			d.flushSnapLocked()
		}
	})
}

func (d *Dialog) flushSnapLocked() {
	if d.dirty {
		d.commitSnapLocked()
	}
}

// commitSnapLocked freezes recovery metadata separately from the
// unversioned confirmation event. Only state transitions stamp snapshots.
func (d *Dialog) commitSnapLocked() {
	if !d.snapReadyLocked() {
		// The first ACK captures prior mutations itself. Only an eligible
		// handshake blocked by a temporary hold needs a release-time retry.
		d.dirty = d.initialAckLocked()
		return
	}
	// Overlapping target refreshes can leave the original target in place.
	// Only counters and the target can change between stable live commits.
	prev := d.committed
	d.dirty = false
	if !d.termSet && prev != nil && prev.LocalCSeq == d.locCSeq && prev.RemoteCSeq == d.rmtCSeq &&
		prev.RemoteTarget != nil && d.trgt != nil && prev.RemoteTarget.String() == d.trgt.String() {
		return
	}
	v := d.snapLocked()
	v.Version = snapVer
	v.Revision = 1
	if prev != nil {
		v.Revision = prev.Revision + 1
	}
	v.Time = time.Now().UTC()
	v.InitialInviteCSeq = d.cseqNum
	v.Acknowledged = d.initialAckLocked()
	v.TerminationReason = d.term.Reason
	d.committed = &v
	d.snapCnt.committed = d.snapCnt.staged
	delivery := d.deliveryLocked()
	if reg := d.reg; reg != nil && reg.active && reg.snapBinds != nil {
		reg.snapBinds.publish(delivery)
	}
	d.snapBinds.publish(delivery)
	d.sessPub.commit(delivery)
}

func (v *Snapshot) clone() Snapshot {
	out := *v
	out.Local = v.Local.Clone()
	out.Remote = v.Remote.Clone()
	out.RouteSet = cloneRouteSet(v.RouteSet)
	if v.RemoteTarget != nil {
		if u, ok := v.RemoteTarget.Clone().(*sip.URI); ok {
			out.RemoteTarget = u
		}
	}
	return out
}

// snapLocked builds the detached observation with d.mu held.
func (d *Dialog) snapLocked() Snapshot {
	v := Snapshot{
		ID:           d.id,
		Role:         d.role,
		State:        d.state,
		Local:        d.loc,
		Remote:       d.rmt,
		LocalCSeq:    d.locCSeq,
		RemoteCSeq:   d.rmtCSeq,
		RemoteTarget: d.trgt,
		RouteSet:     d.routes,
	}
	return v.clone()
}
