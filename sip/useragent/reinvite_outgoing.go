package useragent

import (
	"context"
	"iter"
	"log/slog"
	"sync"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/shared"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
)

// reInviteClnCtxKey stamps the re-INVITE send context with the client
// that owns the exchange, so the private endpoint adapter admits
// the exact transaction the element registers before it starts.
type reInviteClnCtxKey struct{}

// reInviteClnEvent is one detached observation of the re-INVITE
// transaction: either a cloned final response or a terminal state marker
// after which the transaction's LastError is stable.
type reInviteClnEvent struct {
	res   *sip.ResponseEnvelope // detached clone; nil for state events
	state sip.TransactionState  // zero for response events
}

// reInviteClient observes the single client transaction of one outgoing
// re-INVITE exchange. Transaction handlers bound at registration only
// enqueue detached copies and wake the worker — they never call back
// into a transaction, transport, or session. The worker drains the queue
// in arrival order; the caller-facing result commits exactly once under
// mu, racing caller cancellation so whichever commits first wins.
type reInviteClient struct {
	ua              *UserAgent
	sess            *Session
	slot            *reInviteSlot
	releaseExchange func()

	notify          chan struct{}
	done            chan struct{}
	cancelRequested chan struct{}

	wireCtx      context.Context //nolint:containedctx // detached protocol scope, revocable by UA lifecycle
	endWire      context.CancelFunc
	pendingCtx   context.Context //nolint:containedctx // separate from accepted ACK replay
	endPending   context.CancelFunc
	denyDecision context.CancelFunc
	timing       sip.TimingConfig

	mu             sync.Mutex
	queue          shared.Queue[reInviteClnEvent]
	txKey          sip.ClientTransactionKey
	hasTx          bool
	unbinds        []func()
	res            *sip.ResponseEnvelope
	err            error
	settled        bool
	canceled       bool
	closed         bool
	cancelTmr      *time.Timer
	cancelDeadline time.Time
}

func newReInviteClient(ctx context.Context, ua *UserAgent, sess *Session, slot *reInviteSlot) *reInviteClient {
	timing := dialogcore.ReInviteTiming(sess.Dialog())
	wireCtx, endWire := context.WithCancel(context.WithoutCancel(ctx))
	pendingCtx, endPending := context.WithTimeout(wireCtx, timing.TimeC()+timing.TimeM())
	cl := &reInviteClient{
		ua:              ua,
		sess:            sess,
		slot:            slot,
		notify:          make(chan struct{}, 1),
		done:            make(chan struct{}),
		cancelRequested: make(chan struct{}),
		wireCtx:         wireCtx,
		endWire:         endWire,
		pendingCtx:      pendingCtx,
		endPending:      endPending,
		timing:          timing,
	}
	return cl
}

// bind attaches the client to its one transaction in the pre-Start
// window. Only the first transaction admitted under the stamped context
// is bound; handlers enqueue owned copies so even a response delivered
// synchronously inside the first send is observed by the worker. The
// owned detachers are recorded after both synchronous Bind calls: the
// worker — the only caller of detach — cannot reach detach before the
// registration and first send inside StartReInvite return, so the
// detachers are always fully recorded before they can run.
func (cl *reInviteClient) bind(tx sip.ClientTransaction) {
	cl.mu.Lock()
	if cl.hasTx || cl.closed {
		cl.mu.Unlock()
		return
	}
	cl.hasTx = true
	cl.txKey = tx.Key()
	cl.mu.Unlock()

	cl.ua.retainOutReInvite(cl.wireCtx, tx)

	unbindRes := tx.BindResponseHandler(sip.InboundResponseHandlerFunc(
		func(_ context.Context, res *sip.ResponseEnvelope) {
			if res == nil || res.Status().IsProvisional() {
				return
			}
			cl.push(reInviteClnEvent{res: res.Clone().(*sip.ResponseEnvelope)}) //nolint:forcetypeassert // Clone preserves the concrete type
		},
	))
	unbindState := tx.BindStateHandler(sip.TransactionStateHandlerFunc(
		func(_ context.Context, _, to sip.TransactionState) {
			if to == sip.TransactionStateCompleted || to == sip.TransactionStateTerminated {
				cl.push(reInviteClnEvent{state: to})
			}
		},
	))

	cl.mu.Lock()
	cl.unbinds = append(cl.unbinds, unbindRes, unbindState)
	cl.mu.Unlock()
}

