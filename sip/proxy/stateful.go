package proxy

import (
	"context"
	"iter"
	"log/slog"
	"maps"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/util"
	"github.com/ghettovoice/gosip/pkg/log"
	"github.com/ghettovoice/gosip/sip"
)

// txOwnerCtxKey is the private context key carrying the transaction
// ownership token. The token marks transactions created by this proxy: it is
// installed into the admission context before the transaction factory runs so
// [Proxy.HandleClientTransaction] and [Proxy.HandleServerTransaction] can
// claim the admitted transaction before Start. It is unforgeable outside this
// package; envelope metadata such as the recorded [Metadata] is
// application-controlled and never proves ownership.
type txOwnerCtxKey struct{}

// txOwner is the private ownership token for a proxy-created
// transaction. A server-side token (srv) claims the upstream transaction of a
// request coordinator; a client-side token additionally carries the target ID
// and attempt generation of the runner the transaction belongs to, so
// callbacks can be correlated independently of the transaction key. The
// token also collects the pending client-transaction admissions created
// under it — at most two per send, when the pre-wire size switch retries on
// a reliable transport — so the runner can commit exactly one of them once
// the outer send result is known.
type txOwner struct {
	req   *Request
	tgtID string
	gen   uint64
	srv   bool
	adms  []*admission
}

// ctxWithTxOwner returns a context carrying the ownership token.
func ctxWithTxOwner(ctx context.Context, owner *txOwner) context.Context {
	return context.WithValue(ctx, txOwnerCtxKey{}, owner)
}

// txOwnerFromCtx returns the ownership token carried by ctx.
func txOwnerFromCtx(ctx context.Context) (*txOwner, bool) {
	owner, ok := ctx.Value(txOwnerCtxKey{}).(*txOwner)
	return owner, ok && owner != nil
}

// workEvtKind identifies one unit of coordinator work.
type workEvtKind uint8

const (
	// workEvtKindSchedule runs target selection: the current selection snapshot is
	// computed under the coordinator guard and the selection hook runs as an
	// outside effect feeding evtSelection back through the queue.
	workEvtKindSchedule workEvtKind = iota + 1
	// workEvtKindSelection applies a validated selection result.
	workEvtKindSelection
	// workEvtKindAttErr reports a failed initial send of one attempt
	// generation.
	workEvtKindAttErr
	// workEvtKindClnRes carries a detached downstream response copy.
	workEvtKindClnRes
	// workEvtKindClnState carries a client transaction state transition.
	workEvtKindClnState
	// workEvtKindClnErr carries a client transaction error report.
	workEvtKindClnErr
	// workEvtKindSrvState carries a server transaction state transition.
	workEvtKindSrvState
	// workEvtKindSrvErr carries a server transaction error report.
	workEvtKindSrvErr
	// workEvtKindFinRes signals that the committed final response is
	// ready for the forwarding decision.
	workEvtKindFinRes
	// workEvtKindFinSelection applies a custom final-response resolver result.
	workEvtKindFinSelection
	// workEvtKindSrvSend carries the actual wire result of a proxy-initiated
	// upstream response send, correlated by the one-shot send token.
	workEvtKindSrvSend
	// workEvtKindCancel records an accepted upstream CANCEL on the request:
	// cancellation intent is installed, scheduling closes, and every
	// eligible pending attempt is cancelled through the deferred builder.
	workEvtKindCancel
	// workEvtKindTmrC carries the expiry of one attempt generation's armed
	// Timer C deadline.
	workEvtKindTmrC
	// workEvtKindStart queues the activation resume of a dormant restored
	// request: preserved deadlines re-arm, live targets rebuild their lazy
	// address runners, deferred retry and cancellation work resumes, and
	// scheduling continues from the restored progress.
	workEvtKindStart
)

// workEvent is one detached unit of coordinator work. Transaction
// callbacks only copy data into an event and enqueue it; all payloads are
// owned copies, never live protocol objects shared with a transaction.
type workEvent struct {
	kind  workEvtKind
	tgtID string
	attID string
	// relID carries the related child identity of an accepted CANCEL —
	// the child's own claim identity — so the downstream CANCELs the
	// cancellation spawns share its attribution.
	relID  string
	gen    uint64
	key    sip.ClientTransactionKey
	ids    []string
	res    *sip.ResponseEnvelope
	err    error
	from   sip.TransactionState
	to     sip.TransactionState
	finIdx int
	// resolution belongs to the final-response decision, not admission gen.
	resolution uint64
}

// effect is one transport/transaction or application effect computed by
// the drain under the coordinator guard and executed outside it.
type effect func(ctx context.Context)

// attempt records one committed downstream client transaction together
// with the admission generation it was created for. Correlation by admission
// generation plus key prevents events from a replaced or failed physical
// transaction from being attributed to its successor. Once the attempt
// produced its decision — a settle or a failover advance — settled events
// only release the attempt record without changing target state again.
type attempt struct {
	tgtID string
	attID string
	gen   uint64
	tx    sip.ClientTransaction
	// reqCopy is the owned attempt request copy adopted at restore: the
	// live path always clones the transaction's own request, while a
	// restored attempt keeps the checkpoint's request so its rebuilt
	// forward stamp survives into later snapshots.
	reqCopy *sip.RequestEnvelope
	addr    sip.ResolvedAddr
	lastErr error
	sawRes  bool
	settled bool

	// cancelled records that a downstream CANCEL was already initiated for
	// this attempt — immediately for a transaction able to carry one, or
	// deferred to its first provisional response — so a repeated
	// cancellation pass never emits a second one.
	cancelled bool

	// sendSettled and sendOK record the already committed observation of
	// the attempt's initial send, and sendErrCls its failure
	// classification. A committed attempt record implies a successful send
	// observation — a failed initial send discards its admission and
	// leaves no record — so a live attempt only ever carries (true, true,
	// ""); the fields exist so a restored checkpoint can keep its stored
	// values intact.
	sendSettled bool
	sendOK      bool
	sendErrCls  string
}

// targetState tracks one logical plan target: whether it was started,
// its current attempt generation and client transaction, the lazy
// address-attempt runner, the recorded attempted addresses, the latest
// response seen, its settled state, and its Timer C deadline.
type targetState struct {
	trgt    Target
	started bool
	done    bool
	gen     uint64
	txKey   sip.ClientTransactionKey
	runner  *attemptRunner
	lastRes *sip.ResponseEnvelope

	// timeC is the armed absolute Timer C deadline of the current attempt
	// generation; tmrC is its runtime timer reporting the expiry through the
	// coordinator event queue. The pair is armed once per generation, is
	// re-armed by 101-199 provisional responses, and is released only when
	// the attempt generation is truly settled or abandoned — an initiated
	// cancellation keeps it armed so a cancelled branch that never answers
	// stays bounded.
	timeC time.Time
	tmrC  *time.Timer

	// cancelling records that cancellation was initiated for the target —
	// a received 6xx (and later an accepted upstream CANCEL) marks every
	// still-active target so no retryable outcome spawns a new branch.
	// Cancellation never settles the branch: a racing INVITE 2xx must
	// still reach the response context.
	cancelling bool

	// attAddrs is the ordered history of executed candidate addresses,
	// recorded for request snapshots.
	attAddrs []sip.ResolvedAddr
}

