package useragent

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/util"
	"github.com/ghettovoice/gosip/sip"
)

// inviteAttemptCtxKey stamps a send context with the INVITE leg that owns
// every client transaction admitted through it. The stored value is the
// private *inviteAttemptLeg the attempt runner created for one logical
// send.
type inviteAttemptCtxKey struct{}

// inviteAttemptEventKind identifies one unit of observed attempt work.
type inviteAttemptEventKind uint8

const (
	// inviteAttemptEvtRes carries a detached inbound response copy.
	inviteAttemptEvtRes inviteAttemptEventKind = iota + 1
	// inviteAttemptEvtState carries a client transaction state transition.
	inviteAttemptEvtState
	// inviteAttemptEvtErr carries a client transaction error report.
	inviteAttemptEvtErr
)

// inviteAttemptEvent is one detached observation of a real client
// transaction attempt. Transaction callbacks only copy data into an event
// and enqueue it; every payload is an owned value or clone, never a live
// protocol object shared with the transaction.
type inviteAttemptEvent struct {
	kind inviteAttemptEventKind
	att  *inviteAttempt
	req  *sip.RequestEnvelope
	res  *sip.ResponseEnvelope
	from sip.TransactionState
	to   sip.TransactionState
	err  error
}

// inviteAttempt records one admitted client transaction together with the
// logical send leg that created it. req is the detached request copy taken
// at admission so every event correlates with the real request and
// transaction key. accepted marks that the transaction produced a
// successful response, which keeps the attempt bound through the rest of
// its Timer M window. unbinds collects the handler detachers registered at
// admission under mu; a release racing a late binding detaches it
// immediately.
type inviteAttempt struct {
	leg      *inviteAttemptLeg
	tx       sip.ClientTransaction
	key      sip.ClientTransactionKey
	req      *sip.RequestEnvelope
	accepted atomic.Bool

	mu       sync.Mutex
	unbinds  []func()
	released bool
}

// addUnbind stores a handler detacher, or runs it immediately when the
// attempt was already released, so a binding racing teardown never leaks.
func (att *inviteAttempt) addUnbind(unbind func()) {
	att.mu.Lock()
	if att.released {
		att.mu.Unlock()
		unbind()
		return
	}
	att.unbinds = append(att.unbinds, unbind)
	att.mu.Unlock()
}

// release detaches every bound handler exactly once; later calls are
// no-ops, so teardown is safe against concurrent delivery.
func (att *inviteAttempt) release() {
	att.mu.Lock()
	if att.released {
		att.mu.Unlock()
		return
	}
	att.released = true
	unbinds := att.unbinds
	att.unbinds = nil
	att.mu.Unlock()
	for _, unbind := range unbinds {
		unbind()
	}
}

// inviteAttemptLeg is one logical send of an outbound INVITE operation:
// the initial request or one authentication or redirect retry. It owns
// the stamped send context — every transaction the element creates for
// the send is admitted under it — and the successful branch observed for
// it. cancel unwinds the leg's send context; it is assigned before the
// leg's send starts, which is before any of the leg's transactions can
// exist, so the handlers reading it are already ordered after the write.
type inviteAttemptLeg struct {
	obs    *inviteAttemptObserver
	cancel context.CancelFunc
	// accepted holds the most recent successful response observed for the
	// leg, matching LastResponse freshness. It is set by the response
	// callback the moment a 2xx reaches a bound transaction.
	accepted atomic.Pointer[sip.ResponseEnvelope]
}

// noteAccepted records a successful branch for the leg and unblocks its
// send: once a 2xx is observed the logical send is decided even when the
// element's confirmation is still waiting for an outcome the response
// window already consumed.
func (leg *inviteAttemptLeg) noteAccepted(res *sip.ResponseEnvelope) {
	leg.accepted.Store(res)
	if leg.cancel != nil {
		leg.cancel()
	}
}

// acceptedRes reports the latest successful branch response observed for
// the leg, or nil when none was seen.
func (leg *inviteAttemptLeg) acceptedRes() *sip.ResponseEnvelope {
	return leg.accepted.Load()
}

