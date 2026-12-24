package useragent

import (
	"context"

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

// newReg constructs one registration on the user agent's private
// Element with validated and copied registration-owned options.
func (ua *UserAgent) newReg(contact, registrar *sip.URI, opts RegisterOptions) (*registration.Registration, error) {
	if contact == nil {
		return nil, errors.Wrap(NewInvalidConfigError("registration requires a reachable Contact"))
	}
	reg, err := registration.New(ua.elm, ua.aor, contact, registrar, ua.registrationOpts(opts))
	if err != nil {
		return nil, errors.JoinWrap(NewInvalidConfigError("registration"), err)
	}
	return reg, nil
}

func (ua *UserAgent) prepareConfiguredRegs(contact *sip.URI) ([]*registration.Registration, error) {
	regs := make([]*registration.Registration, 0, len(ua.opts.Registrations))
	for i, cfg := range ua.opts.Registrations {
		reg, err := ua.newReg(contact, cfg.Registrar, cfg.Options)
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
		regs = append(regs, reg)
	}
	return regs, nil
}

// LookupRegistration returns the live registration for registrar and the
// user agent's configured address of record. It performs no network traffic
// and reports a miss before successful startup or after lifecycle sealing.
func (ua *UserAgent) LookupRegistration(registrar *sip.URI) (*registration.Registration, bool) {
	if ua == nil {
		return nil, false
	}
	ua.mu.Lock()
	err := ua.admitEndpointLocked()
	manager := ua.regMng
	aor := ua.aor
	ua.mu.Unlock()
	if err != nil || manager == nil || aor == nil {
		return nil, false
	}
	return manager.LookupRegistration(aor, registrar)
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
	reg, err := ua.newReg(ua.contactURI(), registrar, util.LastSliceElem(opts, RegisterOptions{}))
	if err != nil {
		ua.mu.Unlock()
		return nil, errors.Wrap(err)
	}
	if err := ua.regMng.TrackRegistration(reg); err != nil {
		ua.mu.Unlock()
		return nil, errors.Wrap(err)
	}
	raw, opCtx := newOper(ctx, OperationOptions{})
	op := &RegisterOperation{operation: raw, reg: reg}
	ua.trackOpLocked(raw)
	ua.mu.Unlock()

	go op.run(opCtx, reg.Start)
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
