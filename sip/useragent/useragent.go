package useragent

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/shared"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
	"github.com/ghettovoice/gosip/sip/internal/registercore"
	"github.com/ghettovoice/gosip/sip/registration"
)

//nolint:unused // the ownership marker is consumed through interface assertion outside this package
type standaloneEndpoint = sip.StandaloneEndpoint

// UserAgent is a SIP user agent endpoint with one owned [sip.Element].
//
// The zero value is not usable: build a user agent with [New] and start its
// endpoint with [UserAgent.Start].
type UserAgent struct {
	//nolint:unused // the ownership marker is consumed through interface assertion outside this package
	standaloneEndpoint

	// aor is the immutable user-agent-owned copy of the construction
	// address of record.
	aor *sip.URI

	// opts is the normalized user-agent-owned copy of the construction
	// options.
	opts Options

	// derivedContact is set once when startup commits; opts.Contact stays immutable.
	derivedContact atomic.Pointer[sip.URI]

	// elm is the endpoint's private SIP element. Construction only creates
	// it; startup and component wiring remain lifecycle work.
	elm *sip.Element

	// mu serializes lifecycle transitions and the operation and inbound
	// registries: admission and the workers count commit inside the same
	// critical section as the seal, so a workers.Add can never race the
	// drain's Wait. closed commits the lifecycle end; ops tracks every
	// admitted operation's cancel and inbounds every admitted inbound
	// handle, whose release the seal snapshots for cleanup; drained is
	// the shared channel the first seal creates together with the single
	// waiter goroutine that closes it once the admitted workers finish.
	mu            sync.Mutex
	closed        bool
	regSealed     atomic.Bool // Blocks retained registration handles before manager cleanup.
	startupDone   chan struct{}
	cancelStartup context.CancelFunc
	started       bool
	restoreReady  dialogcore.SendReadiness
	ops           map[*operation]context.CancelFunc
	inviteOps     map[*InviteOperation]struct{}
	inbounds      map[inboundResponder]struct{}
	reInviteWorks map[reInviteWork]struct{}
	drained       chan struct{}
	workers       sync.WaitGroup

	shutdownOnce     sync.Once
	shutdownErr      error
	closeOnce        sync.Once
	closeErr         error
	pendingCloseOnce sync.Once
	pendingCloseErr  error

	// invites correlates CANCEL to an INVITE on the owned element. Entries drop
	// on transaction termination, not on the committed final, so a late
	// CANCEL still gets its own response. Re-INVITE correlation lives in
	// inReInviteWires instead.
	invites map[sip.ServerTransactionKey]*IncomingInvite
	// inReInviteWires retains server transactions for wire revocation and CANCEL
	// correlation, not graceful drain.
	inReInviteWires map[sip.ServerTransactionKey]*inReInviteWire
	// outReInviteWires retains managed client transactions for wire
	// revocation at close; entries retire on transaction termination.
	outReInviteWires map[*outReInviteWire]struct{}

	// regMng owns all registrations. Only dormant restores have a staged
	// startup capability. stagedMu independently guards exact-pointer staged
	// entries so Registration.Stop hooks never re-enter mu.
	regMng     *registration.Manager
	stagedMu   sync.Mutex
	stagedRegs map[*registration.Registration]registercore.Start

	// dlgMng is the user-agent-owned dialog registry consulted before the
	// agent's own standalone-method dispatch: inbound requests on the
	// owned endpoint are offered to it first, so a registered dialog keeps
	// answering in-dialog requests during the graceful drain that seals new
	// agent work. The manager is created by [New]; a zero-value agent has
	// none and intercepts nothing.
	dlgMng *dialog.Manager
	// dlgSubs holds the synchronous branch-setup subscriptions run by
	// [UserAgent.registerBranch] while the dialog's notification
	// delivery is held. Handlers bind and unbind through
	// [UserAgent.BindDialogHandler].
	dlgSubs shared.CallbackManager[DialogHandler]

	// sessReg is the agent's internal registry of live session
	// associations. Each attached session registers itself through
	// newSess and is retired by its own terminal transition,
	// independently of public termination callbacks.
	sessReg sessRegistry
}

