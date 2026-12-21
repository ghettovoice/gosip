package useragent

import (
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/util"
	"github.com/ghettovoice/gosip/pkg/log"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/registration"
)

// Default bounds applied by [New] when the corresponding option is left at
// its zero value.
const (
	// defMaxAuthAttempts is the default per-operation authentication retry
	// limit.
	defMaxAuthAttempts = 3
	// defRedirectMaxDepth is the default bound on followed redirect hops.
	defRedirectMaxDepth = 5
	// defRedirectMaxAttempts is the default bound on total request sends
	// across a redirect chain, including the initial send.
	defRedirectMaxAttempts = 10
	// defRedirectTimeout is the default shared deadline of a redirect chain; it
	// matches [sip.TimeD], the maximum duration a message remains in the network.
	defRedirectTimeout = 32 * time.Second
)

// ListenerConfig describes one network listener owned by a [UserAgent].
type ListenerConfig struct {
	// Protocol is the listener transport protocol. It is required and must
	// match a configured transport.
	Protocol sip.TransportProto
	// Address is the local bind address. It is required and must be
	// nonempty. An explicit port zero selects a system-assigned port.
	Address string
}

// RegisterOptions configures one registration binding.
type RegisterOptions = registration.BindingOptions

// RegistrationConfig configures one registrar binding started by the user agent.
type RegistrationConfig struct {
	// Registrar is the configured registrar Request-URI. It is required.
	Registrar *sip.URI
	// Options configures the binding lifetime and refresh behavior.
	Options RegisterOptions
}

// Options configures a [UserAgent].
type Options struct {
	// ElementOptions configures the owned SIP element. A nil
	// ElementOptions.Logger falls back to Options.Logger.
	sip.ElementOptions

	// Contact supplies the Contact header for outgoing OPTIONS and INVITE
	// requests and for inbound INVITE responses that establish a dialog.
	// MESSAGE requests and MESSAGE/OPTIONS responses do not carry it. An
	// explicit Contact always wins. When it is nil, successful startup may
	// derive one for a non-SIPS address of record: either from exactly one
	// configured listener on an unsecured transport bound to one concrete
	// unicast IP and port, with the transport parameter for a non-UDP
	// listener, or shared by exactly one UDP and one TCP listener bound to
	// the same concrete unicast IP and port, without a transport parameter.
	// Startup never forces a shared port on listeners configured with :0.
	// Wildcard, multicast, and scoped addresses do not derive a Contact,
	// and neither NAT routability nor a certificate identity is ever
	// inferred: a secured transport or a SIPS address of record requires an
	// explicit Contact. Without an effective Contact, INVITE
	// falls back to the address of record and OPTIONS omits Contact. The
	// effective Contact is also a local Request-URI alias. Configured and
	// dynamic registrations require a reachable effective Contact because
	// the same address is the owned registration Contact.
	Contact *sip.URI
	// Authenticator supplies credentials answering 401/407 challenges.
	// Nil disables authentication retry: a challenge response is the
	// final outcome.
	Authenticator sip.ClientAuthenticator
	// RedirectPolicy bounds automatic 3xx following. Nil disables
	// redirect following: a redirect response is the final outcome.
	RedirectPolicy *RedirectPolicy
	// MaxAuthAttempts bounds the number of authentication retries per
	// operation. Zero selects the default; negative is invalid.
	MaxAuthAttempts int
	// DisableOptionsAutoAnswer turns off the automatic 200 capabilities
	// answer to inbound OPTIONS requests no handler claims.
	DisableOptionsAutoAnswer bool
	// OnMessage handles inbound MESSAGE requests. Nil means MESSAGE is
	// not claimed and passes to the next interceptor.
	OnMessage RequestHandler
	// OnOptions handles inbound OPTIONS requests, overriding the
	// auto-answer. Nil falls back to the auto-answer unless disabled.
	OnOptions RequestHandler
	// OnInvite handles initial INVITE requests offered to the user
	// agent. Nil means INVITE is not claimed: an untagged INVITE falls
	// through to the next interceptor and the agent does not advertise
	// the method.
	OnInvite InviteHandler
	// OnReInvite handles offers on established sessions, independently
	// of OnInvite. A matching re-INVITE receives 405 if this is nil.
	OnReInvite func(context.Context, *IncomingReInvite)
	// InviteServerTiming configures the server transactions for inbound INVITE
	// and matched CANCEL requests, including the 2xx retransmission schedule
	// and ACK timeout. The zero value uses the standard SIP defaults.
	InviteServerTiming sip.TimingConfig
	// Negotiator is the offer/answer SPI consulted by the initial INVITE
	// exchange, per branch, with opaque [Body] values the stack never
	// interprets. Nil disables negotiation: an explicitly supplied body
	// passes through unchanged and the agent never synthesizes SDP or
	// any other offer or answer content.
	Negotiator OfferAnswerNegotiator
	// Logger configures user-agent diagnostics and exchange client
	// transactions. Nil uses [log.Default].
	Logger *slog.Logger
	// Listeners configures the network listeners bound by Start. An empty
	// list opens no listening socket, but does not prevent handling requests
	// received on an existing outbound connection.
	Listeners []ListenerConfig
	// Transports configures the endpoint's transports.
	// When Transports is empty, Start creates one built-in transport for each
	// requested UDP or TCP protocol, or UDP if there are no listeners. A
	// nonempty list must explicitly cover every listener protocol and is
	// used exactly as configured. Other protocols, including TLS and the
	// WebSocket transports, always require an explicit transport.
	Transports []sip.Transport
	// Components configures optional element components ahead of the user
	// agent's own inbound handling.
	Components []sip.ElementComponent
	// OnRuntimeError observes asynchronous endpoint runtime failures.
	OnRuntimeError func(context.Context, error)
	// MatchLocalRequest extends the built-in Request-URI match for standalone
	// requests. It never replaces the AOR or effective Contact match.
	MatchLocalRequest func(context.Context, *sip.RequestEnvelope) bool
	// OnUnhandledRequest inspects a request the endpoint did not route.
	// Returning true or sending a final response consumes it; returning false
	// without an error passes it downstream.
	OnUnhandledRequest func(context.Context, *UnhandledRequest) (handled bool, err error)
	// Registrations configures registrar bindings started after a successful
	// endpoint startup. Startup binds listeners, resolves the effective
	// Contact, and admits their initial REGISTER exchanges without waiting
	// for registrar outcomes.
	Registrations []RegistrationConfig
}