// push appends one event and wakes the worker without blocking the
// transaction callback stack.
func (cl *reInviteClient) push(evt reInviteClnEvent) {
	cl.mu.Lock()
	if cl.closed {
		cl.mu.Unlock()
		return
	}
	cl.queue.Push(evt)
	cl.mu.Unlock()

	select {
	case cl.notify <- struct{}{}:
	default:
	}
}

// detach ends event collection when the worker exits: it marks the
// client closed, drops the queued clones, and releases the transaction
// handler bindings. The detachers run outside the mutex — they are
// idempotent registration teardown, not worker state.
func (cl *reInviteClient) detach() {
	cl.mu.Lock()
	if cl.closed {
		cl.mu.Unlock()
		return
	}
	cl.closed = true
	if cl.cancelTmr != nil {
		cl.cancelTmr.Stop()
	}
	cl.queue.Drain()
	unbinds := cl.unbinds
	cl.unbinds = nil
	cl.mu.Unlock()

	for _, unbind := range unbinds {
		unbind()
	}
}

// settle commits the caller-facing outcome exactly once. The response is
// cloned for the caller so later mutation cannot alter worker state. It
// reports whether cancellation actually won the race — true only when
// the caller's cancellation committed first and this outcome is no
// longer observable.
func (cl *reInviteClient) settle(res *sip.ResponseEnvelope, err error) (canceled bool) {
	cl.mu.Lock()
	defer cl.mu.Unlock()

	if cl.settled {
		return cl.canceled
	}

	cl.settled = true
	if res != nil {
		res = res.Clone().(*sip.ResponseEnvelope) //nolint:forcetypeassert // Clone preserves the concrete type
	}
	cl.res = res
	cl.err = err
	close(cl.done)
	return false
}

// cancel commits the cancellation outcome if no result settled yet; a
// result already committed always wins over the caller's cancellation.
func (cl *reInviteClient) cancel(cause error) {
	cl.cancelBy(errors.Wrap(cause), time.Now().Add(cl.timing.TimeM()))
}

func (cl *reInviteClient) cancelBy(cause error, deadline time.Time) {
	cl.mu.Lock()
	defer cl.mu.Unlock()

	if !cl.settled {
		cl.canceled = true
		cl.settled = true
		cl.err = NewCanceledError(cause)
		cl.denyDecision()
		close(cl.cancelRequested)
		close(cl.done)
	}
	if cl.canceled && !cl.closed && cl.wireCtx.Err() == nil && (cl.cancelTmr == nil || deadline.Before(cl.cancelDeadline)) {
		if cl.cancelTmr != nil {
			cl.cancelTmr.Stop()
		}
		cl.cancelDeadline = deadline
		cl.cancelTmr = time.AfterFunc(time.Until(deadline), cl.endPending)
	}
}

func (cl *reInviteClient) stopReInvite(ctx context.Context) {
	if ctx == nil || ctx.Err() != nil {
		cl.endReInviteWire()
		cl.cancel(errors.Wrap(NewClosedError()))
		return
	}

	deadline := time.Now().Add(cl.timing.TimeM())
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	cl.cancelBy(errors.Wrap(NewClosedError()), deadline)
}

func (cl *reInviteClient) endReInviteWire() { cl.endWire() }

// result returns the committed outcome after done closed.
func (cl *reInviteClient) result() (*sip.ResponseEnvelope, error) {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	return cl.res, errors.Wrap(cl.err)
}

