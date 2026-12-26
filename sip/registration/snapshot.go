package registration

import (
	"math"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/grammar"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/internal/registercore"
)

// Snapshot represents one committed registration sequence.
// Version 1 uses UTC timestamps, zero times for absent deadlines and
// nanosecond durations. Revision orders commits even at identical times.
type Snapshot struct {
	Version         uint            `json:"version"`
	Revision        uint64          `json:"revision"`
	CommittedAt     time.Time       `json:"committed_at"`
	AOR             string          `json:"aor"`
	Registrar       string          `json:"registrar"`
	BindingDefaults BindingOptions  `json:"binding_defaults"`
	CallID          string          `json:"call_id"`
	LocalTag        string          `json:"local_tag"`
	CSeq            uint            `json:"cseq"`
	IntervalFloors  []IntervalFloor `json:"interval_floors"`
	Bindings        []SavedBinding  `json:"bindings"`
}

// IntervalFloor records a registrar's minimum registration interval.
type IntervalFloor struct {
	Registrar string        `json:"registrar"`
	TTL       time.Duration `json:"ttl"`
}

// SavedBinding records one Contact and its maintenance schedule.
type SavedBinding struct {
	Contact            string        `json:"contact"`
	EffectiveRegistrar string        `json:"effective_registrar"`
	TTL                time.Duration `json:"ttl"`
	GrantedTTL         time.Duration `json:"granted_ttl"`
	RefreshFraction    float64       `json:"refresh_fraction"`
	ManualRefresh      bool          `json:"manual_refresh"`
	Removed            bool          `json:"removed"`
	Expired            bool          `json:"expired"`
	ConfirmedAt        time.Time     `json:"confirmed_at"`
	ExpiresAt          time.Time     `json:"expires_at"`
	RefreshAt          time.Time     `json:"refresh_at"`
	RetryAt            time.Time     `json:"retry_at"`
	RecoveryDelay      time.Duration `json:"recovery_delay"`
}

