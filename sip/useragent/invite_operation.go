package useragent

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/util"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
)

// InviteOptions configures a single outgoing INVITE operation.
//
// Timing carries the SIP timing the operation's client transactions and
// dialog close exchanges run on; a zero value leaves every timer at its
// default. Offer is the request body the INVITE carries: it is validated
// and detached before the operation starts. Offerless requests an
// INVITE without an offer — the remote offer arrives in the 2xx — and
// requires a negotiator to answer it; it conflicts with an explicit
// Offer. Negotiator overrides the user agent's configured negotiator
// for this operation; nil falls back to [Options.Negotiator].
//
// The callbacks are observational and bound at operation creation:
// OnProgress reports each received 101–199 response as a detached clone
// — never a bare 100 Trying — and is suppressed once the operation
// settles. OnEarlyMedia reports the first valid tagged 183 preview per
// branch, on the branch's early dialog, before that branch's OnSession.
// OnSession reports every published session in publication order. The
// ordered notification queue serializes OnEarlyMedia before its
// branch's OnSession; no callback may drive ACK, BYE, or closure, and
// none blocks ACKs, publication, or waiters.
type InviteOptions struct {
	Timing       sip.TimingConfig
	Offer        Body
	Offerless    bool
	Negotiator   OfferAnswerNegotiator
	OnProgress   func(context.Context, *sip.ResponseEnvelope)
	OnEarlyMedia func(context.Context, *dialog.Dialog, Body)
	OnSession    func(context.Context, *Session)
}

// InviteOperation is the handle of one in-flight outgoing INVITE.
//
// Keep-all is the only fork policy: every usable branch publishes its
// own session exactly once — after that branch's ACK left the endpoint —
// and no branch is canceled or terminated because a sibling succeeded.
// The handle's lifecycle ends when response observation closes: the
// terminal INVITE client transaction's retransmission window drained
// every admitted event. Published sessions outlive it.
type InviteOperation struct {
	ua     *UserAgent
	timing sip.TimingConfig
	neg    OfferAnswerNegotiator
	opts   InviteOptions
	// offered records whether the wire INVITE carried a nonempty offer
	// body: it decides the 2xx body's negotiation direction and gates
	// early-media preview eligibility.
	offered bool

	// opCtx is the operation-owned context derived from the caller's
	// context; its end is the cancellation commit. obs is the pre-Start
	// transaction observer whose FIFO queue is the only fork stream;
	// notify serializes the ordered application notifications.
	opCtx  context.Context //nolint:containedctx // the operation owns the derived context lifetime
	cancel context.CancelFunc
	obs    *inviteAttemptObserver
	notify *inviteNotifyQueue

	// wireCtx is the operation-owned, bounded wire-cleanup scope handed
	// to the element as the stateful send's CancelContext: it survives
	// the operation context's end so a committed cancellation can still
	// drive the eligible CANCEL and the ACK/BYE exchanges it admits.
	// The coordinator derives it from a parent canceled by wireCancel
	// on forced teardown or operation exit, so no pending CANCEL
	// eligibility wait outlives them.
	wireCtx    context.Context //nolint:containedctx // the operation owns the cleanup scope lifetime
	wireCancel context.CancelFunc

	// done closes when the terminal outcome commits — after observation
	// closed and drained — and exited when every owned worker, the
	// ordered notifier, and the tracked cleanup exchanges finished.
	// firstCh closes at the first session publication.
	done    chan struct{}
	exited  chan struct{}
	firstCh chan struct{}

	// mu guards the branch table, the published session list, the
	// cancellation commit, the send outcome, and the committed result.
	mu       sync.Mutex
	branches map[inviteBranchKey]*inviteBranch
	sessions []*Session
	// canceling records the cancellation commit under mu: the same lock
	// serializes it against publication, so a racing Cancel and publish
	// always see exactly one winner. The operation context's end implies
	// the same outcome.
	canceling bool
	// forced records the forced-teardown commit under mu: cleanup admission after
	// it lands finishes branches locally through [dialogcore.Finish] instead of
	// opening a graceful BYE exchange.
	forced bool
	// settled guards the once-only outcome commit: a canceled operation
	// settles before its wire cleanup drains, then settles again
	// idempotently at observation end.
	settled  bool
	firstRes *sip.ResponseEnvelope
	res      *sip.ResponseEnvelope
	rerr     error
	sendDone bool
	sendRes  *sip.ResponseEnvelope
	sendErr  error

	// cleanupWG tracks the admitted cleanup workers — the per-branch
	// bounded Dialog.Terminate exchanges — so the operation exits only
	// after the wire cleanup it started has run its course.
	cleanupWG sync.WaitGroup
}

