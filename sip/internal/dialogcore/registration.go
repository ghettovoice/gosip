package dialogcore

import (
	"reflect"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
)

// regLease binds a dialog to the manager that currently owns it. It
// stores only the entry token and owner identity — never element data —
// active marks the lease published by its manager, and claimed
// serializes a pending close or force-finish against an explicit
// detach.
type regLease struct {
	token   uint64
	owner   any
	active  bool
	claimed bool
}

// RegistrationError reports why dlg cannot be registered: nil, without a
// constructor-bound request attempt producer, or already terminated. It
// returns nil for a live constructor-built dialog.
func RegistrationError(dlg *Dialog) error {
	if dlg == nil {
		return errors.ErrorWrap("nil dialog")
	}
	if dlg.attempts == nil {
		return errors.ErrorWrap("uninitialized dialog")
	}

	dlg.mu.Lock()
	defer dlg.mu.Unlock()

	if dlg.termSet || dlg.state == StateTerminated {
		return errors.ErrorWrap("terminated dialog")
	}
	return nil
}

// AcquireRegistration installs owner as d's registration owner with the
// entry token and the retire hook fired by the first terminal commit. It
// reports false when the dialog is already owned, already terminated, or
// was terminated between the caller's pre-checks and the lease install.
// The lease stays tentative until ActivateRegistration publishes it and
// grants no managed state before that.
func AcquireRegistration(dlg *Dialog, owner any, token uint64, retire func()) bool {
	dlg.mu.Lock()
	defer dlg.mu.Unlock()

	if dlg.reg != nil || dlg.termSet || dlg.state == StateTerminated {
		return false
	}

	dlg.reg = &regLease{token: token, owner: owner}
	dlg.retireHook = retire
	return true
}

// ActivateRegistration publishes the tentative lease owned by
// owner/token; only an active lease grants managed state. It reports
// false when the dialog already terminated — the terminal commit clears
// the lease — or the lease no longer matches.
func ActivateRegistration(dlg *Dialog, owner any, token uint64) bool {
	dlg.mu.Lock()
	defer dlg.mu.Unlock()

	if dlg.termSet || dlg.reg == nil || dlg.reg.owner != owner || dlg.reg.token != token {
		return false
	}

	dlg.reg.active = true
	return true
}

// ClaimRegistration marks the registration claimed by a pending close or
// force-finish. It reports whether the published lease still belongs to
// this owner/token: a dialog detached first — or one still holding only
// a tentative lease — is no longer the manager's to finish, while an
// already claimed lease stays owned.
func ClaimRegistration(dlg *Dialog, owner any, token uint64) bool {
	dlg.mu.Lock()
	defer dlg.mu.Unlock()

	if dlg.reg == nil || dlg.reg.token != token || dlg.reg.owner != owner || !dlg.reg.active {
		return false
	}

	dlg.reg.claimed = true
	dlg.signalCloseStartedLocked()
	return true
}

// ReleaseRegistration detaches the lease when it is unclaimed. It
// reports false when the registration does not match or a pending close
// or force-finish claimed it first — that registration stays routable
// until the terminal commit retires it.
func ReleaseRegistration(dlg *Dialog, owner any, token uint64) bool {
	dlg.mu.Lock()
	defer dlg.mu.Unlock()

	if dlg.reg == nil || dlg.reg.token != token || dlg.reg.owner != owner || dlg.reg.claimed {
		return false
	}

	dlg.reg = nil
	dlg.retireHook = nil
	return true
}

// ValidateInitialInviteTransaction reports whether tx can be the initial
// INVITE server transaction of dlg: the dialog is a UAS, tx is an INVITE
// server transaction, and its key equals the dialog's captured initial
// INVITE key. It performs no locking, lookup, or I/O; callers pass
// non-nil inputs.
func ValidateInitialInviteTransaction(dlg *Dialog, tx sip.ServerTransaction) error {
	if dlg.role != RoleUAS ||
		tx.Type() != sip.TransactionTypeServerInvite ||
		!dlg.srvKey.IsValid() ||
		!dlg.srvKey.Equal(tx.Key()) {
		return errors.ErrorWrap("initial INVITE transaction does not match dialog")
	}
	if !reflect.ValueOf(tx).Comparable() {
		return errors.ErrorWrap("initial INVITE transaction must have comparable identity")
	}
	return nil
}

// BindRegisteredUASInvite installs the registration watchers on the
// validated initial INVITE server transaction; the transaction's timing
// is adopted for the close budgets when no explicit override exists. It
// is a no-op when the transaction is absent or already bound. The
// returned rollback removes the watch installed by this call; it is nil
// when none was installed.
func BindRegisteredUASInvite(dlg *Dialog, tx sip.ServerTransaction) (rollback func()) {
	rb := bindUASInvite(dlg, tx, nil)
	if snap, ok := tx.(sip.ServerTransactionSnapshotter); ok {
		if s, err := snap.Snapshot(); err == nil && s != nil {
			dlg.mu.Lock()
			if !dlg.timingSet {
				dlg.timing = s.Timing
			}
			dlg.mu.Unlock()
		}
	}
	return rb
}
