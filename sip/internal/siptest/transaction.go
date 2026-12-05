package siptest

import (
	"context"

	"github.com/ghettovoice/gosip/sip"
)

// TransactionDefaults provides default methods to embed in transaction stubs.
type TransactionDefaults struct{}

func (TransactionDefaults) MatchMessage(sip.Message) bool            { return true }
func (TransactionDefaults) LastError() error                         { return nil }
func (TransactionDefaults) BindErrorHandler(sip.ErrorHandler) func() { return func() {} }
func (TransactionDefaults) Terminate(context.Context, error) error   { return nil }

// ClientTransactionDefaults provides default methods to embed in client transaction stubs.
type ClientTransactionDefaults struct{}

func (ClientTransactionDefaults) Request() *sip.RequestEnvelope { return nil }
func (ClientTransactionDefaults) LastResponse() *sip.ResponseEnvelope {
	return nil
}

func (ClientTransactionDefaults) Transport() sip.ClientTransport { return nil }
func (ClientTransactionDefaults) RecvResponse(context.Context, *sip.ResponseEnvelope) error {
	return nil
}

func (ClientTransactionDefaults) BindResponseHandler(sip.InboundResponseHandler) func() {
	return func() {}
}

// ServerTransactionDefaults provides default methods to embed in server transaction stubs.
type ServerTransactionDefaults struct{}

func (ServerTransactionDefaults) Request() *sip.RequestEnvelope { return nil }
func (ServerTransactionDefaults) LastResponse() *sip.ResponseEnvelope {
	return nil
}

func (ServerTransactionDefaults) Transport() sip.ServerTransport { return nil }
func (ServerTransactionDefaults) RecvRequest(context.Context, *sip.RequestEnvelope) error {
	return nil
}

func (ServerTransactionDefaults) SendResponse(
	context.Context,
	*sip.ResponseEnvelope,
	...sip.SendResponseOptions,
) error {
	return nil
}

func (ServerTransactionDefaults) Respond(context.Context, sip.ResponseStatus, ...sip.RespondOptions) error {
	return nil
}
