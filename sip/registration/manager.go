package registration

import (
	"context"
	"slices"
	"sync"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
)

// Manager tracks existing registrations for lookup and coordinated lifecycle
// management. The zero value is ready to use. Tracking never starts a
// registration or sends a request.
type Manager struct {
	mu     sync.Mutex
	regs   []*Registration
	closed bool
}

func sameRegKey(aor1, registrar1, aor2, registrar2 *sip.URI) bool {
	return aor1.Equal(aor2) && registrar1.Equal(registrar2)
}

// TrackRegistration admits an initialized, not-yet-started registration.
//
// At most one manager may own a registration, and one manager admits at most
// one registration for each AOR/configured-registrar SIP identity. Tracking
// performs no I/O.
func (m *Manager) TrackRegistration(reg *Registration) error {
	if reg == nil || reg.snd == nil {
		return errors.Wrap(newInvalidRegErr("uninitialized registration"))
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return errors.Wrap(newRegClosedErr())
	}

	reg.mu.Lock()
	defer reg.mu.Unlock()
	if reg.stopped {
		return errors.Wrap(newRegClosedErr())
	}
	if reg.owner != nil {
		return errors.Wrap(newRegConflictErr("registration already tracked"))
	}
	if reg.state != startupStateIdle {
		return errors.Wrap(newRegConflictErr("registration already started"))
	}

	for _, existing := range m.regs {
		if sameRegKey(existing.opts.AOR, existing.opts.Registrar, reg.opts.AOR, reg.opts.Registrar) {
			return errors.Wrap(newRegConflictErr("duplicate registration identity"))
		}
	}

	reg.owner = m
	m.regs = append(m.regs, reg)
	return nil
}

// LookupRegistration returns the tracked registration for the exact SIP
// identity of its AOR and configured registrar. It performs no I/O and does
// not use resolved or redirected destinations.
func (m *Manager) LookupRegistration(aor, registrar *sip.URI) (*Registration, bool) {
	if aor == nil || registrar == nil {
		return nil, false
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return nil, false
	}

	for _, reg := range m.regs {
		if !sameRegKey(reg.opts.AOR, reg.opts.Registrar, aor, registrar) {
			continue
		}
		reg.mu.Lock()
		stopped := reg.stopped
		reg.mu.Unlock()
		if !stopped {
			return reg, true
		}
	}
	return nil, false
}

func (m *Manager) removeReg(reg *Registration) {
	m.mu.Lock()
	defer m.mu.Unlock()

	for i, existing := range m.regs {
		if existing == reg {
			m.regs = slices.Delete(m.regs, i, i+1)
			return
		}
	}
}

// Close seals all tracked registrations and rejects later tracking or lookup.
//
// Close is idempotent and does not wait for in-flight exchanges, application
// callbacks, or network I/O. It does not close or shut down the borrowed
// Element. Registrations with an active or draining exchange remain internally
// retained so Shutdown can observe their completion; idle registrations are
// removed immediately.
func (m *Manager) Close() error {
	if m == nil {
		return nil
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true

	var cancels []context.CancelFunc
	kept := m.regs[:0]
	for _, reg := range m.regs {
		reg.mu.Lock()
		cancel := reg.sealLocked()
		active := reg.exchangeDone != nil
		reg.mu.Unlock()
		if cancel != nil {
			cancels = append(cancels, cancel)
		}
		if active {
			kept = append(kept, reg)
		}
	}
	for i := len(kept); i < len(m.regs); i++ {
		m.regs[i] = nil
	}
	m.regs = kept
	m.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
	return nil
}

// Shutdown seals the manager and waits for currently active registration
// exchange leases to settle.
//
// Shutdown never sends deregistration, never cancels an already sent SIP
// transaction, and does not close or shut down the borrowed Element. The
// supplied context bounds only the caller's wait; a deadline or cancellation
// is returned with its context identity preserved.
func (m *Manager) Shutdown(ctx context.Context) error {
	if err := m.Close(); err != nil {
		return errors.Wrap(err)
	}
	if m == nil {
		return nil
	}

	var draining []chan struct{}
	m.mu.Lock()
	for _, reg := range m.regs {
		reg.mu.Lock()
		if reg.exchangeDone != nil {
			draining = append(draining, reg.exchangeDone)
		}
		reg.mu.Unlock()
	}
	m.mu.Unlock()

	for _, done := range draining {
		select {
		case <-done:
		case <-ctx.Done():
			return errors.Wrap(ctxErr(ctx))
		}
	}
	return nil
}
