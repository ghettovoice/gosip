package dialog

import (
	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/internal/diagcore"
)

// Public dialog types forwarded from the shared dialog core.
type (
	// ID identifies a SIP dialog by its Call-ID and role-relative endpoint
	// tags: the local tag belongs to the endpoint holding the [Dialog] and
	// the remote tag to its peer. Tags compare byte for byte.
	ID = diagcore.ID
	// Role is the endpoint role of the local party in a dialog.
	Role = diagcore.Role
	// State is the lifecycle state of a [Dialog].
	State = diagcore.State
	// Snapshot holds detached dialog state. Version zero denotes an observation,
	// not a recovery commit. Use [Restore] with a stable confirmed commit.
	Snapshot = diagcore.Snapshot
	// SnapshotHandler observes independent recovery snapshots.
	SnapshotHandler = diagcore.SnapshotHandler
	// SnapshotHandlerFunc adapts a function to [SnapshotHandler].
	SnapshotHandlerFunc = diagcore.SnapshotHandlerFunc
	// Dialog is a single SIP dialog leg created by an INVITE exchange.
	// Its ID, Role, State, Local, Remote, LocalCSeq, RemoteCSeq, RemoteTarget
	// and RouteSet accessors are safe to call concurrently.
	// Standalone UACs send the initial ACK with [diagcore.Dialog.SendAck].
	Dialog = diagcore.Dialog
	// Event is a committed dialog lifecycle notification.
	Event = diagcore.Event
	// EventHandler observes a dialog's committed lifecycle events.
	EventHandler = diagcore.EventHandler
	// EventHandlerFunc adapts a function to [EventHandler].
	EventHandlerFunc = diagcore.EventHandlerFunc
	// ConfirmedEvent reports an unversioned observation at confirmation.
	ConfirmedEvent = diagcore.ConfirmedEvent
	// AcknowledgedEvent reports the first matching initial ACK on a UAS dialog.
	AcknowledgedEvent = diagcore.AcknowledgedEvent
	// TerminatedEvent reports the dialog's committed terminal result.
	TerminatedEvent = diagcore.TerminatedEvent
	// RequestOptions customizes headers, body, MaxForwards and RPort for
	// [diagcore.Dialog.DoRequest] and the first [diagcore.Dialog.SendAck].
	RequestOptions = diagcore.RequestOptions
	// RequestAttemptProducer produces the ordered send candidates of one
	// outbound request: a SIP endpoint element satisfies it, and the
	// dialog constructors accept any implementation of it.
	RequestAttemptProducer = diagcore.RequestAttemptProducer
	// Termination is the committed terminal result of a [Dialog].
	Termination = diagcore.Termination
	// TerminationReason identifies how a [Dialog] ended.
	TerminationReason = diagcore.TerminationReason
)

const (
	// RoleUAC is the caller side that sent the initial INVITE.
	RoleUAC = diagcore.RoleUAC
	// RoleUAS is the callee side that received the initial INVITE.
	RoleUAS = diagcore.RoleUAS
)

const (
	// StateEarly is a dialog established by a tagged provisional response.
	StateEarly = diagcore.StateEarly
	// StateConfirmed is a dialog established or confirmed by a 2xx response.
	StateConfirmed = diagcore.StateConfirmed
	// StateTerminated is a dialog explicitly ended by its consumer.
	StateTerminated = diagcore.StateTerminated
)

const (
	// TerminationReasonExplicit marks a dialog ended by explicit local
	// termination without a completed wire exchange.
	TerminationReasonExplicit = diagcore.TerminationReasonExplicit
	// TerminationReasonRemoteBye marks a dialog ended by a remote BYE request.
	TerminationReasonRemoteBye = diagcore.TerminationReasonRemoteBye
	// TerminationReasonLocalBye marks a dialog ended by its own BYE exchange.
	TerminationReasonLocalBye = diagcore.TerminationReasonLocalBye
	// TerminationReasonTimeout marks a dialog ended after the initial INVITE
	// server transaction's Timer L expired without an ACK.
	TerminationReasonTimeout = diagcore.TerminationReasonTimeout
	// TerminationReasonManagerClosed marks a dialog force-finished by manager
	// teardown.
	TerminationReasonManagerClosed = diagcore.TerminationReasonManagerClosed
)

// NewUAC establishes a caller-side dialog from the sent initial INVITE
// and the dialog-establishing response to it: a tagged provisional
// response creates an early dialog and a valid tagged 2xx a confirmed
// one. attempts is the request attempt producer the dialog is
// permanently bound to; the dialog never owns or closes it. The dialog
// owns copies of the parties taken from the response From and To, and
// the local sequence is seeded with the INVITE's CSeq number.
//
// A nil or typed-nil producer returns an unclassified error. It returns
// [ErrInvalidMessage] for a malformed INVITE or response,
// [ErrNotEstablishing] for a response that cannot establish a dialog
// (100 Trying, an untagged provisional, or an unsuccessful final
// response), and [ErrMismatch] for a well-formed response that does not
// correlate to the INVITE attempt.
func NewUAC(attempts RequestAttemptProducer, invite *sip.Request, res *sip.Response) (*Dialog, error) {
	return errors.Wrap2(diagcore.NewUAC(attempts, invite, res))
}

// NewUAS establishes a callee-side dialog from the received initial
// INVITE and the endpoint's tagged establishing response to it, bound to
// attempts as its request attempt producer. The dialog owns copies of
// the parties taken from the request To and From, with the response's To
// tag installed on the local party, and the remote sequence is seeded
// with the INVITE's CSeq number. Error semantics match [NewUAC].
func NewUAS(attempts RequestAttemptProducer, invite *sip.Request, res *sip.Response) (*Dialog, error) {
	return errors.Wrap2(diagcore.NewUAS(attempts, invite, res))
}

// IDFromRequest extracts the dialog identity of an incoming in-dialog
// request: the To tag is local and the From tag remote. It returns
// [ErrInvalidMessage] when the required headers or tags are unusable. It
// only reads the identity fields; Contact, Via, and CSeq are not
// required.
func IDFromRequest(req *sip.Request) (ID, error) {
	return errors.Wrap2(diagcore.IDFromRequest(req))
}

// IDFromResponse extracts the dialog identity of a response to the
// local initial INVITE: the From tag is local and the To tag remote.
// It returns [ErrInvalidMessage] when the required headers or tags are
// unusable or the response is not for an INVITE.
func IDFromResponse(res *sip.Response) (ID, error) {
	return errors.Wrap2(diagcore.IDFromResponse(res))
}