// LogValue implements [slog.LogValuer] with the user agent's instance identity.
func (ua *UserAgent) LogValue() slog.Value {
	if ua == nil {
		return slog.Value{}
	}
	aor := ua.aor
	if aor != nil {
		if _, hasPassword := aor.User.Password(); hasPassword {
			masked := *aor
			masked.User = sip.MakeUserPasswordInfo(aor.User.Username(), "***")
			aor = &masked
		}
	}
	return slog.GroupValue(
		slog.String("ptr", fmt.Sprintf("%p", ua)),
		slog.Any("aor", aor),
	)
}

// isClosed reports whether the user agent's lifecycle is already sealed.
func (ua *UserAgent) isClosed() bool {
	ua.mu.Lock()
	defer ua.mu.Unlock()
	return ua.closed
}

// capabils advertises the methods the user agent is configured to
// handle: MESSAGE with an [Options.OnMessage] handler, OPTIONS with
// an [Options.OnOptions] handler or the enabled auto answer, INVITE
// with an [Options.OnInvite] handler, and BYE for the agent's managed
// dialogs. Option tags and MIME types are not claimed.
//
// The advertisement follows the immutable construction options, not the
// lifecycle state: a sealed user agent still reports its configuration,
// while an instance that never passed [New] advertises nothing — not
// even BYE, since it owns no dialog manager. Each call builds a fresh
// capability value, so mutating a returned slice never leaks into the
// next call.
func (ua *UserAgent) capabils() sip.ElementCapabilities {
	// aor is immutable after construction, so the never-initialized
	// guard is a plain read, not a lock-sensitive check.
	if ua.aor == nil {
		return sip.ElementCapabilities{}
	}

	var mtds []sip.RequestMethod
	if ua.opts.OnMessage != nil {
		mtds = append(mtds, sip.RequestMethodMessage)
	}
	if ua.opts.OnOptions != nil || !ua.opts.DisableOptionsAutoAnswer {
		mtds = append(mtds, sip.RequestMethodOptions)
	}
	if ua.opts.OnInvite != nil {
		mtds = append(mtds, sip.RequestMethodInvite)
	}
	mtds = append(mtds, sip.RequestMethodBye)
	return sip.ElementCapabilities{Methods: mtds}
}

// startOp admits an operation worker and registers it for the lifecycle
// drain. Admission, registration, and the workers count commit inside the
// seal's critical section, so a sealed — or never-initialized — user agent
// reports a classified [ErrClosed] instead of starting work. The releaser
// launches only after the lock is released and follows worker exit — after
// the completion callback finished — never the outcome publication or a
// waiter, so the drain also covers in-flight callbacks.
func (ua *UserAgent) startOp(
	ctx context.Context,
	opts OperationOptions,
	run func(context.Context) (*sip.ResponseEnvelope, error),
) (*operation, error) {
	ua.mu.Lock()
	if err := ua.admitEndpointLocked(); err != nil {
		ua.mu.Unlock()
		return nil, errors.Wrap(err)
	}
	op := launchOper(ctx, opts, run)
	ua.trackOpLocked(op)
	ua.mu.Unlock()
	return op, nil
}

// trackOpLocked registers an operation and starts its exit reaper.
// The caller holds ua.mu after admitting the operation.
func (ua *UserAgent) trackOpLocked(op *operation) {
	if ua.ops == nil {
		ua.ops = make(map[*operation]context.CancelFunc)
	}
	ua.ops[op] = op.cancel
	ua.workers.Go(func() {
		<-op.exited
		ua.mu.Lock()
		delete(ua.ops, op)
		ua.mu.Unlock()
	})
}

// inboundResponder is the retained inbound handle interface the
// lifecycle drain tracks: [IncomingMessage] for claimed standalone
// requests and [IncomingInvite] for owned initial INVITE exchanges. The
// natural release never touches the wire, while the graceful variant
// receives the drain's send context — a graceful shutdown may still
// have send budget for a best-effort final.
type inboundResponder interface {
	releaseInbound()
	releaseInboundGraceful(ctx context.Context)
}

// trackInbound admits an inbound handler invocation and registers in for
// the lifecycle drain inside the same seal critical section as the
// operation registry, so admission can never race the drain's Wait. The
// returned release is idempotent: it unregisters the handle, unbinds its
// transaction-termination observation, and cancels the inbound scope —
// never with a send context, since a natural release sends nothing. The
// workers slot belongs to the active handler call and is done by the
// caller when it returns — a retained handle never holds a worker.
func (ua *UserAgent) trackInbound(in inboundResponder) (release func(), admitted bool) {
	ua.mu.Lock()
	defer ua.mu.Unlock()

	if ua.closed || ua.aor == nil {
		return nil, false
	}
	if ua.inbounds == nil {
		ua.inbounds = make(map[inboundResponder]struct{})
	}
	ua.inbounds[in] = struct{}{}
	ua.workers.Add(1)
	return in.releaseInbound, true
}

