package useragent

import (
	"context"
	"sync"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/shared"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
)

// UserAgent is a SIP user agent component for an [sip.Element].
//
// The zero value is not usable: build a user agent with [New] and bind it
// to an element with [sip.Element.UseComponent].
type UserAgent struct {
	// opts is the normalized user-agent-owned copy of the construction
	// options.
	opts Options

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
	ops           map[*operation]context.CancelFunc
	inviteOps     map[*InviteOperation]struct{}
	inbounds      map[inboundResponder]struct{}
	reInviteWorks map[reInviteWork]struct{}
	drained       chan struct{}
	workers       sync.WaitGroup

	// invites retains CANCEL correlation ownership, keyed by the
	// receiving element and INVITE server transaction key. Entries drop
	// on transaction termination, not on the committed final, so a late
	// CANCEL still gets its own response. Re-INVITE correlation lives in
	// inboundReInviteWires instead.
	invites map[inviteTxKey]*IncomingInvite
	// inboundReInviteWires retains server transactions for wire revocation and CANCEL
	// correlation, not graceful drain.
	inboundReInviteWires map[inviteTxKey]*inboundReInviteWire
	// outboundReInviteWires retains managed client transactions for wire
	// revocation at close; entries retire on transaction termination.
	outboundReInviteWires map[*outboundReInviteWire]struct{}

	// dlgMng is the user-agent-owned dialog registry consulted
	// before the agent's own inbound claims: a constructed agent routes
	// every inbound request through it first, so a registered dialog
	// keeps answering in-dialog requests on any element the agent is
	// mounted on — including during the graceful drain that seals new
	// agent work. The manager is created by [New]; a zero-value agent
	// has none and intercepts nothing.
	dlgMng *dialog.Manager
	// dlgSubs holds the synchronous branch-setup subscriptions run by
	// [UserAgent.registerBranch] while the dialog's notification
	// delivery is held. Handlers bind and unbind through
	// [UserAgent.BindDialogHandler].
	dlgSubs shared.CallbackManager[func(context.Context, *dialog.Dialog)]

	// sessReg is the agent's internal registry of live session
	// associations. Each attached session registers itself through
	// newSess and is retired by its own terminal transition,
	// independently of public termination callbacks.
	sessReg sessRegistry
}

// isClosed reports whether the user agent's lifecycle is already sealed.
func (ua *UserAgent) isClosed() bool {
	ua.mu.Lock()
	defer ua.mu.Unlock()
	return ua.closed
}

// Capabilities advertises the methods the user agent is configured to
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
func (ua *UserAgent) Capabilities() sip.ElementCapabilities {
	// opts is immutable after construction, so the never-initialized
	// guard is a plain read, not a lock-sensitive check.
	if ua.opts.AOR == nil {
		return sip.ElementCapabilities{}
	}

	var methods []sip.RequestMethod
	if ua.opts.OnMessage != nil {
		methods = append(methods, sip.RequestMethodMessage)
	}
	if ua.opts.OnOptions != nil || !ua.opts.DisableOptionsAutoAnswer {
		methods = append(methods, sip.RequestMethodOptions)
	}
	if ua.opts.OnInvite != nil {
		methods = append(methods, sip.RequestMethodInvite)
	}
	methods = append(methods, sip.RequestMethodBye)
	return sip.ElementCapabilities{Methods: methods}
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
	if ua.closed || ua.opts.AOR == nil {
		ua.mu.Unlock()
		return nil, errors.Wrap(NewClosedError())
	}
	if ua.ops == nil {
		ua.ops = make(map[*operation]context.CancelFunc)
	}
	op := newOper(ctx, opts, run)
	ua.ops[op] = op.cancel
	ua.workers.Add(1)
	ua.mu.Unlock()

	go func() {
		<-op.exited
		ua.mu.Lock()
		delete(ua.ops, op)
		ua.mu.Unlock()
		ua.workers.Done()
	}()

	return op, nil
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

	if ua.closed || ua.opts.AOR == nil {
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
	defer ua.mu.Unlock()

	ua.closed = true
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
	work.wireEnds = append(work.wireEnds, ua.endReInviteTransactions)
	return work
}

// Shutdown gracefully shuts the user agent down.
//
// It is the optional element component shutdown hook: the owning element
// invokes it before component and transport closure, and the lifecycle is
// instance-wide — a user agent registered on several elements has one
// shutdown that seals admission on every element. Shutdown seals the
// lifecycle first, cancels every admitted operation — the eligible
// CANCEL of a pending outgoing INVITE included — and releases inbound
// responders, whose pending exchanges answer one best-effort final
// through the existing final-decision gate. It then asks every admitted
// session to close through the shared dialog path in parallel — while
// the agent-owned manager keeps routing and admitting already-admitted
// exchange cleanup — and drains the in-flight handler and operation
// workers, completion callbacks and the INVITE operations' retained
// response observers included, so a late successful fork is still ACKed
// and torn down and un-ACKed branches are finished locally before the
// owned manager's own graceful sweep runs under the same budget. A
// caller without a deadline still bounds the whole drain by the default
// SIP Timer L. A budget expiring before the admitted workers settle
// reports the caller's context error; a budget expiring inside the
// manager sweep turns the drain forced — wire-cleanup windows end and
// the remaining owned dialogs finish locally, without new SIP — and
// the call reports the settled result.
//
// Repeated and concurrent calls share the first seal's drained channel.
// The component registration itself belongs to the caller: it is
// detached by the unbind returned from [sip.Element.UseComponent], never
// by Shutdown, and the borrowed elements and separately mounted
// managers are never closed.
//
// No callback runs under the lifecycle lock. Shutdown must not be called
// synchronously from an initial INVITE or MESSAGE handler, an operation
// callback, or a synchronous INVITE negotiator call it is draining: it
// would wait for itself. The drain does not wait for OnReInvite handlers.
// [UserAgent.Close] remains safe from any of them.
func (ua *UserAgent) Shutdown(ctx context.Context) error {
	if ctx == nil {
		//nolint:contextcheck // a nil caller context gets the independent background drain
		ctx = context.Background()
	}
	// A caller without a deadline still bounds the whole graceful drain
	// by the default Timer L budget — the upper bound of an unopened
	// acknowledgment gate or a retained observation window.
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, sip.TimingConfig{}.TimeL())
		defer cancel()
	}

	work := ua.snapshotInviteWork()
	defer ua.endReInviteTransactions()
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
		return errors.Wrap(ctx.Err())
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
		}
	}
	// The settled drain implies the session closes resolved: their
	// dialogs committed under the manager sweep or earlier.
	sessWG.Wait()
	return nil
}

// Close seals the user agent's lifecycle. It is the component close hook
// of the owning element and idempotent: repeated and concurrent calls
// share the first call's effect. Unlike [UserAgent.Shutdown], Close is
// the non-graceful seal: it cancels every admitted operation, releases
// inbound responders — never with a best-effort final — and finishes the
// agent-owned manager's dialogs locally, so no new final response, no
// CANCEL after a late provisional, and no new BYE ever leaves. It does
// not wait for the workers to exit. Close does revoke the re-INVITE
// transactions the agent itself manages — inbound replay wires and
// outbound exchanges are terminated — but transaction lifetimes
// otherwise belong to the elements; Close never closes those elements,
// separately mounted managers, or the registration unbind the
// application holds.
func (ua *UserAgent) Close() error {
	work := ua.snapshotInviteWork()
	for _, stop := range work.stops {
		stop(nil)
	}
	ua.endReInviteTransactions()
	if work.mng != nil {
		_ = work.mng.Close()
	}
	return nil
}
