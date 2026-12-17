package sip

import (
	"context"
	"slices"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/shared"
)

// RequestReceiver is an interface for receiving requests.
type RequestReceiver interface {
	// RecvRequest receives a valid inbound request from the transport or downstream receiver.
	RecvRequest(ctx context.Context, req *RequestEnvelope) error
}

type RequestReceiverFunc func(ctx context.Context, req *RequestEnvelope) error

func (fn RequestReceiverFunc) RecvRequest(ctx context.Context, req *RequestEnvelope) error {
	return errors.Wrap(fn(ctx, req))
}

// ResponseReceiver is an interface for receiving responses.
type ResponseReceiver interface {
	// RecvResponse receives a valid inbound response from the transport or downstream receiver.
	RecvResponse(ctx context.Context, res *ResponseEnvelope) error
}

type ResponseReceiverFunc func(ctx context.Context, res *ResponseEnvelope) error

func (fn ResponseReceiverFunc) RecvResponse(ctx context.Context, res *ResponseEnvelope) error {
	return errors.Wrap(fn(ctx, res))
}

// InboundRequestInterceptor intercepts inbound requests before they reach the receiver.
type InboundRequestInterceptor interface {
	InterceptInboundRequest(ctx context.Context, next RequestReceiver, req *RequestEnvelope) error
}

type InboundRequestInterceptorFunc func(ctx context.Context, next RequestReceiver, req *RequestEnvelope) error

func (fn InboundRequestInterceptorFunc) InterceptInboundRequest(
	ctx context.Context,
	next RequestReceiver,
	req *RequestEnvelope,
) error {
	return errors.Wrap(fn(ctx, next, req))
}

// InboundResponseInterceptor intercepts inbound responses before they reach the receiver.
type InboundResponseInterceptor interface {
	InterceptInboundResponse(ctx context.Context, next ResponseReceiver, res *ResponseEnvelope) error
}

type InboundResponseInterceptorFunc func(ctx context.Context, next ResponseReceiver, res *ResponseEnvelope) error

func (fn InboundResponseInterceptorFunc) InterceptInboundResponse(
	ctx context.Context,
	next ResponseReceiver,
	res *ResponseEnvelope,
) error {
	return errors.Wrap(fn(ctx, next, res))
}

// OutboundRequestInterceptor intercepts outbound requests before they are sent.
type OutboundRequestInterceptor interface {
	InterceptOutboundRequest(
		ctx context.Context,
		next RequestSender,
		req *RequestEnvelope,
		opts ...SendRequestOptions,
	) error
}

type OutboundRequestInterceptorFunc func(
	ctx context.Context,
	next RequestSender,
	req *RequestEnvelope,
	opts ...SendRequestOptions,
) error

func (fn OutboundRequestInterceptorFunc) InterceptOutboundRequest(
	ctx context.Context,
	next RequestSender,
	req *RequestEnvelope,
	opts ...SendRequestOptions,
) error {
	return errors.Wrap(fn(ctx, next, req, opts...))
}

// OutboundResponseInterceptor intercepts outbound responses before they are sent.
type OutboundResponseInterceptor interface {
	InterceptOutboundResponse(
		ctx context.Context,
		next ResponseSender,
		res *ResponseEnvelope,
		opts ...SendResponseOptions,
	) error
}

type OutboundResponseInterceptorFunc func(
	ctx context.Context,
	next ResponseSender,
	res *ResponseEnvelope,
	opts ...SendResponseOptions,
) error

func (fn OutboundResponseInterceptorFunc) InterceptOutboundResponse(
	ctx context.Context,
	next ResponseSender,
	res *ResponseEnvelope,
	opts ...SendResponseOptions,
) error {
	return errors.Wrap(fn(ctx, next, res, opts...))
}

// MessageInterceptor provides optional inbound/outbound interceptors.
type MessageInterceptor interface {
	InboundRequestInterceptor
	InboundResponseInterceptor
	OutboundRequestInterceptor
	OutboundResponseInterceptor
}

type StdMessageInterceptor struct {
	InboundRequestInterceptor
	InboundResponseInterceptor
	OutboundRequestInterceptor
	OutboundResponseInterceptor
}