// uaInviteWork is the lifecycle-drain snapshot built by the first seal:
// the shared drained signal and the stops of every admitted worker
// class — operation cancels, INVITE operation cancellations with the
// per-operation ends of their wire-cleanup windows, and inbound
// responder releases — together with the live session set a graceful
// drain asks to close and the agent-owned dialog manager the drain
// sweeps last.
type uaInviteWork struct {
	drained  chan struct{}
	stops    []func(context.Context)
	wireEnds []func()
	sessions []*Session
	mng      *dialog.Manager
}

// endWire ends every operation's retained wire-cleanup window. The
// forced path — Close or an expired drain budget — runs it so no
// pending CANCEL eligibility wait fires after the seal and no queued
// event can still open a graceful BYE exchange.
func (w uaInviteWork) endWire() {
	for _, end := range w.wireEnds {
		end()
	}
}

// snapshotInviteWork commits the lifecycle end under mu and returns the
// drain snapshot the caller runs outside the lock. The first seal —
// Shutdown's or Close's — creates drained and its single waiter
// goroutine; later seals reuse them, so repeated Shutdown calls never
// spawn a waiter per call. The snapshot is the drain point of every
// worker class: operation cancels join it here, inbound-handle releases
// join it from the inbound registry, and the INVITE operations'
// cancellations and wire-cleanup ends join it from the INVITE registry,
// so a retained responder's registration and transaction unbind, an
// in-flight fork's eligible CANCEL, and the live session set are all
// captured while admission is sealed. Each stop takes the caller's send
// context: a graceful shutdown still has send budget, while the forced
// path passes nil — and ends the wire-cleanup window before the
// cancellation commit, so no CANCEL can fire after the seal.
func (ua *UserAgent) snapshotInviteWork() uaInviteWork {
	ua.mu.Lock()
	// Defers run in reverse: release mu before registration stop logs can
	// reenter lookup, but finish closing the manager before drain begins.
	if manager := ua.regMng; manager != nil {
		defer func() { _ = manager.Close() }()
	}
	defer ua.mu.Unlock()

	ua.regSealed.Store(true)
	ua.closed = true
	_ = ua.takeStagedRegs()
	if ua.drained == nil {
		ua.drained = make(chan struct{})
		go func() {
			ua.workers.Wait()
			close(ua.drained)
		}()
	}
	work := uaInviteWork{
		drained:  ua.drained,
		sessions: ua.sessReg.snapshot(),
		mng:      ua.dlgMng,
	}
	for _, cancel := range ua.ops {
		work.stops = append(work.stops, func(context.Context) { cancel() })
	}
	for op := range ua.inviteOps {
		work.wireEnds = append(work.wireEnds, op.endWire)
		work.stops = append(work.stops, func(ctx context.Context) {
			if ctx == nil {
				// The forced path ends the wire-cleanup window first:
				// a pending CANCEL eligibility wait must never fire
				// after the agent was closed, and cleanup admission
				// turns local before the send contexts end.
				op.endWire()
			}
			op.cancel()
		})
	}
	for in := range ua.inbounds {
		work.stops = append(work.stops, in.releaseInboundGraceful)
	}
	for exchange := range ua.reInviteWorks {
		work.stops = append(work.stops, exchange.stopReInvite)
		work.wireEnds = append(work.wireEnds, exchange.endReInviteWire)
	}
	work.wireEnds = append(work.wireEnds, ua.endReInviteTxs)
	return work
}