// Request is the per-request coordinator handle. It owns the upstream
// server transaction, the immutable resolved target plan, per-target and
// per-attempt progress, accumulated branch responses, the forwarded-final
// decision, the cancellation intent, and the Timer C deadlines.
//
// Every decision is serialized through a private event queue with a single
// asynchronous drain owner: transaction callbacks only copy data into events
// and enqueue them, never wait for coordinator work and never call back into
// a transaction while transaction internals may be held. An idle-to-nonempty
// transition schedules a short-lived drain goroutine, so an idle request
// holds no permanent goroutine and there is no proxy-wide decision lock.
//
// [Request.Snapshot] captures the committed state as a detached
// [RequestSnapshot]; every committed drain transition also publishes a
// new revision through [Proxy.BindSnapshotHandler] outside the coordinator
// guard.
type Request struct {
	prx    *Proxy
	route  *Route
	req    *sip.RequestEnvelope
	work   *sip.RequestEnvelope
	srvTx  sip.ServerTransaction
	srvKey sip.ServerTransactionKey
	plan   TargetPlan

	// elm is the immutable processing element the request was claimed or
	// restored under. Transaction factories, lookups, error reporting, and
	// cancellation always use this element — never whichever element a
	// transient callback context happened to carry.
	elm *sip.Element

	// ctx is the stable coordinator context captured from the admission
	// (transport serve) context without its cancellation: transaction
	// callback contexts are transient, so the drain must not inherit a
	// cancellable ctx from whichever enqueue happened to wake it.
	ctx context.Context //nolint:containedctx // stable coordinator context

	mu       sync.Mutex
	queue    []workEvent
	draining bool

	begun   bool
	done    bool
	outcome RequestOutcome
	lastErr error
	srvGone bool
	srvErr  error
	final   *sip.ResponseEnvelope
	// finResIndex names the original arrival-order source of final.
	// Pending custom decisions keep finals frozen until this token commits
	// or a retained INVITE success supersedes it.
	finResIndex  int
	finResolving bool
	finResGen    uint64

	// closed marks the coordinator retired by the proxy lifecycle end:
	// queued and later work events are dropped, and transaction
	// subscriptions staged afterwards detach immediately instead of
	// accumulating past the released coordinator.
	closed bool

	// finals accumulates the attributed downstream final responses in
	// arrival order — the RFC 3261 Section 16.7 response context the final
	// selection ranks once every eligible attempt settles. A declined
	// branch contributes nothing to it; an attempt that ended without a
	// response contributes only its error outcome.
	finals []*sip.ResponseEnvelope

	trgts       map[string]*targetState
	atts        map[sip.ClientTransactionKey]*attempt
	pendingAdms map[uint64]*admission
	outcomes    []BranchOutcome
	genSeq      uint64
	unbinds     []func()

	// cancelIntent records that cancellation was requested for the request;
	// no new branch may start once it is set. CANCEL processing is layered on
	// top of the intent by the cancellation task.
	cancelIntent bool

	// cncID records the lightweight child identity of the accepted CANCEL
	// that initiated cancellation, so the downstream CANCELs it spawns
	// share its attribution. It stays empty for a cancellation the
	// coordinator initiated itself — a received 6xx — where each
	// downstream CANCEL mints its own lightweight identity instead.
	cncID string

	// schedClosed records that target selection is closed: once a final
	// downstream response commits the request direction — a success or a
	// global failure — no new branch may start. Unstarted targets settle as
	// declined when scheduling closes.
	schedClosed bool

	// dormant marks a coordinator installed by [Proxy.RestoreRequest] before
	// its explicit activation: queued events accumulate without scheduling a
	// drain owner, so a dormant request emits no sends, no transaction
	// effects, and no snapshot revisions until activation.
	dormant bool

	// deliveries carries the explicit custom delivery bindings installed by
	// [Proxy.RestoreRequest]: a rebound flow replaces the delivery resolver
	// for the restored request, and a missing required flow is an explicit
	// failure, never a DNS or dial fallback. Nil means ordinary
	// [Options.ResolveDelivery] resolution.
	deliveries map[DeliveryRef]BoundDelivery

	// sentRes records the pointer identities of downstream responses whose
	// upstream send was already initiated, so a response is never forwarded
	// twice through the same identity.
	sentRes map[*sip.ResponseEnvelope]struct{}
	// finForwarded records that a final response was actually written to
	// the upstream transport. Only the intercepted wire result may commit
	// it — a nil transaction-level send return alone never does.
	finForwarded bool
	// sendErr holds the last reported upstream response-send failure. It is
	// bookkeeping only: a write failure never cancels unrelated pending
	// branches.
	sendErr error

	// snapRev is the last committed snapshot revision of the request and
	// snapTime its commit time. Revisions increase monotonically on every
	// published drain transition; a transition that fails the committed
	// state check — a partial branch decision — publishes nothing.
	snapRev  uint64
	snapTime time.Time

	// id is the observation correlation identifier of the request, minted
	// at admission — or restored from the checkpoint so post-activation
	// events keep the original correlation; evSeq is its committed event
	// dispatch sequence; firstFwd marks the already committed first
	// successful initial send; evDone marks the already committed
	// completion observation; attSeq allocates distinct attempt
	// correlation IDs.
	id       string
	evtSeq   uint64
	firstFwd bool
	evtDone  bool
	attSeq   uint64
}

var (
	_ sip.TransactionHandler         = (*Proxy)(nil)
	_ sip.OutboundRequestInterceptor = (*Proxy)(nil)
)

// newReq creates the coordinator for one stateful admission.
// The coordinator exists before the upstream transaction is created so the
// admission-time ownership token can already point at it. The admission ctx
// is captured without cancellation as the coordinator's stable context.
// requestID is the operation identity minted once at the request's claim —
// or restored from a checkpoint — and is adopted as supplied, never
// re-minted: the coordinator, its observation stream, and the envelope
// claim stamps share one identity.
func newReq(
	ctx context.Context,
	elm *sip.Element,
	prx *Proxy,
	route *Route,
	req *sip.RequestEnvelope,
	reqID string,
) *Request {
	return &Request{
		prx:         prx,
		elm:         elm,
		route:       route,
		req:         req,
		ctx:         context.WithoutCancel(sip.ContextWithElement(ctx, elm)),
		trgts:       make(map[string]*targetState),
		atts:        make(map[sip.ClientTransactionKey]*attempt),
		pendingAdms: make(map[uint64]*admission),
		finResIndex: -1,
		id:          reqID,
	}
}

// begin commits the resolved plan to the coordinator and schedules the first
// selection cycle on the event queue.
func (r *Request) begin(ctx context.Context, req *sip.RequestEnvelope, plan TargetPlan) {
	r.mu.Lock()
	if r.begun {
		r.mu.Unlock()
		return
	}
	r.begun = true
	r.work = req
	r.plan = plan
	for _, group := range plan.Groups {
		for _, trgt := range group {
			r.trgts[trgt.ID] = &targetState{trgt: trgt}
		}
	}
	r.mu.Unlock()

	r.enqueue(ctx, workEvent{kind: workEvtKindSchedule})
}

// enqueue appends one detached event to the request queue. It never blocks:
// an idle-to-nonempty transition schedules a single asynchronous drain owner,
// so callbacks return immediately and all coordinator decisions happen in the
// drain. The drain runs under the coordinator's stable admission context, not
// the enqueuing callback's transient ctx. A dormant restored request only
// accumulates events: its queue cannot drain until activation.
func (r *Request) enqueue(ctx context.Context, evt workEvent) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.queue = append(r.queue, evt)
	if r.draining || r.dormant {
		r.mu.Unlock()
		return
	}
	r.draining = true
	drainCtx := r.ctx //nolint:contextcheck // drain intentionally uses the request lifecycle ctx, not the caller ctx
	r.mu.Unlock()

	if drainCtx == nil {
		drainCtx = context.WithoutCancel(ctx)
	}
	go r.drain(drainCtx)
}

// queueLocked appends a follow-up event while the drain is processing under
// the coordinator guard. The current drain iteration picks it up.
func (r *Request) queueLocked(evt workEvent) {
	r.queue = append(r.queue, evt)
}

// drain is the single-owner asynchronous decision path of the coordinator.
// It pops queued events one at a time, computes state transitions under the
// coordinator guard, and executes the resulting transport/transaction and
// application effects outside the guard. It retires as soon as the queue is
// idle, leaving no permanent goroutine behind.
func (r *Request) drain(ctx context.Context) {
	// Every effect and observer notification the drain runs observes the
	// request's own element, never an element a transient enqueue or
	// callback context happened to carry.
	ctx = sip.ContextWithElement(ctx, r.elm)

	defer func() {
		// A panicking effect must neither take down the process nor pin the
		// drain owner flag: release it and log the panic, matching the
		// recover-and-log convention used for inbound message processing in
		// the transport layer, so a later enqueue can schedule a fresh drain.
		if p := recover(); p != nil {
			r.mu.Lock()
			r.draining = false
			// A drain panic is request-scoped, not a stage boundary: the
			// request's recorded claim stamp identifies the coordinator on
			// the line, with the canonical claim record as fallback when
			// the envelope somehow lost it.
			md, ok := MetadataFrom(r.req.Metadata())
			if !ok {
				md = r.stageMetaLocked(StageClaim, "", "")
			}
			r.mu.Unlock()

			r.prx.logger(ctx).ErrorContext(ctx, "panic occurred in proxy request drain",
				slog.Any("proxy_metadata", md),
				slog.Any("error", p),
				slog.Any("stack", log.StringValue(debug.Stack())),
			)
		}
	}()

	for {
		r.mu.Lock()
		if len(r.queue) == 0 {
			r.draining = false
			r.mu.Unlock()
			return
		}
		evt := r.queue[0]
		r.queue[0] = workEvent{}
		r.queue = r.queue[1:]
		effects := r.applyEvtLocked(ctx, evt)
		r.mu.Unlock()

		for _, ef := range effects {
			ef(ctx)
		}

		r.publishSnap(ctx)
	}
}

// applyEvtLocked computes the state transition for one queued event and
// returns the effects to execute outside the coordinator guard.
//
// Events of a still-pending client-transaction admission are buffered on the
// admission itself: nothing may observe a success or failure before the
// outer send operation's return is known and the admission is committed or
// discarded.
func (r *Request) applyEvtLocked(ctx context.Context, evt workEvent) []effect {
	if r.closed {
		return nil
	}
	if adm, ok := r.pendingAdms[evt.gen]; ok && evt.kind != workEvtKindFinSelection {
		adm.evts = append(adm.evts, evt)
		return nil
	}

	switch evt.kind {
	case workEvtKindSchedule:
		return r.applyScheduleLocked(ctx)
	case workEvtKindSelection:
		return r.applySelectionLocked(ctx, evt)
	case workEvtKindAttErr:
		return r.applyAttemptErrLocked(ctx, evt)
	case workEvtKindClnRes:
		return r.applyClnResLocked(ctx, evt)
	case workEvtKindClnState:
		return r.applyClnStateLocked(ctx, evt)
	case workEvtKindClnErr:
		return r.applyClnErrLocked(ctx, evt)
	case workEvtKindSrvState:
		return r.applySrvStateLocked(ctx, evt)
	case workEvtKindSrvErr:
		r.srvErr = evt.err
		return nil
	case workEvtKindFinRes:
		return r.applyFinResLocked(ctx)
	case workEvtKindFinSelection:
		return r.applyFinSelectionLocked(ctx, evt)
	case workEvtKindSrvSend:
		return r.applySrvSendLocked(ctx, evt)
	case workEvtKindCancel:
		return r.applyCancelLocked(evt)
	case workEvtKindTmrC:
		return r.applyTmrCLocked(ctx, evt)
	case workEvtKindStart:
		return r.applyStartLocked(ctx)
	default:
		return nil
	}
}