// RedirectPolicy bounds automatic 3xx following by an operation. Every
// limit is explicit: a redirect chain never exceeds the configured depth,
// total sends, or shared deadline, a visited-target set detects loops, and
// AllowTarget gates each new target before credentials are recomputed.
type RedirectPolicy struct {
	// MaxDepth bounds the number of followed redirect hops. Zero selects
	// the default; negative is invalid.
	MaxDepth int
	// MaxAttempts bounds the total number of request sends, including the
	// initial send. Zero selects the default; negative is invalid.
	MaxAttempts int
	// Timeout bounds the whole redirect chain with a shared deadline.
	// Zero selects the default; negative is invalid.
	Timeout time.Duration
	// AllowTarget decides whether the redirect target may be followed; it
	// runs before credentials are recomputed for the new target. It is
	// required: [New] rejects a policy without it.
	AllowTarget func(context.Context, *sip.RequestEnvelope, *sip.URI) (bool, error)
}

// New creates a [UserAgent] endpoint for aor, the local identity URI
// carried into outgoing requests. It is required and must be a valid SIP
// URI; the constructor copies it, so later changes to the caller's URI do
// not affect the running user agent.
//
// The options are validated and copied the same way. The constructor
// creates the owned element but performs no runtime setup; [UserAgent.Start]
// tracks transports, attaches the private endpoint adapter, binds listeners,
// and starts network work.
//
// Options are optional: no value — and an explicit zero [Options] alike —
// selects the zero [Options], and when several values are supplied the
// last whole value wins — option fields are not merged.
func New(aor *sip.URI, opts ...Options) (*UserAgent, error) {
	if aor == nil {
		return nil, errors.Wrap(NewInvalidConfigError("missing address of record"))
	}
	if !aor.IsValid() {
		return nil, errors.Wrap(NewInvalidConfigError("invalid address of record %q", aor))
	}

	uaOpts := util.LastSliceElem(opts, Options{})
	if err := uaOpts.validate(); err != nil {
		return nil, errors.Wrap(err)
	}
	uaOpts.normalize()
	//nolint:forcetypeassert // Clone preserves the concrete type
	ua := &UserAgent{
		aor:    aor.Clone().(*sip.URI),
		opts:   uaOpts,
		elm:    &sip.Element{ElementOptions: uaOpts.ElementOptions},
		dlgMng: &dialog.Manager{},
		regMng: &registration.Manager{},
	}

	ua.opts.Logger = uaOpts.Logger.With(slog.Any("user_agent", ua))
	if ua.elm.ElementOptions.Logger == nil {
		ua.elm.ElementOptions.Logger = ua.opts.Logger
	} else {
		ua.elm.ElementOptions.Logger = ua.elm.ElementOptions.Logger.With(slog.Any("user_agent", ua))
	}

	if err := ua.validateRegs(); err != nil {
		return nil, errors.Wrap(err)
	}
	return ua, nil
}