// retire detaches the leg's attempts that never produced a successful
// response and whose transaction window already closed: only the
// abandoned attempt's own early branches are retired. Accepted attempts
// stay bound so their response window remains covered through Timer M,
// and a still-pending attempt stays bound until its transaction
// terminates — a leg can only end with a live transaction when its send
// context died, and that transaction may still produce the very late
// forks a canceled operation must ACK and tear down.
func (leg *inviteAttemptLeg) retire() {
	obs := leg.obs
	obs.mu.Lock()
	var cands []*inviteAttempt
	for _, att := range obs.attempts {
		if att.leg == leg && !att.accepted.Load() {
			cands = append(cands, att)
		}
	}
	obs.mu.Unlock()
	for _, att := range cands {
		// Transaction state is read outside the observer lock: state
		// deliveries enqueue under it, so the lock order must never
		// invert. A pending transaction stays bound so its very late
		// forks still reach the observer.
		if st := att.tx.State(); st == sip.TransactionStateCalling || st == sip.TransactionStateProceeding {
			continue
		}
		obs.releaseAttempt(att.key)
	}
}

// inviteAttemptObserver collects detached events from the real client
// transactions an outbound INVITE operation creates. Transactions are
// admitted in the private endpoint adapter before they start —
// through the send context the attempt runner stamps for each logical
// send leg — so every response, state transition, and error the
// transaction produces is observed even when it is delivered before the
// element's send call returns.
//
// Handlers bound on the actual transactions only enqueue owned copies:
// they never block a transaction callback stack and never call back into
// a transaction. Consumers read events in arrival order through next;
// close ends the stream, releases every surviving binding, and is
// idempotent and safe against concurrent delivery. An attempt that
// produced a successful response stays bound until the transaction
// terminates — Timer M covers the rest of its response window.
type inviteAttemptObserver struct {
	ua  *UserAgent
	elm *sip.Element

	// notify signals an idle-to-nonempty queue transition; done unblocks
	// waiters once the stream is closed. A single consumer drains the
	// queue, so FIFO arrival order is preserved.
	notify chan struct{}
	done   chan struct{}

	mu       sync.Mutex
	attempts map[sip.ClientTransactionKey]*inviteAttempt
	queue    []inviteAttemptEvent
	closed   bool
}

func newInviteAttemptObs(ua *UserAgent, elm *sip.Element) *inviteAttemptObserver {
	return &inviteAttemptObserver{
		ua:       ua,
		elm:      elm,
		notify:   make(chan struct{}, 1),
		done:     make(chan struct{}),
		attempts: make(map[sip.ClientTransactionKey]*inviteAttempt),
	}
}

// beginLeg starts a logical send leg: the attempt runner stamps the send
// context with it, and every transaction created under that context is
// admitted as one of the leg's attempts.
func (obs *inviteAttemptObserver) beginLeg() *inviteAttemptLeg {
	return &inviteAttemptLeg{obs: obs}
}

// admit binds the observer to an actual client transaction in the
// pre-Start window. The attempt record is installed before any handler is
// bound: binding may synchronously deliver events that are already
// pending, and those callbacks must find the record they enqueue for.
func (obs *inviteAttemptObserver) admit(leg *inviteAttemptLeg, tx sip.ClientTransaction) {
	att := &inviteAttempt{
		leg: leg,
		tx:  tx,
		key: tx.Key(),
		req: tx.Request(),
	}

	obs.mu.Lock()
	if obs.closed {
		obs.mu.Unlock()
		return
	}
	obs.attempts[att.key] = att
	obs.mu.Unlock()

	att.addUnbind(tx.BindResponseHandler(sip.InboundResponseHandlerFunc(
		func(_ context.Context, res *sip.ResponseEnvelope) { obs.noteRes(att, res) },
	)))
	att.addUnbind(tx.BindStateHandler(sip.TransactionStateHandlerFunc(
		func(_ context.Context, from, to sip.TransactionState) { obs.noteState(att, from, to) },
	)))
	att.addUnbind(tx.BindErrorHandler(sip.ErrorHandlerFunc(func(_ context.Context, err error) { obs.noteErr(att, err) })))
}

