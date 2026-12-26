package registration

import (
	"context"
	"log/slog"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/pkg/log"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/internal/registercore"
)

const (
	defTTL              = 10 * time.Minute
	defRefreshFrac      = 0.5
	defMaxAuthAttempts  = 3
	defRedirectDepth    = 5
	defRedirectAttempts = 10
	defRedirectTimeout  = 32 * time.Second
)

// BindingOptions configures one registration binding's requested lifetime and
// maintenance policy.
type BindingOptions struct {
	// TTL is the requested binding lifetime. Zero selects ten minutes.
	TTL time.Duration `json:"ttl"`
	// RefreshFraction is the fraction of the confirmed lifetime after which
	// automatic refresh runs. Zero selects one half; nonzero values must be
	// strictly between zero and one.
	RefreshFraction float64 `json:"refresh_fraction"`
	// ManualRefresh disables automatic refresh and recovery.
	ManualRefresh bool `json:"manual_refresh"`
}

// RedirectPolicy bounds automatic redirect following by a registration.
type RedirectPolicy struct {
	// MaxDepth bounds the number of followed redirect hops. Zero selects
	// five hops.
	MaxDepth int
	// MaxAttempts bounds the total number of request sends. Zero selects
	// ten sends.
	MaxAttempts int
	// Timeout bounds the whole redirect chain. Zero selects 32 seconds.
	Timeout time.Duration
	// AllowTarget decides whether a redirect target may be followed. It is required.
	AllowTarget func(context.Context, *sip.RequestEnvelope, *sip.URI) (bool, error)
}

// Options configures a standalone SIP registration.
type Options struct {
	// Binding configures the initial binding.
	Binding BindingOptions
	// Authenticator supplies credentials for registrar challenges. Nil
	// disables authentication retries.
	Authenticator sip.ClientAuthenticator
	// MaxAuthAttempts bounds authentication retries. Zero selects three
	// retries; negative is invalid.
	MaxAuthAttempts int
	// RedirectPolicy bounds opt-in redirect following. Nil disables
	// redirect following.
	RedirectPolicy *RedirectPolicy
	// Logger configures registration and exchange logging. Nil uses [log.Default].
	Logger *slog.Logger
}

func cloneRegURI(u *sip.URI) *sip.URI {
	if u == nil {
		return nil
	}
	return u.Clone().(*sip.URI) //nolint:forcetypeassert // Clone preserves the concrete URI type
}

func cloneOpts(o Options) Options {
	if o.RedirectPolicy != nil {
		policy := *o.RedirectPolicy
		o.RedirectPolicy = &policy
	}
	return o
}

func normalizeBindOpts(o *BindingOptions) {
	if o.TTL == 0 {
		o.TTL = defTTL
	}
	if o.RefreshFraction == 0 {
		o.RefreshFraction = defRefreshFrac
	}
}

func validateOpts(o Options) error {
	if err := registercore.ValidateBinding(o.Binding.TTL, o.Binding.RefreshFraction); err != nil {
		return errors.Wrap(err)
	}
	if o.MaxAuthAttempts < 0 {
		return errors.Wrap(newInvalidRegErr("negative authentication attempt bound"))
	}
	if o.RedirectPolicy != nil {
		policy := o.RedirectPolicy
		if policy.AllowTarget == nil {
			return errors.Wrap(newInvalidRegErr("redirect policy missing AllowTarget"))
		}
		if policy.MaxDepth < 0 || policy.MaxAttempts < 0 || policy.Timeout < 0 {
			return errors.Wrap(newInvalidRegErr("negative redirect retry bound"))
		}
	}
	return nil
}

func normalizeOpts(o *Options) {
	normalizeBindOpts(&o.Binding)
	if o.Logger == nil {
		o.Logger = log.Default()
	}
	if o.MaxAuthAttempts == 0 {
		o.MaxAuthAttempts = defMaxAuthAttempts
	}
	if o.RedirectPolicy != nil {
		if o.RedirectPolicy.MaxDepth == 0 {
			o.RedirectPolicy.MaxDepth = defRedirectDepth
		}
		if o.RedirectPolicy.MaxAttempts == 0 {
			o.RedirectPolicy.MaxAttempts = defRedirectAttempts
		}
		if o.RedirectPolicy.Timeout == 0 {
			o.RedirectPolicy.Timeout = defRedirectTimeout
		}
	}
}
