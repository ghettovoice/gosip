package registration

import (
	"context"
	"log/slog"
	"math"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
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
	TTL time.Duration
	// RefreshFraction is the fraction of the confirmed lifetime after which
	// automatic refresh runs. Zero selects one half; nonzero values must be
	// strictly between zero and one.
	RefreshFraction float64
	// ManualRefresh disables automatic refresh and recovery.
	ManualRefresh bool
}

// RedirectPolicy bounds automatic redirect following by a registration.
type RedirectPolicy struct {
	// MaxDepth bounds the number of followed redirect hops. Zero selects the default.
	MaxDepth int
	// MaxAttempts bounds the total number of request sends. Zero selects the default.
	MaxAttempts int
	// Timeout bounds the whole redirect chain. Zero selects the default.
	Timeout time.Duration
	// AllowTarget decides whether a redirect target may be followed. It is required.
	AllowTarget func(context.Context, *sip.RequestEnvelope, *sip.URI) (bool, error)
}

// Options configures a standalone SIP registration.
type Options struct {
	// AOR is the registered address of record. It is required.
	AOR *sip.URI
	// Contact is the explicitly owned contact registered for AOR. It is required.
	Contact *sip.URI
	// Registrar is the SIP/SIPS registrar Request-URI. It is required and must
	// not carry userinfo.
	Registrar *sip.URI
	// Binding configures the initial binding.
	Binding BindingOptions
	// Authenticator supplies credentials for registrar challenges.
	Authenticator sip.ClientAuthenticator
	// MaxAuthAttempts bounds authentication retries. Zero selects the default.
	MaxAuthAttempts int
	// RedirectPolicy bounds opt-in redirect following.
	RedirectPolicy *RedirectPolicy
	// Logger configures exchange logging. Nil inherits the Element logger.
	Logger *slog.Logger
}

func cloneRegURI(u *sip.URI) *sip.URI {
	if u == nil {
		return nil
	}
	return u.Clone().(*sip.URI) //nolint:forcetypeassert // Clone preserves the concrete URI type
}

func cloneOpts(o Options) Options {
	o.AOR = cloneRegURI(o.AOR)
	o.Contact = cloneRegURI(o.Contact)
	o.Registrar = cloneRegURI(o.Registrar)
	if o.RedirectPolicy != nil {
		policy := *o.RedirectPolicy
		o.RedirectPolicy = &policy
	}
	return o
}

func hasOutboundParams(u *sip.URI) bool {
	return u != nil && (u.Params.Has("outbound") || u.Params.Has("+sip.instance") || u.Params.Has("reg-id"))
}

func validateURI(name string, u *sip.URI) error {
	if u == nil || !u.IsValid() {
		return errors.Wrap(newInvalidRegErr("missing or invalid %s URI", name))
	}
	return nil
}

func validateBindingContact(contact *sip.URI) error {
	if err := validateURI("Contact", contact); err != nil {
		return errors.Wrap(err)
	}
	if hasOutboundParams(contact) {
		return errors.Wrap(newInvalidRegErr("Contact URI carries SIP Outbound parameters"))
	}
	return nil
}

func validateBindingOpts(o BindingOptions) error {
	if o.TTL < 0 || o.TTL%time.Second != 0 {
		return errors.Wrap(newInvalidRegErr("TTL must be a nonnegative whole number of seconds"))
	}
	fraction := o.RefreshFraction
	if math.IsNaN(fraction) || math.IsInf(fraction, 0) || fraction < 0 || fraction >= 1 {
		return errors.Wrap(newInvalidRegErr("refresh fraction must be zero or strictly between zero and one"))
	}
	return nil
}

func normalizeBindingOpts(o *BindingOptions) {
	if o.TTL == 0 {
		o.TTL = defTTL
	}
	if o.RefreshFraction == 0 {
		o.RefreshFraction = defRefreshFrac
	}
}

func validateOpts(o Options) error {
	if err := validateURI("AOR", o.AOR); err != nil {
		return errors.Wrap(err)
	}
	if err := validateBindingContact(o.Contact); err != nil {
		return errors.Wrap(err)
	}
	if err := validateURI("registrar", o.Registrar); err != nil {
		return errors.Wrap(err)
	}
	if !o.Registrar.User.IsZero() {
		return errors.Wrap(newInvalidRegErr("registrar URI carries userinfo"))
	}

	if err := validateBindingOpts(o.Binding); err != nil {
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
	normalizeBindingOpts(&o.Binding)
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