// noteRes enqueues a detached response event. A successful status also
// marks the attempt and records the branch outcome for the leg's retry
// gate.
func (obs *inviteAttemptObserver) noteRes(att *inviteAttempt, res *sip.ResponseEnvelope) {
	if res == nil {
		return
	}

	det := res.Clone().(*sip.ResponseEnvelope) //nolint:forcetypeassert // Clone preserves the concrete envelope type
	if det.Status().IsSuccessful() {
		att.accepted.Store(true)
		att.leg.noteAccepted(det)
	}
	obs.enqueue(inviteAttemptEvent{
		kind: inviteAttemptEvtRes,
		att:  att,
		req:  att.req,
		res:  det,
	})
}

// noteState enqueues a state transition event. Termination ends the
// attempt's observation window: its bindings are released so a dead
// transaction cannot accumulate observers.
func (obs *inviteAttemptObserver) noteState(att *inviteAttempt, from, to sip.TransactionState) {
	obs.enqueue(inviteAttemptEvent{
		kind: inviteAttemptEvtState,
		att:  att,
		req:  att.req,
		from: from,
		to:   to,
	})
	if to == sip.TransactionStateTerminated {
		obs.releaseAttempt(att.key)
	}
}

// noteErr enqueues a detached transaction error event.
func (obs *inviteAttemptObserver) noteErr(att *inviteAttempt, err error) {
	obs.enqueue(inviteAttemptEvent{
		kind: inviteAttemptEvtErr,
		att:  att,
		req:  att.req,
		err:  errors.Wrap(err),
	})
}

// enqueue appends an event unless the stream is closed. It never blocks:
// transaction callbacks only copy and enqueue.
func (obs *inviteAttemptObserver) enqueue(ev inviteAttemptEvent) {
	obs.mu.Lock()
	if obs.closed {
		obs.mu.Unlock()
		return
	}

	empty := len(obs.queue) == 0
	obs.queue = append(obs.queue, ev)
	obs.mu.Unlock()

	if empty {
		select {
		case obs.notify <- struct{}{}:
		default:
		}
	}
}

// next returns the next queued event in arrival order. The second result
// is false once the stream is closed and drained, or when ctx ends. A
// done consumer context stops delivery even while events remain queued,
// so a canceled outcome settles before the backlog drains; with a live
// context, queued events are still delivered after close.
func (obs *inviteAttemptObserver) next(ctx context.Context) (inviteAttemptEvent, bool) {
	for ctx.Err() == nil {
		obs.mu.Lock()
		if len(obs.queue) > 0 {
			ev := obs.queue[0]
			obs.queue[0] = inviteAttemptEvent{}
			obs.queue = obs.queue[1:]
			obs.mu.Unlock()
			return ev, true
		}
		closed := obs.closed
		obs.mu.Unlock()

		if closed {
			return inviteAttemptEvent{}, false
		}

		select {
		case <-obs.notify:
		case <-obs.done:
		case <-ctx.Done():
			return inviteAttemptEvent{}, false
		}
	}
	return inviteAttemptEvent{}, false
}

// live reports the number of attempts still bound to their
// transactions: the responses an accepted attempt's window may still
// produce keep it counted until termination.
func (obs *inviteAttemptObserver) live() int {
	obs.mu.Lock()
	defer obs.mu.Unlock()
	return len(obs.attempts)
}

// liveAttempt reports whether att is still bound: a retired or
// terminated attempt can produce no further events, so its early
// branches reach their boundary without another event.
func (obs *inviteAttemptObserver) liveAttempt(att *inviteAttempt) bool {
	if att == nil {
		return false
	}

	obs.mu.Lock()
	defer obs.mu.Unlock()

	_, ok := obs.attempts[att.key]
	return ok
}

// releaseAttempt detaches one attempt's bindings and drops its record.
// It is idempotent: concurrent termination, retirement, and teardown
// paths each see their own no-op.
func (obs *inviteAttemptObserver) releaseAttempt(key sip.ClientTransactionKey) {
	obs.mu.Lock()
	att, ok := obs.attempts[key]
	if ok {
		delete(obs.attempts, key)
	}
	obs.mu.Unlock()

	if ok {
		att.release()
	}
}