// Shutdown gracefully shuts the user agent endpoint down. It seals new UA
// work, drains admitted operations, responders, dialogs, and sessions within
// the graceful budget, then shuts down the owned Element and its components
// and transports. The final Element close has no hard context deadline.
//
// Shutdown must not be called synchronously from any callback it may drain,
// including Element runtime-error, unhandled-request, operation-completion,
// and negotiator callbacks: doing so can wait on the caller's own callback.
// Use a separate goroutine or return from the callback first.
func (ua *UserAgent) Shutdown(ctx context.Context) error {
	// A caller without a deadline still bounds the whole graceful drain
	// by the default Timer L budget — the upper bound of an unopened
	// acknowledgment gate or a retained observation window.
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, sip.TimingConfig{}.TimeL())
		defer cancel()
	}

	var ran, forced bool
	ua.shutdownOnce.Do(func() {
		ran = true
		drainForced, drainErr := ua.drainUA(ctx)
		forced = drainForced
		ua.stopStartup()
		var regErr error
		if ua.regMng != nil {
			regErr = ua.regMng.Shutdown(ctx)
		}
		if ua.elm == nil {
			ua.shutdownErr = errors.Join(drainErr, regErr)
			return
		}
		ua.shutdownErr = errors.Join(drainErr, regErr, ua.elm.Shutdown(ctx), ua.closePending())
	})
	if ran && ua.elm != nil {
		ua.opts.Logger.InfoContext(ctx, "user agent shutdown completed",
			slog.Bool("forced", forced),
			slog.Bool("failed", ua.shutdownErr != nil),
		)
	}
	return errors.Wrap(ua.shutdownErr)
}

// drainUA seals and drains only user-agent work; endpoint teardown remains
// the public lifecycle's responsibility. It reports whether the UA drain
// switched to forced cleanup.
func (ua *UserAgent) drainUA(ctx context.Context) (forced bool, err error) {
	defer ua.sessReg.snaps.Retire()
	work := ua.snapshotInviteWork()
	defer ua.endReInviteTxs() //nolint:contextcheck // wire revocation is lifecycle cleanup independent of the drain ctx
	for _, stop := range work.stops {
		stop(ctx)
	}
	// Admitted sessions close through the shared dialog path in parallel
	// with the worker drain: each call joins the dialog's single bounded
	// BYE exchange while the owned manager keeps ingress and registration
	// available for already-admitted cleanup.
	var sessWG sync.WaitGroup
	for _, s := range work.sessions {
		sessWG.Go(func() { _ = s.Terminate(ctx, nil) })
	}

	select {
	case <-work.drained:
	case <-ctx.Done():
		// The budget ended before the admitted work settled: the drain
		// turns forced — wire-cleanup windows end and the owned
		// manager's remaining entries finish locally, without SIP.
		work.endWire()
		if work.mng != nil {
			_ = work.mng.Close()
		}
		return true, errors.Wrap(ctx.Err())
	}

	// Every admitted worker exited — the INVITE operations' observers,
	// held for late-2xx ACK/BYE, and their local finish of un-ACKed
	// branches included — so the owned manager's graceful sweep under
	// the drain's remaining budget closes only what is still live.
	if work.mng != nil {
		_ = work.mng.Shutdown(ctx)
		if ctx.Err() != nil {
			// The budget ended inside the manager sweep: its drain's
			// own deadline path force-finishes the stragglers, and the
			// synchronous forced close settles any entry that drain
			// goroutine still holds. The drain itself completed — every
			// owned dialog is finished locally — so only the worker
			// wait's expiry reports the caller's context error; a
			// settled forced drain is a completed shutdown.
			_ = work.mng.Close()
			forced = true
		}
	}
	// The settled drain implies the session closes resolved: their
	// dialogs committed under the manager sweep or earlier.
	sessWG.Wait()
	return forced, nil
}

// Close forcefully seals the user agent endpoint. It cancels admitted UA
// work without initiating a new BYE, terminates managed re-INVITE replay,
// finishes the owned dialog manager locally, then closes the owned Element
// and all owned components and transports. Element transaction cleanup may
// still make its documented best-effort protocol cancellations.
//
// Close must not be called synchronously from any callback it may drain,
// including Element runtime-error, unhandled-request, operation-completion,
// and negotiator callbacks: doing so can wait on the caller's own callback.
// Use a separate goroutine or return from the callback first.
func (ua *UserAgent) Close() error {
	ua.closeOnce.Do(func() {
		ua.forceUA()
		ua.stopStartup()
		if ua.elm != nil {
			ua.closeErr = errors.Join(ua.elm.Close(), ua.closePending())
		}
	})
	return errors.Wrap(ua.closeErr)
}

// forceUA is the non-graceful UA-only cleanup: it never waits for workers
// and never initiates a new BYE.
func (ua *UserAgent) forceUA() {
	defer ua.sessReg.snaps.Retire()
	work := ua.snapshotInviteWork()
	for _, stop := range work.stops {
		stop(nil)
	}
	ua.endReInviteTxs()
	if work.mng != nil {
		_ = work.mng.Close()
	}
}