// DoInvite starts an outgoing INVITE operation toward target.
//
// The operation uses the endpoint owned by the user agent and derives its
// own context from ctx, so a later cancellation reports a canceled outcome
// and stops new publications without revoking sessions already delivered.
//
// Validation and operation admission are synchronous and precede every
// application callback: the context, endpoint admission, and lifecycle seal
// are settled before the offer is prepared. With a configured negotiator
// and no explicit offer, [OfferAnswerNegotiator.MakeOffer] runs once on
// the admitted operation's context before the initial INVITE is built —
// a lifecycle seal landing during preparation cancels it — and on
// success the application worker starts.
func (ua *UserAgent) DoInvite(ctx context.Context, target sip.AnyURI, opts ...InviteOptions) (*InviteOperation, error) {
	if err := ctx.Err(); err != nil {
		return nil, errors.Wrap(NewCanceledError(err))
	}
	if err := ua.admitEndpoint(); err != nil {
		return nil, errors.Wrap(err)
	}

	elm := ua.elm
	ctx = sip.ContextWithElement(ctx, elm)

	opOpts := util.LastSliceElem(opts, InviteOptions{})

	neg := opOpts.Negotiator
	if neg == nil {
		neg = ua.opts.Negotiator
	}

	opCtx, cancelWithCause := context.WithCancelCause(ctx)
	cancel := func() { cancelWithCause(context.Canceled) }
	// The wire scope is independent of opCtx so an admitted cancellation
	// can still drive CANCEL and late ACK/BYE. Its cleanup timer starts
	// only when opCtx ends, not while the INVITE is active.
	wireParent, wireCancel := context.WithCancel(context.WithoutCancel(opCtx))
	op := &InviteOperation{
		ua:         ua,
		timing:     opOpts.Timing,
		neg:        neg,
		opts:       opOpts,
		opCtx:      opCtx,
		cancel:     cancel,
		wireCancel: wireCancel,
		obs:        newInviteAttemptObserver(ua),
		notify:     newInviteNotifyQueue(),
		done:       make(chan struct{}),
		exited:     make(chan struct{}),
		firstCh:    make(chan struct{}),
	}
	op.branches = make(map[inviteBranchKey]*inviteBranch)

	// Admission precedes every application callback: a sealed agent
	// rejects the operation before the negotiator is ever invoked, and
	// a seal admitted during preparation cancels it through opCtx.
	if err := ua.startInviteOp(op); err != nil {
		wireCancel()
		cancel()
		return nil, errors.Wrap(err)
	}
	// The admitted worker is released on every path that never launches
	// the operation — a preparation error, a seal landing during the
	// synchronous negotiator call, or a panic unwinding through it.
	launched := false
	defer func() {
		if !launched {
			wireCancel()
			cancel()
			close(op.exited)
		}
	}()
	req, err := ua.prepareInvite(opCtx, target, opOpts, neg)
	if cause := opCtx.Err(); cause != nil {
		return nil, errors.Wrap(NewCanceledError(cause))
	}
	if err != nil {
		return nil, errors.Wrap(err)
	}

	op.offered = len(req.Message().Body) > 0
	launched = true
	go op.notify.run()
	go op.coordinate(wireParent, cancelWithCause, req)
	return op, nil
}

