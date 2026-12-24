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
// creates it on the receiving endpoint before calling — so ingress never
// alters the dialog's request attempt producer binding and retains no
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
	if !d.sendReadiness.Ready() {
		return errors.Wrap(newInvalidStateErr("endpoint not started"))
	}
	if req == nil || req.Message() == nil {
		return errors.Wrap(newInvalidMsgErr("nil request"))
	}

	msg := req.Message()
	if msg.Method.Canonic() == sip.RequestMethodAck {
		if !DispatchDialogAck(d, req) {
			return errors.Wrap(newMismatchErr("request does not match the dialog"))
		}
		return nil
	}

	exchange := inboundExchange{release: BeginExchange(d)}
	defer func() {
		if !exchange.retained {
			exchange.release()
		}
	}()

	// The exact binding is captured once and re-checked at admission: a
	// swapped or removed binding never invokes its stale hook, but an
	// unbind landing after admission does not revoke the request already
	// admitted.
	var binding *reInviteBinding
	if msg.Method.Canonic() == sip.RequestMethodInvite {
		d.mu.Lock()
		binding = d.reInvite
		d.mu.Unlock()
	}

	// A managed re-INVITE is validated against its server transaction
	// before any sequence adoption: a direct call without the working
	// transaction consumes no remote CSeq and never reaches the hook.
	var tx sip.ServerTransaction
	if binding != nil {
		var terr error
		tx, terr = reInviteSrvTx(ctx, msg)
		if terr != nil {
			return errors.Wrap(terr)
		}
	}

	seq, err := d.validateReq(msg, binding)
	if err != nil {
		var (
			status = sip.ResponseStatusBadRequest
			opts   []sip.ResponseOptions
		)
		switch {
		case errors.Is(err, ErrTerminated), errors.Is(err, ErrMismatch), errors.Is(err, ErrInvalidState):
			status = sip.ResponseStatusCallTransactionDoesNotExist
		case errors.Is(err, ErrCSeqOutOfOrder):
			status = sip.ResponseStatusServerInternalError
		case errors.Is(err, ErrUnsupportedMethod):
			status = sip.ResponseStatusMethodNotAllowed
			opts = []sip.ResponseOptions{{Headers: make(sip.Headers).Set(d.allowMethods())}}
		}
		if re := d.respond(ctx, req, status, opts...); re != nil {
			return errors.JoinPrefixWrap("dialog request not answered:", err, re)
		}
		return nil
	}

	switch {
	case msg.Method.Equal(sip.RequestMethodBye):
		// The 200 goes out before the terminal commit; a send failure is
		// left to the transaction and never blocks termination.
		re := d.respond(ctx, req, sip.ResponseStatusOK)
		Finish(d, TerminationReasonRemoteBye, nil, nil)
		return errors.Wrap(re)
	case binding != nil:
		ctx = context.WithValue(ctx, inboundExchangeKey{}, &exchange)
		return errors.Wrap(binding.recv(ctx, req, tx, seq))
	case !sip.IsKnownRequestMethod(msg.Method):
		return errors.Wrap(d.respond(ctx, req, sip.ResponseStatusNotImplemented))
	default:
		return errors.Wrap(d.respond(ctx, req, sip.ResponseStatusMethodNotAllowed, sip.ResponseOptions{
			Headers: make(sip.Headers).Set(d.allowMethods()),
		}))
	}
}

// reInviteSrvTx adopts the server transaction of one inbound
// re-INVITE from ctx: it must exist and belong to exactly this request.
// A key that cannot be computed preserves the inspection error; a
// key-carrying but foreign transaction reports the same not-found class
// as a missing one.
func reInviteSrvTx(ctx context.Context, msg *sip.Request) (sip.ServerTransaction, error) {
	tx, ok := sip.ServerTransactionFromContext(ctx)
	if !ok || tx == nil {
		return nil, errors.Wrap(sip.NewTransactionNotFoundError("no server transaction for inbound re-INVITE"))
	}
	key, err := sip.MakeServerTransactionKey(msg)
	if err != nil {
		return nil, errors.Wrap(err)
	}
	if !tx.Key().Equal(key) {
		return nil, errors.Wrap(sip.NewTransactionNotFoundError("server transaction does not match the inbound re-INVITE"))
	}
	return tx, nil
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

// allowMethods advertises the in-dialog methods this receiver accepts:
// INVITE only while an inbound re-INVITE endpoint is bound. It takes the
// dialog lock itself and must be called outside it.
func (d *Dialog) allowMethods() header.Allow {
	d.mu.Lock()
	bound := d.reInvite != nil
	d.mu.Unlock()

	allow := header.Allow{sip.RequestMethodAck, sip.RequestMethodBye}
	if bound {
		allow = append(allow, sip.RequestMethodInvite)
	}
	return allow
}
