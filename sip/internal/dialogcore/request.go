package dialogcore

import (
	"bytes"
	"context"
	"iter"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/util"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

// RequestAttemptProducer produces the ordered send candidates of one
// outbound request: a SIP endpoint element satisfies it, and dialog
// constructors accept any implementation of it. The dialog stores it
// permanently and uses it for sends but never owns or closes it. A nil
// sequence with a nil error means no candidates.
type RequestAttemptProducer interface {
	ProduceRequestAttempts(
		ctx context.Context,
		req *sip.RequestEnvelope,
		opts ...sip.LookupMessageAddrsOptions,
	) (iter.Seq[*sip.RequestAttempt], error)
}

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
// detached final response. The bound producer supplies send candidates;
// [sip.RequestAttempt.DoStateful] creates and starts the transaction.
// The dialog never owns transport or transaction lifetime.
//
// A detached, unconfirmed, closing, or terminated dialog rejects the send
// before any CSeq is allocated, and a UAC dialog awaiting its initial ACK
// rejects ordinary sends as well. ACK, CANCEL, BYE, INVITE, and UPDATE are
// reserved: BYE goes through [Dialog.Terminate] and the session methods
// through their own exchanges. It returns [ErrInvalidMessage] for an
// invalid method token or options, [ErrUnsupportedMethod] for a reserved
// method, [ErrInvalidState] on a detached or non-sendable dialog, and
// [ErrTerminated] after the terminal commit.
func (d *Dialog) Request(
	ctx context.Context,
	method sip.RequestMethod,
	opts ...RequestOptions,
) (*sip.ResponseEnvelope, error) {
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
	return errors.Wrap2(d.sendInDiag(ctx, method, opts...))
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
		return nil, errors.Wrap(newTermErr())
	}

	seq, err := d.nextLocCSeqLocked()
	if err != nil {
		d.mu.Unlock()
		return nil, errors.Wrap(err)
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
		return nil, errors.Wrap(newInvalidMsgErr("invalid request method %q", method))
	}
	if opts.ContentType != nil && !opts.ContentType.IsValid() {
		return nil, errors.Wrap(newInvalidMsgErr("invalid Content-Type"))
	}
	if len(opts.Body) > 0 && opts.ContentType == nil {
		return nil, errors.Wrap(newInvalidMsgErr("body without Content-Type"))
	}
	if route.target == nil {
		return nil, errors.Wrap(newInvalidMsgErr("missing remote target"))
	}

	req, err := sip.NewRequest(method, route.target, route.loc.URI, route.rmt.URI, sip.RequestOptions{
		CallID: route.id.CallID,
		SeqNum: 1,
		Body:   bytes.Clone(opts.Body),
	})
	if err != nil {
		return nil, errors.Wrap(newInvalidMsgErr(err))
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

// sendInDiag sends one ordinary managed in-dialog request through the
// shared first-send gate: local CSeq allocation and the first wire send
// are serialized per dialog, and the gate is released once the first
// transport send returns, including on send errors. Admission runs
// inside the gate and before any CSeq is consumed: an unregistered,
// unconfirmed, closing, or terminated dialog rejects the send with no
// wire traffic and no sequence number, and a UAC dialog awaiting its
// initial ACK rejects ordinary sends as well. The admitted close
// exchange's own request is the one send allowed while closing and goes
// through sendClose.
//
// It reports ErrInvalidState on a detached or non-sendable dialog and
// ErrTerminated after the terminal commit.
func (d *Dialog) sendInDiag(ctx context.Context, method sip.RequestMethod, opts ...RequestOptions) (*sip.ResponseEnvelope, error) {
	return errors.Wrap2(d.dispatchInDiag(ctx, method, true, opts...))
}

// sendClose sends the admitted close exchange's own request — the one
// send allowed while the dialog is closing. It still requires a live
// registration and shares the first-send gate with ordinary sends.
func (d *Dialog) sendClose(ctx context.Context, method sip.RequestMethod) (*sip.ResponseEnvelope, error) {
	return errors.Wrap2(d.dispatchInDiag(ctx, method, false))
}

// dispatchInDiag sends one in-dialog request through the dialog's
// request attempt producer under the shared first-send gate. Admission
// runs inside the gate and before any CSeq is allocated; ordinary sends
// additionally require a live confirmed dialog that is not closing and
// not awaiting its initial ACK. Retries apply only to attempts that
// created no transaction; once a transaction exists, an ambiguous send
// is never retried and no 503-driven resend happens. The call then
// waits for the transaction's detached final response, honoring the
// caller's context and the dialog's own terminal commit.
//
// It reports ErrInvalidState on a detached or non-sendable dialog and
// ErrTerminated after the terminal commit.
func (d *Dialog) dispatchInDiag(
	ctx context.Context,
	method sip.RequestMethod,
	ordinary bool,
	opts ...RequestOptions,
) (*sip.ResponseEnvelope, error) {
	select {
	case d.sendGate <- struct{}{}:
	case <-d.done:
		return nil, errors.Wrap(newTermErr())
	case <-ctx.Done():
		return nil, errors.Wrap(ctx.Err())
	}
	releaseGate := func() { <-d.sendGate }

	d.mu.Lock()
	timing := d.timing
	var serr error
	switch {
	case d.termSet:
		// Terminal commit wins over every other admission outcome, so a
		// send racing the gate acquire against done always reports the
		// same error class.
		serr = newTermErr()
	case d.reg == nil || !d.reg.active:
		serr = newInvalidStateErr("dialog is not registered")
	case ordinary && d.state != StateConfirmed:
		serr = newInvalidStateErr("dialog is not confirmed")
	case ordinary && d.holds > 0:
		// A staged UAS confirmation owns the dialog until its accepting
		// send commits: no managed request may start inside it.
		serr = newInvalidStateErr("dialog is staging its confirmation")
	case ordinary && d.reg.claimed:
		serr = newInvalidStateErr("dialog is closing")
	case ordinary && d.ackPending && !d.ackDone:
		serr = newInvalidStateErr("dialog is awaiting its initial ACK")
	}
	d.mu.Unlock()
	if serr != nil {
		releaseGate()
		return nil, errors.Wrap(serr)
	}

	req, err := d.NewRequest(method, opts...)
	if err != nil {
		releaseGate()
		return nil, errors.Wrap(err)
	}

	tx, err := d.startInDiagTx(ctx, req, timing)
	releaseGate()
	if err != nil {
		return nil, errors.Wrap(err)
	}
	return errors.Wrap2(d.waitInDiagRes(ctx, tx))
}

// produceReqAttempts normalizes the stored producer's outcome: a
// nil sequence with a nil error means no candidates and is replaced
// with an empty one so the consumer loop never iterates a nil sequence.
func (d *Dialog) produceReqAttempts(ctx context.Context, req *sip.RequestEnvelope) (iter.Seq[*sip.RequestAttempt], error) {
	attempts, err := d.attempts.ProduceRequestAttempts(ctx, req)
	if err == nil && attempts == nil {
		attempts = func(func(*sip.RequestAttempt) bool) {}
	}
	return attempts, errors.Wrap(err)
}

// startInDiagTx produces the request attempts and starts the first
// usable client transaction. Retries apply only to attempts that created
// no transaction; once a transaction exists, an ambiguous send is never
// retried and no 503-driven resend happens.
func (d *Dialog) startInDiagTx(ctx context.Context, req *sip.RequestEnvelope, timing sip.TimingConfig) (sip.ClientTransaction, error) {
	attempts, err := d.produceReqAttempts(ctx, req)
	if err != nil {
		return nil, errors.Wrap(err)
	}

	var tx sip.ClientTransaction
	for att := range attempts {
		if att.IsRFC2543Fallback() {
			continue
		}
		var serr error
		tx, serr = att.DoStateful(ctx, sip.ClientTransactionOptions{Timing: timing})
		if tx != nil {
			err = serr
			break
		}
		err = serr
	}
	if tx == nil {
		if err == nil {
			return nil, errors.ErrorfWrap("dialog %v send produced no transaction", req.Message().Method)
		}
		return nil, errors.Wrap(err)
	}
	if err != nil {
		// The transaction exists, so the first send outcome is
		// ambiguous: report it without any retry.
		return nil, errors.Wrap(err)
	}
	return tx, nil
}

// waitInDiagRes waits for the transaction's detached final response,
// honoring the caller's context and the dialog's own terminal commit.
func (d *Dialog) waitInDiagRes(ctx context.Context, tx sip.ClientTransaction) (*sip.ResponseEnvelope, error) {
	resCh := make(chan *sip.ResponseEnvelope, 1)
	txDone := make(chan struct{}, 1)
	unbindRes := tx.BindResponseHandler(sip.InboundResponseHandlerFunc(func(_ context.Context, res *sip.ResponseEnvelope) {
		if !res.Status().IsFinal() {
			return
		}
		select {
		case resCh <- res.Clone().(*sip.ResponseEnvelope): //nolint:forcetypeassert // the concrete type is fixed by construction
		default:
		}
	}))
	unbindState := tx.BindStateHandler(sip.TransactionStateHandlerFunc(func(_ context.Context, _, to sip.TransactionState) {
		if to != sip.TransactionStateTerminated {
			return
		}
		select {
		case txDone <- struct{}{}:
		default:
		}
	}))
	defer func() {
		unbindRes()
		unbindState()
	}()

	// Recheck what the transaction may have settled between Start and
	// the binds: a response delivered during Start predates the handler.
	if last := tx.LastResponse(); last != nil && last.Status().IsFinal() {
		select {
		case resCh <- last:
		default:
		}
	} else if tx.State() == sip.TransactionStateTerminated {
		select {
		case txDone <- struct{}{}:
		default:
		}
	}

	select {
	case res := <-resCh:
		return res, nil
	case <-txDone:
		// Termination is an error only when no final response was
		// recorded: a completed exchange that raced its own teardown
		// still reports its detached last response.
		if last := tx.LastResponse(); last != nil && last.Status().IsFinal() {
			return last, nil
		}
		return nil, errors.Wrap(txErr(tx))
	case <-d.done:
		return nil, errors.Wrap(newTermErr())
	case <-ctx.Done():
		return nil, errors.Wrap(ctx.Err())
	}
}

// txErr returns the transaction's last error, or reports that it terminated
// without a final response if no error was recorded.
func txErr(tx sip.ClientTransaction) error {
	if err := tx.LastError(); err != nil {
		return errors.Wrap(err)
	}
	return errors.ErrorfWrap("dialog request transaction terminated without a final response")
}