func (i StdMessageInterceptor) InterceptInboundRequest(
	ctx context.Context,
	next RequestReceiver,
	req *RequestEnvelope,
) error {
	if i.InboundRequestInterceptor == nil {
		return errors.Wrap(next.RecvRequest(ctx, req))
	}
	return errors.Wrap(i.InboundRequestInterceptor.InterceptInboundRequest(ctx, next, req))
}

func (i StdMessageInterceptor) InterceptInboundResponse(
	ctx context.Context,
	next ResponseReceiver,
	res *ResponseEnvelope,
) error {
	if i.InboundResponseInterceptor == nil {
		return errors.Wrap(next.RecvResponse(ctx, res))
	}
	return errors.Wrap(i.InboundResponseInterceptor.InterceptInboundResponse(ctx, next, res))
}

func (i StdMessageInterceptor) InterceptOutboundRequest(
	ctx context.Context,
	next RequestSender,
	req *RequestEnvelope,
	opts ...SendRequestOptions,
) error {
	if i.OutboundRequestInterceptor == nil {
		return errors.Wrap(next.SendRequest(ctx, req, opts...))
	}
	return errors.Wrap(i.OutboundRequestInterceptor.InterceptOutboundRequest(ctx, next, req, opts...))
}

func (i StdMessageInterceptor) InterceptOutboundResponse(
	ctx context.Context,
	next ResponseSender,
	res *ResponseEnvelope,
	opts ...SendResponseOptions,
) error {
	if i.OutboundResponseInterceptor == nil {
		return errors.Wrap(next.SendResponse(ctx, res, opts...))
	}
	return errors.Wrap(i.OutboundResponseInterceptor.InterceptOutboundResponse(ctx, next, res, opts...))
}

// NoopMessageInterceptor is a passthrough MessageInterceptor that delegates all calls to next.
// Embed it to satisfy MessageInterceptor while only overriding the methods you need.
type NoopMessageInterceptor struct{}

func (NoopMessageInterceptor) InterceptInboundRequest(
	ctx context.Context,
	next RequestReceiver,
	req *RequestEnvelope,
) error {
	return errors.Wrap(next.RecvRequest(ctx, req))
}

func (NoopMessageInterceptor) InterceptInboundResponse(
	ctx context.Context,
	next ResponseReceiver,
	res *ResponseEnvelope,
) error {
	return errors.Wrap(next.RecvResponse(ctx, res))
}

func (NoopMessageInterceptor) InterceptOutboundRequest(
	ctx context.Context,
	next RequestSender,
	req *RequestEnvelope, opts ...SendRequestOptions,
) error {
	return errors.Wrap(next.SendRequest(ctx, req, opts...))
}

func (NoopMessageInterceptor) InterceptOutboundResponse(
	ctx context.Context,
	next ResponseSender,
	res *ResponseEnvelope,
	opts ...SendResponseOptions,
) error {
	return errors.Wrap(next.SendResponse(ctx, res, opts...))
}

// InterceptInboundRequest builds a request receiver pipeline in FIFO order.
func InterceptInboundRequest(ints []InboundRequestInterceptor, final RequestReceiver) RequestReceiver {
	if final == nil {
		return nil
	}

	rcv := final
	for _, i := range slices.Backward(ints) {
		if i == nil {
			continue
		}

		next := rcv
		rcv = RequestReceiverFunc(func(ctx context.Context, req *RequestEnvelope) error {
			return errors.Wrap(i.InterceptInboundRequest(ctx, next, req))
		})
	}
	return rcv
}

// InterceptInboundResponse builds a response receiver pipeline in FIFO order.
func InterceptInboundResponse(ints []InboundResponseInterceptor, final ResponseReceiver) ResponseReceiver {
	if final == nil {
		return nil
	}

	rcv := final
	for _, i := range slices.Backward(ints) {
		if i == nil {
			continue
		}

		next := rcv
		rcv = ResponseReceiverFunc(func(ctx context.Context, res *ResponseEnvelope) error {
			return errors.Wrap(i.InterceptInboundResponse(ctx, next, res))
		})
	}
	return rcv
}