// Snapshot returns a detached copy of the latest stable registration state.
// It returns ErrSnapshotUnstable during exchanges or while any grant is
// unresolved, and ErrInvalidSnapshot if the state cannot be saved safely.
func (r *Registration) Snapshot() (Snapshot, error) {
	if r == nil {
		return Snapshot{}, errors.Wrap(ErrSnapshotUnstable)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.exchangeDone != nil || r.snapDirty {
		return Snapshot{}, errors.Wrap(ErrSnapshotUnstable)
	}
	if r.snapErr != nil {
		return Snapshot{}, errors.Wrap(r.snapErr)
	}
	if r.lastSnap.Revision == 0 {
		return Snapshot{}, errors.Wrap(ErrSnapshotUnstable)
	}

	return cloneSnap(r.lastSnap), nil
}

func cloneSnap(s Snapshot) Snapshot {
	s.IntervalFloors = slices.Clone(s.IntervalFloors)
	s.Bindings = slices.Clone(s.Bindings)
	return s
}

// commitSnapLocked publishes only after settlement. Keep lastSnap intact
// while an addition is unresolved or the new state is unsafe to serialize.
func (r *Registration) commitSnapLocked(now time.Time) {
	if r.exchangeDone != nil || !r.snapDirty || !r.hadGrant {
		return
	}

	for _, b := range r.binds {
		if b.snap.ConfirmedAt.IsZero() {
			return
		}
	}

	if r.lastSnap.Revision >= math.MaxUint64-1 {
		r.snapDirty = false
		r.snapErr = errors.Wrap(ErrInvalidSnapshot)
		return
	}

	s := Snapshot{
		Version: 1, Revision: r.lastSnap.Revision + 1, CommittedAt: now.UTC(),
		AOR: r.aor.String(), Registrar: r.registrar.String(), BindingDefaults: r.opts.Binding,
		CallID: r.callID, LocalTag: r.locTag, CSeq: r.cseq,
	}

	if len(r.retired)+len(r.binds) > 0 {
		s.Bindings = make([]SavedBinding, 0, len(r.retired)+len(r.binds))
		s.Bindings = append(s.Bindings, r.retired...)
	}

	if len(r.intervalFloors) > 0 {
		s.IntervalFloors = make([]IntervalFloor, 0, len(r.intervalFloors))
		for _, floor := range r.intervalFloors {
			s.IntervalFloors = append(s.IntervalFloors, IntervalFloor{Registrar: floor.trgt.String(), TTL: floor.ttl})
		}
	}

	for _, b := range r.binds {
		b.markExpiredLocked(now)
		s.Bindings = append(s.Bindings, b.savedLocked())
	}

	r.snapDirty = false
	if sameSnapIdentity(s, r.lastSnap) {
		r.snapErr = validateSnapShape(s)
	} else {
		r.snapErr = validateSnap(s)
	}

	if r.snapErr == nil {
		r.lastSnap = s
		for _, sub := range r.snapSubs {
			r.enqueueSnapLocked(sub)
		}
	}
}

func (r *Registration) forgetRetiredLocked(contact *sip.URI) {
	r.retired = slices.DeleteFunc(r.retired, func(marker SavedBinding) bool {
		old, err := sip.ParseURI(marker.Contact)
		return err == nil && old.Equal(contact)
	})
}

func (b *Binding) savedLocked() SavedBinding {
	target := b.route.trgt
	if target == nil {
		target = b.reg.registrar
	}

	s := SavedBinding{
		Contact: b.snap.Contact.String(), EffectiveRegistrar: target.String(),
		TTL: b.opts.TTL, RefreshFraction: b.opts.RefreshFraction,
		ManualRefresh: b.opts.ManualRefresh, Removed: b.removed,
	}
	if b.removed {
		return s
	}

	s.ConfirmedAt = b.snap.ConfirmedAt.UTC()
	s.ExpiresAt = b.snap.ExpiresAt.UTC()
	s.GrantedTTL = s.ExpiresAt.Sub(s.ConfirmedAt)
	s.Expired = !b.snap.Active

	if b.retryPending {
		s.RetryAt = b.refreshAt.UTC()
		s.RecoveryDelay = b.recoveryDelay
	} else {
		s.RefreshAt = b.refreshAt.UTC()
	}

	return s
}

func safeSnapURI(u *sip.URI) bool {
	if u == nil {
		return false
	}
	if _, present := u.User.Password(); present || strings.IndexFunc(u.User.Username(), unicode.IsControl) >= 0 {
		return false
	}

	for name := range u.Headers {
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "authorization", "proxy-authorization", "www-authenticate", "proxy-authenticate",
			"authentication-info", "proxy-authentication-info":
			return false
		}
	}

	return true
}

// snapURI discards parser diagnostics, which may include secret input.
func snapURI(raw string) *sip.URI {
	u, err := sip.ParseURI(raw)
	if err != nil || !safeSnapURI(u) {
		return nil
	}
	return u
}

func containsSnapURI(seen []*sip.URI, u *sip.URI) bool {
	return slices.ContainsFunc(seen, func(prev *sip.URI) bool { return prev.Equal(u) })
}

func validateSnapShape(s Snapshot) error {
	if s.Version != 1 || s.Revision == 0 || s.Revision == math.MaxUint64 || s.CommittedAt.IsZero() || len(s.Bindings) == 0 ||
		!validSnapTime(s.CommittedAt) || s.CSeq == 0 || s.CSeq > math.MaxInt32 {
		return errors.PrefixWrap(ErrInvalidSnapshot, "invalid sequence")
	}

	if s.BindingDefaults.TTL <= 0 || s.BindingDefaults.RefreshFraction <= 0 ||
		registercore.ValidateBinding(s.BindingDefaults.TTL, s.BindingDefaults.RefreshFraction) != nil {
		return errors.PrefixWrap(ErrInvalidSnapshot, "invalid binding defaults")
	}

	for _, b := range s.Bindings {
		if !b.validAt(s.CommittedAt) {
			return errors.PrefixWrap(ErrInvalidSnapshot, "invalid binding schedule")
		}
	}

	return nil
}

func validSnapTargetScheme(configured, target *sip.URI) bool {
	return configured != nil && target != nil && (!configured.Secured || target.Secured)
}

