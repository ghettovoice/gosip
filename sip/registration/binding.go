package registration

import (
	"context"
	"net/netip"
	"slices"
	"strconv"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/util"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

// BindingSnapshot is a detached view of one binding's latest confirmed state
// and latest exchange result. Contact and Response are copies owned by the
// snapshot. Active is evaluated at the time Snapshot is read; expired confirmed
// bindings are inactive even before automatic maintenance runs.
type BindingSnapshot struct {
	Contact     *sip.URI              `json:"contact"`
	ConfirmedAt time.Time             `json:"confirmed_at"`
	ExpiresAt   time.Time             `json:"expires_at"`
	Active      bool                  `json:"active"`
	Response    *sip.ResponseEnvelope `json:"response"`
	// Err is the latest exchange error. It is not part of the JSON representation.
	Err error `json:"-"`
}

// Binding is a stable caller-owned handle for one Contact binding in a
// registration. Handles are ordered stable objects: mutation methods update
// their own binding and do not copy or replace the handle. A confirmed removal
// retires the handle from Registration.Bindings; Snapshot remains available.
type Binding struct {
	reg     *Registration
	opts    BindingOptions
	snap    BindingSnapshot
	route   regRoute
	removed bool

	expiryTmr     *time.Timer
	refreshTmr    *time.Timer
	scheduleGen   uint64
	refreshAt     time.Time
	recoveryDelay time.Duration
}

// Bindings returns the registration's stable binding handles in admission
// order. The slice is detached, while the handles remain associated with the
// registration. Unconfirmed and failed bindings are included; confirmed
// removals are excluded.
func (r *Registration) Bindings() []*Binding {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.binds)
}

// snapLocked returns detached binding state as observed at now. The
// caller holds b.reg.mu.
func (b *Binding) snapLocked(now time.Time) BindingSnapshot {
	snap := b.snap
	snap.Contact = cloneRegURI(snap.Contact)
	snap.Response = cloneRes(snap.Response)
	if snap.Active {
		snap.Active = !snap.ExpiresAt.IsZero() && now.Before(snap.ExpiresAt)
	}
	return snap
}

// Snapshot returns a detached snapshot of the binding. The zero value is
// returned for a nil or zero-value binding. Snapshot remains available after
// the binding is removed.
func (b *Binding) Snapshot() BindingSnapshot {
	if b == nil || b.reg == nil {
		return BindingSnapshot{}
	}
	r := b.reg
	r.mu.Lock()
	snap := b.snapLocked(time.Now())
	r.mu.Unlock()
	return snap
}

func bindingOwner(bnd *Binding) (*Registration, error) {
	if bnd == nil || bnd.reg == nil || bnd.reg.sender == nil {
		return nil, errors.Wrap(newInvalidRegErr("uninitialized binding"))
	}
	return bnd.reg, nil
}

func (r *Registration) validateBindingLocked(bnd *Binding) error {
	if bnd == nil || bnd.reg != r || bnd.reg.sender == nil {
		return errors.Wrap(newInvalidRegErr("uninitialized or foreign binding"))
	}
	if r.stopped {
		return errors.Wrap(newRegClosedErr())
	}
	if bnd.removed {
		return errors.Wrap(newRegClosedErr())
	}
	for _, existing := range r.binds {
		if existing != bnd {
			continue
		}
		if bnd.snap.Contact == nil {
			return errors.Wrap(newInvalidRegErr("binding has no Contact"))
		}
		return nil
	}
	return errors.Wrap(newInvalidRegErr("unknown registration binding"))
}

// acquireBindingExchange returns the exclusive registration exchange permit.
func (r *Registration) acquireBindingExchange(ctx context.Context) (chan struct{}, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, errors.Wrap(ctxErr(ctx))
		}

		r.mu.Lock()
		if r.stopped {
			r.mu.Unlock()
			return nil, errors.Wrap(newRegClosedErr())
		}
		if r.state == startupIdle {
			r.mu.Unlock()
			return nil, errors.Wrap(newRegConflictErr("initial exchange has not started"))
		}
		if r.exchangeDone == nil {
			done := make(chan struct{})
			r.exchangeDone = done
			r.mu.Unlock()
			return done, nil
		}
		done := r.exchangeDone
		r.mu.Unlock()

		select {
		case <-done:
		case <-ctx.Done():
			return nil, errors.Wrap(ctxErr(ctx))
		case <-r.lcCtx.Done():
			return nil, errors.Wrap(newRegClosedErr())
		}
	}
}