// applyStartLocked computes the activation continuation of a dormant
// restored request once [Request.Start] queues it. Everything it does
// continues from the checkpoint instead of replaying it: preserved
// absolute Timer C deadlines re-arm as runtime timers — an expired
// deadline fires immediately rather than after a fresh interval — live
// targets rebuild the lazy address runners a checkpoint cannot carry, a
// pending address retry resumes its deferred failover, a recorded
// cancellation resumes only the work still legally deferred, and target
// scheduling continues from the restored progress. Completed groups and
// settled targets are never touched again.
func (r *Request) applyStartLocked(ctx context.Context) []effect {
	if r.done || !r.begun {
		// A terminal restored request is inspect-only: its decisions are
		// already committed and no deferred work may resume.
		return nil
	}

	var effects []effect
	for _, id := range slices.Sorted(maps.Keys(r.trgts)) {
		st := r.trgts[id]
		if !st.started || st.done {
			continue
		}
		if !st.timeC.IsZero() && st.tmrC == nil {
			r.armRestoredTmrCLocked(ctx, st)
		}
		if r.cancelIntent || st.cancelling || st.runner != nil || st.trgt.Delivery != (DeliveryRef{}) {
			continue
		}
		// A pending address retry owns a deferred failover: the rebuilt
		// runner advances to the next candidate. A live attempt only
		// rebuilds the runner a future retryable outcome may still need.
		tgtID, gen, resume := id, st.gen, false
		if att := r.atts[st.txKey]; att == nil || att.settled {
			resume = true
		}
		effects = append(effects, func(ctx context.Context) {
			if r.rebuildAttemptRunner(ctx, tgtID, gen) && resume {
				r.advanceAttempt(ctx, tgtID, gen)
			}
		})
	}
	// A recorded cancellation resumes only the work still legally
	// deferred: the upstream CANCEL intent cancels every still-active
	// target, while a recorded per-target cancellation — a committed
	// global-failure direction — owes only the deferred downstream
	// CANCELs the checkpoint could not emit. The supplied transactions
	// are started by now, so a CANCEL on a Proceeding branch is legal.
	if r.cancelIntent {
		effects = append(effects, r.cancelPendingAttemptsLocked()...)
	} else {
		effects = append(effects, r.cancelMarkedAttemptsLocked()...)
	}
	r.queueLocked(workEvent{kind: workEvtKindSchedule})
	return effects
}

// rebuildAttemptRunner reopens the lazy next-hop candidate iterator of one
// restored live target. The checkpoint carried the target's attempted
// candidate addresses and settled attempt errors but no live iterator, so
// the rebuilt runner skips every already executed candidate and keeps the
// recorded failover errors: contacts are never re-resolved, and no
// completed decision replays. A request-preparation or producer failure
// settles the target through the ordinary attempt-error event. It reports
// whether the rebuilt runner was installed — a deferred failover may only
// resume on an installed runner.
func (r *Request) rebuildAttemptRunner(ctx context.Context, tgtID string, gen uint64) bool {
	r.mu.Lock()
	st := r.trgts[tgtID]
	if st == nil || !st.started || st.done ||
		st.gen != gen || st.runner != nil ||
		st.trgt.Delivery != (DeliveryRef{}) ||
		r.done || r.cancelIntent {
		r.mu.Unlock()
		return false
	}
	var (
		prx   = r.prx
		route = r.route
		input = reqInput{origin: r.req, working: r.work}
		trgt  = st.trgt
		tried = slices.Clone(st.attAddrs)
		errs  []error
	)
	for i := range r.outcomes {
		if oc := &r.outcomes[i]; oc.TargetID == tgtID && oc.Error != nil {
			errs = append(errs, oc.Error)
		}
	}
	r.mu.Unlock()

	outReq, err := prx.prepareTargetReq(ctx, route, input, trgt)
	if err != nil {
		r.obsAttemptSettled(ctx, tgtID, r.nextAttemptID(tgtID), errors.Wrap(err))
		r.failAttempt(ctx, tgtID, gen, errors.Wrap(err))
		return false
	}
	atts, err := r.elm.ProduceRequestAttempts(ctx, outReq)
	if err != nil {
		r.obsAttemptSettled(ctx, tgtID, r.nextAttemptID(tgtID), errors.Wrap(err))
		r.failAttempt(ctx, tgtID, gen, errors.Wrap(err))
		return false
	}

	next, stop := iter.Pull(atts)
	rn := &attemptRunner{trgtID: tgtID, gen: gen, stopFn: stop, errs: errs}
	rn.nextFn = func() (*sip.RequestAttempt, bool) {
		for {
			attempt, ok := next()
			if !ok {
				return nil, false
			}
			// The checkpoint already executed these candidates: the rebuilt
			// runner never repeats them.
			if attempt == nil || slices.Contains(tried, attempt.Addr) {
				continue
			}
			return attempt, true
		}
	}

	r.mu.Lock()
	if st = r.trgts[tgtID]; st == nil || st.done || st.gen != gen || st.runner != nil || r.done {
		r.mu.Unlock()
		rn.stop()
		return false
	}
	st.runner = rn
	r.mu.Unlock()
	return true
}

// selectionLocked builds the read-only selection view of the unstarted
// groups, active target IDs, and settled outcomes.
//
// Groups are strictly sequential: only the earliest group that still holds
// an unsettled target may supply the next selection, so a later group stays
// hidden until every earlier target resolves.
func (r *Request) selectionLocked() Selection {
	sel := Selection{Request: r.work}
	for _, group := range r.plan.Groups {
		var rem []Target
		open := false
		for _, trgt := range group {
			st := r.trgts[trgt.ID]
			if st == nil || !st.done {
				open = true
			}
			if st == nil || (!st.started && !st.done) {
				rem = append(rem, trgt)
			}
		}
		if len(rem) > 0 {
			sel.RemainingGroups = append(sel.RemainingGroups, rem)
		}
		if open {
			break
		}
	}
	for id, st := range r.trgts {
		if st.started && !st.done {
			sel.ActiveTargetIDs = append(sel.ActiveTargetIDs, id)
		}
	}
	slices.Sort(sel.ActiveTargetIDs)
	sel.CompletedOutcomes = slices.Clone(r.outcomes)
	return sel
}

// applyScheduleLocked decides whether target selection may run now and, if
// so, defers the selection hook call to an outside effect.
//
// A cancellation or a committed direction that landed before the plan was
// committed leaves targets created after the close unsettled: scheduling
// closes again so they decline and the request can still complete.
func (r *Request) applyScheduleLocked(context.Context) []effect {
	if r.done || !r.begun {
		return nil
	}
	if r.cancelIntent || r.schedClosed {
		r.closeSchedulingLocked()
		return r.finishLocked()
	}
	sel := r.selectionLocked()
	if len(sel.RemainingGroups) == 0 && len(sel.ActiveTargetIDs) == 0 {
		return r.finishLocked()
	}

	route := r.route
	return []effect{func(ctx context.Context) {
		ids, err := r.prx.selectTargets(ctx, route, sel)
		r.enqueue(ctx, workEvent{kind: workEvtKindSelection, ids: ids, err: err})
	}}
}

// applySelectionLocked validates the selection result and emits one start
// effect per selected unstarted target. An empty selection waits while
// attempts are active and declines the remaining targets otherwise.
func (r *Request) applySelectionLocked(ctx context.Context, evt workEvent) []effect {
	if r.done || r.cancelIntent || r.schedClosed {
		return nil
	}
	if evt.err != nil {
		r.prx.logger(ctx).WarnContext(ctx, "proxy target selection failed",
			slog.Any("proxy_metadata", r.stageMetaLocked(StageForward, "", "")),
			slog.Any("error", evt.err),
		)
		return r.failLocked(errors.Wrap(evt.err))
	}
	if len(evt.ids) == 0 {
		if len(r.activeTargetIDsLocked()) == 0 {
			for _, st := range r.trgts {
				if !st.started {
					st.done = true
				}
			}
			return r.finishLocked()
		}
		return nil
	}

	invite := r.req.Method().Equal(sip.RequestMethodInvite)
	var effects []effect
	for _, id := range evt.ids {
		st := r.trgts[id]
		if st == nil || st.started || st.done {
			continue
		}
		st.started = true
		st.gen = r.nextGenLocked()
		if invite {
			r.armTmrCLocked(ctx, st)
		}
		gen := st.gen
		effects = append(effects, func(ctx context.Context) {
			r.startAttempt(ctx, id, gen)
		})
	}
	return effects
}

// applyAttemptErrLocked settles an attempt whose initial send failed and
// schedules continuation.
func (r *Request) applyAttemptErrLocked(_ context.Context, evt workEvent) []effect {
	st := r.trgts[evt.tgtID]
	if st == nil || st.done || st.gen != evt.gen {
		return nil
	}
	st.done = true
	disarmTmrCLocked(st)
	r.outcomes = append(r.outcomes, BranchOutcome{
		TargetID:  evt.tgtID,
		Error:     evt.err,
		Completed: true,
	})
	r.lastErr = evt.err
	r.queueLocked(workEvent{kind: workEvtKindSchedule})
	return append(detachAttemptRunnerLocked(st), r.finishLocked()...)
}

// req returns the committed transaction's request copy, when known. A
// restored attempt owns the checkpoint's adopted copy; a live attempt
// clones its transaction's request.
func (att *attempt) req() *sip.RequestEnvelope {
	if att.reqCopy != nil {
		return att.reqCopy
	}
	if att.tx == nil {
		return nil
	}
	return att.tx.Request()
}

