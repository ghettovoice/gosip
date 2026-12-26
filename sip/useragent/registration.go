package useragent

import (
	"context"
	"sync/atomic"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/util"
	"github.com/ghettovoice/gosip/pkg/errclass"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/internal/registercore"
	"github.com/ghettovoice/gosip/sip/registration"
)

func (ua *UserAgent) registrationOpts(opts RegisterOptions) registration.Options {
	var policy *registration.RedirectPolicy
	if ua.opts.RedirectPolicy != nil {
		p := ua.opts.RedirectPolicy
		policy = &registration.RedirectPolicy{
			MaxDepth:    p.MaxDepth,
			MaxAttempts: p.MaxAttempts,
			Timeout:     p.Timeout,
			AllowTarget: p.AllowTarget,
		}
	}
	return registration.Options{
		Binding:         opts,
		Authenticator:   ua.opts.Authenticator,
		MaxAuthAttempts: ua.opts.MaxAuthAttempts,
		Logger:          ua.opts.Logger,
		RedirectPolicy:  policy,
	}
}

func (ua *UserAgent) validateRegs() error {
	if len(ua.opts.Registrations) != 0 && ua.opts.Contact == nil && !ua.canDeriveContact() {
		return errors.Wrap(NewInvalidConfigError("registration requires an explicit Contact when automatic derivation is unavailable"))
	}
	for i, cfg := range ua.opts.Registrations {
		if err := registercore.ValidateURIs(ua.aor, ua.opts.Contact, cfg.Registrar); err != nil {
			return errors.JoinWrap(NewInvalidConfigError("registration at index %d", i), err)
		}
		if err := registercore.ValidateBinding(cfg.Options.TTL, cfg.Options.RefreshFraction); err != nil {
			return errors.JoinWrap(NewInvalidConfigError("registration at index %d", i), err)
		}

		for _, previous := range ua.opts.Registrations[:i] {
			if previous.Registrar.Equal(cfg.Registrar) {
				return errors.Wrap(errclass.Classify(NewInvalidConfigError("duplicate registration identity at index %d", i), errclass.ClassConflict))
			}
		}
	}

	return nil
}

type managedSender struct {
	registration.StatefulRequestSender
	sealed *atomic.Bool
	start  registercore.Start
	onStop func()
}

func (s *managedSender) SetStart(start registercore.Start) { s.start = start }

func (s *managedSender) RegistrationClosed() bool { return s.sealed.Load() }

func (s *managedSender) RegistrationStopped() {
	if s.onStop != nil {
		s.onStop()
	}
}

// newReg constructs one registration on the user agent's private
// Element with validated and copied registration-owned options.
func (ua *UserAgent) newReg(contact, registrar *sip.URI, opts RegisterOptions) (*registration.Registration, *managedSender, error) {
	ua.mu.Lock()
	elm, aor, runtime := ua.elm, ua.aor, ua.registrationOpts(opts)
	ua.mu.Unlock()
	return errors.Wrap3(ua.newManagedReg(elm, aor, contact, registrar, runtime))
}

func (ua *UserAgent) newManagedReg(elm *sip.Element, aor, contact, registrar *sip.URI, opts registration.Options) (*registration.Registration, *managedSender, error) {
	if contact == nil {
		return nil, nil, errors.Wrap(NewInvalidConfigError("registration requires a reachable Contact"))
	}

	sender := &managedSender{StatefulRequestSender: elm, sealed: &ua.regSealed}
	reg, err := registration.New(sender, aor, contact, registrar, opts)
	if err != nil {
		return nil, nil, errors.JoinWrap(NewInvalidConfigError("registration"), err)
	}

	return reg, sender, nil
}

func (ua *UserAgent) prepareConfiguredRegs(contact *sip.URI) ([]registercore.Start, error) {
	starts := make([]registercore.Start, 0, len(ua.opts.Registrations))
	for i, cfg := range ua.opts.Registrations {
		reg, sender, err := ua.newReg(contact, cfg.Registrar, cfg.Options)
		if err != nil {
			return nil, errors.PrefixWrap(err, "prepare registration at index %d", i)
		}

		if err := ua.regMng.TrackRegistration(reg); err != nil {
			reg.Stop()
			if errclass.IsClosed(err) {
				return nil, errors.Wrap(NewClosedError())
			}
			return nil, errors.Wrap(err)
		}
		starts = append(starts, sender.start)
	}

	return starts, nil
}