func responseObservedAt(res *sip.ResponseEnvelope) time.Time {
	if res != nil {
		if observed := res.MessageTime(); !observed.IsZero() {
			return observed
		}
	}
	return time.Now()
}

func (r *Registration) performBindingExchange(
	ctx context.Context,
	done chan struct{},
	bnd *Binding,
	changes []contactChange,
	replacement *sip.URI,
	rem bool,
) (*sip.ResponseEnvelope, error) {
	sent, res, exchangeErr := r.exchange(ctx, bnd, changes)
	observedAt := responseObservedAt(res)

	r.mu.Lock()
	commitInput := exchangeErr
	localCanceled := ctx.Err() != nil
	if localCanceled {
		commitInput = errors.JoinWrap(exchangeErr, ctxErr(ctx))
	}
	commitErr := r.commitBindingLocked(bnd, sent, res, commitInput, observedAt, replacement, rem, localCanceled)
	r.mu.Unlock()
	r.finishExchange(done, exchangeErr)
	return res, errors.Wrap(commitErr)
}

func controlBinding(
	ctx context.Context,
	bnd *Binding,
	replacement *sip.URI,
	remove bool,
	gen *uint64,
	prepareLocked func() ([]contactChange, error),
) (*sip.ResponseEnvelope, error) {
	r, err := bindingOwner(bnd)
	if err != nil {
		return nil, errors.Wrap(err)
	}
	done, err := r.acquireBindingExchange(ctx)
	if err != nil {
		return nil, errors.Wrap(err)
	}

	r.mu.Lock()
	err = r.validateBindingLocked(bnd)
	if err == nil && gen != nil && *gen != bnd.scheduleGen {
		err = errors.Wrap(errSupersededRefresh)
	}
	if err == nil && ctx.Err() != nil {
		err = errors.Wrap(ctxErr(ctx))
	}
	var changes []contactChange
	if err == nil {
		changes, err = prepareLocked()
	}
	r.mu.Unlock()
	if err != nil {
		r.releaseExchange(done)
		return nil, errors.Wrap(err)
	}
	return r.performBindingExchange(ctx, done, bnd, changes, replacement, remove)
}

func (r *Registration) contactInUseLocked(cnt *sip.URI, except *Binding) bool {
	for _, binding := range r.binds {
		if binding == except || binding.removed || binding.snap.Contact == nil {
			continue
		}
		if binding.snap.Contact.Equal(cnt) {
			return true
		}
	}
	return false
}

// AddBinding admits and registers an additional Contact. With no options the
// binding inherits the registration's normalized BindingOptions; supplied
// variadic values use the last whole value and normal zero-value defaults. A
// valid admitted handle is retained even when its first exchange is rejected
// or unconfirmed, so callers can inspect it and refresh it manually. The
// retained handle owns its Contact URI; it can be observed and refreshed, but
// the same Contact cannot be added again while owned.
func (r *Registration) AddBinding(
	ctx context.Context,
	cnt *sip.URI,
	opts ...BindingOptions,
) (*Binding, *sip.ResponseEnvelope, error) {
	if r == nil || r.sender == nil {
		return nil, nil, errors.Wrap(newInvalidRegErr("uninitialized registration"))
	}
	if err := validateBindingContact(cnt); err != nil {
		return nil, nil, errors.Wrap(err)
	}

	bindingOpts := util.LastSliceElem(opts, r.opts.Binding)
	if err := validateBindingOpts(bindingOpts); err != nil {
		return nil, nil, errors.Wrap(err)
	}
	normalizeBindingOpts(&bindingOpts)
	cnt = cloneRegURI(cnt)

	done, err := r.acquireBindingExchange(ctx)
	if err != nil {
		return nil, nil, errors.Wrap(err)
	}

	r.mu.Lock()
	switch {
	case ctx.Err() != nil:
		err = errors.Wrap(ctxErr(ctx))
	case r.stopped:
		err = errors.Wrap(newRegClosedErr())
	case r.contactInUseLocked(cnt, nil):
		err = errors.Wrap(newRegConflictErr("duplicate binding Contact"))
	}
	var bnd *Binding
	if err == nil {
		bnd = &Binding{
			reg:  r,
			opts: bindingOpts,
			snap: BindingSnapshot{
				Contact: cloneRegURI(cnt),
			},
		}
		r.binds = append(r.binds, bnd)
	}
	r.mu.Unlock()
	if err != nil {
		r.releaseExchange(done)
		return nil, nil, errors.Wrap(err)
	}

	changes := []contactChange{{contact: cloneRegURI(cnt), ttl: bindingOpts.TTL}}
	res, err := r.performBindingExchange(ctx, done, bnd, changes, nil, false)
	return bnd, res, errors.Wrap(err)
}

