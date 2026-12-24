package useragent

import (
	"context"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
)

// RestoreSession attaches a saved confirmed session before Start or while running
// without signaling or replaying setup callbacks. Invalid recovery data returns
// [dialog.ErrInvalidSnapshot]; an occupied ID returns [dialog.ErrDuplicateRegistration].
// The caller owns freshness, reachability and exclusive use of the saved leg.
func (ua *UserAgent) RestoreSession(ctx context.Context, snap *SessionSnapshot) (*Session, error) {
	if ua == nil {
		return nil, errors.Wrap(NewClosedError())
	}
	if err := ctx.Err(); err != nil {
		return nil, errors.Wrap(err)
	}
	if snap == nil || snap.Version != sessSnapVer {
		return nil, errors.PrefixWrap(dialog.ErrInvalidSnapshot, "missing or unsupported session snapshot")
	}
	if snap.AOR == nil || !snap.AOR.IsValid() || (snap.Contact != nil && !snap.Contact.IsValid()) {
		return nil, errors.PrefixWrap(dialog.ErrInvalidSnapshot, "invalid session AOR or Contact")
	}
	ua.mu.Lock()
	err := ua.admitRestoreLocked()
	ua.mu.Unlock()
	if err != nil {
		return nil, errors.Wrap(err)
	}
	dlg, err := dialog.RestoreDialog(ua.elm, &snap.Dialog)
	if err != nil {
		return nil, errors.Wrap(err)
	}
	dialogcore.RestoreFrozenContact(dlg, snap.Contact)
	dialogcore.SetSendReadiness(dlg, &ua.restoreReady)
	b := newSessBranch(dlg)
	b.origAOR, _ = snap.AOR.Clone().(*sip.URI)
	b.setOwner(ua)
	if err := ua.commitRestore(ctx, b); err != nil {
		dialogcore.Finish(dlg, dialogcore.TerminationReasonExplicit, errors.Wrap(err), errors.Wrap(err))
		return nil, errors.Wrap(err)
	}
	return b.sess, nil
}

func (ua *UserAgent) admitRestoreLocked() error {
	if ua.startupDone == nil && !ua.closed && ua.elm != nil {
		return nil
	}
	return errors.Wrap(ua.admitEndpointLocked())
}

func (ua *UserAgent) commitRestore(ctx context.Context, b *sessBranch) error {
	ua.mu.Lock()
	defer ua.mu.Unlock()
	if err := ua.admitRestoreLocked(); err != nil {
		b.setOwner(nil)
		return errors.Wrap(err)
	}

	// Route insertion is the visibility boundary. The lifecycle guard also
	// keeps drain from observing a temporary registry entry on rollback.
	s := attachSess(b, ua.opts.InviteServerTiming)
	if s.Dialog() != b.dlg {
		b.setOwner(nil)
		return errors.Wrap(NewClosedError())
	}
	s.published = true
	ua.sessReg.publish(s)
	dialogcore.MarkAppVisible(b.dlg)
	dialogcore.CheckRestoreRegistration(ctx, b.dlg)
	if err := ua.dlgMng.RegisterDialog(b.dlg); err != nil {
		ua.sessReg.remove(s)
		s.published = false
		s.branch.Store(nil)
		b.sess = nil
		b.setOwner(nil)
		b.seal()
		return errors.Wrap(err)
	}
	dialogcore.PublishSessionSnapshots(b.dlg)
	go s.watch() //nolint:contextcheck // the session watcher outlives the restore context
	return nil
}
