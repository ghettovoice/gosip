package registration

import (
	"log/slog"
	"syscall"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/pkg/errclass"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/transport"
)

const (
	recoveryInitialDelay = time.Second
	recoveryMaxDelay     = 30 * time.Second
)

func stopTmr(tmr *time.Timer) {
	if tmr != nil {
		tmr.Stop()
	}
}

// stopScheduleLocked invalidates and detaches pending timer callbacks. The
// caller holds b.reg.mu.
func (b *Binding) stopScheduleLocked() {
	b.scheduleGen++
	stopTmr(b.expiryTmr)
	stopTmr(b.refreshTmr)
	b.expiryTmr = nil
	b.refreshTmr = nil
}

// rescheduleLocked owns one binding's independent expiry and maintenance
// timers. The caller holds b.reg.mu.
func (b *Binding) rescheduleLocked(now, refreshAt time.Time) {
	b.stopScheduleLocked()
	gen := b.scheduleGen
	if b.reg == nil || b.reg.stopped || b.removed {
		return
	}

	if b.snap.Active && !b.snap.ExpiresAt.IsZero() {
		delay := max(b.snap.ExpiresAt.Sub(now), time.Duration(0))
		b.expiryTmr = time.AfterFunc(delay, func() { b.expireScheduled(gen) })
	}

	if !b.opts.ManualRefresh && !refreshAt.IsZero() {
		delay := max(refreshAt.Sub(now), time.Duration(0))
		b.refreshTmr = time.AfterFunc(delay, func() { b.refreshScheduled(gen) })
	}
}

func (b *Binding) scheduleValidLocked(gen uint64) bool {
	return b.scheduleGen == gen &&
		b.reg != nil &&
		!b.reg.stopped &&
		!b.removed
}

func (b *Binding) expireScheduled(gen uint64) {
	if b == nil || b.reg == nil {
		return
	}
	r := b.reg

	r.mu.Lock()
	defer r.mu.Unlock()

	if !b.scheduleValidLocked(gen) {
		return
	}

	b.expiryTmr = nil
	b.expireIfDueLocked(time.Now())
}

func (b *Binding) refreshScheduled(gen uint64) {
	if b == nil || b.reg == nil {
		return
	}

	r := b.reg
	r.mu.Lock()
	valid := b.scheduleValidLocked(gen) && !b.opts.ManualRefresh && b.refreshTmr != nil
	if valid {
		b.refreshTmr = nil
	}
	r.mu.Unlock()
	if !valid {
		return
	}

	// Timer-driven maintenance is independent of the caller context that
	// originally started or refreshed the registration.
	r.opts.Logger.DebugContext(r.lcCtx, "scheduled registration refresh due", slog.String("call_id", r.callID))
	_, _ = b.refresh(r.lcCtx, &gen)
}

// expireIfDueLocked expires only the active flag. Confirmation timestamps and
// exchange evidence remain visible after expiry. The caller holds b.reg.mu.
func (b *Binding) expireIfDueLocked(now time.Time) {
	if b.markExpiredLocked(now) && b.reg != nil {
		b.reg.commitSnapLocked(now)
	}
}

// markExpiredLocked lets settlement fold due sibling expiries into one commit.
func (b *Binding) markExpiredLocked(now time.Time) bool {
	if !b.snap.Active || b.snap.ExpiresAt.IsZero() || b.snap.ExpiresAt.After(now) {
		return false
	}

	b.snap.Active = false
	if b.reg != nil {
		b.reg.snapDirty = true
		b.reg.publishBindEvtLocked(EventKindExpired, b)
	}
	return true
}

func retryableBindRes(sts sip.ResponseStatus) bool {
	return sts.Equal(sip.ResponseStatusRequestTimeout) ||
		sts.Equal(sip.ResponseStatusServerInternalError) ||
		sts.Equal(sip.ResponseStatusBadGateway) ||
		sts.Equal(sip.ResponseStatusServiceUnavailable) ||
		sts.Equal(sip.ResponseStatusGatewayTimeout)
}

func resRetryAfter(res *sip.ResponseEnvelope) (time.Duration, bool) {
	if res == nil {
		return 0, false
	}
	vals := res.Headers().Get("Retry-After")
	if len(vals) != 1 {
		return 0, false
	}
	retryAfter, ok := vals[0].(*header.RetryAfter)
	if !ok || retryAfter == nil || !retryAfter.IsValid() || retryAfter.Delay <= 0 {
		return 0, false
	}
	return retryAfter.Delay, true
}

func retryableBindFailure(err error, res *sip.ResponseEnvelope, locCanceled bool) bool {
	if locCanceled || errclass.IsCanceled(err) ||
		errors.Is(err, transport.ErrTransportClosed) ||
		errors.Is(err, sip.ErrTransportManagerClosed) ||
		errors.Is(err, sip.ErrTransactionManagerClosed) ||
		errors.Is(err, sip.ErrElementClosed) {
		return false
	}
	if err != nil {
		switch {
		case errors.Is(err, transport.ErrNetworkClosed),
			errors.Is(err, syscall.ECONNREFUSED),
			errors.Is(err, syscall.ECONNRESET),
			errors.Is(err, syscall.EPIPE):
			return true
		default:
			return !errclass.IsClosed(err) &&
				(errclass.IsTemporary(err) || errclass.IsTimeout(err) || errclass.IsDeadline(err))
		}
	}
	return res != nil && retryableBindRes(res.Status())
}

// applyPositiveFailureLocked updates automatic positive maintenance after a
// committed failure. Explicit replacement/removal failures never use it. The
// caller holds b.reg.mu.
func (b *Binding) applyPositiveFailureLocked(
	now time.Time,
	err error,
	res *sip.ResponseEnvelope,
	locCanceled bool,
) {
	if locCanceled || errclass.IsCanceled(err) {
		return
	}

	retryable := !b.opts.ManualRefresh && retryableBindFailure(err, res, locCanceled)
	if retryable || !b.refreshAt.IsZero() {
		b.reg.snapDirty = true
	}

	b.retryPending = retryable
	if retryable {
		if b.recoveryDelay <= 0 {
			b.recoveryDelay = recoveryInitialDelay
		} else {
			b.recoveryDelay = min(2*b.recoveryDelay, recoveryMaxDelay)
		}

		wait := b.recoveryDelay
		if err == nil {
			if retryAfter, ok := resRetryAfter(res); ok {
				wait = max(wait, retryAfter)
			}
		}
		b.refreshAt = now.Add(wait)
	} else {
		b.refreshAt = time.Time{}
		b.recoveryDelay = 0
	}

	b.rescheduleLocked(now, b.refreshAt)
}

func confirmedRefreshDelay(ttl time.Duration, frac float64) time.Duration {
	return max(time.Nanosecond, time.Duration(float64(ttl)*frac))
}
