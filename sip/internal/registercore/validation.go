// Package registercore shares validation rules for SIP REGISTER bindings.
package registercore

import (
	"math"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
)

// ErrInvalid reports missing or invalid registration configuration.
const ErrInvalid errors.Error = "invalid registration"

func validateURI(name string, u *sip.URI) error {
	if u == nil || !u.IsValid() {
		return errors.Wrap(errors.Prefix(ErrInvalid, "missing or invalid %s URI", name))
	}
	return nil
}

func hasOutboundParams(u *sip.URI) bool {
	return u != nil && (u.Params.Has("outbound") || u.Params.Has("+sip.instance") || u.Params.Has("reg-id"))
}

// ValidateContact reports whether contact is usable as a registration
// binding Contact: it must be a valid SIP/SIPS URI without SIP Outbound
// parameters.
func ValidateContact(contact *sip.URI) error {
	if err := validateURI("Contact", contact); err != nil {
		return errors.Wrap(err)
	}
	if hasOutboundParams(contact) {
		return errors.Wrap(errors.Prefix(ErrInvalid, "Contact URI carries SIP Outbound parameters"))
	}
	return nil
}

// ValidateBinding reports whether the binding TTL and refresh fraction are
// usable: the TTL must be a nonnegative whole number of seconds and the
// fraction must be zero or strictly between zero and one.
func ValidateBinding(ttl time.Duration, fraction float64) error {
	if ttl < 0 || ttl%time.Second != 0 {
		return errors.Wrap(errors.Prefix(ErrInvalid, "TTL must be a nonnegative whole number of seconds"))
	}
	if math.IsNaN(fraction) || math.IsInf(fraction, 0) || fraction < 0 || fraction >= 1 {
		return errors.Wrap(errors.Prefix(ErrInvalid, "refresh fraction must be zero or strictly between zero and one"))
	}
	return nil
}

// ValidateURIs reports whether the registration identity URIs are usable:
// the AoR and registrar must be valid SIP/SIPS URIs, the registrar must not
// carry userinfo, and a non-nil contact must satisfy [ValidateContact]. A
// nil contact defers Contact validation to the caller.
func ValidateURIs(aor, contact, registrar *sip.URI) error {
	if err := validateURI("AOR", aor); err != nil {
		return errors.Wrap(err)
	}
	if contact != nil {
		if err := ValidateContact(contact); err != nil {
			return errors.Wrap(err)
		}
	}
	if err := validateURI("registrar", registrar); err != nil {
		return errors.Wrap(err)
	}
	if !registrar.User.IsZero() {
		return errors.Wrap(errors.Prefix(ErrInvalid, "registrar URI carries userinfo"))
	}
	return nil
}