// prepareInvite resolves the offer and builds the initial INVITE
// request for an already admitted operation. ctx is the operation
// context, so a lifecycle seal cancels a synchronous negotiator call;
// no application callback runs while a lock is held.
func (ua *UserAgent) prepareInvite(
	ctx context.Context,
	trgt sip.AnyURI,
	opts InviteOptions,
	neg OfferAnswerNegotiator,
) (*sip.RequestEnvelope, error) {
	offer := opts.Offer
	switch {
	case opts.Offerless && (len(offer.Data) > 0 || offer.ContentType != ""):
		return nil, errors.Wrap(NewInvalidRequestError("offerless invite carries an offer"))
	case opts.Offerless && neg == nil:
		return nil, errors.Wrap(NewInvalidRequestError("offerless invite requires a negotiator"))
	case !opts.Offerless && len(offer.Data) == 0 && neg != nil:
		if err := ctx.Err(); err != nil {
			return nil, errors.Wrap(err)
		}
		// The negotiator's offer is produced once, before the request
		// exists: every branch negotiates against this same body.
		made, err := neg.MakeOffer(ctx)
		if err != nil {
			return nil, errors.Wrap(err)
		}
		offer = made
	}

	req, err := ua.buildInviteReq(trgt, offer)
	if err != nil {
		return nil, errors.Wrap(err)
	}
	return req, nil
}

// coordinate is the operation's single coordinator goroutine: it owns
// the event loop over the attempt observer — never a transaction or
// send callback stack — and settles the operation once the send
// finished, response observation closed, and every admitted event
// drained.
//
//nolint:contextcheck // the wire scope is operation-owned, not the coordinator's parent
func (op *InviteOperation) coordinate(
	wireParent context.Context,
	cancelWithCause context.CancelCauseFunc,
	req *sip.RequestEnvelope,
) {
	// The wire-cleanup scope is the parent itself: it ends only on a
	// forced teardown, on operation exit, or on the cleanup deadline a
	// cancellation arms — never on a fixed clock from operation start,
	// so Timer M's response window and a late cleanup always get their
	// full budget.
	op.wireCtx = wireParent
	// The active phase follows opCtx but unblocks early if the wire
	// scope dies first — a forced teardown must wake a parked read.
	activeCtx, cancelActive := context.WithCancel(op.opCtx)
	defer cancelActive()
	stopActive := context.AfterFunc(wireParent, cancelActive)
	defer stopActive()
	// The cancellation commit arms the cleanup deadline: ACK, BYE, and
	// CANCEL work get TimeC measured from the commit, not from
	// operation start.
	stopCleanup := context.AfterFunc(op.opCtx, func() {
		tmr := time.NewTimer(op.timing.TimeC())
		defer tmr.Stop()
		select {
		case <-tmr.C:
			op.wireCancel()
		case <-wireParent.Done():
		}
	})

	defer func() {
		// Disarm first: the exit's own op.cancel must not start a
		// cleanup timer after the operation already completed. An
		// already-admitted cancellation keeps its running timer.
		stopCleanup()
		op.notify.close()
		// Tracked cleanup workers and the ordered notifier finish
		// before the operation reports exit to the agent drain; neither
		// gates the already-published outcome.
		op.cleanupWG.Wait()
		<-op.notify.exited
		op.cancel()
		op.wireCancel()
		close(op.exited)
	}()

	go func() {
		res, err := op.ua.runInviteAttempts(op.opCtx, op.wireCtx, req, op.timing, op.obs, cancelWithCause)
		op.sendFinished(res, errors.Wrap(err))
	}()

	for {
		evt, ok := op.obs.next(activeCtx)
		if !ok || op.wireCtx.Err() != nil || op.forcedCleanup() {
			break
		}
		op.handleEvt(evt)
		op.maybeCloseObs()
	}
	if op.opCtx.Err() != nil {
		// The cancellation commit settles the application outcome
		// before wire cleanup: waiters resolve now, while observation
		// stays open until the still-live transaction windows close so
		// a late fork is still ACKed and torn down. The wire-cleanup
		// scope bounds how long that wait lasts — a forced teardown or
		// the armed cleanup deadline ends it without waiting on dead
		// transactions.
		op.settle(req)
		for {
			evt, ok := op.obs.next(op.wireCtx)
			if !ok || op.wireCtx.Err() != nil || op.forcedCleanup() {
				break
			}
			op.handleEvt(evt)
			op.maybeCloseObs()
		}
	}
	op.obs.close()
	op.obs.discardPending()
	op.sweepBranches()
	op.settle(req)
}

