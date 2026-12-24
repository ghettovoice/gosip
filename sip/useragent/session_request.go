package useragent

import (
	"context"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
)

// DoRequest sends one ordinary managed in-dialog request through the
// session's bound dialog and waits for the transaction's final response.
// The dialog remains the send authority: it owns method and lifecycle
// admission, shares the first-send gate and local CSeq ordering with the
// close exchange's BYE, and dispatches through its constructor-bound
// element. The session adds no separate send gate — an admitted local
// termination is already observable to the dialog, so a racing DoRequest
// either wins admission under the gate or is rejected there without
// consuming a sequence number. Canceling the wait does not end the dialog's
// recovery exclusion while the transaction still awaits its final response.
//
// It returns [ErrClosed] on an unattached session and [ErrNotStarted] on a
// preloaded session before endpoint startup. Every other rejection is
// classified by the dialog: [dialog.ErrInvalidMessage] for an invalid method
// token or options, [dialog.ErrUnsupportedMethod] for the reserved ACK, CANCEL,
// BYE, INVITE, or UPDATE methods, [dialog.ErrInvalidState] on a detached,
// unconfirmed, closing, or ACK-pending dialog, and [dialog.ErrTerminated] after
// the terminal commit.
func (s *Session) DoRequest(
	ctx context.Context,
	method sip.RequestMethod,
	opts ...dialog.RequestOptions,
) (*sip.ResponseEnvelope, error) {
	b := s.branch.Load()
	if b == nil {
		return nil, errors.Wrap(NewClosedError())
	}
	if !b.sendReady() {
		return nil, errors.Wrap(NewNotStartedError())
	}
	res, err := b.dlg.DoRequest(ctx, method, opts...)
	if err != nil {
		return nil, errors.Wrap(err)
	}
	return res, nil
}
