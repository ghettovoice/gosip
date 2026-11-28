package dialogcore

import (
	"context"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

// RecvRequest processes one inbound request routed to this dialog: a
// matching ACK on a confirmed UAS dialog is observed and stored, a BYE
// is answered 200 and terminates the dialog, and every other in-dialog
// request is sequence-checked and answered per its outcome. Responses go
// through the server transaction carried by ctx — the manager dispatch
// creates it on the receiving element before calling — so ingress never
// alters the dialog's outbound element binding and retains no
// transaction state.
//
// ACK handling performs no transaction work and touches no sequence
// counter. A lower remote CSeq is answered 500, a request on a
// terminated dialog 481, a known but unsupported method 405 with an
// Allow header, and an unrecognized method 501. A malformed request is
// answered 400. The call reports nil once the request is consumed or
// answered: a non-nil result propagates through the receiver chain and
// makes the transport layer send a second rejection. Only an answer
// that could not be sent reports an error.
func (d *Dialog) RecvRequest(ctx context.Context, req *sip.RequestEnvelope) error {
	if req == nil || req.Message() == nil {
		return errors.Wrap(newInvalidMsgErr("nil request"))
	}

	msg := req.Message()

	if msg.Method.Canonic() == sip.RequestMethodAck {
		if !d.MatchAck(msg) {
			return errors.Wrap(newMismatchErr("request does not match the dialog"))
		}
		d.mu.Lock()
		d.recordAckLocked(req)
		d.maybeDrainLocked()
		d.mu.Unlock()
		return nil
	}

	if err := d.ValidateRequest(msg); err != nil {
		var (
			status = sip.ResponseStatusBadRequest
			opts   []sip.ResponseOptions
		)
		switch {
		case errors.Is(err, ErrTerminated), errors.Is(err, ErrMismatch):
			status = sip.ResponseStatusCallTransactionDoesNotExist
		case errors.Is(err, ErrCSeqOutOfOrder):
			status = sip.ResponseStatusServerInternalError
		case errors.Is(err, ErrUnsupportedMethod):
			status = sip.ResponseStatusMethodNotAllowed
			opts = []sip.ResponseOptions{{Headers: make(sip.Headers).Set(allowMethods())}}
		}
		if rerr := d.respond(ctx, req, status, opts...); rerr != nil {
			return errors.JoinPrefixWrap("dialog request not answered:", err, rerr)
		}
		return nil
	}

	switch {
	case msg.Method.Equal(sip.RequestMethodBye):
		// The 200 goes out before the terminal commit; a send failure is
		// left to the transaction and never blocks termination.
		rerr := d.respond(ctx, req, sip.ResponseStatusOK)
		Finish(d, TerminationRemoteBye, nil, nil)
		return errors.Wrap(rerr)
	case !sip.IsKnownRequestMethod(msg.Method):
		return errors.Wrap(d.respond(ctx, req, sip.ResponseStatusNotImplemented))
	default:
		return errors.Wrap(d.respond(ctx, req, sip.ResponseStatusMethodNotAllowed, sip.ResponseOptions{
			Headers: make(sip.Headers).Set(allowMethods()),
		}))
	}
}

// respond sends one response through the server transaction carried by
// ctx. The transaction layer retransmits it for request duplicates, so
// dialog code sends each response once.
func (d *Dialog) respond(
	ctx context.Context,
	req *sip.RequestEnvelope,
	sts sip.ResponseStatus,
	opts ...sip.ResponseOptions,
) error {
	tx, ok := sip.ServerTransactionFromContext(ctx)
	if !ok || tx == nil {
		return errors.Wrap(sip.NewTransactionNotFoundError("no server transaction for inbound request"))
	}
	res, err := req.NewResponse(sts, opts...)
	if err != nil {
		return errors.Wrap(err)
	}
	return errors.Wrap(tx.SendResponse(ctx, res))
}

// allowMethods advertises the in-dialog methods this receiver accepts.
func allowMethods() header.Allow {
	return header.Allow{sip.RequestMethodAck, sip.RequestMethodBye}
}
