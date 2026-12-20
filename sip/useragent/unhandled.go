package useragent

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/util"
	"github.com/ghettovoice/gosip/sip"
)

// UnhandledReason identifies why a request reached the unhandled-request hook.
type UnhandledReason int

const (
	// UnhandledReasonNotLocal means the Request-URI is outside the endpoint's local identities.
	UnhandledReasonNotLocal UnhandledReason = iota + 1
	// UnhandledReasonNoHandler means the request is local but no configured handler claims it.
	UnhandledReasonNoHandler
	// UnhandledReasonNoExchange means the request cannot start or join a standalone exchange.
	UnhandledReasonNoExchange
)

func (r UnhandledReason) logName() string {
	switch r {
	case UnhandledReasonNotLocal:
		return "not_local"
	case UnhandledReasonNoHandler:
		return "no_handler"
	case UnhandledReasonNoExchange:
		return "no_exchange"
	default:
		return "unknown"
	}
}

// UnhandledRequest is the synchronous fallback view of an unclaimed inbound
// request. Respond is valid only until the hook returns and only for an
// eligible final response.
type UnhandledRequest struct {
	ua     *UserAgent
	req    *sip.RequestEnvelope
	reason UnhandledReason

	mu        sync.Mutex
	closed    bool
	final     bool
	duplicate bool
	tx        sip.ServerTransaction
	observed  bool
	sendErr   atomic.Pointer[error]
}

// Request returns a detached snapshot of the inbound request.
func (r *UnhandledRequest) Request() *sip.RequestEnvelope {
	return r.req.Clone().(*sip.RequestEnvelope) //nolint:forcetypeassert // Clone preserves the concrete type
}

// Reason returns why the request reached the fallback.
func (r *UnhandledRequest) Reason() UnhandledReason { return r.reason }

// ensureTxLocked lazily creates the fallback server transaction. The caller
// must hold r.mu.
func (r *UnhandledRequest) ensureTxLocked(ctx context.Context) error {
	if r.tx != nil {
		return nil
	}
	tp, ok := r.ua.elm.LookupTransportForRequest(r.req)
	if !ok {
		return errors.Wrap(NewInvalidRequestError("no transport for inbound request"))
	}
	tx, err := r.ua.startInTx(ctx, r.req, tp, sip.ServerTransactionOptions{})
	if err != nil {
		return errors.Wrap(err)
	}
	if tx == nil {
		r.duplicate = true
		return errors.Wrap(sip.ErrTransactionDuplicate)
	}
	r.tx = tx
	return nil
}

// finish expires the synchronous fallback after the hook returns and reports
// whether the request is already consumed by a final response or by another
// admission owning the transaction.
func (r *UnhandledRequest) finish() (committed bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	return r.final || r.duplicate
}

