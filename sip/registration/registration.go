package registration

import (
	"cmp"
	"context"
	"log/slog"
	"sync"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/util"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/internal/registercore"
)

type startupState uint8

const (
	startupStateIdle startupState = iota
	startupStateRunning
	startupStateSettled
)

// StatefulRequestSender runs the client transactions used by a registration.
// [*sip.Element] implements this interface.
type StatefulRequestSender interface {
	// SendRequestStateful sends req and returns the client transaction whose
	// final response registration should process. A nil error requires a
	// non-nil transaction with a final response available from LastResponse.
	// When set, the last options value's BeforeAttempt must be called before
	// creating or sending each candidate transaction. A false result skips
	// that candidate. This lets registration prevent new attempts after Stop.
	SendRequestStateful(
		ctx context.Context,
		req *sip.RequestEnvelope,
		opts ...sip.SendRequestStatefulOptions,
	) (sip.ClientTransaction, error)
}

// Registration is a standalone client registration owned by its caller.
//
// Construction copies its configuration and sends nothing. Start runs the
// initial REGISTER exchange at most once. The registration borrows, but does
// not close, the sender passed to [New].
type Registration struct {
	snd       StatefulRequestSender
	aor       *sip.URI
	registrar *sip.URI
	opts      Options

	mu      sync.Mutex
	owner   *Manager
	state   startupState
	callID  string
	locTag  string
	stopped bool
	binds   []*Binding
	cseq    uint

	exchangeDone   chan struct{}
	intervalFloors []regIntervalFloor
	subs           []*evtSubscription

	lcCtx    context.Context //nolint:containedctx // registration-owned cancellation signal for maintenance and exchanges
	cancelLC context.CancelFunc
}

// New constructs a registration without sending network traffic.
//
// The aor, contact, and registrar URIs are all required and must be valid
// SIP/SIPS URIs; the registrar must not carry userinfo, and the initial
// contact cannot carry SIP Outbound parameters. The sender must be a usable
// stateful request sender. A nil interface is rejected.
//
// Options are optional, and the last whole value wins. The configuration is
// validated and copied; later caller mutation does not affect the
// registration. A zero-value registration is not valid for use.
func New(snd StatefulRequestSender, aor, contact, registrar *sip.URI, opts ...Options) (*Registration, error) {
	if snd == nil {
		return nil, errors.Wrap(newInvalidRegErr("nil request sender"))
	}
	if contact == nil {
		return nil, errors.Wrap(newInvalidRegErr("missing or invalid Contact URI"))
	}

	if err := registercore.ValidateURIs(aor, contact, registrar); err != nil {
		return nil, errors.Wrap(err)
	}

	regOpts := util.LastSliceElem(opts, Options{})
	if err := validateOpts(regOpts); err != nil {
		return nil, errors.Wrap(err)
	}
	regOpts = cloneOpts(regOpts)
	normalizeOpts(&regOpts)

	lcCtx, cncLC := context.WithCancel(context.Background())
	reg := &Registration{
		snd:       snd,
		aor:       cloneRegURI(aor),
		registrar: cloneRegURI(registrar),
		opts:      regOpts,
		callID:    sip.GenerateCallID(0, "registration"),
		locTag:    sip.GenerateTag(0),
		lcCtx:     lcCtx,
		cancelLC:  cncLC,
	}
	reg.opts.Logger = reg.opts.Logger.With(slog.Any("registration", reg))
	initial := &Binding{
		reg:  reg,
		opts: regOpts.Binding,
		snap: BindingSnapshot{
			Contact: cloneRegURI(contact),
		},
	}
	reg.binds = []*Binding{initial}
	return reg, nil
}

func cloneRes(res *sip.ResponseEnvelope) *sip.ResponseEnvelope {
	if res == nil {
		return nil
	}
	return res.Clone().(*sip.ResponseEnvelope) //nolint:forcetypeassert // Clone preserves the concrete envelope type
}

func ctxErr(ctx context.Context) error {
	err := ctx.Err()
	if err == nil {
		return nil
	}
	cause := context.Cause(ctx)
	if cause != nil && !errors.Is(cause, err) {
		return errors.JoinWrap(err, cause)
	}
	return errors.Wrap(err)
}

func (r *Registration) LogValue() slog.Value {
	if r == nil {
		return slog.Value{}
	}
	aor := r.aor
	if aor != nil {
		if _, hasPassword := aor.User.Password(); hasPassword {
			masked := *aor
			masked.User = sip.MakeUserPasswordInfo(aor.User.Username(), "***")
			aor = &masked
		}
	}
	return slog.GroupValue(
		slog.String("aor", aor.String()),
		slog.String("registrar", r.registrar.String()),
	)
}

