package registration

import (
	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/pkg/errclass"
	"github.com/ghettovoice/gosip/sip/internal/registercore"
)

const (
	// ErrSnapshotUnstable indicates there is no stable registration state to capture.
	ErrSnapshotUnstable errors.Error = "unstable registration snapshot"
	// ErrInvalidSnapshot indicates invalid or unsafe registration recovery state.
	ErrInvalidSnapshot errors.Error = "invalid registration snapshot"
	// ErrUnconfirmed reports a 2xx response that does not confirm the requested binding change.
	ErrUnconfirmed errors.Error = "unconfirmed binding change"
	// ErrStartupCanceled marks cancellation of an initial exchange before
	// its outcome committed. [Registration.Start] returns only admission errors.
	ErrStartupCanceled errors.Error = "registration startup canceled"

	errInvalidReg                     = registercore.ErrInvalid
	errRegConflict       errors.Error = "registration conflict"
	errRegClosed         errors.Error = "registration closed"
	errRegIncomplete     errors.Error = "registration exchange incomplete"
	errSupersededRefresh errors.Error = "superseded binding refresh"
)

type startupCanceledError struct {
	error
	reg *Registration
}

func (e *startupCanceledError) Unwrap() error { return e.error }

// IsStartupCanceled reports whether err marks cancellation of this
// registration's own initial exchange, not cancellation before admission.
func (r *Registration) IsStartupCanceled(err error) bool {
	canceled, ok := errors.AsType[*startupCanceledError](err)
	return ok && canceled.reg == r
}

func newInvalidRegErr(args ...any) error {
	return errors.Prefix(errInvalidReg, args...)
}

func newRegConflictErr(args ...any) error {
	return errclass.Classify(
		errors.Prefix(errRegConflict, args...),
		errclass.ClassConflict,
	)
}

func newRegClosedErr() error {
	return errclass.Classify(
		errors.Prefix(errRegClosed),
		errclass.ClassClosed,
	)
}

func newRegIncompleteErr(args ...any) error {
	return errors.Prefix(errRegIncomplete, args...)
}