// LookupRegistration returns the live registration for registrar and the
// user agent's configured address of record. It performs no network traffic
// and exposes only staged restores before startup. Sealed agents report a miss.
func (ua *UserAgent) LookupRegistration(registrar *sip.URI) (*registration.Registration, bool) {
	if ua == nil {
		return nil, false
	}

	ua.mu.Lock()
	if ua.closed || ua.elm == nil || ua.regMng == nil {
		ua.mu.Unlock()
		return nil, false
	}

	reg, ok := ua.regMng.LookupRegistration(ua.aor, registrar)
	started := ua.started
	ua.mu.Unlock()
	if !ok || !started {
		ua.stagedMu.Lock()
		_, staged := ua.stagedRegs[reg]
		ua.stagedMu.Unlock()
		if !staged {
			return nil, false
		}
	}

	return reg, ok
}

// DoRegister starts one initial REGISTER exchange for registrar. The registrar
// is required and must be a valid SIP/SIPS Request-URI without userinfo. The
// exchange registers the user agent's effective Contact — explicit
// [Options.Contact] or the startup-derived listener address — which must be
// reachable by the registrar.
//
// The operation admits the registration without blocking on network I/O. Its
// context belongs only to the initial exchange: cancellation after a confirmed
// outcome never stops later binding refresh or removal maintenance. The
// returned registration remains owned by the user agent and may be inspected
// through LookupRegistration.
func (ua *UserAgent) DoRegister(
	ctx context.Context,
	registrar *sip.URI,
	opts ...RegisterOptions,
) (*RegisterOperation, error) {
	if ua == nil {
		return nil, errors.Wrap(NewClosedError())
	}

	ua.mu.Lock()
	if err := ua.admitEndpointLocked(); err != nil {
		ua.mu.Unlock()
		return nil, errors.Wrap(err)
	}

	elm, aor, contact := ua.elm, ua.aor, ua.contactURI()
	runtime := ua.registrationOpts(util.LastSliceElem(opts, RegisterOptions{}))
	ua.mu.Unlock()

	// Logger.With can synchronously reenter the agent during construction.
	reg, sender, err := ua.newManagedReg(elm, aor, contact, registrar, runtime)
	if err != nil {
		return nil, errors.Wrap(err)
	}

	raw, opCtx := newOper(ctx, OperationOptions{})
	ua.mu.Lock()
	if ua.elm != elm {
		err = NewClosedError()
	} else if err = ua.admitEndpointLocked(); err == nil {
		err = ua.regMng.TrackRegistration(reg)
	}
	if err != nil {
		ua.mu.Unlock()
		raw.cancel()
		reg.Stop()
		return nil, errors.Wrap(err)
	}

	op := &RegisterOperation{operation: raw, reg: reg}
	ua.trackOpLocked(raw)
	ua.mu.Unlock()

	go op.run(opCtx, sender.start)
	return op, nil
}

// RegisterOperation is the terminal handle of one initial REGISTER exchange.
//
// The operation scope is initial-only: Wait, Done, and Cancel describe the
// first registration exchange, while the exposed registration handle continues
// to own confirmed binding maintenance after that operation completes.
type RegisterOperation struct {
	*operation
	reg *registration.Registration
}

// Registration returns the registration started by this operation.
func (op *RegisterOperation) Registration() *registration.Registration {
	if op == nil {
		return nil
	}
	return op.reg
}

// run invokes start even when ctx is already canceled, preserving the real
// registration startup outcome and response evidence. Only actual startup
// abandonment is normalized to the user-agent cancellation error; a result
// committed before cancellation is not rewritten.
func (op *RegisterOperation) run(
	ctx context.Context,
	start func(context.Context) (*sip.ResponseEnvelope, error),
) {
	defer func() {
		op.cancel()
		close(op.exited)
	}()

	res, err := start(ctx)
	if op.reg.IsStartupCanceled(err) {
		err = NewCanceledError(err)
	}

	op.mu.Lock()
	op.result = Result{Response: cloneOpRes(res), Error: err}
	op.mu.Unlock()
	close(op.done)
}