// Refresh sends this binding's current Contact with its positive configured
// TTL. Ordinary non-2xx responses are SIP outcomes returned with a nil error;
// a 2xx that does not confirm the binding returns ErrUnconfirmed with the
// final response.
func (b *Binding) Refresh(ctx context.Context) (*sip.ResponseEnvelope, error) {
	return b.refresh(ctx, nil)
}

func (b *Binding) refresh(ctx context.Context, gen *uint64) (*sip.ResponseEnvelope, error) {
	return controlBinding(ctx, b, nil, false, gen, func() ([]contactChange, error) {
		return []contactChange{{
			contact: cloneRegURI(b.snap.Contact),
			ttl:     b.opts.TTL,
		}}, nil
	})
}

// Replace atomically requests removal of this binding's current Contact and
// addition of replacement in one REGISTER. The handle continues to represent
// the binding and owns replacement only after the 2xx confirms both sides.
func (b *Binding) Replace(ctx context.Context, replacement *sip.URI) (*sip.ResponseEnvelope, error) {
	if err := validateBindingContact(replacement); err != nil {
		return nil, errors.Wrap(err)
	}
	replacement = cloneRegURI(replacement)
	return controlBinding(ctx, b, replacement, false, nil, func() ([]contactChange, error) {
		current := b.snap.Contact
		if current.Equal(replacement) {
			return nil, errors.Wrap(newRegConflictErr("replacement matches current Contact"))
		}
		if b.reg.contactInUseLocked(replacement, b) {
			return nil, errors.Wrap(newRegConflictErr("replacement Contact already bound"))
		}
		return []contactChange{
			{contact: cloneRegURI(current), ttl: 0},
			{contact: cloneRegURI(replacement), ttl: b.opts.TTL},
		}, nil
	})
}

// Unregister requests removal of this binding's current Contact. The handle
// is retained after rejection or an unconfirmed 2xx. A confirmed removal
// retires it from Registration.Bindings while Snapshot remains readable.
func (b *Binding) Unregister(ctx context.Context) (*sip.ResponseEnvelope, error) {
	return controlBinding(ctx, b, nil, true, nil, func() ([]contactChange, error) {
		return []contactChange{{
			contact: cloneRegURI(b.snap.Contact),
			ttl:     0,
		}}, nil
	})
}

func matchingContact(hdrs sip.Headers, cnt *sip.URI) (*header.ContactAddr, bool) {
	var match *header.ContactAddr
	for _, hdr := range hdrs.Get("Contact") {
		group, ok := hdr.(header.Contact)
		if !ok || len(group) == 0 || !group.IsValid() {
			return nil, false
		}
		for i := range group {
			uri, ok := group[i].URI.(*sip.URI)
			if !ok || uri == nil || !uri.Equal(cnt) {
				continue
			}
			if match != nil {
				return nil, false
			}
			match = &group[i]
		}
	}
	return match, true
}

func positiveExpiresHdr(hdrs sip.Headers) (time.Duration, bool) {
	values := hdrs.Get("Expires")
	if len(values) != 1 {
		return 0, false
	}
	expires, ok := values[0].(*header.Expires)
	if !ok || expires == nil || !expires.IsValid() || expires.Duration <= 0 {
		return 0, false
	}
	return expires.Duration, true
}

func confirmedBindingTTL(hdrs sip.Headers, cnt *sip.URI) (time.Duration, bool) {
	match, valid := matchingContact(hdrs, cnt)
	if !valid || match == nil {
		return 0, false
	}
	if match.Params.Has("expires") {
		values := match.Params.Get("expires")
		if len(values) != 1 {
			return 0, false
		}
		seconds, err := strconv.ParseUint(values[0], 10, 32)
		if err != nil || seconds == 0 {
			return 0, false
		}
		return time.Duration(seconds) * time.Second, true
	}
	return positiveExpiresHdr(hdrs)
}

func bindingRemovalConfirmed(hdrs sip.Headers, cnt *sip.URI) bool {
	match, valid := matchingContact(hdrs, cnt)
	if !valid {
		return false
	}
	if match == nil {
		return true
	}
	if !match.Params.Has("expires") {
		return false
	}
	expires := match.Params.Get("expires")
	if len(expires) != 1 {
		return false
	}
	seconds, err := strconv.ParseUint(expires[0], 10, 32)
	return err == nil && seconds == 0
}