// next pops the oldest event, waiting for a wake signal while the queue
// is empty. The second result is false once ctx expired: an expired
// scope stops draining entirely, so perpetual queued duplicates cannot
// bypass the wire deadline.
func (cl *reInviteClient) next(ctx context.Context) (reInviteClnEvent, bool) {
	for {
		if ctx.Err() != nil {
			return reInviteClnEvent{}, false
		}

		cl.mu.Lock()
		if e, ok := cl.queue.Pop(); ok {
			cl.mu.Unlock()
			return e, true
		}
		cl.mu.Unlock()

		select {
		case <-cl.notify:
		case <-ctx.Done():
			return reInviteClnEvent{}, false
		}
	}
}

// DoReInvite sends one re-INVITE with a new offer on the session's
// confirmed dialog and waits for the exchange outcome. The offer is
// detached before any asynchronous work; the returned response is a
// detached clone safe to retain.
//
// Exactly one re-INVITE — in either direction — occupies the session at
// a time: a concurrent local call or an active inbound exchange fails
// with [ErrReInvitePending] before any sequence number is consumed. A
// 2xx outcome commits the peer Contact as the new remote target before
// the result publishes; failure responses leave routing unchanged and
// never retry. A canceled caller stops waiting immediately. If eligible,
// the wire exchange sends a CANCEL and still ACKs a late 2xx before
// closing the session when that success can no longer be used.
//
// The result of an accepted exchange publishes after the mandatory
// end-to-end ACK leaves: a well-formed 2xx returns the final with a nil
// error; a malformed answer or Contact still returns the final — joined
// with the validation error — after its fallback ACK; a normal non-2xx
// final returns with a nil error.
//
// It returns [ErrInvalidRequest] for an empty or invalid offer, an
// [ErrCanceled]-class error for caller cancellation, [ErrReInvitePending] for a
// conflicting exchange, [dialog.ErrInvalidState] for a dialog not yet ready
// (initial ACK pending) or already closing, and [ErrClosed] on a terminated
// session.
func (s *Session) DoReInvite(ctx context.Context, offer Body) (res *sip.ResponseEnvelope, err error) {
	if len(offer.Data) == 0 {
		return nil, errors.Wrap(NewInvalidRequestError("empty re-INVITE offer"))
	}
	opts, err := normalizeBody(offer)
	if err != nil {
		return nil, errors.Wrap(err)
	}
	if err := ctx.Err(); err != nil {
		return nil, errors.Wrap(NewCanceledError(err))
	}

	branch := s.branch.Load()
	if branch == nil {
		return nil, errors.Wrap(NewClosedError())
	}
	ua := branch.ownerUA()
	if ua == nil || ua.isClosed() {
		return nil, errors.Wrap(NewClosedError())
	}
	if !branch.sendReady() {
		return nil, errors.Wrap(NewNotStartedError())
	}
	dlg := branch.dlg
	if err := dialogcore.CheckReInviteReady(dlg); err != nil {
		return nil, errors.Wrap(err)
	}

	releaseExchange := dialogcore.BeginExchange(dlg)
	slot, err := s.reInvite.beginLocal()
	if err != nil {
		releaseExchange()
		return nil, errors.Wrap(err)
	}

	cl := newReInviteClient(ctx, ua, s, slot)
	cl.releaseExchange = releaseExchange
	decisionCtx, denyDecision := context.WithCancel(ctx)
	cl.denyDecision = denyDecision
	release, admitted := ua.trackReInviteWork(cl)
	if !admitted {
		denyDecision()
		cl.endReInviteWire()
		cl.endPending()
		cl.finishSlot()
		return nil, errors.Wrap(NewClosedError())
	}
	defer func() { logReInviteResult(ctx, ua.opts.Logger, dlg, res, err) }()
	closing := dialogcore.CloseStarted(dlg)
	go func() {
		defer release()
		defer cl.endReInviteWire()
		defer denyDecision()
		cl.run(decisionCtx, dlg, opts)
	}()

	select {
	case <-cl.done:
		return errors.Wrap2(cl.result())
	case <-ctx.Done():
		cl.cancel(errors.Wrap(ctx.Err()))
		return errors.Wrap2(cl.result())
	case <-closing:
		cl.cancel(errors.Wrap(NewClosedError()))
		return errors.Wrap2(cl.result())
	}
}