// InterceptOutboundRequest builds a request sender pipeline in LIFO order.
func InterceptOutboundRequest(ints []OutboundRequestInterceptor, final RequestSender) RequestSender {
	if final == nil {
		return nil
	}

	snd := final
	for n := range ints {
		i := ints[n]
		if i == nil {
			continue
		}

		next := snd
		snd = RequestSenderFunc(func(ctx context.Context, req *RequestEnvelope, opts ...SendRequestOptions) error {
			return errors.Wrap(i.InterceptOutboundRequest(ctx, next, req, opts...))
		})
	}
	return snd
}

// InterceptOutboundResponse builds a response sender pipeline in LIFO order.
func InterceptOutboundResponse(ints []OutboundResponseInterceptor, final ResponseSender) ResponseSender {
	if final == nil {
		return nil
	}

	snd := final
	for n := range ints {
		i := ints[n]
		if i == nil {
			continue
		}

		next := snd
		snd = ResponseSenderFunc(func(ctx context.Context, res *ResponseEnvelope, opts ...SendResponseOptions) error {
			return errors.Wrap(i.InterceptOutboundResponse(ctx, next, res, opts...))
		})
	}
	return snd
}

type InboundRequestInterceptorChain interface {
	// UseInboundRequestInterceptor adds interceptor for inbound requests.
	// The interceptor can be removed by calling the returned unbind function.
	UseInboundRequestInterceptor(interceptor InboundRequestInterceptor) (unbind func())
}

type InboundResponseInterceptorChain interface {
	// UseInboundResponseInterceptor adds interceptor for inbound responses.
	// The interceptor can be removed by calling the returned unbind function.
	UseInboundResponseInterceptor(interceptor InboundResponseInterceptor) (unbind func())
}

type OutboundRequestInterceptorChain interface {
	// UseOutboundRequestInterceptor adds interceptor for outbound requests.
	// The interceptor can be removed by calling the returned unbind function.
	UseOutboundRequestInterceptor(interceptor OutboundRequestInterceptor) (unbind func())
}

type OutboundResponseInterceptorChain interface {
	// UseOutboundResponseInterceptor adds interceptor for outbound responses.
	// The interceptor can be removed by calling the returned unbind function.
	UseOutboundResponseInterceptor(interceptor OutboundResponseInterceptor) (unbind func())
}

type MessageInterceptorChain interface {
	InboundRequestInterceptorChain
	InboundResponseInterceptorChain
	OutboundRequestInterceptorChain
	OutboundResponseInterceptorChain
	// UseMessageInterceptor adds all non-nil interceptors from the provided object.
	// The interceptor can be removed by calling the returned unbind function.
	UseMessageInterceptor(interceptor MessageInterceptor) (unbind func())
}

type StdMessageInterceptorChain struct {
	InboundRequestInterceptors   shared.CallbackManager[InboundRequestInterceptor]
	InboundResponseInterceptors  shared.CallbackManager[InboundResponseInterceptor]
	OutboundRequestInterceptors  shared.CallbackManager[OutboundRequestInterceptor]
	OutboundResponseInterceptors shared.CallbackManager[OutboundResponseInterceptor]
}

func (ch *StdMessageInterceptorChain) UseInboundRequestInterceptor(intc InboundRequestInterceptor) (unbind func()) {
	return ch.InboundRequestInterceptors.Add(intc)
}

func (ch *StdMessageInterceptorChain) UseInboundResponseInterceptor(intc InboundResponseInterceptor) (unbind func()) {
	return ch.InboundResponseInterceptors.Add(intc)
}

func (ch *StdMessageInterceptorChain) UseOutboundRequestInterceptor(intc OutboundRequestInterceptor) (unbind func()) {
	return ch.OutboundRequestInterceptors.Add(intc)
}

func (ch *StdMessageInterceptorChain) UseOutboundResponseInterceptor(intc OutboundResponseInterceptor) (unbind func()) {
	return ch.OutboundResponseInterceptors.Add(intc)
}

func (ch *StdMessageInterceptorChain) UseMessageInterceptor(intc MessageInterceptor) (unbind func()) {
	if intc == nil {
		return noop
	}

	unbinds := []func(){
		ch.UseInboundRequestInterceptor(intc),
		ch.UseInboundResponseInterceptor(intc),
		ch.UseOutboundRequestInterceptor(intc),
		ch.UseOutboundResponseInterceptor(intc),
	}

	return func() {
		for _, fn := range unbinds {
			fn()
		}
	}
}