// applyClnResLocked attributes a detached downstream response to its
// attempt and settles the logical target on a final response. A 503 final
// response is a retryable outcome: the target's address runner advances to
// the next candidate instead of settling.
//
// A response arriving after the request completed — for example after an
// internal abandonment — is a stale discard: the attempt still settles so
// its later transaction termination only releases the record, and nothing
// is forwarded or recorded. An eligible INVITE success is the exception:
// it stays forwardable while the owned transactions remain usable, even on
// a settled attempt, a finished target, or a completed request.
func (r *Request) applyClnResLocked(_ context.Context, evt workEvent) []effect {
	att := r.atts[evt.key]
	if att == nil || att.gen != evt.gen {
		return nil
	}

	// The attribution boundary stamps the detached inbound copy once with
	// the owning request and the attempt that delivered it: the record
	// stays on every stored candidate and forwarded clone until an
	// upstream send stamps its own stage.
	stampRes(evt.res, r.stageMetaLocked(StageResponse, att.tgtID, att.attID))

	// Every attributed response feeds the response-processing path as an
	// outside-guard effect; the minimal engine decides eligibility itself.
	fwd := r.processResEffect(evt.key, evt.res)

	// An eligible INVITE 2xx stays forwardable after logical settlement:
	// RFC 3261 Section 16.7 forwards every 2xx while the owned transactions
	// remain usable, including exact retransmissions and successes racing
	// completion. Only the forwarding effect runs; processRes keeps the
	// abandonment, eligibility, and dedup guards, and no scheduling, branch
	// outcome, Timer C, completion, or first-forward decision reopens.
	st := r.trgts[att.tgtID]
	if r.inviteSuccessAfterSettleLocked(att, st, evt.res) {
		if !att.settled {
			settleAttemptLocked(att, st)
		}
		if r.finResolving {
			// Unlike a historical completion, a pending custom decision must
			// yield to this success before its callback result can commit.
			r.finals = append(r.finals, evt.res)
			return append([]effect{fwd}, r.commitFinSelectionLocked(len(r.finals)-1)...)
		}
		return []effect{fwd}
	}
	if r.finResolving {
		return nil
	}
	// A response on an already settled attempt is a hard discard: only the
	// eligible INVITE 2xx above bypasses settlement.
	if att.settled || st == nil {
		return nil
	}
	if r.done {
		settleAttemptLocked(att, st)
		return nil
	}
	if st.done {
		return nil
	}

	if !evt.res.Status().IsFinal() {
		return r.applyClnProvResLocked(att, st, evt.res, fwd)
	}

	// Every attributed final joins the request's response context in
	// arrival order, including the retryable 503s the address runner
	// consumes: the context spans all attempts of a logical target, so the
	// final selection sees every response that ever arrived. A downstream
	// non-INVITE 408 is the exception: it records its branch outcome but
	// can never cross upstream, so it must not shadow a forwardable
	// sibling final in the selection.
	if r.req.Method().Equal(sip.RequestMethodInvite) || !evt.res.Status().Equal(sip.ResponseStatusRequestTimeout) {
		r.finals = append(r.finals, evt.res)
	}

	if evt.res.Status() == sip.ResponseStatusServiceUnavailable && st.runner != nil && !st.cancelling {
		att.settled = true
		att.sawRes = true
		st.lastRes = evt.res
		return append(
			r.advanceAttemptEffectLocked(st, att, errors.Wrap(&sip.RequestAttemptError{
				Cause:       errServiceUnavail,
				Addr:        att.addr,
				Request:     att.req(),
				Transaction: att.tx,
			})),
			fwd,
		)
	}

	att.settled = true
	st.done = true
	disarmTmrCLocked(st)
	r.outcomes = append(r.outcomes, BranchOutcome{
		TargetID:   att.tgtID,
		AttemptKey: evt.key,
		Response:   evt.res,
		Completed:  true,
	})
	var effects []effect
	// A success commits the request direction and a global failure ends it:
	// in both cases RFC 3261 Section 16.7 forbids starting new branches, so
	// selection closes and every unstarted target settles as declined. The
	// 6xx additionally initiates cancellation of the pending branches while
	// the response context is kept until the committed decision — a racing
	// INVITE 2xx must still be able to win.
	switch sts := evt.res.Status(); {
	case sts.IsGlobalFailure():
		r.closeSchedulingLocked()
		effects = r.cancelPendingAttemptsLocked()
	case sts.IsSuccessful():
		r.closeSchedulingLocked()
	}
	r.queueLocked(workEvent{kind: workEvtKindSchedule})
	effects = append(effects, detachAttemptRunnerLocked(st)...)
	effects = append(effects, fwd)
	return append(effects, r.finishLocked()...)
}

func (r *Request) applyClnProvResLocked(att *attempt, st *targetState, res *sip.ResponseEnvelope, fwd effect) []effect {
	att.sawRes = true
	st.lastRes = res
	// A 101-199 provisional proves the downstream branch is working on
	// the request and re-arms its Timer C; a 100 Trying never refreshes
	// the deadline.
	if !res.Status().Equal(sip.ResponseStatusTrying) {
		r.rearmTmrCLocked(st)
	}
	effects := []effect{fwd}
	// A provisional moves the branch transaction to Proceeding: the
	// first one is the earliest point a deferred branch cancellation
	// may legally emit its downstream CANCEL. The initiated CANCEL
	// keeps Timer C armed — cancellation never settles the branch, so
	// a cancelled branch that never answers its final response is
	// still bounded by the deadline.
	if st.cancelling && !att.cancelled {
		att.cancelled = true
		if tx := att.tx; tx != nil && tx.Type() == sip.TransactionTypeClientInvite {
			tgtID, attID := att.tgtID, att.attID
			effects = append(effects, func(ctx context.Context) {
				r.cancelAttemptTx(ctx, tx, tgtID, attID)
			})
		}
	}
	return effects
}

// processResEffect returns the outside-guard effect that feeds one
// detached downstream response into the response-processing path; the
// minimal engine decides eligibility itself.
func (r *Request) processResEffect(key sip.ClientTransactionKey, res *sip.ResponseEnvelope) effect {
	return effect(func(ctx context.Context) {
		if err := r.processRes(ctx, key, res); err != nil {
			// The failed upstream send owns this boundary's stamp: the
			// response copy crossed upstream under the same stage and
			// attempt correlation.
			tgtID, attID := r.attemptCorrelation(key)
			r.prx.logger(ctx).DebugContext(ctx, "proxy response forwarding failed",
				slog.Any("proxy_metadata", r.stageMeta(StageUpstream, tgtID, attID)),
				slog.Any("error", err),
			)
		}
	})
}

// inviteSuccessAfterSettleLocked reports whether the detached response is
// an INVITE success that arrived after its attempt, its target, or the
// whole request already settled — the case that stays forwardable while
// the owned transactions remain usable.
func (r *Request) inviteSuccessAfterSettleLocked(att *attempt, st *targetState, res *sip.ResponseEnvelope) bool {
	return r.req.Method().Equal(sip.RequestMethodInvite) &&
		res != nil && res.Status().IsSuccessful() &&
		(att.settled || r.done || (st != nil && st.done))
}

// settleAttemptLocked closes an attempt record and its logical target
// without recording a branch outcome: the attempt's later transaction
// termination only releases the record, and no scheduling or completion
// bookkeeping reopens.
func settleAttemptLocked(att *attempt, st *targetState) {
	att.settled = true
	att.sawRes = true
	if st != nil {
		st.done = true
		disarmTmrCLocked(st)
	}
}

// cancelPendingAttemptsLocked initiates cancellation of every still-active
// target, per RFC 3261 Section 16.7: a received 6xx cancels pending client
// transactions. Every unsettled INVITE attempt whose transaction can
// legally carry a CANCEL — it has reached the Proceeding state — receives
// one through the existing transaction builder; an attempt still in
// Calling defers its CANCEL to its first provisional response, and a
// non-INVITE attempt has no cancellation primitive at all and settles on
// its own events. Cancellation marks the target so no retryable outcome
// spawns a new branch; it never settles the branch itself — its armed
// Timer C stays so a cancelled branch that never answers still settles on
// the deadline — so a racing INVITE 2xx can still win.
func (r *Request) cancelPendingAttemptsLocked() []effect {
	for _, st := range r.trgts {
		if st.started && !st.done {
			st.cancelling = true
		}
	}
	return r.cancelMarkedAttemptsLocked()
}

// cancelMarkedAttemptsLocked emits the deferred downstream CANCEL of
// every still-eligible attempt whose target is already under
// cancellation: an attempt whose transaction can legally carry a CANCEL —
// it has reached the Proceeding state — receives one through the existing
// transaction builder, an attempt still in Calling defers its CANCEL to
// its first provisional response, and a non-INVITE attempt has no
// cancellation primitive at all and settles on its own events. The
// attempt's cancellation mark is committed before the send so a repeated
// pass never emits a second CANCEL.
func (r *Request) cancelMarkedAttemptsLocked() []effect {
	var effects []effect
	for _, att := range r.atts {
		if att.settled || att.cancelled || att.tx == nil ||
			att.tx.Type() != sip.TransactionTypeClientInvite ||
			!att.tx.Started() || att.tx.State() != sip.TransactionStateProceeding {
			continue
		}
		st := r.trgts[att.tgtID]
		if st == nil || !st.cancelling {
			continue
		}
		att.cancelled = true
		tx, tgtID, attID := att.tx, att.tgtID, att.attID
		effects = append(effects, func(ctx context.Context) {
			r.cancelAttemptTx(ctx, tx, tgtID, attID)
		})
	}
	return effects
}

