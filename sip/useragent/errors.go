package useragent

import (
	"context"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/pkg/errclass"
)

// ErrClass is the error class assigned to user agent errors.
const ErrClass errclass.Class = "useragent"

// IsError reports whether err is classified as a user agent error.
func IsError(err error) bool {
	return errors.Is(err, ErrClass)
}

// ErrInvalidConfig reports a [New] call whose options fail validation: a
// missing or invalid address of record, an invalid contact, a negative
// authentication-attempt bound, or an unusable redirect policy.
const ErrInvalidConfig errors.Error = "invalid useragent options"

// NewInvalidConfigError creates an [ErrInvalidConfig] error classified
// as a user agent error.
func NewInvalidConfigError(args ...any) error {
	return errclass.Classify(
		errors.GetCaller().Prefix(ErrInvalidConfig, args...),
		ErrClass,
	)
}

// ErrInvalidRequest reports a user agent operation invoked with a request
// that fails validation before it can be sent.
const ErrInvalidRequest errors.Error = "invalid useragent request"

// NewInvalidRequestError creates an [ErrInvalidRequest] error classified
// as a user agent error.
func NewInvalidRequestError(args ...any) error {
	return errclass.Classify(
		errors.GetCaller().Prefix(ErrInvalidRequest, args...),
		ErrClass,
	)
}

// ErrMissingElement reports inbound dispatch without the processing element
// in its internal context. Public operations use the endpoint's own element.
const ErrMissingElement errors.Error = "missing element"

// NewMissingElementError creates an [ErrMissingElement] error classified
// as a user agent error.
func NewMissingElementError() error {
	return errclass.Classify(
		errors.GetCaller().Prefix(ErrMissingElement),
		ErrClass,
	)
}

// ErrStarted reports a duplicate or concurrent endpoint startup.
const ErrStarted errors.Error = "useragent already started"

// NewStartedError creates an [ErrStarted] error classified as a conflicting
// user agent error.
func NewStartedError() error {
	return errclass.Classify(
		errors.GetCaller().Prefix(ErrStarted),
		ErrClass,
		errclass.ClassConflict,
	)
}

// ErrNotStarted reports an operation attempted before endpoint startup
// completed.
const ErrNotStarted errors.Error = "useragent not started"

// NewNotStartedError creates an [ErrNotStarted] error classified as a user
// agent error.
func NewNotStartedError() error {
	return errclass.Classify(
		errors.GetCaller().Prefix(ErrNotStarted),
		ErrClass,
	)
}

// ErrClosed reports an operation attempted on a user agent whose lifecycle
// already ended.
const ErrClosed errors.Error = "useragent closed"

// NewClosedError creates an [ErrClosed] error classified as a closed user
// agent error.
func NewClosedError() error {
	return errclass.Classify(
		errors.GetCaller().Prefix(ErrClosed),
		ErrClass,
		errclass.ClassClosed,
	)
}

// ErrCanceled reports a user agent operation ended by context cancellation
// or deadline. The cancel cause stays attached to the constructed error,
// so a deadline cause keeps matching [context.DeadlineExceeded] instead of
// collapsing into plain cancellation.
const ErrCanceled errors.Error = "useragent operation canceled"

// NewCanceledError creates an [ErrCanceled] error classified as a user
// agent error and as canceled — or as a timeout when cause is a deadline.
// A nil cause still yields a live [ErrCanceled] error, never a typed nil.
func NewCanceledError(cause error) error {
	class := errclass.ClassCanceled
	if errors.Is(cause, context.DeadlineExceeded) {
		class = errclass.ClassTimeout
	}
	return errclass.Classify(
		errors.GetCaller().Prefix(ErrCanceled, cause),
		ErrClass,
		class,
	)
}

// ErrAuthenticationLimited reports a 401/407 challenge chain that reached
// the configured authentication-attempt bound.
const ErrAuthenticationLimited errors.Error = "authentication attempt limit reached"

// NewAuthenticationLimitedError creates an [ErrAuthenticationLimited]
// error classified as a user agent error.
func NewAuthenticationLimitedError(args ...any) error {
	return errclass.Classify(
		errors.GetCaller().Prefix(ErrAuthenticationLimited, args...),
		ErrClass,
	)
}

// ErrRedirectLoop reports a redirect chain that returned to an already
// visited target.
const ErrRedirectLoop errors.Error = "redirect loop detected"

// NewRedirectLoopError creates an [ErrRedirectLoop] error classified
// as a user agent error.
func NewRedirectLoopError(args ...any) error {
	return errclass.Classify(
		errors.GetCaller().Prefix(ErrRedirectLoop, args...),
		ErrClass,
	)
}

