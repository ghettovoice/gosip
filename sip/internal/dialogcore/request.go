package dialogcore

import (
	"bytes"
	"context"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/util"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

// RequestOptions carries the optional payload of an ordinary in-dialog
// request built by [Dialog.NewRequest]. When several values are passed,
// the last whole value wins.
type RequestOptions struct {
	// Body is the request body. It is cloned by the builder.
	Body []byte
	// ContentType describes Body and is required for a nonempty body.
	ContentType *header.ContentType
}

// Request sends one ordinary managed in-dialog request through the
// dialog's registered route: it shares first-send ordering and local CSeq
// allocation with the close exchange's BYE and waits for the transaction's
// detached final response. The dialog's bound element resolves and admits
// the client transaction; the dialog never owns transport or transaction
// lifetime.
//
// A detached, unconfirmed, closing, or terminated dialog rejects the send
// before any CSeq is allocated, and a UAC dialog awaiting its initial ACK
// rejects ordinary sends as well. ACK, CANCEL, BYE, INVITE, and UPDATE are
// reserved: BYE goes through [Dialog.Terminate] and the session methods
// through their own exchanges. It returns [ErrInvalidMessage] for an
// invalid method token or options, [ErrUnsupportedMethod] for a reserved
// method, [ErrInvalidState] on a detached or non-sendable dialog, and
// [ErrTerminated] after the terminal commit.
func (d *Dialog) Request(ctx context.Context, method sip.RequestMethod, opts ...RequestOptions) (*sip.ResponseEnvelope, error) {
	if !method.IsValid() {
		return nil, errors.Wrap(newInvalidMsgErr("invalid request method %q", method))
	}
	if mtd := method.Canonic(); mtd == sip.RequestMethodAck ||
		mtd == sip.RequestMethodCancel ||
		mtd == sip.RequestMethodBye ||
		mtd == sip.RequestMethodInvite ||
		mtd == sip.RequestMethodUpdate {
		return nil, errors.Wrap(newUnsupportedMethodErr("method %q", method))
	}
	return d.sendInDiag(ctx, method, opts...)
}

// NewRequest builds an ordinary in-dialog request and wraps it in a fresh
// envelope carrying no transport, address, forwarding, or resolution
// state. The Request-URI is the dialog remote target, From and To are
// exact detached copies of the dialog parties, and the dialog route set
// is appended as Route fields in order.
//
// A successful build consumes the next local CSeq number even if the
// request is never dispatched; the number is not rolled back. Callers
// dispatching from a shared dialog must serialize sends so numbers leave
// the endpoint in order.
//
// It returns [ErrInvalidMessage] for an invalid method token or options,
// [ErrUnsupportedMethod] for ACK, CANCEL, INVITE, or UPDATE in any case,
// [ErrTerminated] on a terminated dialog, and [ErrCSeqExhausted] when the
// local sequence counter cannot advance.
func (d *Dialog) NewRequest(method sip.RequestMethod, opts ...RequestOptions) (*sip.RequestEnvelope, error) {
	if !method.IsValid() {
		return nil, errors.Wrap(newInvalidMsgErr("invalid request method %q", method))
	}
	if mtd := method.Canonic(); mtd == sip.RequestMethodAck ||
		mtd == sip.RequestMethodCancel ||
		mtd == sip.RequestMethodInvite ||
		mtd == sip.RequestMethodUpdate {
		return nil, errors.Wrap(newUnsupportedMethodErr("method %q", method))
	}

	d.mu.Lock()
	route := d.routeLocked()
	req, err := route.prepareReq(method, util.LastSliceElem(opts, RequestOptions{}))
	if err != nil {
		d.mu.Unlock()
		return nil, errors.Wrap(err)
	}
	if d.state == StateTerminated {
		d.mu.Unlock()
		return nil, errors.Wrap(newTerminatedErr())
	}

	seq, err := d.nextLocCSeqLocked()
	if err != nil {
		d.mu.Unlock()
		return nil, err
	}
	d.mu.Unlock()

	return finishReq(req, seq, route.routes), nil
}

// prepareReq validates the method and options and builds the request
// message detached from the snapshot's stored state: fresh endpoint
// headers, the remote target as Request-URI (sanitized by the core on a
// copy), exact cloned parties as From/To, and a fresh Via branch. It is
// pure — nothing is committed when it fails — so callers may run it
// inside the state lock at their coherent build and sequence boundary.
func (route ReInviteRoute) prepareReq(method sip.RequestMethod, opts RequestOptions) (*sip.Request, error) {
	if !method.IsValid() {
		return nil, newInvalidMsgErr("invalid request method %q", method)
	}
	if opts.ContentType != nil && !opts.ContentType.IsValid() {
		return nil, newInvalidMsgErr("invalid Content-Type")
	}
	if len(opts.Body) > 0 && opts.ContentType == nil {
		return nil, newInvalidMsgErr("body without Content-Type")
	}
	if route.target == nil {
		return nil, newInvalidMsgErr("missing remote target")
	}

	req, err := sip.NewRequest(method, route.target, route.loc.URI, route.rmt.URI, sip.RequestOptions{
		CallID: route.id.CallID,
		SeqNum: 1,
		Body:   bytes.Clone(opts.Body),
	})
	if err != nil {
		return nil, newInvalidMsgErr(err)
	}

	from := header.From(route.loc.Clone())
	to := header.To(route.rmt.Clone())
	req.Headers.Set(&from).Set(&to)
	if opts.ContentType != nil {
		req.Headers.Set(opts.ContentType.Clone())
	}
	return req, nil
}

// finishReq installs the chosen CSeq number and the route snapshot on
// the prepared request and wraps it in a fresh envelope. The number is
// not necessarily an allocated local one — an ACK carries the
// acknowledged INVITE's number. It runs after any state commit and
// cannot fail.
func finishReq(req *sip.Request, seq uint, routes []header.RouteHop) *sip.RequestEnvelope {
	req.Headers.Set(&header.CSeq{SeqNum: seq, Method: req.Method})
	if len(routes) > 0 {
		req.Headers.Append(header.Route(cloneRouteSet(routes)))
	}
	return sip.NewRequestEnvelope(req)
}
