package dialogcore

import (
	"context"
	"log/slog"
	"strings"
	"sync"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/shared"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

// ID identifies a SIP dialog by its Call-ID and role-relative endpoint
// tags: the local tag belongs to the endpoint holding the [Dialog] and the
// remote tag to its peer. Tags compare byte for byte.
type ID struct {
	CallID    string `json:"call_id"`
	LocalTag  string `json:"local_tag"`
	RemoteTag string `json:"remote_tag"`
}

func (id ID) String() string {
	return strings.Join([]string{id.CallID, id.LocalTag, id.RemoteTag}, "__")
}

// Role is the endpoint role of the local party in a dialog.
type Role uint8

const (
	// RoleUAC is the caller side that sent the initial INVITE.
	RoleUAC Role = iota + 1
	// RoleUAS is the callee side that received the initial INVITE.
	RoleUAS
)

func (r Role) String() string {
	switch r {
	case RoleUAC:
		return "uac"
	case RoleUAS:
		return "uas"
	default:
		return "unknown"
	}
}

// State is the lifecycle state of a [Dialog].
type State uint8

const (
	// StateEarly is a dialog established by a tagged provisional response.
	StateEarly State = iota + 1
	// StateConfirmed is a dialog established or confirmed by a 2xx response.
	StateConfirmed
	// StateTerminated is a dialog explicitly ended by its consumer.
	StateTerminated
)

func (s State) String() string {
	switch s {
	case StateEarly:
		return "early"
	case StateConfirmed:
		return "confirmed"
	case StateTerminated:
		return "terminated"
	default:
		return "unknown"
	}
}

// Snapshot is a detached copy of a [Dialog]'s state, not a checkpoint for
// restoring it. Mutating a snapshot does not affect the dialog it was taken
// from. A zero LocalCSeq or RemoteCSeq means that counter is uninitialized.
type Snapshot struct {
	ID           ID                `json:"id"`
	Role         Role              `json:"role"`
	State        State             `json:"state"`
	Local        header.NameAddr   `json:"local"`
	Remote       header.NameAddr   `json:"remote"`
	LocalCSeq    uint              `json:"local_cseq"`
	RemoteCSeq   uint              `json:"remote_cseq"`
	RemoteTarget *sip.URI          `json:"remote_target"`
	RouteSet     []header.RouteHop `json:"route_set"`
}

// Dialog is a single SIP dialog leg created by an INVITE exchange.
//
// Create a Dialog only with [NewUAC] or [NewUAS]; a Dialog must not be
// copied. Its identity, role, parties, initial INVITE CSeq number, and
// transaction keys are immutable after construction, as is the request
// attempt producer it is bound to: the dialog uses it for sends but
// never owns or closes it. All mutable state is serialized by one mutex;
// observers are invoked through a serialized delivery queue outside that
// mutex, and no FSM or registry lock is held across I/O.
type Dialog struct {
	id      ID
	role    Role
	attProd RequestAttemptProducer

	loc, rmt header.NameAddr
	cseqNum  uint
	key      sip.ClientTransactionKey
	srvKey   sip.ServerTransactionKey // UAS only: initial INVITE server transaction key

	mu      sync.Mutex
	state   State
	trgt    *sip.URI
	routes  []header.RouteHop
	locCSeq uint
	rmtCSeq uint

	// timing drives the close gate and send budgets; timingSet marks an
	// explicit [SetTiming] override so transaction adoption cannot clobber it.
	timing    sip.TimingConfig
	timingSet bool

	// Sticky lifecycle signals: done closes on the terminal commit,
	// ackedCh on the first matching UAS ACK, gateCh when the BYE gate
	// opens, and ackWait when an ACK-pending UAC's initial ACK is sent.
	done       chan struct{}
	ackedCh    chan struct{}
	gateCh     chan struct{}
	ackWait    chan struct{}
	ackDone    bool
	ackPending bool

	// recvAck retains the detached first matching ACK; gateRes records
	// the preferred terminal result a Timer L gate-open captured.
	recvAck  *sip.RequestEnvelope
	gateOpen bool
	gateRes  *Termination
	termSet  bool
	term     Termination

	closeStarted chan struct{}

	// Lifecycle event history and subscribers; deliveries serialize through pending.
	evts    []Event
	evtSubs shared.CallbackManager[*evtSubscription]

	// Delivery queue: holds pauses draining during branch setup, pending
	// keeps commit order, draining marks the running worker. holdCh is a
	// lazily created staging-boundary channel: a close exchange parked
	// while a confirmation scope is staged waits on it until the
	// outermost hold releases, then re-evaluates the real BYE gate.
	holds    int
	pending  []queuedDelivery
	draining bool
	holdCh   chan struct{}

	// Registration ownership lease and the retire hook fired by Finish.
	reg        *regLease
	retireHook func()
	// appVisible distinguishes a user agent's public branch from a cleanup-only route.
	appVisible bool

	// Shared close exchange: at most one is admitted per dialog, gated
	// by the registration lease's claimed flag; closeCancel cancels the
	// exchange worker's context and Finish invokes it on the terminal
	// commit.
	closeCancel context.CancelFunc

	// UAS initial INVITE server transaction binding for ACK and Timer L
	// observation; watchers are released on the terminal commit.
	invWatches []*inviteWatch
	ackCause   error

	// sendGate serializes local CSeq allocation with first-wire-send
	// admission for managed outbound requests.
	sendGate chan struct{}

	// reInvite is the exact managed inbound re-INVITE binding, replaced
	// wholesale or nilled but never mutated; reInviteAcks tracks
	// close-only ACK waiters keyed by re-INVITE CSeq. The terminal
	// commit clears both without closing any waiter channel — teardown
	// observers have d.done.
	reInvite     *reInviteBinding
	reInviteAcks map[uint]chan struct{}
}

// ID returns the dialog's immutable identity.
func (d *Dialog) ID() ID { return d.id }

func (d *Dialog) LogValue() slog.Value {
	if d == nil {
		return slog.Value{}
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	return slog.GroupValue(
		slog.String("id", d.id.String()),
		slog.Any("local", logNameAddr(d.loc)),
		slog.Any("remote", logNameAddr(d.rmt)),
	)
}

func logNameAddr(addr header.NameAddr) header.NameAddr {
	if u, ok := addr.URI.(*sip.URI); ok && u != nil {
		if _, hasPassword := u.User.Password(); hasPassword {
			masked := *u
			masked.User = sip.MakeUserPasswordInfo(u.User.Username(), "***")
			addr.URI = &masked
		}
	}
	return addr
}

// MarkAppVisible marks a registered user-agent branch as visible to the application.
func MarkAppVisible(dlg *Dialog) {
	dlg.mu.Lock()
	dlg.appVisible = true
	dlg.mu.Unlock()
}

// IsAppVisible reports whether the branch was made public and is still live.
func IsAppVisible(dlg *Dialog) bool {
	dlg.mu.Lock()
	defer dlg.mu.Unlock()
	return dlg.appVisible && !dlg.termSet
}

// Snapshot returns a detached snapshot of the dialog's current state. The
// party addresses, remote target, and route hops are clones, so mutating
// them does not affect the dialog.
func (d *Dialog) Snapshot() Snapshot {
	d.mu.Lock()
	snap := d.snapLocked()
	d.mu.Unlock()
	return snap
}

// clone returns a detached copy of the snapshot: the party addresses,
// remote target, and route hops are cloned so mutating the copy affects
// neither the dialog nor other snapshots built from the same commit.
func (v Snapshot) clone() Snapshot {
	v.Local = v.Local.Clone()
	v.Remote = v.Remote.Clone()
	v.RouteSet = cloneRouteSet(v.RouteSet)
	if v.RemoteTarget != nil {
		if u, ok := v.RemoteTarget.Clone().(*sip.URI); ok {
			v.RemoteTarget = u
		}
	}
	return v
}

// snapLocked builds the detached snapshot and must be called with d.mu held.
func (d *Dialog) snapLocked() Snapshot {
	return Snapshot{
		ID:           d.id,
		Role:         d.role,
		State:        d.state,
		Local:        d.loc,
		Remote:       d.rmt,
		LocalCSeq:    d.locCSeq,
		RemoteCSeq:   d.rmtCSeq,
		RemoteTarget: d.trgt,
		RouteSet:     d.routes,
	}.clone()
}

// Confirm processes a response to the dialog's initial INVITE. The
// candidate is fully validated before the dialog state is examined, so a
// malformed or unrelated response reports its own error even on a
// terminated dialog.
//
// It returns (true, nil) the first time a valid 2xx confirms an early
// dialog, and (false, nil) for a matching tagged provisional response or a
// repeated same-leg 2xx, which change nothing. [ErrInvalidMessage] reports
// a malformed response, [ErrNotEstablishing] a response that cannot
// establish a dialog (100 Trying, an untagged provisional, or an
// unsuccessful final response), [ErrMismatch] a well-formed response
// belonging to another fork or INVITE attempt, and [ErrTerminated] a valid
// matched response after termination. Failed calls commit no state.
func (d *Dialog) Confirm(res *sip.Response) (bool, error) {
	est, err := validRes(res)
	if err != nil {
		return false, errors.Wrap(err)
	}

	locTag, rmtTag := est.fromTag, est.toTag
	if d.role == RoleUAS {
		locTag, rmtTag = est.toTag, est.fromTag
	}
	if est.callID != d.id.CallID || locTag != d.id.LocalTag || rmtTag != d.id.RemoteTag ||
		est.cseqNum != d.cseqNum || !est.key.Equal(d.key) {
		return false, errors.Wrap(newMismatchErr("response does not match the dialog"))
	}

	// Validate the final response's routes before changing state on either
	// role. Only the UAC installs this route set; the UAS keeps the INVITE's.
	var routes []header.RouteHop
	if !est.early {
		routes, err = recRouteSet(res.Headers, d.role == RoleUAC)
		if err != nil {
			return false, errors.Wrap(err)
		}
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if d.state == StateTerminated {
		return false, errors.Wrap(newTermErr())
	}
	if est.early || d.state != StateEarly {
		return false, nil
	}

	if d.role == RoleUAC {
		d.routes = routes
	}
	d.confirmLocked()
	d.maybeDrainLocked()
	return true, nil
}

// confirmLocked commits the Early-to-Confirmed transition: it flips the
// dialog state and records the detached confirmation snapshot in event
// history. It must be called with d.mu held on a StateEarly dialog. It
// does not start delivery; each caller drains the pending notifications
// at its own point.
func (d *Dialog) confirmLocked() {
	d.state = StateConfirmed
	d.commitEvtLocked(ConfirmedEvent{Snapshot: d.snapLocked()})
}

// IDFromRequest extracts the dialog identity of an incoming in-dialog
// request: the To tag is local and the From tag remote. It returns
// [ErrInvalidMessage] when the required headers or tags are unusable. It
// only reads the identity fields; Contact, Via, and CSeq are not required.
func IDFromRequest(req *sip.Request) (ID, error) {
	if req == nil {
		return ID{}, errors.Wrap(newInvalidMsgErr("nil request"))
	}

	callID, err := singleCallID(req.Headers)
	if err != nil {
		return ID{}, errors.Wrap(err)
	}

	from, err := singleFrom(req.Headers)
	if err != nil {
		return ID{}, errors.Wrap(err)
	}

	to, err := singleTo(req.Headers)
	if err != nil {
		return ID{}, errors.Wrap(err)
	}

	fromTag, present, err := tagParam(from.Params)
	if err != nil {
		return ID{}, errors.Wrap(err)
	}
	if !present {
		return ID{}, errors.Wrap(newInvalidMsgErr("missing From tag"))
	}

	toTag, present, err := tagParam(to.Params)
	if err != nil {
		return ID{}, errors.Wrap(err)
	}
	if !present {
		return ID{}, errors.Wrap(newInvalidMsgErr("missing To tag"))
	}

	return ID{CallID: callID, LocalTag: toTag, RemoteTag: fromTag}, nil
}

// IDFromResponse extracts the dialog identity of a response to the local
// initial INVITE: the From tag is local and the To tag remote. It returns
// [ErrInvalidMessage] when the required headers or tags are unusable or the
// response is not for an INVITE.
func IDFromResponse(res *sip.Response) (ID, error) {
	if res == nil {
		return ID{}, errors.Wrap(newInvalidMsgErr("nil response"))
	}

	callID, err := singleCallID(res.Headers)
	if err != nil {
		return ID{}, errors.Wrap(err)
	}

	from, err := singleFrom(res.Headers)
	if err != nil {
		return ID{}, errors.Wrap(err)
	}

	to, err := singleTo(res.Headers)
	if err != nil {
		return ID{}, errors.Wrap(err)
	}

	fromTag, present, err := tagParam(from.Params)
	if err != nil {
		return ID{}, errors.Wrap(err)
	}
	if !present {
		return ID{}, errors.Wrap(newInvalidMsgErr("missing From tag"))
	}

	toTag, present, err := tagParam(to.Params)
	if err != nil {
		return ID{}, errors.Wrap(err)
	}
	if !present {
		return ID{}, errors.Wrap(newInvalidMsgErr("missing To tag"))
	}

	if _, err := singleCSeq(res.Headers); err != nil {
		return ID{}, errors.Wrap(err)
	}

	return ID{CallID: callID, LocalTag: fromTag, RemoteTag: toTag}, nil
}
