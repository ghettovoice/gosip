package dialogcore

import (
	"context"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

// recRouteSet extracts the message's Record-Route header set as a flat list of
// owned route hops in wire order, reversing the whole list when reverse is set
// (the UAC direction, RFC 3261 section 12.1.2). Every Record-Route field must
// be a nonempty [header.RecordRoute] and every hop must carry a usable SIP or
// SIPS URI and valid parameters; a malformed entry fails the whole set so no
// partial routes can be installed.
func recRouteSet(hdrs sip.Headers, reverse bool) ([]header.RouteHop, error) {
	for _, h := range hdrs.Get("Record-Route") {
		rr, ok := h.(header.RecordRoute)
		if !ok {
			return nil, newInvalidMsgErr("invalid Record-Route header type %T", h)
		}
		if len(rr) == 0 {
			return nil, newInvalidMsgErr("empty Record-Route header")
		}
	}

	var hops []header.RouteHop
	for hop := range hdrs.RecordRoutes() {
		u, ok := hop.URI.(*sip.URI)
		if !ok || u == nil || !u.IsValid() || !hop.IsValid() {
			return nil, newInvalidMsgErr("unusable Record-Route hop")
		}
		hops = append(hops, hop.Clone())
	}
	if !reverse {
		return hops, nil
	}
	for i, j := 0, len(hops)-1; i < j; i, j = i+1, j-1 {
		hops[i], hops[j] = hops[j], hops[i]
	}
	return hops, nil
}

// cloneRouteSet returns a detached copy of the route set, or nil when the
// set is empty.
func cloneRouteSet(routes []header.RouteHop) []header.RouteHop {
	if len(routes) == 0 {
		return nil
	}
	cloned := make([]header.RouteHop, len(routes))
	for i := range routes {
		cloned[i] = routes[i].Clone()
	}
	return cloned
}

// ReInviteRoute is a coherent snapshot of the dialog's routing state
// captured under d.mu. It shares stored values without copying: the
// dialog only replaces them wholesale and builders clone before exposure.
type ReInviteRoute struct {
	id       ID
	loc, rmt header.NameAddr
	target   *sip.URI
	routes   []header.RouteHop
}

// routeLocked captures the dialog's current routing snapshot and must be
// called with d.mu held.
func (d *Dialog) routeLocked() ReInviteRoute {
	return ReInviteRoute{id: d.id, loc: d.loc, rmt: d.rmt, target: d.target, routes: d.routes}
}

// PeerContact returns a detached copy of the message's sole usable SIP or
// SIPS Contact URI. An absent Contact reports (nil, nil); a wildcard,
// duplicated, mistyped, or unusable Contact reports [ErrInvalidMessage].
func PeerContact(hdrs sip.Headers) (*sip.URI, error) {
	if len(hdrs.Get("Contact")) == 0 {
		return nil, nil //nolint:nilnil // a nil target is the "no Contact, no refresh" signal
	}
	return errors.Wrap2(singleContact(hdrs))
}

// cloneReInviteTarget validates and detaches a refresh candidate. A nil
// target stays nil — the "leave routing unchanged" signal.
func cloneReInviteTarget(target *sip.URI) (*sip.URI, error) {
	if target == nil {
		return nil, nil //nolint:nilnil // a nil target is the "no refresh" signal
	}
	if !target.IsValid() {
		return nil, errors.Wrap(newInvalidMsgErr("invalid remote target URI"))
	}
	if u, ok := target.Clone().(*sip.URI); ok {
		target = u
	}
	return target, nil
}

// commitReInviteTarget is the shared locked commit of a detached target:
// a live dialog and a live caller scope are required, a nil target is a
// no-op, and the stored form is republished and compared exactly.
func (d *Dialog) commitReInviteTarget(ctx context.Context, target *sip.URI) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.reInviteAdmitLocked(); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, errors.Wrap(err)
	}
	if target == nil {
		return false, nil
	}

	changed := d.target == nil || d.target.String() != target.String()
	d.target = target
	return changed, nil
}

// RefreshReInviteTarget applies an already successful re-INVITE
// exchange's peer target to the dialog. The exchange was received, not
// sent here, so the commit never waits for the dialog's send gate: a
// response observed while another managed send is in flight still
// commits. It reports whether the stored target changed.
//
//nolint:contextcheck // a nil caller context normalizes to a background wait
func RefreshReInviteTarget(ctx context.Context, dlg *Dialog, target *sip.URI) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	target, err := cloneReInviteTarget(target)
	if err != nil {
		return false, err
	}
	return errors.Wrap2(dlg.commitReInviteTarget(ctx, target))
}

// SendReInviteSuccess orders an accepting send and its target commit with
// other managed sends through the dialog's shared send gate. A nil send
// applies an already received success; a nil target leaves routing
// unchanged. The send runs outside d.mu, admission rejects a canceled ctx
// or a non-live dialog before it, and the commit is skipped when the
// dialog stops being live — but never for a ctx canceled only after the
// send succeeded. The detached URI is republished and compared by its
// exact form, so a new extension param still reports changed. It returns
// [ErrInvalidMessage] for an invalid target, [ErrInvalidState] on a
// non-sendable dialog, and [ErrTerminated] after the terminal commit.
//
//nolint:contextcheck // a nil caller context normalizes to a background wait
func SendReInviteSuccess(
	ctx context.Context,
	dlg *Dialog,
	target *sip.URI,
	send func(context.Context) error,
) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	target, err := cloneReInviteTarget(target)
	if err != nil {
		return false, err
	}

	select {
	case dlg.sendGate <- struct{}{}:
	case <-dlg.done:
		return false, errors.Wrap(newTerminatedErr())
	case <-ctx.Done():
		return false, errors.Wrap(ctx.Err())
	}
	defer func() { <-dlg.sendGate }()

	dlg.mu.Lock()
	serr := dlg.reInviteAdmitLocked()
	dlg.mu.Unlock()
	if serr != nil {
		return false, serr
	}
	if err := ctx.Err(); err != nil {
		return false, errors.Wrap(err)
	}

	if send != nil {
		if err := send(ctx); err != nil {
			return false, errors.Wrap(err)
		}
	}

	// The send succeeded: only the dialog's own state may still gate the
	// commit — a ctx canceled in the meantime does not undo wire success.
	return errors.Wrap2(dlg.commitReInviteTarget(context.WithoutCancel(ctx), target))
}

// reInviteAdmitLocked requires a live, confirmed, actively registered
// dialog that is neither closing nor staging its confirmation. It must be
// called with d.mu held.
func (d *Dialog) reInviteAdmitLocked() error {
	switch {
	case d.termSet:
		return errors.Wrap(newTerminatedErr())
	case d.reg == nil || !d.reg.active:
		return errors.Wrap(newInvalidStateErr("dialog is not registered"))
	case d.state != StateConfirmed:
		return errors.Wrap(newInvalidStateErr("dialog is not confirmed"))
	case d.holds > 0:
		return errors.Wrap(newInvalidStateErr("dialog is staging its confirmation"))
	case d.reg.claimed:
		return errors.Wrap(newInvalidStateErr("dialog is closing"))
	}
	return nil
}