// handleEvt dispatches one observer event: responses drive the branch
// state machine, a terminated attempt retires its unconfirmed early
// branches, and transaction errors need no work — the send outcome
// already carries them.
func (op *InviteOperation) handleEvt(evt inviteAttemptEvent) {
	switch evt.kind {
	case inviteAttEvtKindRes:
		op.handleRes(evt)
	case inviteAttEvtKindState:
		if evt.to == sip.TransactionStateTerminated {
			op.retireEarly(evt.att)
		}
	case inviteAttEvtKindErr:
	}
}

// sendFinished records the send chain's terminal outcome — the stored
// accepted 2xx outranks a leg-cancel error — and retires early branches
// whose attempt was abandoned mid-chain. It runs on the send goroutine.
func (op *InviteOperation) sendFinished(res *sip.ResponseEnvelope, err error) {
	op.mu.Lock()
	op.sendRes = res
	op.sendErr = err
	op.sendDone = true
	op.mu.Unlock()

	// A leg retired by an auth or redirect retry — or by the chain's
	// end — leaves no transaction event to retire its early branches;
	// finish them at this attempt boundary.
	for _, b := range op.branchesSnap() {
		if b.failed.Load() || op.obs.liveAttempt(b.att) {
			continue
		}
		if d := b.diag(); d.Snapshot().State == dialog.StateEarly {
			dialogcore.Finish(d, dialogcore.TerminationReasonExplicit, nil, nil)
		}
	}
	op.maybeCloseObs()
}

// maybeCloseObs ends response observation once the send chain finished
// and no attempt still owns a live transaction window.
func (op *InviteOperation) maybeCloseObs() {
	op.mu.Lock()
	done := op.sendDone
	op.mu.Unlock()

	if done && op.obs.live() == 0 {
		op.obs.close()
	}
}

// endWire commits the operation's forced teardown: cleanup admission
// turns local first — a queued event can no longer open a graceful BYE
// exchange — and only then does the wire-cleanup context end, so no
// pending CANCEL eligibility wait outlives the seal that ran it.
func (op *InviteOperation) endWire() {
	op.forceCleanup()
	op.wireCancel()
}

// forceCleanup switches the operation's cleanup admission to the forced
// path: branches admitted after the flag lands finish locally without a
// BYE. The commit is idempotent and affects only later admissions — an
// exchange already in flight keeps its own lifecycle.
func (op *InviteOperation) forceCleanup() {
	op.mu.Lock()
	op.forced = true
	op.mu.Unlock()
}

// forcedCleanup reports whether cleanup admission must finish branches
// locally instead of running the graceful BYE exchange.
func (op *InviteOperation) forcedCleanup() bool {
	op.mu.Lock()
	defer op.mu.Unlock()
	return op.forced
}

// Cancel commits the operation's cancellation: no further progress,
// preview, or session publication happens, and the element's automatic
// CANCEL path ends each still-pending INVITE transaction once — the
// element owns the wire CANCEL, so no competing or per-tag CANCEL is
// ever issued, and an already accepted transaction is never canceled.
// Sessions published before the commit stay owned by the application;
// a late successful fork is ACKed and torn down through the cleanup
// path instead of publishing.
//
// The commit is idempotent and settles the application outcome before
// wire cleanup runs — Wait and First resolve promptly while ACK/BYE
// work continues inside the operation's bounded cleanup window. A done
// ctx only rejects this call; it never vetoes a commit already made.
func (op *InviteOperation) Cancel(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return errors.Wrap(err)
	}

	op.mu.Lock()
	op.canceling = true
	op.mu.Unlock()
	// Ending the operation context is the single signal: the element's
	// eligible-pending-transaction CANCEL path owns the wire CANCEL,
	// and the coordinator settles the application outcome.
	op.cancel()
	return nil
}