const logOutcomeCanceled = "canceled"

func logReInviteResult(ctx context.Context, logger *slog.Logger, dlg *dialogcore.Dialog, res *sip.ResponseEnvelope, err error) {
	if !logger.Enabled(ctx, slog.LevelDebug) {
		return
	}
	var sts sip.ResponseStatus
	if res != nil {
		sts = res.Status()
	}
	outcome := "accepted"
	switch {
	case errors.Is(err, ErrCanceled):
		outcome = logOutcomeCanceled
	case err != nil && sts.IsSuccessful():
		outcome = "accepted_but_failed"
	case err != nil || res == nil:
		outcome = "failed"
	case !sts.IsSuccessful():
		outcome = "rejected"
	}
	var response slog.Attr
	if res != nil {
		response = slog.Any("response", res)
	}
	logger.DebugContext(ctx, "user agent re-invite completed",
		slog.Any("dialog", dlg),
		slog.String("outcome", outcome),
		response,
	)
}

// reInviteWire holds the worker's response-window state: the first
// matched final, the prepared ACK and its first resolved send, the
// aggregate answer-validation failure reported with the final, and the
// shared-close trigger. All fields are worker-owned — the queue consumer
// is the only goroutine that touches them.
type reInviteWire struct {
	cl        *reInviteClient
	dlg       *dialogcore.Dialog
	callerCtx context.Context //nolint:containedctx // the caller scope bounds only the target refresh
	wireCtx   context.Context //nolint:containedctx // wire state carries the exchange scope by design
	timing    sip.TimingConfig

	final     *sip.ResponseEnvelope
	ack       *sip.RequestEnvelope
	ackCtx    context.Context //nolint:containedctx // child ACK/refresh budget created at the first correlated 2xx
	ackCancel context.CancelFunc
	ackSent   bool
	ackErr    error
	bodyErr   error
}

// closeSess asks the live session to admit its shared close exchange;
// observation does not wait for BYE completion.
func (w *reInviteWire) closeSess(cause error) {
	w.cl.sess.closeAfterReInvite(w.wireCtx, errors.Wrap(cause), w.timing.TimeC()+w.timing.TimeM())
}

// openAckBudget derives the child ACK/refresh budget at the first
// correlated 2xx: accepting end-to-end work ends no later than TimeM
// after that final, independent of the longer wire scope.
func (w *reInviteWire) openAckBudget() {
	if w.ackCtx != nil {
		return
	}
	w.ackCtx, w.ackCancel = context.WithTimeout(w.wireCtx, w.timing.TimeM())
}

// finish2xx validates contact and answer of the first correlated 2xx,
// refreshes the remote target once, and prepares the mandatory ACK.
func (w *reInviteWire) finish2xx(res *sip.ResponseEnvelope, route dialogcore.ReInviteRoute, inv *sip.Request) {
	w.final = res
	msg := res.Message()

	target, cErr := dialogcore.PeerContact(msg.Headers)
	if cErr != nil {
		w.bodyErr = errors.Join(w.bodyErr, cErr)
	}
	if _, bErr := reInviteBody(msg.Body, msg.Headers); bErr != nil {
		w.bodyErr = errors.Join(w.bodyErr, bErr)
	}

	// A valid Contact commits before the ACK and overrides the ACK
	// target; anything else falls back to the routing snapshot. The
	// refresh runs on the child ACK budget alone: the exchange was
	// received, so even a caller who already left cannot block the
	// commit, and a refresh that fails because the dialog is gone
	// commits nothing and is not the caller's outcome. Any other
	// failure is surfaced with the final.
	if cErr == nil && target != nil {
		_, rErr := dialogcore.RefreshReInviteTarget(w.ackCtx, w.dlg, target)
		if rErr != nil &&
			!errors.Is(rErr, dialogcore.ErrTerminated) &&
			!errors.Is(rErr, dialogcore.ErrInvalidState) &&
			!errors.Is(rErr, context.Canceled) {
			w.bodyErr = errors.Join(w.bodyErr, rErr)
		}
	}

	ackTarget := target
	if cErr != nil {
		ackTarget = nil
	}
	ack, err := dialogcore.BuildReInviteAck(route, inv, ackTarget)
	if err != nil {
		w.ackErr = err
		return
	}
	w.ack = ack
}