// applyCancelLocked records an accepted upstream CANCEL: no new branch may
// start, unstarted targets settle as declined, and every still-eligible
// attempt is cancelled through the deferred builder — an attempt still in
// Calling receives its downstream CANCEL on its first provisional
// response, an attempt that already produced its decision is never
// touched. Cancellation never settles a branch: a racing INVITE 2xx must
// still reach the response context.
func (r *Request) applyCancelLocked(evt workEvent) []effect {
	if r.done || r.cancelIntent {
		return nil
	}
	r.cancelIntent = true
	r.cncID = evt.relID
	r.closeSchedulingLocked()
	return append(r.cancelPendingAttemptsLocked(), r.finishLocked()...)
}

// cancelAttemptTx emits the downstream CANCEL of one cancelled attempt as
// an outside-guard effect. The transaction state is rechecked at effect
// time and again inside the builder: a branch that already moved past
// Proceeding — for example a racing success — must not receive a late
// CANCEL. A failed cancellation is logged and left to the branch's own
// settlement; it never disturbs the request.
func (r *Request) cancelAttemptTx(ctx context.Context, tx sip.ClientTransaction, tgtID, attID string) {
	if tx.Type() != sip.TransactionTypeClientInvite || tx.State() != sip.TransactionStateProceeding {
		return
	}

	// The downstream CANCEL is built through the same core provenance
	// copy the transaction factory would make — the INVITE top Via and
	// the forwarding marks — and the child attribution is stamped on the
	// envelope before it ever reaches a transaction: a transaction's
	// stored request is immutable once admitted. The same stamp
	// correlates the cancellation's own log lines.
	md := r.cancelReqStamp(tgtID, attID)
	cncReq, err := sip.NewCancelRequestEnvelope(tx.Request())
	if err != nil {
		r.prx.logger(ctx).WarnContext(ctx, "proxy branch cancellation failed",
			slog.Any("proxy_metadata", md),
			slog.Any("transaction", tx),
			slog.Any("error", err),
		)
		return
	}
	stampForward(cncReq, md)

	cncTx, err := r.elm.NewClientTransaction(ctx, cncReq, tx.Transport())
	switch {
	case err == nil:
	case errors.Is(err, sip.ErrTransactionActionNotAllowed),
		errors.Is(err, sip.ErrTransactionManagerClosed),
		errors.Is(err, sip.ErrTransactionDuplicate):
		// The branch already settled, the manager is closing, or a
		// CANCEL for this branch exists already — nothing left to do.
		return
	default:
		r.prx.logger(ctx).WarnContext(ctx, "proxy branch cancellation failed",
			slog.Any("proxy_metadata", md),
			slog.Any("transaction", tx),
			slog.Any("error", err),
		)
		return
	}
	if err := cncTx.Start(sip.ContextWithTransaction(ctx, cncTx)); err != nil {
		r.prx.logger(ctx).WarnContext(ctx, "proxy branch cancellation transaction start failed",
			slog.Any("proxy_metadata", md),
			slog.Any("transaction", cncTx),
			slog.Any("error", err),
		)
	}
}

// cancelReqStamp builds the child attribution stamp of one downstream
// CANCEL before its transaction starts: the accepted CANCEL's own
// lightweight identity when one initiated this request's cancellation,
// otherwise a fresh one — always linked to the parent request and the
// cancelled attempt known at build time. The caller stamps it on the
// CANCEL envelope and attaches it to the cancellation's log lines; the
// core provenance copy keeps its forwarding marks untouched.
func (r *Request) cancelReqStamp(tgtID, attID string) Metadata {
	r.mu.Lock()
	md := r.stageMetaLocked(StageForward, tgtID, attID)
	md.RelatedRequestID = md.RequestID
	md.RequestID = r.cncID
	r.mu.Unlock()

	if md.RequestID == "" {
		md.RequestID = util.RandString(24)
	}
	return md
}

// applyClnStateLocked tracks client transaction termination: a transaction
// that ends without a final response settles its attempt with the recorded
// transaction error, or advances the target's address runner when the
// outcome is retryable.
func (r *Request) applyClnStateLocked(_ context.Context, evt workEvent) []effect {
	att := r.atts[evt.key]
	if att == nil || att.gen != evt.gen {
		return nil
	}
	if evt.to != sip.TransactionStateTerminated {
		return nil
	}
	delete(r.atts, evt.key)

	if att.settled {
		return nil
	}
	st := r.trgts[att.tgtID]
	if st == nil || st.done {
		return nil
	}
	att.settled = true

	err := att.lastErr
	if err == nil {
		err = sip.NewTransactionTimedOutError()
	}
	// A target under cancellation may not spawn a new branch: the outcome
	// settles it instead of advancing the address runner.
	if st.runner != nil && !st.cancelling && attemptOutcomeRetryable(att, err) {
		return r.advanceAttemptEffectLocked(st, att, errors.Wrap(&sip.RequestAttemptError{
			Cause:       err,
			Addr:        att.addr,
			Request:     att.req(),
			Transaction: att.tx,
		}))
	}

	st.done = true
	disarmTmrCLocked(st)
	r.outcomes = append(r.outcomes, BranchOutcome{
		TargetID:   att.tgtID,
		AttemptKey: evt.key,
		Error:      err,
		Completed:  true,
	})
	r.lastErr = err
	r.queueLocked(workEvent{kind: workEvtKindSchedule})
	return append(detachAttemptRunnerLocked(st), r.finishLocked()...)
}

// advanceAttemptEffectLocked records a retryable attempt outcome on the
// target's runner and returns the effect that pulls the next lazy
// next-hop candidate.
func (r *Request) advanceAttemptEffectLocked(st *targetState, att *attempt, err error) []effect {
	st.runner.errs = append(st.runner.errs, err)
	tgtID := att.tgtID
	gen := st.gen
	return []effect{func(ctx context.Context) { r.advanceAttempt(ctx, tgtID, gen) }}
}

// detachAttemptRunnerLocked releases the target's lazy candidate iterator.
// The iterator stop runs as an outside-guard effect because its cleanup
// belongs to the producer, never to the coordinator guard.
func detachAttemptRunnerLocked(st *targetState) []effect {
	rn := st.runner
	st.runner = nil
	if rn == nil {
		return nil
	}
	return []effect{func(context.Context) { rn.stop() }}
}

// applyClnErrLocked records a client transaction error report; termination
// settles the attempt.
func (r *Request) applyClnErrLocked(_ context.Context, evt workEvent) []effect {
	if att := r.atts[evt.key]; att != nil && att.gen == evt.gen {
		att.lastErr = evt.err
	}
	return nil
}

// applyFinResLocked emits the forwarding decision for the committed
// final response. A downstream final decision runs inside processRes
// outside the guard, so the send never happens under the coordinator mutex.
//
// An INVITE exhausted without a usable final is answered by a generated
// response sent through the original upstream transaction: a 408 for the
// local-timeout outcome, a 487 for the cancelled outcome — a request with
// an accepted upstream CANCEL and no forwardable final is answered like a
// terminated request, per RFC 3261 Section 9.2. The response is built
// from the inbound request, whose own Via stack it keeps verbatim, so it
// skips the downstream Via removal entirely. A non-INVITE exhaustion never
// manufactures a 408 — the local timeout outcome is the recorded result and
// owned state retires silently.
func (r *Request) applyFinResLocked(context.Context) []effect {
	res := r.final
	if res != nil {
		// The committed final answers upstream without a single-attempt
		// source: the stamp keeps the request identity only.
		md := r.stageMetaLocked(StageUpstream, "", "")
		return []effect{func(ctx context.Context) {
			if err := r.processRes(ctx, sip.ClientTransactionKey{}, res); err != nil {
				r.prx.logger(ctx).DebugContext(ctx, "proxy final response forwarding failed",
					slog.Any("proxy_metadata", md),
					slog.Any("error", err),
				)
			}
		}}
	}

	var genSts sip.ResponseStatus
	switch {
	case r.outcome == RequestOutcomeCancelled:
		// Cancellation intent only ever lands on an INVITE coordinator, so
		// the generated response is always the 487 termination response.
		genSts = sip.ResponseStatusRequestTerminated
	case r.outcome == RequestOutcomeTimeout && r.req.Method().Equal(sip.RequestMethodInvite):
		genSts = sip.ResponseStatusRequestTimeout
	default:
		return nil
	}
	req := r.req
	md := r.stageMetaLocked(StageUpstream, "", "")
	return []effect{func(ctx context.Context) {
		res, err := req.NewResponse(genSts)
		if err != nil {
			r.prx.logger(ctx).DebugContext(ctx, "proxy generated response build failed",
				slog.Any("proxy_metadata", md),
				slog.Any("error", err),
			)
			return
		}
		if err := r.sendUpstream(ctx, res, "", ""); err != nil {
			r.prx.logger(ctx).DebugContext(ctx, "proxy generated response forwarding failed",
				slog.Any("proxy_metadata", md),
				slog.Any("error", err),
			)
		}
	}}
}

// applySrvSendLocked records the actual wire result of a proxy-initiated
// upstream response send. Only a successful intercepted write commits the
// forwarded-final decision; a failure is recorded once and reported through
// the element error handlers — it never cancels unrelated pending branches.
func (r *Request) applySrvSendLocked(_ context.Context, evt workEvent) []effect {
	if evt.err != nil {
		r.sendErr = evt.err
		return []effect{func(ctx context.Context) { r.elm.ReportError(ctx, errors.Wrap(evt.err)) }}
	}
	if evt.res != nil && evt.res.Status().IsFinal() {
		r.finForwarded = true
	}
	var sts int
	if evt.res != nil {
		sts = int(evt.res.Status())
	}
	return []effect{func(ctx context.Context) {
		r.emitObs(ctx, Event{
			Kind:       EventKindResponseForwarded,
			StatusCode: sts,
			TargetID:   evt.tgtID,
			AttemptID:  evt.attID,
		})
	}}
}