func validSnapFloor(aor, configured, target *sip.URI, ttl time.Duration) bool {
	return registercore.ValidateURIs(aor, nil, target) == nil && validSnapTargetScheme(configured, target) &&
		ttl > 0 && registercore.ValidateBinding(ttl, 0) == nil
}

func validateSnap(s Snapshot) error {
	if err := validateSnapShape(s); err != nil {
		return errors.Wrap(err)
	}

	callID, err := header.Parse("Call-ID: " + s.CallID)
	if err != nil || !callID.Equal(header.CallID(s.CallID)) || !grammar.IsToken(s.LocalTag) {
		return errors.PrefixWrap(ErrInvalidSnapshot, "invalid Call-ID or tag")
	}

	aor := snapURI(s.AOR)
	registrar := snapURI(s.Registrar)
	if registercore.ValidateURIs(aor, nil, registrar) != nil {
		return errors.PrefixWrap(ErrInvalidSnapshot, "invalid registration identity")
	}

	var targets, contacts []*sip.URI
	for _, floor := range s.IntervalFloors {
		target := snapURI(floor.Registrar)
		if !validSnapFloor(aor, registrar, target, floor.TTL) || containsSnapURI(targets, target) {
			return errors.PrefixWrap(ErrInvalidSnapshot, "invalid interval floor")
		}
		targets = append(targets, target)
	}

	for _, b := range s.Bindings {
		contact := snapURI(b.Contact)
		target := snapURI(b.EffectiveRegistrar)
		if registercore.ValidateContact(contact) != nil || containsSnapURI(contacts, contact) ||
			registercore.ValidateURIs(aor, nil, target) != nil || !validSnapTargetScheme(registrar, target) {
			return errors.PrefixWrap(ErrInvalidSnapshot, "invalid binding identity")
		}
		contacts = append(contacts, contact)
	}

	return nil
}

func sameSnapIdentity(a, b Snapshot) bool {
	return a.AOR == b.AOR && a.Registrar == b.Registrar && a.CallID == b.CallID && a.LocalTag == b.LocalTag &&
		slices.Equal(a.IntervalFloors, b.IntervalFloors) &&
		slices.EqualFunc(a.Bindings, b.Bindings, func(x, y SavedBinding) bool {
			return x.Contact == y.Contact && x.EffectiveRegistrar == y.EffectiveRegistrar
		})
}

func validSnapTime(at time.Time) bool {
	return at.Location() == time.UTC && at.Year() >= 0 && at.Year() <= 9999
}

func (b SavedBinding) validAt(commit time.Time) bool {
	if b.TTL <= 0 || b.RefreshFraction == 0 || registercore.ValidateBinding(b.TTL, b.RefreshFraction) != nil ||
		!validSnapTime(b.ConfirmedAt) || !validSnapTime(b.ExpiresAt) ||
		!validSnapTime(b.RefreshAt) || !validSnapTime(b.RetryAt) {
		return false
	}

	if b.Removed {
		return !b.Expired && b.GrantedTTL == 0 && b.ConfirmedAt.IsZero() && b.ExpiresAt.IsZero() &&
			b.RefreshAt.IsZero() && b.RetryAt.IsZero() && b.RecoveryDelay == 0
	}

	if b.ConfirmedAt.IsZero() || b.ConfirmedAt.After(commit) ||
		b.GrantedTTL <= 0 || registercore.ValidateBinding(b.GrantedTTL, 0) != nil ||
		!b.ConfirmedAt.Add(b.GrantedTTL).Equal(b.ExpiresAt) || b.Expired != !b.ExpiresAt.After(commit) {
		return false
	}

	if !b.RetryAt.IsZero() {
		return !b.ManualRefresh && b.RefreshAt.IsZero() && b.RetryAt.After(b.ConfirmedAt) &&
			b.RecoveryDelay >= recoveryInitialDelay && b.RecoveryDelay <= recoveryMaxDelay
	}

	return b.RecoveryDelay == 0 && (b.RefreshAt.IsZero() ||
		!b.ManualRefresh && b.RefreshAt.After(b.ConfirmedAt) && b.RefreshAt.Before(b.ExpiresAt))
}