func (r *Registration) logBindingResult(ctx context.Context, res *sip.ResponseEnvelope, err error) {
	var status sip.ResponseStatus
	if res != nil {
		status = res.Status()
	}
	outcome := "confirmed"
	switch {
	case errors.Is(err, ErrUnconfirmed):
		outcome = "unconfirmed"
	case errors.Is(err, context.Canceled):
		outcome = "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		outcome = "timeout"
	case err != nil || res == nil:
		outcome = "failed"
	case !status.IsSuccessful():
		outcome = "rejected"
	}
	r.opts.Logger.DebugContext(ctx, "registration binding exchange completed",
		slog.String("call_id", r.callID),
		slog.String("outcome", outcome),
		slog.Int("status_code", int(status)),
	)
}

// sealLocked stops local admission and maintenance without waiting for I/O.
// Callers hold r.mu while sealing and invoke the returned hook outside all
// registration and manager locks.
func (r *Registration) sealLocked() context.CancelFunc {
	if r.stopped {
		return nil
	}
	r.stopped = true
	confirmed := false
	for _, b := range r.binds {
		confirmed = confirmed || !b.snap.ConfirmedAt.IsZero()
		b.stopScheduleLocked()
	}
	r.clearSubscriptLocked()
	if confirmed {
		return func() {
			r.cancelLC()
			r.opts.Logger.InfoContext(r.lcCtx, "registration stopped", slog.String("call_id", r.callID))
		}
	}
	return r.cancelLC
}

// Stop locally seals the registration without sending deregistration.
//
// Stop is idempotent and never waits for exchange I/O or application
// callbacks. The last committed binding state remains visible through
// snapshots until its expiration. A tracked idle registration is retired from
// its manager immediately; a registration with an exchange in flight is
// retired when that exchange lease settles.
func (r *Registration) Stop() {
	if r == nil || r.snd == nil {
		return
	}

	r.mu.Lock()
	cancel := r.sealLocked()
	var owner *Manager
	if r.exchangeDone == nil {
		owner = r.owner
	}
	r.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if owner != nil {
		owner.removeReg(r)
	}
}

// Start runs the initial REGISTER exchange once.
//
// An ordinary final SIP response, including a rejection, is returned with a
// nil error. Cancellation before the exchange outcome commits stops the
// registration locally and returns [ErrStartupCanceled] while preserving the
// caller's context cause. A second Start is a conflict whether the first
// exchange is still running or already settled.
func (r *Registration) Start(ctx context.Context) (*sip.ResponseEnvelope, error) {
	if r == nil || r.snd == nil {
		return nil, errors.Wrap(newInvalidRegErr("uninitialized registration"))
	}

	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return nil, errors.Wrap(newRegClosedErr())
	}
	if r.state != startupStateIdle {
		r.mu.Unlock()
		return nil, errors.Wrap(newRegConflictErr("initial exchange already started"))
	}
	r.state = startupStateRunning
	exchangeDone := make(chan struct{})
	r.exchangeDone = exchangeDone
	initialBnd := r.binds[0]
	initialCnt := cloneRegURI(initialBnd.snap.Contact)
	initialTTL := initialBnd.opts.TTL
	r.mu.Unlock()

	initial := []contactChange{{
		cnt: initialCnt,
		ttl: initialTTL,
	}}
	sent, res, err := r.exchange(ctx, initialBnd, initial)
	observedAt := resObservedAt(res)

	r.mu.Lock()
	if ctx.Err() != nil {
		cerr := ctxErr(ctx)
		r.state = startupStateSettled
		cancel := r.sealLocked()
		r.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		r.finishExchange(exchangeDone, errors.Wrap(err))
		r.logBindingResult(ctx, res, cerr)
		return res, errors.Wrap(&startupCanceledError{error: errors.Prefix(ErrStartupCanceled, cerr), reg: r})
	}
	if r.stopped {
		r.mu.Unlock()
		r.finishExchange(exchangeDone, errors.Wrap(err))
		closedErr := newRegClosedErr()
		r.logBindingResult(ctx, res, closedErr)
		return res, errors.Wrap(closedErr)
	}
	r.state = startupStateSettled
	commitErr := r.commitBindLocked(initialBnd, sent, res, errors.Wrap(err), observedAt, nil, false, false)
	r.mu.Unlock()
	r.finishExchange(exchangeDone, errors.Wrap(err))
	if err == nil && commitErr == nil && res != nil && res.Status().IsSuccessful() {
		r.opts.Logger.InfoContext(ctx, "registration confirmed", slog.String("call_id", r.callID))
	} else {
		r.logBindingResult(ctx, res, cmp.Or(err, commitErr))
	}
	if err != nil {
		return res, errors.Wrap(err)
	}
	return res, errors.Wrap(commitErr)
}