// close ends the event stream and detaches every surviving binding.
// Queued events remain readable, but a delivery racing teardown sees the
// closed queue and drops its event.
func (obs *inviteAttemptObserver) close() {
	obs.mu.Lock()
	if obs.closed {
		obs.mu.Unlock()
		return
	}
	obs.closed = true
	atts := make([]*inviteAttempt, 0, len(obs.attempts))
	for _, att := range obs.attempts {
		atts = append(atts, att)
	}
	clear(obs.attempts)
	obs.mu.Unlock()

	for _, att := range atts {
		att.release()
	}
	close(obs.done)
}

// discardPending drops every queued but undelivered event. It runs only
// after close, when enqueue already refuses later writes and the queue
// can never regrow.
func (obs *inviteAttemptObserver) discardPending() {
	obs.mu.Lock()
	obs.queue = nil
	obs.mu.Unlock()
}

// handleClientTransaction implements the pre-Start client-transaction
// admission half of the private endpoint adapter. The transaction manager
// invokes it after a client transaction is registered and before it starts, inside the send context
// the attempt runner stamped with the owning INVITE leg. Only INVITE
// transactions created under a stamped context on the observer's element
// are admitted; foreign, non-INVITE, and cross-element transactions are
// left untouched.
func (ua *UserAgent) handleClientTransaction(ctx context.Context, tx sip.ClientTransaction) {
	if util.IsNil(tx) || tx.Type() != sip.TransactionTypeClientInvite {
		return
	}

	if cl, ok := ctx.Value(reInviteClientCtxKey{}).(*reInviteClient); ok &&
		cl != nil && cl.ua == ua {
		if elm, ok := sip.ElementFromContext(ctx); !ok || elm != cl.elm {
			return
		}
		cl.bind(tx)
		return
	}

	leg, ok := ctx.Value(inviteAttemptCtxKey{}).(*inviteAttemptLeg)
	if !ok || leg == nil || leg.obs == nil || leg.obs.ua != ua {
		return
	}

	if elm, ok := sip.ElementFromContext(ctx); !ok || elm != leg.obs.elm {
		return
	}

	leg.obs.admit(leg, tx)
}

