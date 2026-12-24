package dialog

import (
	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/pkg/errclass"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
)

// ErrClass is the error class assigned to dialog errors.
const ErrClass = dialogcore.ErrClass

// Dialog errors shared with the dialog core.
const (
	// ErrInvalidMessage reports a message that cannot supply the required
	// dialog fields: nil input, missing headers, or empty Call-ID or tag.
	ErrInvalidMessage = dialogcore.ErrInvalidMessage
	// ErrNotEstablishing reports a well-formed message that cannot
	// establish or confirm a dialog, such as an untagged provisional or an
	// unsuccessful final response.
	ErrNotEstablishing = dialogcore.ErrNotEstablishing
	// ErrMismatch reports a well-formed message whose Call-ID, tags,
	// sequence number, or transaction attempt belongs to another dialog.
	ErrMismatch = dialogcore.ErrMismatch
	// ErrTerminated reports an operation on an already terminated dialog.
	ErrTerminated = dialogcore.ErrTerminated
	// ErrUnsupportedMethod reports a request method that must not be sent
	// as an ordinary in-dialog request: ACK, CANCEL, INVITE, or UPDATE.
	// The managed send additionally reserves BYE, while the low-level
	// request builder still permits it.
	ErrUnsupportedMethod = dialogcore.ErrUnsupportedMethod
	// ErrCSeqExhausted reports that the local CSeq counter cannot
	// allocate another sequence number.
	ErrCSeqExhausted = dialogcore.ErrCSeqExhausted
	// ErrCSeqOutOfOrder reports an inbound in-dialog request whose CSeq
	// number is lower than the remote baseline already seen.
	ErrCSeqOutOfOrder = dialogcore.ErrCSeqOutOfOrder
	// ErrInvalidState reports an operation that is not defined for the
	// dialog's current role and lifecycle state.
	ErrInvalidState = dialogcore.ErrInvalidState
	// ErrSnapshotUnstable reports that no current recovery commit is available.
	ErrSnapshotUnstable = dialogcore.ErrSnapshotUnstable
	// ErrInvalidSnapshot reports invalid recovery data or a missing restore producer.
	ErrInvalidSnapshot = dialogcore.ErrInvalidSnapshot
)

// Dialog registry errors.
const (
	// ErrDuplicateRegistration reports a registration whose dialog
	// identity is already held by the manager, or a live dialog instance
	// already owned by another manager.
	ErrDuplicateRegistration errors.Error = "duplicate dialog registration"
	// ErrInvalidRegistration reports a registration attempt on a nil,
	// uninitialized, or terminated dialog, or one whose optional initial
	// INVITE transaction does not match the dialog.
	ErrInvalidRegistration errors.Error = "invalid dialog registration"
	// ErrManagerClosed reports a registration attempt on a closed manager.
	ErrManagerClosed errors.Error = "dialog manager closed"
)

// IsError reports whether err is classified as a dialog error.
func IsError(err error) bool {
	return errors.Is(err, ErrClass)
}

// newInvalidRegErr returns an [ErrInvalidRegistration] error classified
// as a SIP element error, with the optional detail attached.
func newInvalidRegErr(args ...any) error {
	return errclass.Classify(
		errors.Prefix(ErrInvalidRegistration, args...),
		ErrClass,
		sip.ErrClassElement,
	)
}

// newDupRegErr returns an [ErrDuplicateRegistration] error classified as
// a conflicting SIP element error, with the optional detail attached.
func newDupRegErr(args ...any) error {
	return errclass.Classify(
		errors.Prefix(ErrDuplicateRegistration, args...),
		ErrClass,
		sip.ErrClassElement,
		errclass.ClassConflict,
	)
}

// newMngClosedErr returns an [ErrManagerClosed] error classified as a
// closed SIP element error, with the optional detail attached.
func newMngClosedErr(args ...any) error {
	return errclass.Classify(
		errors.Prefix(ErrManagerClosed, args...),
		ErrClass,
		sip.ErrClassElement,
		errclass.ClassClosed,
	)
}