// ErrResponseFinal reports a second final response attempted on an inbound
// request that was already answered.
const ErrResponseFinal errors.Error = "final response already sent"

// NewResponseFinalError creates an [ErrResponseFinal] error classified
// as a conflicting user agent error.
func NewResponseFinalError() error {
	return errclass.Classify(
		errors.GetCaller().Prefix(ErrResponseFinal),
		ErrClass,
		errclass.ClassConflict,
	)
}

// ErrCSeqExhausted reports a retry that cannot allocate a fresh CSeq: the
// sequence reached its maximum value.
const ErrCSeqExhausted errors.Error = "cseq sequence exhausted"

// NewCSeqExhaustedError creates an [ErrCSeqExhausted] error classified
// as a user agent error.
func NewCSeqExhaustedError() error {
	return errclass.Classify(
		errors.GetCaller().Prefix(ErrCSeqExhausted),
		ErrClass,
	)
}

// ErrNoFinalResponse reports an operation outcome asked for a final
// response when the exchange produced none.
const ErrNoFinalResponse errors.Error = "no final response"

// NewNoFinalResponseError creates an [ErrNoFinalResponse] error classified
// as a user agent error.
func NewNoFinalResponseError() error {
	return errclass.Classify(
		errors.GetCaller().Prefix(ErrNoFinalResponse),
		ErrClass,
	)
}

// ErrInviteDeclined reports an outgoing INVITE operation that reached its
// terminal outcome with a non-2xx final response before any session was
// published. The declining response stays inspectable through
// [InviteOperation.Wait].
const ErrInviteDeclined errors.Error = "invite declined"

// NewInviteDeclinedError creates an [ErrInviteDeclined] error classified
// as a user agent error.
func NewInviteDeclinedError(args ...any) error {
	return errclass.Classify(
		errors.GetCaller().Prefix(ErrInviteDeclined, args...),
		ErrClass,
	)
}

// ErrInviteNoUsableSession reports an outgoing INVITE operation whose
// successful responses never produced a publishable branch: every fork
// failed negotiation or its ACK never left the endpoint. The terminal
// response stays inspectable through [InviteOperation.Wait].
const ErrInviteNoUsableSession errors.Error = "no usable invite session"

// NewInviteNoUsableSessionError creates an [ErrInviteNoUsableSession]
// error classified as a user agent error.
func NewInviteNoUsableSessionError(args ...any) error {
	return errclass.Classify(
		errors.GetCaller().Prefix(ErrInviteNoUsableSession, args...),
		ErrClass,
	)
}

// ErrInviteAckTimeout reports an accepted inbound INVITE session whose
// matching ACK never arrived before the initial INVITE server
// transaction's Timer L expired: the dialog's close gate records it as
// the preferred terminal result, and it sticks to the session outcome
// and to callers waiting on a close already in flight.
const ErrInviteAckTimeout errors.Error = "invite ACK timeout"

// NewInviteAckTimeoutError creates an [ErrInviteAckTimeout] error
// classified as a user agent error and as a timeout, keeping
// [context.DeadlineExceeded] as the cause so deadline inspection still
// matches the Timer L expiry the sentinel reports.
func NewInviteAckTimeoutError() error {
	return errclass.Classify(
		errors.GetCaller().Prefix(ErrInviteAckTimeout, context.DeadlineExceeded),
		ErrClass,
		errclass.ClassTimeout,
	)
}

// ErrSessionByeFailed reports a session whose dialog close exchange
// committed a failed BYE: the request was rejected or its transaction
// ended without a successful final response. The exchange cause stays
// attached to the constructed error.
const ErrSessionByeFailed errors.Error = "session BYE failed"

// NewSessionByeFailedError creates an [ErrSessionByeFailed] error
// classified as a user agent error, keeping cause for [errors.Is]
// inspection. A nil cause still yields a live [ErrSessionByeFailed]
// error, never a typed nil.
func NewSessionByeFailedError(cause error) error {
	return errclass.Classify(
		errors.GetCaller().Prefix(ErrSessionByeFailed, cause),
		ErrClass,
	)
}

// ErrReInvitePending reports a session that already negotiates a
// re-INVITE exchange: a competing local reservation or a live remote
// boundary hold bars local initiation.
const ErrReInvitePending errors.Error = "re-INVITE negotiation pending"

// newReInvitePendingErr creates an [ErrReInvitePending] error classified
// as a conflicting user agent error.
func newReInvitePendingErr() error {
	return errclass.Classify(
		errors.GetCaller().Prefix(ErrReInvitePending),
		ErrClass,
		errclass.ClassConflict,
	)
}