// validate reports whether the options describe a usable user agent.
func (o *Options) validate() error {
	if o.Contact != nil && !o.Contact.IsValid() {
		return errors.Wrap(NewInvalidConfigError("invalid contact %q", o.Contact))
	}
	if o.MaxAuthAttempts < 0 {
		return errors.Wrap(NewInvalidConfigError("negative max auth attempts %d", o.MaxAuthAttempts))
	}
	if o.RedirectPolicy != nil {
		if err := o.RedirectPolicy.validate(); err != nil {
			return errors.Wrap(err)
		}
	}
	if err := o.validateComps(); err != nil {
		return errors.Wrap(err)
	}

	protos := make(map[sip.TransportProto]struct{}, len(o.Transports))
	for i, tp := range o.Transports {
		if util.IsNil(tp) {
			return errors.Wrap(NewInvalidConfigError("nil transport at index %d", i))
		}
		meta := tp.Metadata().Canonic()
		if !meta.Proto.IsValid() {
			return errors.Wrap(NewInvalidConfigError("invalid transport protocol %q at index %d", meta.Proto, i))
		}
		if _, exists := protos[meta.Proto]; exists {
			return errors.Wrap(NewInvalidConfigError("duplicate transport protocol %q", meta.Proto))
		}
		protos[meta.Proto] = struct{}{}
	}
	for i, lis := range o.Listeners {
		if lis.Address == "" {
			return errors.Wrap(NewInvalidConfigError("empty listener address at index %d", i))
		}
		proto := lis.Protocol.Canonic()
		if _, exists := protos[proto]; !exists && (len(o.Transports) != 0 || (proto != protoUDP && proto != protoTCP)) {
			return errors.Wrap(NewInvalidConfigError("listener protocol %q has no configured transport", lis.Protocol))
		}
	}
	return nil
}

// validateComps reports whether every configured component is usable by
// the endpoint without violating lifecycle ownership.
func (o *Options) validateComps() error {
	for i, comp := range o.Components {
		if util.IsNil(comp) {
			return errors.Wrap(NewInvalidConfigError("nil component at index %d", i))
		}
		if sip.IsStandaloneEndpoint(comp) {
			return errors.Wrap(NewInvalidConfigError("standalone endpoint at component index %d", i))
		}
	}
	return nil
}

// normalize replaces caller-owned option values with user-agent-owned
// copies and applies the documented defaults. It runs only after
// [Options.validate] accepted the options.
func (o *Options) normalize() {
	o.Capabilities = sip.ElementCapabilities{
		Methods:   o.Capabilities.NewAllowHeader(),
		Options:   o.Capabilities.NewSupportedHeader(),
		MIMETypes: o.Capabilities.NewAcceptHeader(),
	}

	if o.Contact != nil {
		o.Contact = o.Contact.Clone().(*sip.URI) //nolint:forcetypeassert // Clone preserves the concrete type
	}

	if o.MaxAuthAttempts == 0 {
		o.MaxAuthAttempts = defMaxAuthAttempts
	}

	if o.RedirectPolicy != nil {
		p := *o.RedirectPolicy
		p.normalize()
		o.RedirectPolicy = &p
	}

	o.Listeners = slices.Clone(o.Listeners)
	o.Transports = slices.Clone(o.Transports)
	o.Components = slices.Clone(o.Components)

	o.Registrations = slices.Clone(o.Registrations)
	for i := range o.Registrations {
		if o.Registrations[i].Registrar != nil {
			o.Registrations[i].Registrar = o.Registrations[i].Registrar.Clone().(*sip.URI) //nolint:forcetypeassert // Clone preserves the concrete type
		}
	}

	if o.Logger == nil {
		o.Logger = log.Default()
	}
}

// validate reports whether the policy bounds are usable.
func (p *RedirectPolicy) validate() error {
	if p.AllowTarget == nil {
		return errors.Wrap(NewInvalidConfigError("redirect policy: nil target check"))
	}
	if p.MaxDepth < 0 {
		return errors.Wrap(NewInvalidConfigError("redirect policy: negative max depth %d", p.MaxDepth))
	}
	if p.MaxAttempts < 0 {
		return errors.Wrap(NewInvalidConfigError("redirect policy: negative max attempts %d", p.MaxAttempts))
	}
	if p.Timeout < 0 {
		return errors.Wrap(NewInvalidConfigError("redirect policy: negative timeout %s", p.Timeout))
	}
	return nil
}

// normalize applies the documented defaults to a validated policy copy.
func (p *RedirectPolicy) normalize() {
	if p.MaxDepth == 0 {
		p.MaxDepth = defRedirectMaxDepth
	}
	if p.MaxAttempts == 0 {
		p.MaxAttempts = defRedirectMaxAttempts
	}
	if p.Timeout == 0 {
		p.Timeout = defRedirectTimeout
	}
}