// applySrvStateLocked tracks the upstream transaction lifecycle; once it is
// gone the request index entry is released.
func (r *Request) applySrvStateLocked(_ context.Context, evt workEvent) []effect {
	if evt.to != sip.TransactionStateTerminated {
		return nil
	}
	r.srvGone = true
	if r.srvKey.IsValid() {
		r.prx.unregisterSrvReq(r.srvKey, r)
	}
	return nil
}

// activeTargetIDsLocked returns the IDs of started unfinished targets.
func (r *Request) activeTargetIDsLocked() []string {
	var ids []string
	for id, st := range r.trgts {
		if st.started && !st.done {
			ids = append(ids, id)
		}
	}
	return ids
}

// nextGenLocked allocates a new admission generation.
func (r *Request) nextGenLocked() uint64 {
	r.genSeq++
	return r.genSeq
}

// closeSchedulingLocked ends target selection: no new branch may start once
// a final downstream response commits the request direction. Unstarted
// targets settle as declined so request completion does not wait on
// branches that will never run; already started attempts keep settling
// through their own events.
func (r *Request) closeSchedulingLocked() {
	r.schedClosed = true
	for _, st := range r.trgts {
		if !st.started {
			st.done = true
		}
	}
}

// failLocked completes the request with an error when it cannot proceed
// and returns the abandon effects. Every still-open target settles without
// a recorded outcome, pending client-transaction admissions and lazy
// address runners are released, and a live upstream transaction is answered
// with the mapped rejection before being terminated: an application
// failure — for example a selection hook error or a selection contract
// violation — is answered coherently instead of leaving the caller to its
// own transaction timeout, and the fully done request forwards nothing
// more. A request without a live upstream transaction retires silently;
// an index entry that can no longer be released by a transaction lifecycle
// event is unregistered eagerly.
func (r *Request) failLocked(err error) []effect {
	if r.done {
		return nil
	}
	r.done = true
	r.finResolving = false
	r.finResGen++
	r.lastErr = err
	r.outcome = RequestOutcomeAbandoned

	var effects []effect
	for _, st := range r.trgts {
		st.done = true
		disarmTmrCLocked(st)
		effects = append(effects, detachAttemptRunnerLocked(st)...)
	}
	clear(r.pendingAdms)

	tx := r.srvTx
	if tx == nil || r.srvGone {
		if r.srvKey.IsValid() {
			effects = append(effects, func(context.Context) {
				r.prx.unregisterSrvReq(r.srvKey, r)
			})
		}
		return append(effects, r.obsCompletionEffectLocked())
	}

	req := r.req
	return append(effects,
		r.obsCompletionEffectLocked(),
		func(ctx context.Context) {
			r.rejectUpstream(ctx, req, errors.Wrap(err), tx)
		},
	)
}

// finishLocked completes the request once every plan target is settled and
// commits the outcome decision.
//
// A committed downstream final queues the forwarding decision; an INVITE
// exhausted without a usable final queues the same event so the proxy
// answers with a generated 408 through the original upstream transaction.
// When no permitted final response will ever be sent — a non-INVITE
// exhaustion or any other no-response outcome — the owned upstream
// transaction is retired silently instead of being abandoned to stale
// transaction cleanup.
func (r *Request) finishLocked() []effect {
	if r.done || r.closed || r.finResolving || !r.begun || len(r.trgts) == 0 {
		return nil
	}
	for _, st := range r.trgts {
		if !st.done {
			return nil
		}
	}
	if idx, err := defFinResIdx(r.finals); err == nil {
		if r.route == nil || r.route.ResolveFinalResponse == nil || r.finals[idx].Status().IsSuccessful() {
			return r.commitFinSelectionLocked(idx)
		}
		rslvr := r.route.ResolveFinalResponse
		sel := FinalResponseSelection{
			Request:    cloneReqEnvelope(r.req),
			Candidates: make([]*sip.ResponseEnvelope, len(r.finals)),
		}
		for i, candidate := range r.finals {
			sel.Candidates[i] = cloneResEnvelope(candidate)
		}
		r.finResolving = true
		r.finResGen++
		resolution := r.finResGen
		return []effect{func(ctx context.Context) {
			idx, err := rslvr(ctx, sel)
			r.enqueue(ctx, workEvent{
				kind:       workEvtKindFinSelection,
				resolution: resolution,
				finIdx:     idx,
				err:        err,
			})
		}}
	}
	r.done = true
	r.outcome = r.outcomeWithoutResLocked()

	switch {
	case r.outcome == RequestOutcomeCancelled:
		// Cancellation intent only ever lands on the INVITE coordinator a
		// CANCEL matched, so no method check is needed here.
		r.queueLocked(workEvent{kind: workEvtKindFinRes})
	case r.outcome == RequestOutcomeTimeout && r.req.Method().Equal(sip.RequestMethodInvite):
		r.queueLocked(workEvent{kind: workEvtKindFinRes})
	default:
		if tx := r.srvTx; tx != nil {
			md := r.stageMetaLocked(StageUpstream, "", "")
			return []effect{
				r.obsCompletionEffectLocked(),
				func(ctx context.Context) {
					if err := tx.Terminate(ctx, nil); err != nil {
						r.prx.logger(ctx).DebugContext(ctx, "proxy upstream transaction retirement failed",
							slog.Any("proxy_metadata", md),
							slog.Any("error", err),
						)
					}
				},
			}
		}
	}
	return []effect{r.obsCompletionEffectLocked()}
}

// outcomeWithoutResLocked classifies a settled request with no usable
// final response. Accepted cancellation takes precedence over a transaction
// timeout or a downstream non-INVITE 408, which take precedence over other
// send failures. A request with no branch outcomes classifies as a timeout.
func (r *Request) outcomeWithoutResLocked() RequestOutcome {
	// An accepted CANCEL ends the request without a usable final: the
	// original INVITE is answered by a generated 487 rather than the
	// local-timeout 408.
	if r.cancelIntent {
		return RequestOutcomeCancelled
	}
	invite := r.req.Method().Equal(sip.RequestMethodInvite)
	for i := range r.outcomes {
		oc := &r.outcomes[i]
		if errors.Is(oc.Error, sip.ErrTransactionTimedOut) ||
			(!invite && oc.Response != nil && oc.Response.Status().Equal(sip.ResponseStatusRequestTimeout)) {
			return RequestOutcomeTimeout
		}
	}
	if len(r.outcomes) > 0 {
		return RequestOutcomeSendFailure
	}
	return RequestOutcomeTimeout
}

// attachSrvTx claims the admitted upstream server transaction and installs
// the event subscriptions. It runs inside transaction admission, before
// Start, so no transaction event can outrun the association.
func (r *Request) attachSrvTx(tx sip.ServerTransaction) {
	key := tx.Key()
	r.stageSrvTx(tx)
	r.prx.registerSrvReq(key, r)
}

// stageSrvTx claims a server transaction and installs the event
// subscriptions without committing the request index. Restored requests
// bind through this seam before the guarded index commit, so a failed
// install can roll back only its own staged registrations.
func (r *Request) stageSrvTx(tx sip.ServerTransaction) {
	key := tx.Key()
	unbinds := []func(){
		tx.BindStateHandler(sip.TransactionStateHandlerFunc(func(ctx context.Context, from, to sip.TransactionState) {
			r.enqueue(ctx, workEvent{kind: workEvtKindSrvState, from: from, to: to})
		})),
		tx.BindErrorHandler(sip.ErrorHandlerFunc(func(ctx context.Context, err error) {
			r.enqueue(ctx, workEvent{kind: workEvtKindSrvErr, err: err})
		})),
	}

	r.mu.Lock()
	if r.closed {
		// A retired coordinator never accumulates staged subscriptions:
		// they detach immediately instead of leaking past the shutdown.
		r.mu.Unlock()
		for _, unbind := range unbinds {
			unbind()
		}
		return
	}
	r.srvTx = tx
	r.srvKey = key
	if tx.State() == sip.TransactionStateTerminated {
		r.srvGone = true
	}
	r.unbinds = append(r.unbinds, unbinds...)
	r.mu.Unlock()
}

// attachClnTx claims the admitted downstream client transaction and
// installs the event subscriptions. It runs inside transaction admission,
// before Start, so a response received inside the initial send is captured
// and attributed instead of racing the association.
//
// The admission gets its own generation and starts as pending: its events
// are buffered until the attempt runner learns the outer send result and
// commits exactly one admission. A discarded physical transaction — for
// example the failed UDP side of a local size switch that shares the branch
// key — keeps its own generation and can never settle the succeeding
// transaction.
func (r *Request) attachClnTx(tx sip.ClientTransaction, owner *txOwner) {
	key := tx.Key()

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	admGen := r.nextGenLocked()
	adm := &admission{
		tgtID:  owner.tgtID,
		runGen: owner.gen,
		gen:    admGen,
		key:    key,
		tx:     tx,
	}
	owner.adms = append(owner.adms, adm)
	r.pendingAdms[admGen] = adm
	r.mu.Unlock()

	unbinds := []func(){
		tx.BindResponseHandler(sip.InboundResponseHandlerFunc(func(ctx context.Context, res *sip.ResponseEnvelope) {
			r.enqueue(ctx, workEvent{
				kind: workEvtKindClnRes,
				gen:  admGen,
				key:  key,
				res:  res.Clone().(*sip.ResponseEnvelope), //nolint:forcetypeassert // the concrete type is fixed by construction
			})
		})),
		tx.BindStateHandler(sip.TransactionStateHandlerFunc(func(ctx context.Context, from, to sip.TransactionState) {
			r.enqueue(ctx, workEvent{
				kind: workEvtKindClnState,
				gen:  admGen,
				key:  key,
				from: from,
				to:   to,
			})
		})),
		tx.BindErrorHandler(sip.ErrorHandlerFunc(func(ctx context.Context, err error) {
			r.enqueue(ctx, workEvent{
				kind: workEvtKindClnErr,
				gen:  admGen,
				key:  key,
				err:  err,
			})
		})),
	}

	r.mu.Lock()
	if r.closed {
		// A retired coordinator never accumulates staged subscriptions:
		// the fresh binds detach immediately and the staged admission is
		// dropped so the runner can never commit it.
		delete(r.pendingAdms, adm.gen)
		owner.adms = slices.DeleteFunc(owner.adms, func(a *admission) bool {
			return a == adm
		})
		r.mu.Unlock()
		for _, unbind := range unbinds {
			unbind()
		}
		return
	}
	r.unbinds = append(r.unbinds, unbinds...)
	r.mu.Unlock()
}