// errInviteRedirectDeadline is the private context cause a redirect
// policy's shared timeout stamps on the operation's cancellation, so
// settlement can distinguish the policy deadline from a caller cancel.
const errInviteRedirectDeadline errors.Error = "invite redirect policy deadline exceeded"

// settle commits the terminal outcome exactly once: a canceled or
// force-torn-down operation reports ErrCanceled, a redirect policy
// deadline reports its wrapped context deadline, a published operation
// reports the first published 2xx, and an unpublished one classifies
// its send outcome — ErrInviteDeclined for a SIP decline,
// ErrInviteNoUsableSession when no successful fork could publish. The
// forced commit can precede the operation context's end, so the
// mu-held flags settle it when the ctx still looks live.
func (op *InviteOperation) settle(req *sip.RequestEnvelope) {
	op.mu.Lock()
	if op.settled {
		op.mu.Unlock()
		return
	}
	op.settled = true

	var res *sip.ResponseEnvelope
	var rerr error
	outcome := "established"
	switch {
	case errors.Is(context.Cause(op.opCtx), errInviteRedirectDeadline):
		// The policy's send clock committed the operation; report the
		// deadline itself, never a caller cancellation.
		rerr = context.DeadlineExceeded
		outcome = "deadline"
	case op.opCtx.Err() != nil:
		rerr = NewCanceledError(op.opCtx.Err())
		outcome = "canceled"
	case op.canceling || op.forced:
		rerr = NewCanceledError(context.Canceled)
		outcome = "canceled"
	case len(op.sessions) > 0:
		res = op.firstRes
	default:
		res = op.sendRes
		switch {
		case op.sendErr != nil:
			rerr = op.sendErr
			outcome = "send_failed"
		case res == nil:
			rerr = NewNoFinalResponseError()
			outcome = "no_final_response"
		case res.Status().IsSuccessful():
			rerr = NewInviteNoUsableSessionError()
			outcome = "no_usable_session"
		default:
			rerr = NewInviteDeclinedError()
			outcome = "declined"
		}
	}

	op.res = res
	op.rerr = rerr
	op.mu.Unlock()

	close(op.done)

	if logger := op.ua.opts.Logger; logger.Enabled(op.opCtx, slog.LevelDebug) {
		callID, _ := req.Headers().CallID()
		var response slog.Attr
		if res != nil {
			response = slog.Any("response", res)
		}
		logger.DebugContext(op.opCtx, "user agent invite completed",
			slog.String("call_id", string(callID)),
			slog.String("outcome", outcome),
			response,
		)
	}
}

// First waits for the first published session or the operation's
// terminal outcome. The returned handle is the stable first
// publication — it never changes once committed — and a failed outcome
// reports the operation's terminal error. A done ctx only fails this
// waiter; it never cancels the operation.
func (op *InviteOperation) First(ctx context.Context) (*Session, error) {
	// A published handle always outranks the terminal outcome: after
	// settle both channels are closed, so every outcome branch rechecks
	// the first handle instead of racing firstCh for selection.
	select {
	case <-op.firstCh:
		return op.firstSess(), nil
	case <-op.done:
		if s := op.firstSess(); s != nil {
			return s, nil
		}
		return nil, errors.Wrap(op.errOutcome())
	case <-ctx.Done():
		select {
		case <-op.firstCh:
			return op.firstSess(), nil
		case <-op.done:
			if s := op.firstSess(); s != nil {
				return s, nil
			}
			return nil, errors.Wrap(op.errOutcome())
		default:
			return nil, errors.Wrap(ctx.Err())
		}
	}
}

// Sessions returns a detached slice of the currently published session
// handles, in publication order. Mutating the slice never affects the
// operation, and a session that already closed stays listed: the slice
// is the publication history, not a liveness view.
func (op *InviteOperation) Sessions() []*Session {
	op.mu.Lock()
	defer op.mu.Unlock()

	out := make([]*Session, len(op.sessions))
	copy(out, op.sessions)
	return out
}

