package useragent

import (
	"context"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/util"
	"github.com/ghettovoice/gosip/sip"
)

// OptionsOperationOptions configures a [UserAgent.DoOptions] operation.
type OptionsOperationOptions struct {
	// OperationOptions carries the shared per-operation timing and the
	// progress and completion callbacks bound at creation.
	OperationOptions
}

// OptionsOperation is the handle of an in-flight [UserAgent.DoOptions] operation.
// The embedded operation exposes Wait, Cancel, and Done.
type OptionsOperation struct{ *operation }

// DoOptions starts an OPTIONS operation toward target on the endpoint owned by
// the user agent.
//
// The synchronous gate runs before any worker starts: a done context
// reports [ErrCanceled], an unstarted endpoint [ErrNotStarted], and a sealed
// or never-initialized user agent [ErrClosed]. The target is
// validated and cloned — nil, typed-nil, or invalid targets report
// [ErrInvalidRequest] — but its scheme is not restricted: non-SIP URIs are
// left to the element's URIConverter for routing. The built request never
// carries a body. It carries a Contact header only when the user agent has
// an explicit or startup-derived Contact (see [Options.Contact]).
//
// The returned handle resolves through [operation.Wait]: an ordinary final
// response — success or failure — resolves the response outcome, while a
// send failure, cancellation, or shutdown resolves the classified error.
func (ua *UserAgent) DoOptions(ctx context.Context, trgt sip.AnyURI, opts ...OptionsOperationOptions) (*OptionsOperation, error) {
	// A pre-canceled caller never reaches a worker.
	if err := ctx.Err(); err != nil {
		return nil, errors.Wrap(NewCanceledError(err))
	}
	if err := ua.admitEndpoint(); err != nil {
		return nil, errors.Wrap(err)
	}

	elm := ua.elm
	ctx = sip.ContextWithElement(ctx, elm)

	opOpts := util.LastSliceElem(opts, OptionsOperationOptions{})

	// The URI scheme is deliberately not checked: the element's
	// URIConverter owns non-SIP target conversion.
	if util.IsNil(trgt) || !trgt.IsValid() {
		return nil, errors.Wrap(NewInvalidRequestError("invalid target URI %q", trgt))
	}
	trgt = trgt.Clone()

	req, err := ua.buildReq(sip.RequestMethodOptions, trgt, nil, "")
	if err != nil {
		return nil, errors.Wrap(err)
	}

	op, err := ua.startOp(ctx, opOpts.OperationOptions, func(opCtx context.Context) (*sip.ResponseEnvelope, error) {
		return errors.Wrap2(ua.runOp(opCtx, req, opOpts.OperationOptions))
	})
	if err != nil {
		return nil, errors.Wrap(err)
	}
	return &OptionsOperation{op}, nil
}