// sendAck clones the cached ACK and sends it statelessly on the
// original element under the child ACK budget. The first successful
// send replaces the cache with the resolved wire copy — endpoint and
// version fixed, no stale lookup metadata — so replays neither
// re-resolve nor re-apply strict routing.
func (w *reInviteWire) sendAck() error {
	if err := w.ackCtx.Err(); err != nil {
		return errors.Wrap(err)
	}
	if w.ack == nil {
		return errors.Wrap(w.ackErr)
	}
	env, _ := w.ack.Clone().(*sip.RequestEnvelope)
	if err := w.cl.ua.elm.SendRequestStateless(w.ackCtx, env); err != nil {
		return errors.Wrap(err)
	}
	if !w.ackSent {
		w.ackSent = true
		w.ack = sip.NewRequestEnvelope(env.Message().Clone().(*sip.Request)). //nolint:forcetypeassert // Clone preserves the concrete type
											SetTransport(env.Transport()).
											SetRemoteAddr(env.RemoteAddr()).
											SetLocalAddr(env.LocalAddr())
	}
	return nil
}

// settleFinal commits the outcome for the first matched final, starting
// the shared close where the exchange leaves the session unusable.
func (w *reInviteWire) settleFinal() {
	select {
	case <-dialogcore.CloseStarted(w.dlg):
		w.cl.cancel(errors.Wrap(NewClosedError()))
	default:
		if err := w.callerCtx.Err(); err != nil {
			w.cl.cancel(errors.Wrap(err))
		}
	}
	sts := w.final.Status()
	switch {
	case sts.IsSuccessful():
		canceled := w.cl.settle(w.final, errors.Wrap(w.bodyErr))
		if w.bodyErr != nil || canceled {
			// A malformed success, an exhausted ACK window, or a
			// caller who already left makes the session unusable.
			cause := w.bodyErr
			if cause == nil {
				cause = NewCanceledError(w.callerCtx.Err())
			}
			w.closeSess(errors.Wrap(cause))
		}
	case sts == sip.ResponseStatusRequestTimeout || sts == sip.ResponseStatusCallTransactionDoesNotExist:
		if !w.cl.settle(w.final, nil) && w.callerCtx.Err() == nil {
			w.closeSess(errors.Wrap(sip.NewTransactionTimedOutError()))
		}
	default:
		w.cl.settle(w.final, nil)
	}
}

// finishSlot releases the admission slot; pointer-identity finish makes
// the repeated calls at the protocol boundaries safe.
func (cl *reInviteClient) finishSlot() {
	cl.sess.reInvite.finish(cl.slot)
	cl.releaseExchange()
}

