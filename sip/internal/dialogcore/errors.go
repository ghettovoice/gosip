package dialogcore

import (
	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/pkg/errclass"
	"github.com/ghettovoice/gosip/sip"
)

// ErrClass is the error class assigned to dialog errors.
const ErrClass errclass.Class = "dialog"

// Dialog errors.
const (
	// ErrInvalidMessage reports a message that cannot supply the required
	// dialog fields: nil input, missing headers, or empty Call-ID or tag.
	ErrInvalidMessage errors.Error = "invalid message"
	// ErrNotEstablishing reports a well-formed message that cannot
	// establish or confirm a dialog, such as an untagged provisional or an
	// unsuccessful final response.
	ErrNotEstablishing errors.Error = "non-establishing message"
	// ErrMismatch reports a well-formed message whose Call-ID, tags,
	// sequence number, or transaction attempt belongs to another dialog.
	ErrMismatch errors.Error = "dialog mismatch"
	// ErrTerminated reports an operation on an already terminated dialog.
	ErrTerminated errors.Error = "dialog terminated"
	// ErrUnsupportedMethod reports a request method that must not be sent
	// as an ordinary in-dialog request: ACK, CANCEL, INVITE, or UPDATE.
	// The managed send additionally reserves BYE, while the low-level
	// request builder still permits it.
	ErrUnsupportedMethod errors.Error = "unsupported method"
	// ErrCSeqExhausted reports that the local CSeq counter cannot
	// allocate another sequence number.
	ErrCSeqExhausted errors.Error = "cseq exhausted"
	// ErrCSeqOutOfOrder reports an inbound in-dialog request whose CSeq
	// number is lower than the remote baseline already seen.
	ErrCSeqOutOfOrder errors.Error = "cseq out of order"
	// ErrInvalidState reports an operation that is not defined for the
	// dialog's current role and lifecycle state.
	ErrInvalidState errors.Error = "invalid dialog state"
	// ErrSnapshotUnstable reports that no current recovery commit is available.
	ErrSnapshotUnstable errors.Error = "dialog snapshot unstable"
	// ErrInvalidSnapshot reports invalid recovery data or a missing restore producer.
	ErrInvalidSnapshot errors.Error = "invalid dialog snapshot"
)

func newSnapUnstableErr() error {
	return errclass.Classify(ErrSnapshotUnstable, ErrClass)
}

func newInvalidSnapErr(args ...any) error {
	return errclass.Classify(errors.Prefix(ErrInvalidSnapshot, args...), ErrClass)
}

// newInvalidMsgErr returns an [ErrInvalidMessage] error classified as a
// SIP message error, with the optional detail attached.
func newInvalidMsgErr(args ...any) error {
	return errclass.Classify(
		errors.Prefix(ErrInvalidMessage, args...),
		ErrClass,
		sip.ErrClassMessage,
	)
}

// newNotEstablishingErr returns an [ErrNotEstablishing] error classified
// as a SIP message error, with the optional detail attached.
func newNotEstablishingErr(args ...any) error {
	return errclass.Classify(
		errors.Prefix(ErrNotEstablishing, args...),
		ErrClass,
		sip.ErrClassMessage,
	)
}

// newMismatchErr returns an [ErrMismatch] error classified as a SIP
// message error, with the optional detail attached.
func newMismatchErr(args ...any) error {
	return errclass.Classify(
		errors.Prefix(ErrMismatch, args...),
		ErrClass,
		sip.ErrClassMessage,
	)
}

// newUnsupportMethodErr returns an [ErrUnsupportedMethod] error
// classified as a SIP message error, with the optional detail attached.
func newUnsupportMethodErr(args ...any) error {
	return errclass.Classify(
		errors.Prefix(ErrUnsupportedMethod, args...),
		ErrClass,
		sip.ErrClassMessage,
	)
}

// newCSeqOutOfOrderErr returns an [ErrCSeqOutOfOrder] error classified
// as a SIP message error, with the optional detail attached.
func newCSeqOutOfOrderErr(args ...any) error {
	return errclass.Classify(
		errors.Prefix(ErrCSeqOutOfOrder, args...),
		ErrClass,
		sip.ErrClassMessage,
	)
}

// newTermErr returns an [ErrTerminated] error classified as a
// closed dialog error.
func newTermErr() error {
	return errclass.Classify(
		errors.Prefix(ErrTerminated),
		ErrClass,
		errclass.ClassClosed,
	)
}

// newInvalidStateErr returns an [ErrInvalidState] error classified as a
// dialog error, with the optional detail attached.
func newInvalidStateErr(args ...any) error {
	return errclass.Classify(
		errors.Prefix(ErrInvalidState, args...),
		ErrClass,
	)
}

// newCSeqExhaustedErr returns an [ErrCSeqExhausted] error classified as
// a dialog error.
func newCSeqExhaustedErr() error {
	return errclass.Classify(
		errors.Prefix(ErrCSeqExhausted),
		ErrClass,
	)
}