// Wait blocks until the operation commits its terminal outcome — the
// end of response observation — and returns the stored response with
// the committed error. It never waits for published sessions to close.
// Repeated and concurrent calls resolve through independent detached
// clones, and a done ctx only fails this waiter.
func (op *InviteOperation) Wait(ctx context.Context) (*sip.ResponseEnvelope, error) {
	select {
	case <-op.done:
		return errors.Wrap2(op.outcome())
	case <-ctx.Done():
		select {
		case <-op.done:
			return errors.Wrap2(op.outcome())
		default:
			return nil, errors.Wrap(ctx.Err())
		}
	}
}

// Done returns a channel closed once the operation commits its terminal
// outcome — for every outcome including cancellation.
func (op *InviteOperation) Done() <-chan struct{} { return op.done }

// outcome returns a detached copy of the committed result.
func (op *InviteOperation) outcome() (*sip.ResponseEnvelope, error) {
	op.mu.Lock()
	defer op.mu.Unlock()
	return cloneOpRes(op.res), errors.Wrap(op.rerr)
}

// errOutcome returns the committed terminal error alone.
func (op *InviteOperation) errOutcome() error {
	op.mu.Lock()
	defer op.mu.Unlock()
	return errors.Wrap(op.rerr)
}

// firstSess returns the stable first published session.
func (op *InviteOperation) firstSess() *Session {
	op.mu.Lock()
	defer op.mu.Unlock()

	if len(op.sessions) == 0 {
		return nil
	}
	return op.sessions[0]
}

// startInviteOp admits an outgoing INVITE operation and registers it
// for the lifecycle drain, inside the same seal critical section as the
// other registries: a sealed or never-initialized agent reports
// [ErrClosed]. The releaser follows exited — after the notifier and
// cleanup workers finished — so the drain covers every owned worker.
func (ua *UserAgent) startInviteOp(op *InviteOperation) error {
	ua.mu.Lock()
	if err := ua.admitEndpointLocked(); err != nil {
		ua.mu.Unlock()
		return errors.Wrap(err)
	}
	if ua.inviteOps == nil {
		ua.inviteOps = make(map[*InviteOperation]struct{})
	}
	ua.inviteOps[op] = struct{}{}
	ua.workers.Add(1)
	ua.mu.Unlock()

	go func() {
		<-op.exited
		ua.mu.Lock()
		delete(ua.inviteOps, op)
		ua.mu.Unlock()
		ua.workers.Done()
	}()
	return nil
}

// inviteNotifyQueue serializes the operation's ordered notification
// callbacks — OnEarlyMedia and OnSession — on one worker. Enqueueing
// never blocks, so a stalled callback can never delay protocol work;
// the worker drains every queued notification even after close, which
// only ends the wait for further events.
type inviteNotifyQueue struct {
	sig    chan struct{}
	done   chan struct{}
	exited chan struct{}

	mu sync.Mutex
	q  []func()
}

func newInviteNotifyQueue() *inviteNotifyQueue {
	return &inviteNotifyQueue{
		sig:    make(chan struct{}, 1),
		done:   make(chan struct{}),
		exited: make(chan struct{}),
	}
}

// push appends fn to the ordered queue. It never blocks.
func (q *inviteNotifyQueue) push(fn func()) {
	if fn == nil {
		return
	}

	q.mu.Lock()
	q.q = append(q.q, fn)
	q.mu.Unlock()

	select {
	case q.sig <- struct{}{}:
	default:
	}
}

// close ends the wait for further notifications; already queued
// callbacks still drain.
func (q *inviteNotifyQueue) close() { close(q.done) }

// run is the single delivery worker: callbacks run one at a time, in
// enqueue order, outside every protocol lock.
func (q *inviteNotifyQueue) run() {
	defer close(q.exited)
	for {
		select {
		case <-q.sig:
		case <-q.done:
		}

		for {
			q.mu.Lock()
			if len(q.q) == 0 {
				q.mu.Unlock()
				break
			}
			fn := q.q[0]
			q.q[0] = nil
			q.q = q.q[1:]
			q.mu.Unlock()
			fn()
		}

		select {
		case <-q.done:
		default:
			continue
		}

		q.mu.Lock()
		empty := len(q.q) == 0
		q.mu.Unlock()

		if empty {
			return
		}
	}
}