// expire settles the exchange at the end of its wire window. An INVITE
// that never got a final can still be in Proceeding without an FSM timer.
func (w *reInviteWire) expire(startErr error, tx sip.ClientTransaction) {
	defer w.cl.finishSlot()
	if w.final == nil {
		if st := tx.State(); st == sip.TransactionStateCalling || st == sip.TransactionStateProceeding {
			cause := w.cl.pendingCtx.Err()
			_ = tx.Terminate(context.WithoutCancel(w.wireCtx), errors.Wrap(cause))
		}
	}
	switch {
	case w.wireCtx.Err() != nil:
		w.cl.finishSlot()
		w.cl.cancel(errors.Wrap(NewClosedError()))
	case w.final != nil && w.ackSent:
		return
	case w.final != nil:
		if w.ackErr != nil {
			w.bodyErr = errors.Join(w.bodyErr, w.ackErr)
		}
		w.cl.finishSlot()
		w.settleFinal()
	case startErr != nil:
		w.cl.finishSlot()
		w.cl.settle(nil, errors.Wrap(startErr))
	default:
		terr := sip.NewTransactionTimedOutError()
		if !w.cl.settle(nil, errors.Wrap(terr)) && w.callerCtx.Err() == nil {
			w.closeSess(errors.Wrap(terr))
		}
	}
}

// handle2xx processes one correlated 2xx: the first prepares and sends
// the ACK, duplicates replay the cached copy — the only retry
// opportunity after a failed first send. The settlement boundary is the
// first successful ACK, not the caller's result state: a success after
// caller cancellation still publishes internally, closes the session,
// and releases the slot.
func (w *reInviteWire) handle2xx(res *sip.ResponseEnvelope, route dialogcore.ReInviteRoute, inv *sip.Request) {
	if w.final == nil {
		w.finish2xx(res, route, inv)
	}
	wasAcked := w.ackSent
	if err := w.sendAck(); err != nil {
		w.ackErr = err
		return
	}
	if !wasAcked {
		// The outcome publishes once the mandatory ACK left; admission
		// frees at the same boundary.
		w.cl.finishSlot()
		w.settleFinal()
	}
}

// handleTerminal processes the first stable post-transition evidence of
// a Completed or Terminated marker; the worker always exits on it.
func (w *reInviteWire) handleTerminal(startErr error, tx sip.ClientTransaction) {
	w.cl.finishSlot()
	if w.wireCtx.Err() != nil {
		w.cl.cancel(errors.Wrap(NewClosedError()))
		return
	}
	switch {
	case w.final != nil && w.final.Status().IsSuccessful():
		// 2xx observation ends at termination (Timer M). An ACK that
		// never left fails the exchange with the final. A forced or
		// transport termination carries a stable LastError — the
		// teardown already runs elsewhere, so the outcome reports the
		// final with the failure evidence but opens no new BYE. A clean
		// Timer M leaves a still-active session update unusable.
		if !w.ackSent {
			if w.ackErr != nil {
				w.bodyErr = errors.Join(w.bodyErr, w.ackErr)
			}
			if terr := tx.LastError(); terr != nil {
				w.bodyErr = errors.Join(w.bodyErr, terr)
				w.cl.settle(w.final, errors.Wrap(w.bodyErr))
			} else {
				w.settleFinal()
			}
		}
	case w.final != nil:
		w.settleFinal()
	default:
		// No matched final at all: the transaction died on its own.
		// Distinguish a forced or error termination — no new BYE — from
		// a genuine timeout of a dead peer, which closes the session
		// only while the caller is still active.
		if startErr != nil {
			w.cl.settle(nil, errors.Wrap(startErr))
			return
		}
		terr := tx.LastError()
		switch {
		case terr == nil:
			w.cl.settle(nil, errors.Wrap(NewNoFinalResponseError()))
		case errors.Is(terr, sip.ErrTransactionTimedOut):
			if !w.cl.settle(nil, errors.Wrap(terr)) && w.callerCtx.Err() == nil {
				w.closeSess(errors.Wrap(terr))
			}
		default:
			w.cl.settle(nil, errors.Wrap(terr))
		}
	}
}