// Respond sends a final response statefully through a lazily created server
// transaction. It rejects ACK requests, provisional responses, invalid
// statuses, a successful response to INVITE, a response after a committed
// final, and any call after the synchronous hook has returned or the endpoint
// has sealed. INVITE acceptance that creates a dialog belongs to local routing
// through OnInvite and [IncomingInvite.Accept].
func (r *UnhandledRequest) Respond(ctx context.Context, status sip.ResponseStatus, opts ...sip.ResponseOptions) error {
	if err := r.ua.admitEndpoint(); err != nil {
		return errors.Wrap(err)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed {
		return errors.Wrap(NewClosedError())
	}
	if r.final {
		return errors.Wrap(NewResponseFinalError())
	}
	if r.req.Method().Equal(sip.RequestMethodAck) {
		return errors.Wrap(NewInvalidRequestError("ACK request must not be answered"))
	}
	if !status.IsValid() {
		return errors.Wrap(NewInvalidRequestError("invalid response status %d", status))
	}
	if !status.IsFinal() {
		return errors.Wrap(NewInvalidRequestError("unhandled response status %d is not final", status))
	}
	if r.req.Method().Equal(sip.RequestMethodInvite) && status.IsSuccessful() {
		return errors.Wrap(NewInvalidRequestError("successful INVITE response requires IncomingInvite.Accept"))
	}
	resOpts := util.LastSliceElem(opts, sip.ResponseOptions{})
	if err := validateMsgRes(r.req, status, resOpts); err != nil {
		return errors.Wrap(err)
	}

	if err := r.ua.admitEndpoint(); err != nil {
		return errors.Wrap(err)
	}
	if err := r.ensureTxLocked(ctx); err != nil {
		return errors.Wrap(err)
	}
	if !r.observed {
		unbindErr := r.tx.BindErrorHandler(sip.ErrorHandlerFunc(func(_ context.Context, err error) {
			r.sendErr.Store(&err)
		}))
		r.tx.BindStateHandler(sip.TransactionStateHandlerFunc(func(ctx context.Context, _, to sip.TransactionState) {
			if to == sip.TransactionStateTerminated {
				unbindErr()
			}
		}))
		r.observed = true
	}

	r.sendErr.Store(nil)
	if err := r.tx.Respond(sip.ContextWithTransaction(ctx, r.tx), status, sip.RespondOptions{
		ResponseOptions: resOpts,
	}); err != nil {
		return errors.Wrap(err)
	}
	if err := r.sendErr.Swap(nil); err != nil {
		return errors.Wrap(*err)
	}

	r.final = true
	return nil
}

// handleUnhandled invokes the synchronous fallback without allocating a
// transaction first. A committed final consumes the request regardless of the
// hook result; with no committed answer, an error becomes the normal stateful
// rejection for non-ACK requests, a handled result consumes the request, and a
// plain decline passes it downstream.
func (ua *UserAgent) handleUnhandled(
	ctx context.Context,
	next sip.RequestReceiver,
	req *sip.RequestEnvelope,
	reason UnhandledReason,
) error {
	if reason != UnhandledReasonNotLocal || ua.opts.OnUnhandledRequest != nil {
		ua.opts.Logger.DebugContext(ctx, "user agent request not claimed",
			slog.Any("method", req.Method()),
			slog.String("reason", reason.logName()),
		)
	}
	if ua.opts.OnUnhandledRequest == nil {
		return errors.Wrap(next.RecvRequest(ctx, req))
	}
	if err := ua.admitEndpoint(); err != nil {
		return errors.Wrap(next.RecvRequest(ctx, req))
	}

	fallback := &UnhandledRequest{ua: ua, req: req, reason: reason}
	// The hook runs on the owning element's scope; downstream receivers
	// still see the exact original context.
	handled, hookErr := ua.opts.OnUnhandledRequest(sip.ContextWithElement(ctx, ua.elm), fallback)
	committed := fallback.finish()

	if committed {
		if hookErr != nil {
			ua.opts.Logger.WarnContext(ctx, "unhandled request hook failed after committed response", slog.Any("error", hookErr))
		}
		return nil
	}
	if hookErr != nil {
		if ua.isClosed() {
			return nil
		}
		if req.Method().Equal(sip.RequestMethodAck) {
			ua.opts.Logger.WarnContext(ctx, "unhandled ACK hook failed", slog.Any("error", hookErr))
			return nil
		}
		fallback.mu.Lock()
		txErr := fallback.ensureTxLocked(ctx)
		fallback.mu.Unlock()
		if errors.Is(txErr, sip.ErrTransactionDuplicate) {
			return nil
		}
		if txErr != nil {
			return errors.Wrap(txErr)
		}
		rej, _ := errors.AsType[*sip.RequestRejectedError](hookErr)
		sts := rej.ResponseStatus()
		if !sts.IsFinal() || (req.Method().Equal(sip.RequestMethodInvite) && sts.IsSuccessful()) {
			hookErr = sip.NewRequestRejectedError(hookErr, slog.LevelWarn, sip.ResponseStatusServerInternalError)
		}
		return errors.Wrap(hookErr)
	}
	if handled {
		return nil
	}
	return errors.Wrap(next.RecvRequest(ctx, req))
}
