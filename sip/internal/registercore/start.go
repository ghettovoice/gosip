package registercore

import (
	"context"

	"github.com/ghettovoice/gosip/sip"
)

// Start admits managed startup and returns the initial exchange evidence, if any.
type Start func(context.Context) (*sip.ResponseEnvelope, error)

// StartReceiver accepts the private startup capability during construction.
type StartReceiver interface {
	SetStart(Start) //nolint:inamedparam // Keep the private capability contract identical to the shared declaration.
	RegistrationClosed() bool
	RegistrationStopped()
}