// startReInviteTx starts the first usable client transaction from the
// produced attempts without any size-driven transport switch: the single
// registration is a constraint of the user agent's pre-Start observer —
// it binds exactly one transaction before Start and expects the send to
// return that same transaction — not a SIP prohibition on transport
// fallback. Retries apply only to candidates that created no
// transaction; the first transaction is returned even when its first
// send failed.
func (cl *reInviteClient) startReInviteTx(
	ctx context.Context,
	attempts iter.Seq[*sip.RequestAttempt],
	timing sip.TimingConfig,
) (sip.ClientTransaction, error) {
	elm := cl.ua.elm
	var last error
	for att := range attempts {
		if att.IsRFC2543Fallback() {
			continue
		}
		tp, ok := elm.LookupTransport(att.Addr.Transport)
		if !ok {
			last = sip.NewNoTransportError()
			continue
		}
		// ProduceRequestAttempts owns a separate envelope per candidate,
		// and no later candidate is touched once a transaction exists.
		att.Request.PrepareVia(tp.Metadata().Proto, sip.Addr{})
		tx, err := elm.NewClientTransaction(ctx, att.Request, tp, sip.ClientTransactionOptions{Timing: timing})
		if tx == nil {
			last = err
			continue
		}
		if err != nil {
			return tx, errors.Wrap(err)
		}
		if err := ctx.Err(); err != nil {
			_ = tx.Terminate(context.WithoutCancel(ctx), errors.Wrap(err))
			return tx, errors.Wrap(err)
		}
		return tx, errors.Wrap(tx.Start(sip.ContextWithTransaction(cl.pendingCtx, tx))) //nolint:contextcheck // the transaction lifetime belongs to the pending wire scope, not the per-attempt ctx
	}
	if last == nil {
		return nil, errors.ErrorfWrap("dialog %v send produced no transaction", sip.RequestMethodInvite)
	}
	return nil, errors.Wrap(last)
}

// run is the re-INVITE worker: it owns the wire exchange independent of
// the caller's context, so a canceled caller never strands a 2xx without
// its ACK. Admission through registration is cancelable by the caller.
// The pending scope also bounds the transaction's INVITE sends. Once
// accepted, the observer uses its separate ACK budget under wireCtx.
func (cl *reInviteClient) run(callerCtx context.Context, dlg *dialogcore.Dialog, opts dialogcore.RequestOptions) {
	var cancelDone <-chan struct{}
	defer func() {
		cl.endPending()
		cl.detach()
		cl.finishSlot()
		if cancelDone != nil {
			<-cancelDone
		}
	}()
	sendBase, stopSend := linkReInviteWire(callerCtx, cl.pendingCtx)
	defer stopSend()

	sendCtx := context.WithValue(sendBase, reInviteClnCtxKey{}, cl)
	route, tx, startErr := dialogcore.StartReInvite(sendCtx, dlg, opts, cl.ua.inviteContact(), cl.startReInviteTx)
	if startErr == nil && tx != nil {
		stageAdvertisedContact(dlg, tx.Request().Message().Headers)
	}
	if cause := callerCtx.Err(); cause != nil && (tx == nil || errors.Is(startErr, cause)) {
		startErr = NewCanceledError(cause)
	}
	if tx == nil {
		// Nothing can arrive late. Release admission before publishing
		// the start failure.
		cl.finishSlot()
		cl.settle(nil, errors.Wrap(startErr))
		return
	}
	if !tx.Key().Equal(cl.txKey) {
		// The transaction the element selected is not the one admitted
		// at registration: no observation is possible, treat it as a
		// start failure.
		cl.finishSlot()
		cl.settle(nil, errors.Wrap(sip.NewInvalidMessageError("re-INVITE transaction key mismatch")))
		return
	}

	done := make(chan struct{})
	cancelDone = done
	go func() {
		defer close(done)
		cl.awaitCancel(cl.pendingCtx, tx)
	}()

	wire := &reInviteWire{
		cl:        cl,
		dlg:       dlg,
		callerCtx: callerCtx,
		wireCtx:   cl.wireCtx,
		timing:    cl.timing,
	}
	wire.observe(route, tx, errors.Wrap(startErr)) //nolint:contextcheck // observe owns the pending and accepted wire scopes
}