// runInviteAttempts performs an outbound INVITE operation's logical sends
// through elm while feeding every observed attempt event to observer.
// Each logical send — the initial request and every authentication or
// redirect retry — runs on a stamped leg context so the transactions the
// element creates are admitted by the pre-Start observer; the observer,
// never [sip.Element]'s progress hook, is the only source of provisional
// and 2xx events.
//
// RFC 3263 candidate policy stays inside [sip.Element.SendRequestStateful]:
// its OnAttemptError snapshots the 503 that ended one candidate of the
// current logical send, so an exhausted resolution reports the captured
// response together with the element's own error, a later candidate
// success discards it, and transport-only failures produce no fabricated
// response. The selected transaction's LastResponse drives the nextSend
// retry decision only; it is never used to enumerate forks. A successful
// branch observed on the leg outranks every other send outcome and never
// lets another logical retry start. Event delivery does not wait for the
// send call to return: callbacks enqueue detached copies while
// [sip.Element.SendRequestStateful] is still waiting for a final.
//
// cancelCtx is the operation-owned wire-cleanup scope forwarded to the
// element as [sip.SendRequestStatefulOptions.CancelContext]: it bounds
// the element's automatic CANCEL after the send context ends without
// tying that work to the canceled send. cancelOperation, when non-nil,
// commits the operation's own context with the private
// [errInviteRedirectDeadline] cause when the policy's send clock wins —
// ending publication and arming the cleanup deadline while the wire
// scope itself stays open for the admitted CANCEL and late ACK/BYE.
func (ua *UserAgent) runInviteAttempts(
	ctx context.Context,
	cancelCtx context.Context,
	elm *sip.Element,
	req *sip.RequestEnvelope,
	timing sip.TimingConfig,
	observer *inviteAttemptObserver,
	cancelOperation context.CancelCauseFunc,
) (*sip.ResponseEnvelope, error) {
	// The redirect tracker shares the operation context and the send
	// budget exactly as in runOp: the policy deadline bounds the whole
	// chain and the initial target seeds the visited set at depth 0.
	var rs *redirectState
	if policy := ua.opts.RedirectPolicy; policy != nil {
		sendCtx, cancelSend := context.WithTimeoutCause(ctx, policy.Timeout, errInviteRedirectDeadline)
		ctx = sendCtx
		rs = &redirectState{policy: *policy, visited: []sip.AnyURI{req.URI()}}
		// The timeout commit is asynchronous: it cancels the operation
		// context while the element may still be waiting for the
		// provisional that permits its automatic CANCEL. The deferred
		// check covers the clock winning between the send's return and
		// this goroutine's AfterFunc delivery; the cause commit is
		// idempotent, so an earlier caller cancellation keeps its own
		// cause.
		onTimeout := func() {
			if cancelOperation != nil && errors.Is(context.Cause(sendCtx), errInviteRedirectDeadline) {
				cancelOperation(errInviteRedirectDeadline)
			}
		}
		stopTimeout := context.AfterFunc(sendCtx, onTimeout)
		defer func() {
			cancelSend()
			stopTimeout()
			onTimeout()
		}()
	}

	// authSends counts the authentication retries sent on the wire. It is
	// operation-wide and never resets, so a redirect hop shares the same
	// bound when redirect retargeting lands.
	var authSends int
	for {
		if rs != nil {
			rs.sends++
		}

		// One leg per logical send: the stamped context claims every
		// transaction the element creates for it. The leg context is
		// canceled by the first observed successful branch, which also
		// unwinds a send whose confirmation missed an outcome the
		// observer already has.
		leg := observer.beginLeg()
		stamped := context.WithValue(ctx, inviteAttemptCtxKey{}, leg)
		legCtx, legCancel := context.WithCancel(stamped)
		leg.cancel = legCancel

		tx, unavailable, err := ua.sendInviteLeg(legCtx, cancelCtx, elm, req, timing)
		legCancel()
		leg.retire()

		// A successful branch outranks the send result: the send call
		// may legitimately report the leg context that the branch
		// canceled.
		if acc := leg.acceptedRes(); acc != nil {
			return acc, nil
		}
		if err != nil {
			return unavailable, errors.Wrap(err)
		}

		var res *sip.ResponseEnvelope
		if !util.IsNil(tx) {
			res = tx.LastResponse()
		}
		if res == nil {
			return nil, errors.Wrap(NewNoFinalResponseError())
		}

		next, out, err := ua.nextSend(ctx, tx.Request(), res, rs, &authSends)
		if err != nil {
			return out, err
		}
		if next == nil {
			return out, nil
		}
		// A success observed while the retry was being computed ends the
		// chain instead of producing another wire leg.
		if acc := leg.acceptedRes(); acc != nil {
			return acc, nil
		}
		req = next
	}
}

// sendInviteLeg performs one logical INVITE send through elm and reports
// the selected transaction together with the 503 captured while the send
// exhausted its candidates. The 503 snapshot is the response part of the
// send result, not a decision input: transport and timeout failures carry
// no response and fabricate none. cancelCtx bounds the element's
// automatic CANCEL independently of the leg's own send context.
func (ua *UserAgent) sendInviteLeg(
	ctx context.Context,
	cancelCtx context.Context,
	elm *sip.Element,
	req *sip.RequestEnvelope,
	timing sip.TimingConfig,
) (sip.ClientTransaction, *sip.ResponseEnvelope, error) {
	var unavailable *sip.ResponseEnvelope
	tx, err := elm.SendRequestStateful(ctx, req, sip.SendRequestStatefulOptions{
		Timing:        timing,
		Logger:        ua.opts.Logger,
		CancelContext: cancelCtx,
		OnAttemptError: func(_ context.Context, _ *sip.RequestAttempt, attErr error) bool {
			// Snapshot the 503 that ended this candidate and leave
			// iteration enabled; transport and timeout failures carry no
			// response and fabricate none.
			if raErr, ok := errors.AsType[*sip.RequestAttemptError](attErr); ok &&
				raErr.Transaction != nil {
				if res := raErr.Transaction.LastResponse(); res != nil &&
					res.Status().Equal(sip.ResponseStatusServiceUnavailable) {
					unavailable = res
				}
			}
			return true
		},
	})
	return tx, unavailable, errors.Wrap(err)
}