//nolint:gocognit // commit branches correspond to distinct SIP outcome classes
func (r *Registration) commitBindingLocked(
	bnd *Binding,
	sent *sip.RequestEnvelope,
	res *sip.ResponseEnvelope,
	exchangeErr error,
	observedAt time.Time,
	replacement *sip.URI,
	remove bool,
	localCanceled bool,
) error {
	if err := r.validateBindingLocked(bnd); err != nil {
		return errors.Wrap(err)
	}

	now := time.Now()
	bnd.expireIfDueLocked(now)
	positiveMaintenance := !remove && replacement == nil
	if positiveMaintenance && bnd.route.target == nil {
		bnd.rememberPossibleDestLocked(sent, res, exchangeErr)
	}
	if retryableBindingFailure(exchangeErr, res, localCanceled) ||
		localCanceled && sent != nil && res == nil && sent.RemoteAddr() == bnd.route.addr {
		bnd.route.addr = netip.AddrPort{}
		bnd.route.tp = sip.TransportMetadata{}
	}

	if exchangeErr != nil {
		bnd.snap.Response = cloneRes(res)
		bnd.snap.Err = exchangeErr
		if positiveMaintenance {
			bnd.applyPositiveFailureLocked(now, exchangeErr, nil, localCanceled)
		}
		r.publishBindEvtLocked(EventExchangeFailed, bnd)
		return errors.Wrap(exchangeErr)
	}
	if res == nil {
		err := errors.Wrap(newRegIncompleteErr("missing binding exchange response"))
		bnd.snap.Response = nil
		bnd.snap.Err = err
		if positiveMaintenance {
			bnd.applyPositiveFailureLocked(now, err, nil, localCanceled)
		}
		r.publishBindEvtLocked(EventExchangeFailed, bnd)
		return err
	}
	if !res.Status().IsSuccessful() {
		bnd.snap.Response = cloneRes(res)
		bnd.snap.Err = nil
		if positiveMaintenance {
			bnd.applyPositiveFailureLocked(now, nil, res, localCanceled)
		}
		r.publishBindEvtLocked(EventExchangeFailed, bnd)
		return nil
	}

	var ttl time.Duration
	var confirmed bool
	if remove {
		confirmed = bindingRemovalConfirmed(res.Headers(), bnd.snap.Contact)
	} else {
		contact := bnd.snap.Contact
		if replacement != nil {
			confirmed = bindingRemovalConfirmed(res.Headers(), contact)
			contact = replacement
		} else {
			confirmed = true
		}
		if confirmed {
			ttl, confirmed = confirmedBindingTTL(res.Headers(), contact)
		}
	}
	if !confirmed {
		err := errors.Wrap(ErrUnconfirmed)
		bnd.snap.Response = cloneRes(res)
		bnd.snap.Err = err
		if positiveMaintenance {
			bnd.applyPositiveFailureLocked(now, err, res, localCanceled)
		}
		r.publishBindEvtLocked(EventExchangeFailed, bnd)
		return err
	}

	bnd.rememberDestLocked(sent)
	bnd.snap.Response = cloneRes(res)
	bnd.snap.Err = nil
	if remove {
		bnd.snap.ConfirmedAt = time.Time{}
		bnd.snap.ExpiresAt = time.Time{}
		bnd.snap.Active = false
		bnd.refreshAt = time.Time{}
		bnd.recoveryDelay = 0
		bnd.stopScheduleLocked()
		bnd.removed = true
		for i, existing := range r.binds {
			if existing == bnd {
				r.binds = slices.Delete(r.binds, i, i+1)
				break
			}
		}
		r.publishBindEvtLocked(EventRemoved, bnd)
		return nil
	}

	if replacement != nil {
		bnd.snap.Contact = cloneRegURI(replacement)
	}
	bnd.snap.ConfirmedAt = observedAt
	bnd.snap.ExpiresAt = observedAt.Add(ttl)
	bnd.snap.Active = true
	bnd.recoveryDelay = 0
	bnd.refreshAt = time.Time{}
	if !bnd.opts.ManualRefresh {
		bnd.refreshAt = observedAt.Add(confirmedRefreshDelay(ttl, bnd.opts.RefreshFraction))
	}
	bnd.rescheduleLocked(now)
	r.publishBindEvtLocked(EventConfirmed, bnd)
	return nil
}