func (w *reInviteWire) observe(route dialogcore.ReInviteRoute, tx sip.ClientTransaction, startErr error) {
	defer func() {
		if w.ackCancel != nil {
			w.ackCancel()
		}
	}()
	// Use the transacted INVITE's credentials and CSeq for the ACK.
	inv := tx.Request().Message()

	for {
		// Once the first 2xx opened the child ACK budget, draining is
		// bounded by it rather than the longer wire scope: accepting
		// work ends no later than TimeM after that final even if
		// duplicates keep arriving.
		drain := w.cl.pendingCtx
		if w.ackCtx != nil {
			drain = w.ackCtx
		}
		evt, ok := w.cl.next(drain)
		if !ok {
			w.expire(errors.Wrap(startErr), tx)
			return
		}

		if evt.res != nil {
			res := evt.res
			sts := res.Status()
			if !dialogcore.MatchReInviteResponse(route, tx, res) {
				continue
			}
			if sts.IsSuccessful() {
				w.openAckBudget()
				w.handle2xx(res, route, inv)
			} else if w.final == nil {
				// Non-2xx final: the transaction layer owns the
				// hop-by-hop ACK; completion or termination ends the
				// exchange.
				w.final = res
			}
			continue
		}

		if evt.state == sip.TransactionStateCompleted || evt.state == sip.TransactionStateTerminated {
			w.handleTerminal(errors.Wrap(startErr), tx)
			return
		}
	}
}

func (cl *reInviteClient) awaitCancel(ctx context.Context, tx sip.ClientTransaction) {
	select {
	case <-cl.cancelRequested:
		cl.sendCancel(ctx, tx)
	case <-ctx.Done():
	}
}

// sendCancel waits for the exact INVITE's eligibility off the caller's
// path. Once eligible, CANCEL gets its own retransmission budget.
func (cl *reInviteClient) sendCancel(ctx context.Context, tx sip.ClientTransaction) {
	cnc, err := cl.ua.elm.NewCancelClientTransaction(ctx, tx, sip.ClientTransactionOptions{Timing: cl.timing})
	if err != nil {
		return
	}
	err = ctx.Err()
	if err == nil && tx.State() != sip.TransactionStateProceeding {
		err = sip.NewTransactionActionNotAllowedError()
	}
	if err != nil {
		_ = cnc.Terminate(context.WithoutCancel(ctx), errors.Wrap(err))
		return
	}

	// The INVITE worker may exit on a final before CANCEL receives its own.
	cl.runCancel(cnc) //nolint:contextcheck // CANCEL retransmits outlive eligibility, not wire revocation
}

func (cl *reInviteClient) runCancel(cnc sip.ClientTransaction) {
	scope, stop := context.WithTimeout(cl.wireCtx, cl.timing.TimeF())
	defer stop()
	if err := scope.Err(); err != nil {
		_ = cnc.Terminate(context.WithoutCancel(scope), errors.Wrap(err))
		return
	}
	if err := cnc.Start(sip.ContextWithTransaction(scope, cnc)); err != nil {
		_ = cnc.Terminate(context.WithoutCancel(scope), errors.Wrap(err))
		return
	}
	done, unbind := watchReInviteTxState(cnc, sip.TransactionStateTerminated)
	defer unbind()
	select {
	case <-done:
	case <-scope.Done():
	}
}

// reInviteBody validates the offer or answer of a re-INVITE: the
// payload must be nonempty and carry exactly one typed valid
// Content-Type.
func reInviteBody(data []byte, hdrs sip.Headers) (Body, error) {
	if len(data) == 0 {
		return Body{}, errors.Wrap(sip.NewInvalidMessageError("empty re-INVITE body"))
	}
	if n := len(hdrs.Get("Content-Type")); n != 1 {
		return Body{}, errors.Wrap(sip.NewInvalidMessageError("re-INVITE body with %d Content-Type fields", n))
	}
	return errors.Wrap2(msgBody(data, hdrs))
}
