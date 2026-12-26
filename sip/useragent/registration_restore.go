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

// RestoreRegistration restores a saved registration under the UserAgent lifecycle.
// Before Start, the handle is visible for lookup and subscriptions but dormant.
// A running agent resumes maintenance without waiting for a response. Only Policy
// may be set in the last options value. The caller must ensure saved Contacts
// remain reachable and no newer registration sequence can conflict.
func (ua *UserAgent) RestoreRegistration(snap registration.Snapshot, opts ...registration.RestoreOptions) (*registration.Registration, error) {
	if ua == nil {
		return nil, errors.Wrap(NewClosedError())
	}

	restoreOpts := util.LastSliceElem(opts, registration.RestoreOptions{})

	ua.mu.Lock()
	if err := ua.admitRegRestoreLocked(snap, restoreOpts); err != nil {
		ua.mu.Unlock()
		return nil, errors.Wrap(err)
	}

	elm, started := ua.elm, ua.started
	runtime := ua.registrationOpts(RegisterOptions{})
	ua.mu.Unlock()

	// Restore calls Logger.With, which can reenter lookup or change the
	// endpoint lifecycle. Publish only in the phase we captured above.
	sender := &managedSender{StatefulRequestSender: elm, sealed: &ua.regSealed}
	reg, err := registration.Restore(sender, snap, registration.RestoreOptions{
		Policy:          restoreOpts.Policy,
		Authenticator:   runtime.Authenticator,
		MaxAuthAttempts: runtime.MaxAuthAttempts,
		RedirectPolicy:  runtime.RedirectPolicy,
		Logger:          runtime.Logger,
	})
	if err != nil {
		return nil, errors.Wrap(err)
	}

	ua.mu.Lock()
	defer ua.mu.Unlock()

	if ua.elm != elm {
		err = NewClosedError()
	} else if err = ua.admitRegRestoreLocked(snap, restoreOpts); err == nil {
		if ua.started != started {
			err = NewStartedError()
		} else {
			err = ua.regMng.TrackRegistration(reg)
		}
	}
	if err != nil {
		reg.Stop()
		return nil, errors.Wrap(err)
	}

	if !ua.started {
		sender.onStop = func() {
			ua.stagedMu.Lock()
			delete(ua.stagedRegs, reg)
			ua.stagedMu.Unlock()
		}

		ua.stagedMu.Lock()
		if ua.stagedRegs == nil {
			ua.stagedRegs = make(map[*registration.Registration]registercore.Start)
		}
		ua.stagedRegs[reg] = sender.start
		ua.stagedMu.Unlock()
	} else if _, err := sender.start(context.Background()); err != nil {
		reg.Stop()
		return nil, errors.Wrap(err)
	}

	return reg, nil
}

func (ua *UserAgent) admitRegRestoreLocked(snap registration.Snapshot, o registration.RestoreOptions) error {
	if err := ua.admitRestoreLocked(); err != nil {
		return errors.Wrap(err)
	}
	if ua.regMng == nil {
		return errors.Wrap(NewClosedError())
	}

	if o.Authenticator != nil || o.MaxAuthAttempts != 0 || o.RedirectPolicy != nil || o.Logger != nil {
		return errors.Wrap(NewInvalidConfigError("registration restore accepts only policy"))
	}

	aor, err := sip.ParseURI(snap.AOR)
	if err != nil {
		return errors.PrefixWrap(registration.ErrInvalidSnapshot, "invalid AOR")
	}
	if !ua.aor.Equal(aor) {
		return errors.Wrap(NewInvalidConfigError("registration AOR mismatch"))
	}

	registrar, err := sip.ParseURI(snap.Registrar)
	if err != nil {
		return errors.PrefixWrap(registration.ErrInvalidSnapshot, "invalid registrar")
	}

	for _, cfg := range ua.opts.Registrations {
		if cfg.Registrar.Equal(registrar) {
			return errors.Wrap(errclass.Classify(NewInvalidConfigError("configured registration already exists"), errclass.ClassConflict))
		}
	}

	return nil
}
