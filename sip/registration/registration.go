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

// Registration manages client bindings. Construction copies its configuration
// and sends nothing. The registration borrows, but does not close, its sender.
type Registration struct {
	snd       StatefulRequestSender
	aor       *sip.URI
	registrar *sip.URI
	opts      Options
	managed   registercore.StartReceiver
	restored  bool
	policy    RestorePolicy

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
	snapSubs       []*snapSubscription

	lastSnap  Snapshot
	snapErr   error
	snapDirty bool
	hadGrant  bool
	retired   []SavedBinding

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
	regOpts := util.LastSliceElem(opts, Options{})
	return errors.Wrap2(newReg(snd, aor, contact, registrar, regOpts, regOpts.Binding, nil))
}

func newReg(
	snd StatefulRequestSender,
	aor, contact, registrar *sip.URI,
	o Options,
	first BindingOptions,
	snap *Snapshot,
) (*Registration, error) {
	if snd == nil {
		return nil, errors.Wrap(newInvalidRegErr("nil request sender"))
	}
	if contact == nil {
		return nil, errors.Wrap(newInvalidRegErr("missing or invalid Contact URI"))
	}

	if err := registercore.ValidateURIs(aor, contact, registrar); err != nil {
		return nil, errors.Wrap(err)
	}

	if err := validateOpts(o); err != nil {
		return nil, errors.Wrap(err)
	}

	o = cloneOpts(o)
	normalizeOpts(&o)
	normalizeBindOpts(&first)

	var callID, tag string
	var cseq uint
	if snap == nil {
		callID, tag = sip.GenerateCallID(0, "registration"), sip.GenerateTag(0)
	} else {
		callID, tag, cseq = snap.CallID, snap.LocalTag, snap.CSeq
	}

	lcCtx, cncLC := context.WithCancel(context.Background())
	reg := &Registration{
		snd:       snd,
		aor:       cloneRegURI(aor),
		registrar: cloneRegURI(registrar),
		opts:      o,
		callID:    callID,
		locTag:    tag,
		cseq:      cseq,
		lcCtx:     lcCtx,
		cancelLC:  cncLC,
	}
	reg.opts.Logger = reg.opts.Logger.With(slog.Any("registration", reg))

	initial := &Binding{
		reg:  reg,
		opts: first,
		snap: BindingSnapshot{
			Contact: cloneRegURI(contact),
		},
	}
	reg.binds = []*Binding{initial}

	if r, ok := snd.(registercore.StartReceiver); ok {
		reg.managed = r
		r.SetStart(reg.startManaged)
	}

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

// admissionClosedLocked also observes the endpoint seal while the manager
// still owes this registration its local sealLocked cleanup.
func (r *Registration) admissionClosedLocked() bool {
	return r.stopped || (r.managed != nil && r.managed.RegistrationClosed())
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
	for _, sub := range r.snapSubs {
		sub.clearLocked()
	}
	r.snapSubs = nil

	// A dormant restore has historical grants but no local activity to log.
	if confirmed && r.state != startupStateIdle {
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
	var receiver registercore.StartReceiver
	if cancel != nil {
		receiver = r.managed
	}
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

	if receiver != nil {
		receiver.RegistrationStopped()
	}
}

// Start admits standalone startup once without waiting for SIP. Fresh
// registrations send an initial REGISTER asynchronously; restored ones
// resume maintenance. Subscribe with BindEventHandler before Start to
// observe outcomes. Cancellation before admission leaves startup retryable;
// after admission only Stop ends the registration lifecycle.
func (r *Registration) Start(ctx context.Context) error {
	done, err := r.admitStart(ctx, false)
	if err != nil {
		return errors.Wrap(err)
	}

	if done != nil {
		go func() {
			_, _ = r.runInitial(r.lcCtx, done)
		}()
	}

	return nil
}

func (r *Registration) startManaged(ctx context.Context) (*sip.ResponseEnvelope, error) {
	done, err := r.admitStart(ctx, true)
	if err != nil || done == nil {
		return nil, errors.Wrap(err)
	}
	return errors.Wrap2(r.runInitial(ctx, done))
}

func (r *Registration) admitStart(ctx context.Context, managed bool) (chan struct{}, error) {
	if r == nil || r.snd == nil {
		return nil, errors.Wrap(newInvalidRegErr("uninitialized registration"))
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.admissionClosedLocked() {
		return nil, errors.Wrap(newRegClosedErr())
	}
	if r.managed != nil && !managed {
		return nil, errors.Wrap(newRegConflictErr("managed registration"))
	}
	if r.state != startupStateIdle {
		return nil, errors.Wrap(newRegConflictErr("registration already started"))
	}

	// Fresh managed operations own cancellation through settlement, including
	// a cancellation that wins before their worker is scheduled.
	if !managed || r.restored {
		if err := ctxErr(ctx); err != nil {
			return nil, errors.Wrap(err)
		}
	}

	if r.restored {
		r.state = startupStateSettled
		r.resumeLocked()
		return nil, nil //nolint:nilnil // Restored admission succeeds without an initial exchange lease.
	}

	r.state = startupStateRunning
	r.exchangeDone = make(chan struct{})
	return r.exchangeDone, nil
}

func (r *Registration) runInitial(ctx context.Context, done chan struct{}) (*sip.ResponseEnvelope, error) {
	initialBnd := r.binds[0]
	initialCnt := cloneRegURI(initialBnd.snap.Contact)
	initialTTL := initialBnd.opts.TTL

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

		r.finishExchange(done, errors.Wrap(err))
		r.logBindingResult(ctx, res, cerr)
		return res, errors.Wrap(&startupCanceledError{error: errors.Prefix(ErrStartupCanceled, cerr), reg: r})
	}

	if r.stopped {
		r.mu.Unlock()
		r.finishExchange(done, errors.Wrap(err))
		closedErr := newRegClosedErr()
		r.logBindingResult(ctx, res, closedErr)
		return res, errors.Wrap(closedErr)
	}

	r.state = startupStateSettled
	commitErr := r.commitBindLocked(initialBnd, sent, res, errors.Wrap(err), observedAt, nil, false, false)
	r.mu.Unlock()

	r.finishExchange(done, errors.Wrap(err))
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
