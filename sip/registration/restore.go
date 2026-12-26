package registration

import (
	"cmp"
	"log/slog"
	"slices"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/util"
	"github.com/ghettovoice/gosip/sip"
)

// RestorePolicy selects how Start resumes automatic maintenance.
type RestorePolicy uint8

const (
	// RestorePolicyResume preserves saved maintenance deadlines. Expiry does
	// not cancel a future retry, including one extended by Retry-After.
	RestorePolicyResume RestorePolicy = iota
	// RestorePolicyRefreshImmediately queues automatic bindings at startup,
	// even when a future retry remains. Manual bindings remain silent.
	RestorePolicyRefreshImmediately
)

// RestoreOptions supplies runtime settings not persisted in a Snapshot.
type RestoreOptions struct {
	Policy          RestorePolicy
	Authenticator   sip.ClientAuthenticator
	MaxAuthAttempts int
	RedirectPolicy  *RedirectPolicy
	Logger          *slog.Logger
}

// Restore reconstructs a dormant registration from saved state.
// The last options value wins. Before calling Start the caller must ensure
// the saved Contacts remain reachable and no newer sequence can conflict.
func Restore(snd StatefulRequestSender, snap Snapshot, opts ...RestoreOptions) (*Registration, error) {
	restoreOpts := util.LastSliceElem(opts, RestoreOptions{})
	if restoreOpts.Policy != RestorePolicyResume && restoreOpts.Policy != RestorePolicyRefreshImmediately {
		return nil, errors.Wrap(newInvalidRegErr("unknown restore policy"))
	}

	if err := validateSnap(snap); err != nil {
		return nil, errors.Wrap(err)
	}

	first := slices.IndexFunc(snap.Bindings, func(b SavedBinding) bool { return !b.Removed })
	if first < 0 {
		return nil, errors.PrefixWrap(ErrInvalidSnapshot, "no live bindings")
	}

	initial := snap.Bindings[first]
	r, err := newReg(snd, snapURI(snap.AOR), snapURI(initial.Contact), snapURI(snap.Registrar), Options{
		Binding:         snap.BindingDefaults,
		Authenticator:   restoreOpts.Authenticator,
		MaxAuthAttempts: restoreOpts.MaxAuthAttempts,
		RedirectPolicy:  restoreOpts.RedirectPolicy,
		Logger:          restoreOpts.Logger,
	}, initial.bindingOpts(), &snap)
	if err != nil {
		return nil, errors.Wrap(err)
	}

	r.restored, r.policy = true, restoreOpts.Policy
	r.lastSnap, r.hadGrant = cloneSnap(snap), true

	for _, floor := range snap.IntervalFloors {
		r.intervalFloors = append(r.intervalFloors, regIntervalFloor{trgt: snapURI(floor.Registrar), ttl: floor.TTL})
	}

	for i, saved := range snap.Bindings {
		if saved.Removed {
			r.retired = append(r.retired, saved)
			continue
		}

		b := r.binds[0]
		if i != first {
			b = &Binding{reg: r, opts: saved.bindingOpts()}
			b.snap.Contact = snapURI(saved.Contact)
			r.binds = append(r.binds, b)
		}

		b.snap.Active = !saved.Expired
		b.snap.ConfirmedAt, b.snap.ExpiresAt = saved.ConfirmedAt, saved.ExpiresAt
		b.route.trgt = snapURI(saved.EffectiveRegistrar)

		b.retryPending = !saved.RetryAt.IsZero()
		b.recoveryDelay = saved.RecoveryDelay
		b.refreshAt = cmp.Or(saved.RetryAt, saved.RefreshAt)
	}

	return r, nil
}

func (s SavedBinding) bindingOpts() BindingOptions {
	return BindingOptions{TTL: s.TTL, RefreshFraction: s.RefreshFraction, ManualRefresh: s.ManualRefresh}
}

func (r *Registration) resumeLocked() {
	now := time.Now()
	for _, b := range r.binds {
		b.markExpiredLocked(now)
	}
	r.commitSnapLocked(now)

	for _, b := range r.binds {
		runAt := b.refreshAt
		switch {
		case b.opts.ManualRefresh:
			runAt = time.Time{}
		case r.policy == RestorePolicyRefreshImmediately || (!b.snap.Active && !b.retryPending):
			runAt = now
		case !runAt.IsZero() && runAt.Before(now):
			runAt = now
		}
		b.rescheduleLocked(now, runAt)
	}
}