// preparedRouting transfers an accepted routing result across the pre-send
// promotion boundary, retaining upstream identity separately from working state.
type preparedRouting struct {
	input reqInput
	plan  TargetPlan
}

func newPreparedRouting(origin, working *sip.RequestEnvelope, plan TargetPlan) (preparedRouting, error) {
	if origin == nil || origin.MessageEnvelope == nil || working == nil || working.MessageEnvelope == nil {
		return preparedRouting{}, errors.Wrap(sip.NewInvalidMessageError("missing prepared routing request"))
	}
	input := reqInput{
		origin:  cloneReqEnvelope(origin),
		working: cloneReqEnvelope(working),
	}
	if err := input.origin.Validate(); err != nil {
		return preparedRouting{}, errors.Wrap(err)
	}
	if err := input.working.Validate(); err != nil {
		return preparedRouting{}, errors.Wrap(err)
	}
	owned, err := cloneTargetPlan(plan)
	if err != nil {
		return preparedRouting{}, errors.Wrap(err)
	}
	if !owned.hasTargets() {
		return preparedRouting{}, errors.Wrap(errNoFwdTargets)
	}
	return preparedRouting{input: input, plan: owned}, nil
}

// admitStatefulReq owns one matched stateful request through admission:
// it creates and claims the upstream server transaction, starts it, runs
// authorization, routing preprocess and target resolution exactly once, then
// hands the owned plan to the request coordinator.
//
// A duplicate request maps to the already admitted transaction and is
// consumed by transaction-local retransmission rules, so concurrent
// admissions never repeat authorization or resolution.
func (prx *Proxy) admitStatefulReq(
	ctx context.Context,
	elm *sip.Element,
	route *Route,
	req *sip.RequestEnvelope,
) error {
	return errors.Wrap(prx.admitStatefulRouting(ctx, elm, route, req, nil))
}

// admitStatefulRouting shares transaction ownership, duplicate handling and
// admission-before-Start for ordinary routing and accepted-result promotion.
// Only a winning nil-prepared admission runs application routing policy.
func (prx *Proxy) admitStatefulRouting(
	ctx context.Context,
	elm *sip.Element,
	route *Route,
	origin *sip.RequestEnvelope,
	prepared *preparedRouting,
) error {
	if prepared != nil {
		origin = prepared.input.origin
		if origin == nil || prepared.input.working == nil || !prepared.plan.hasTargets() {
			return errors.Wrap(sip.NewInvalidMessageError("incomplete prepared routing"))
		}
	}
	tp := prx.srvTpOf(elm, origin)
	if tp == nil {
		return errors.Wrap(sip.NewRequestRejectedError(
			sip.NewNoTransportError(),
			slog.LevelError,
			sip.ResponseStatusServerInternalError,
		))
	}

	// The coordinator exists before the transaction: the ownership token in
	// the admission context lets HandleServerTransaction claim the registered
	// transaction and install its subscriptions before Start. The claim
	// stamp carries the operation identity minted once at the claim; a
	// direct admission without it — a restore or an internal probe — still
	// gives the coordinator a usable correlation.
	reqID := claimID(origin)
	if reqID == "" {
		reqID = util.RandString(24)
	}
	req := newReq(ctx, elm, prx, route, origin, reqID)
	ownerCtx := ctxWithTxOwner(ctx, &txOwner{req: req, srv: true})

	srvTx, err := prx.newSrvTx(ownerCtx, elm, route, origin, tp)
	if errors.Is(err, sip.ErrTransactionDuplicate) {
		return errors.Wrap(prx.consumeDupReq(ctx, elm, origin, errors.Wrap(err)))
	}
	if err != nil {
		return errors.Wrap(sip.NewRequestRejectedError(err, slog.LevelError, sip.ResponseStatusServerInternalError))
	}

	ctx = sip.ContextWithTransaction(ctx, srvTx)
	if err := srvTx.Start(ctx); err != nil {
		return errors.Wrap(sip.NewRequestRejectedError(err, slog.LevelError, sip.ResponseStatusServerInternalError))
	}

	// The lifecycle seal may have landed while the admission ran: the
	// request index already refused the registration, so the staged
	// coordinator retires here and the sealed claim answers coherently
	// instead of leaving a live transaction behind.
	if prx.closed.Load() {
		req.shutdown(ctx)
		return errors.Wrap(sip.NewRequestRejectedError(
			NewClosedError(),
			slog.LevelDebug,
			sip.ResponseStatusServiceUnavailable,
		))
	}

	var (
		wReq *sip.RequestEnvelope
		plan TargetPlan
	)
	if prepared != nil {
		wReq, plan = prepared.input.working, prepared.plan
	} else {
		wReq, plan, err = prx.prepareRouting(ctx, elm, route, origin)
		if err != nil {
			return errors.Wrap(err)
		}
	}

	// The admission is won and owned: the handled observation is committed
	// before the coordinator schedules its first selection cycle so it
	// always occupies sequence 1 of the request's event stream.
	req.emitObs(ctx, Event{Kind: EventKindRequestHandled})
	req.begin(ctx, wReq, plan)
	return nil
}

// consumeDupReq completes one lost admission race: the retransmitted
// request is delivered to the already admitted owner transaction, whose
// request identity rewrites the claim stamp before consumption — the
// duplicate emits no observation of its own. A transaction key that
// cannot be rebuilt, or an upstream transaction already gone, reports
// the admission error unchanged. An owner retired from the request index
// between the transaction lookup and the request lookup leaves the
// retransmission's own claim record: no live identity exists to join.
func (prx *Proxy) consumeDupReq(
	ctx context.Context,
	elm *sip.Element,
	req *sip.RequestEnvelope,
	dupErr error,
) error {
	key, keyErr := sip.MakeServerTransactionKey(req)
	if keyErr != nil {
		return errors.Wrap(dupErr)
	}
	existTx, ok := elm.LookupServerTransaction(key)
	if !ok {
		return errors.Wrap(dupErr)
	}

	if owner, ok := prx.loadSrvReq(elm, key); ok {
		// The absorbed retransmission joins the live owner's effective
		// claim — its request identity and mode — rather than keeping a
		// claim record minted under this traversal's configured route.
		stampClaim(req, owner.stageMeta(StageClaim, "", ""))
	}
	if err := existTx.RecvRequest(sip.ContextWithTransaction(ctx, existTx), req); err != nil {
		return errors.Wrap(err)
	}
	return errors.Wrap(errReqConsumed)
}

// srvTpOf picks the server transport for an upstream transaction
// serving req: the transport bound to the request's inbound protocol wins,
// otherwise any tracked transport.
func (prx *Proxy) srvTpOf(elm *sip.Element, req *sip.RequestEnvelope) sip.ServerTransport {
	tp, ok := elm.LookupTransport(req.Transport().Proto)
	if !ok {
		for tp = range elm.AllTransports() {
			break
		}
	}
	return tp
}

// promoteStatefulReq is the pre-send promotion seam of the stateless
// path: a response-eligible request whose deterministic stateless
// invariants cannot be established continues through stateful admission
// before any wire send. The accepted working request and complete plan
// bypass routing policy replay; the original retains transaction identity.
//
// The admission runs under a stateful-mode copy of the route: the
// promoted request is owned by the stateful pipeline and sent through
// client transactions, so every Via it emits must carry the stateful
// ownership mark. The stateless mark is reserved for genuine stateless
// sends — the inbound response path attributes ownership by it — and the
// stored route is never mutated.
func (prx *Proxy) promoteStatefulReq(
	ctx context.Context,
	elm *sip.Element,
	route *Route,
	prepared preparedRouting,
) error {
	if route != nil && route.ForwardMode != ForwardModeStateful {
		st := *route
		st.ForwardMode = ForwardModeStateful
		route = &st
		// The owned promotion copies record the effective mode they
		// continue under: the claiming route name and the operation
		// identity are unchanged, so both copies always carry the same
		// promotion record — an unstamped copy still gets one under a
		// shared minted identity. The app-facing envelope is reconciled
		// to this authoritative claim by the caller once admission wins.
		reqID := claimID(prepared.input.origin)
		if reqID == "" {
			reqID = util.RandString(24)
		}
		for _, env := range []*sip.RequestEnvelope{prepared.input.origin, prepared.input.working} {
			md, ok := MetadataFrom(env.Metadata())
			if !ok {
				md = Metadata{RouteName: route.Name, Stage: StageClaim}
			}
			md.RequestID = reqID
			md.Mode = ForwardModeStateful
			stampClaim(env, md)
		}
	}
	return errors.Wrap(prx.admitStatefulRouting(ctx, elm, route, prepared.input.origin, &prepared))
}

// promoteStatefulResult completes a pre-send promotion for the
// application-facing req: on a winning admission its envelope joins the
// effective claim the owned promotion copies received, and on a lost
// admission race — when the already admitted owner consumed the promoted
// admission of a retransmission that re-traversed the stateless path — it
// joins the winning owner's effective claim, so no stale configured-mode
// record survives either reconciliation. An owner retired from the
// request index leaves this traversal's own claim record: no live
// identity exists to join.
func (prx *Proxy) promoteStatefulResult(
	ctx context.Context,
	elm *sip.Element,
	route *Route,
	req *sip.RequestEnvelope,
	prepared preparedRouting,
) error {
	err := prx.promoteStatefulReq(ctx, elm, route, prepared)
	if !errors.Is(err, errReqConsumed) {
		if err == nil {
			// The promotion was admitted: the app-facing envelope joins
			// the same effective claim the owned promotion copies
			// received, so its inbound record carries the stateful mode
			// the request actually continues under.
			if md, ok := MetadataFrom(prepared.input.origin.Metadata()); ok {
				stampClaim(req, md)
			}
		}
		return errors.Wrap(err)
	}
	if key, keyErr := sip.MakeServerTransactionKey(req); keyErr == nil {
		if owner, ok := prx.loadSrvReq(elm, key); ok {
			// A live owner absorbed the promoted admission: the duplicate
			// inherits the owner's effective claim, not the stateless
			// record this traversal minted before losing the race.
			stampClaim(req, owner.stageMeta(StageClaim, "", ""))
		}
	}
	return errors.Wrap(err)
}

// HandleServerTransaction claims the server transactions this proxy created.
//
// The admission seam runs before transaction Start: when the ownership token
// proves the transaction belongs to a request of this proxy, the coordinator
// association and event subscriptions are installed immediately. Transactions
// without the token — or carrying only an application-controlled route name —
// are ignored.
func (prx *Proxy) HandleServerTransaction(ctx context.Context, tx sip.ServerTransaction) {
	owner, ok := txOwnerFromCtx(ctx)
	if !ok || !owner.srv || owner.req == nil || owner.req.prx != prx {
		return
	}
	owner.req.attachSrvTx(tx)
}

// HandleClientTransaction claims the client transactions this proxy created.
//
// Like [Proxy.HandleServerTransaction] it runs inside admission before Start:
// the transaction is registered into the request context first, so a response
// received inside the initial send is captured and attributed to the attempt
// generation that created the transaction.
func (prx *Proxy) HandleClientTransaction(ctx context.Context, tx sip.ClientTransaction) {
	owner, ok := txOwnerFromCtx(ctx)
	if !ok || owner.srv || owner.req == nil || owner.req.prx != prx {
		return
	}
	owner.req.attachClnTx(tx, owner)
}

// InterceptOutboundRequest rewrites the correlation stamp of an outbound
// request only when the private ownership token proves the send belongs to
// one of this proxy's committed attempts: the bound element must match the
// coordinator's, the request's canonical client transaction key must resolve
// to an attempt record carrying the token's target and admission generation,
// and the coordinator must still be live. The attempt's authoritative forward
// stamp then replaces whatever the envelope carried — a restored transaction
// retransmits its own checkpoint-era request, whose stamp is the record the
// rebuild already committed. Every other send delegates unchanged: no
// request identity, route name, or attempt correlation is ever minted here,
// and an ACK or CANCEL key can never inherit an INVITE attempt's stamp.
func (prx *Proxy) InterceptOutboundRequest(
	ctx context.Context,
	next sip.RequestSender,
	req *sip.RequestEnvelope,
	opts ...sip.SendRequestOptions,
) error {
	owner, ok := txOwnerFromCtx(ctx)
	if !ok || owner.srv || owner.req == nil || owner.req.prx != prx {
		return errors.Wrap(next.SendRequest(ctx, req, opts...))
	}

	r := owner.req
	var md Metadata
	stamp := false
	r.mu.Lock()
	if !r.closed && r.elm != nil {
		if elm, ok := sip.ElementFromContext(ctx); ok && elm == r.elm {
			if key, err := sip.MakeClientTransactionKey(req); err == nil {
				if rec := r.atts[key]; rec != nil && rec.tgtID == owner.tgtID && rec.gen == owner.gen {
					md = r.stageMetaLocked(StageForward, rec.tgtID, rec.attID)
					stamp = true
				}
			}
		}
	}
	r.mu.Unlock()

	if stamp {
		stampForward(req, md)
	}
	return errors.Wrap(next.SendRequest(ctx, req, opts...))
}

// registerSrvReq indexes an owned request by its upstream transaction
// key inside the request's element namespace. A registration racing the
// lifecycle seal is refused and reports false: the caller's post-admission
// seal check retires the coordinator instead of leaving it indexed past
// the close snapshot.
func (prx *Proxy) registerSrvReq(key sip.ServerTransactionKey, req *Request) bool {
	es := prx.getElemState(req.elm, true)
	if es == nil {
		return false
	}

	es.reqsMu.Lock()
	defer es.reqsMu.Unlock()

	if prx.closed.Load() {
		return false
	}
	es.srvReqs[key] = req
	return true
}

// unregisterSrvReq removes the request index entry from the request's
// element namespace if it still names this coordinator.
func (prx *Proxy) unregisterSrvReq(key sip.ServerTransactionKey, req *Request) {
	es := prx.getElemState(req.elm, false)
	if es == nil {
		return
	}
	es.reqsMu.Lock()
	if cur, ok := es.srvReqs[key]; ok && cur == req {
		delete(es.srvReqs, key)
	}
	es.reqsMu.Unlock()
}

// loadSrvReq returns the coordinator associated with an upstream
// transaction key inside the element's namespace. A nil or unseen element
// reports no association and never allocates a scope.
func (prx *Proxy) loadSrvReq(elm *sip.Element, key sip.ServerTransactionKey) (*Request, bool) {
	es := prx.getElemState(elm, false)
	if es == nil {
		return nil, false
	}

	es.reqsMu.Lock()
	defer es.reqsMu.Unlock()

	r, ok := es.srvReqs[key]
	return r, ok
}

// LookupRequest returns the request coordinator associated with the given
// upstream server transaction key inside elm's processing namespace. A nil or
// unseen element reports no association and never allocates a scope: element
// identity is the [*sip.Element] pointer alone.
func (prx *Proxy) LookupRequest(elm *sip.Element, key sip.ServerTransactionKey) (*Request, bool) {
	return prx.loadSrvReq(elm, key)
}

// shutdown retires the coordinator at the proxy lifecycle end. Queued
// decisions and every later enqueue are dropped, armed Timer C deadlines
// disarm, lazy address runners release, the staged transaction
// subscriptions detach, and every still-live owned transaction
// terminates — which also stops its transaction-owned timers, including a
// pending Trying. Every unbind and transaction effect runs outside the
// coordinator guard, so an in-flight drain or observer dispatch already
// past the guard finishes undisturbed and a reentrant unbind cannot
// deadlock.
func (r *Request) shutdown(ctx context.Context) {
	// Retirement effects run under the request's own processing element,
	// never under whichever element the lifecycle context happened to
	// carry: one instance-wide shutdown retires requests claimed on
	// different elements, and transaction callbacks must still resolve
	// the element that claimed them.
	ctx = sip.ContextWithElement(ctx, r.elm)

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	r.queue = nil
	r.finResolving = false
	r.finResGen++

	r.disarmAllTmrsLocked()
	var (
		stops   []func()
		clnTxs  []sip.ClientTransaction
		srvTx   = r.srvTx
		srvGone = r.srvGone
		srvKey  = r.srvKey
		unbinds = r.unbinds
		srvMD   = r.stageMetaLocked(StageUpstream, "", "")
	)
	r.unbinds = nil
	for _, st := range r.trgts {
		if rn := st.runner; rn != nil {
			st.runner = nil
			stops = append(stops, rn.stop)
		}
	}
	// Every collected branch transaction keeps the forward-stage stamp its
	// send boundary owned, so a retirement failure stays correlated to the
	// attempt — or, for a still-pending admission, to its target.
	var txMDs []Metadata
	for _, att := range r.atts {
		if att.tx != nil {
			clnTxs = append(clnTxs, att.tx)
			txMDs = append(txMDs, r.stageMetaLocked(StageForward, att.tgtID, att.attID))
		}
	}
	// A still-pending client-transaction admission owns its transaction the
	// same way a committed attempt does: it must terminate here instead of
	// lingering in the element manager until its own timeout.
	for _, adm := range r.pendingAdms {
		if adm.tx != nil {
			clnTxs = append(clnTxs, adm.tx)
			txMDs = append(txMDs, r.stageMetaLocked(StageForward, adm.tgtID, ""))
		}
	}
	clear(r.pendingAdms)
	r.mu.Unlock()

	for _, stop := range stops {
		stop()
	}
	for _, unbind := range unbinds {
		unbind()
	}
	for i, tx := range clnTxs {
		if err := tx.Terminate(ctx, nil); err != nil {
			r.prx.logger(ctx).DebugContext(ctx, "proxy branch transaction retirement failed",
				slog.Any("proxy_metadata", txMDs[i]),
				slog.Any("error", err),
			)
		}
	}
	if srvTx != nil && !srvGone {
		if err := srvTx.Terminate(ctx, nil); err != nil {
			r.prx.logger(ctx).DebugContext(ctx, "proxy upstream transaction retirement failed",
				slog.Any("proxy_metadata", srvMD),
				slog.Any("error", err),
			)
		}
	}
	// The transaction subscriptions already detached, so no lifecycle
	// event can release the index entry: it is released eagerly here.
	if srvKey.IsValid() {
		r.prx.unregisterSrvReq(srvKey, r)
	}
}
