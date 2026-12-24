package useragent

import (
	"context"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
)

// recvReInvite runs after the dialog has checked its state, identity and
// CSeq and the receiving Element has started the server transaction.
func (s *Session) recvReInvite(
	ctx context.Context,
	req *sip.RequestEnvelope,
	tx sip.ServerTransaction,
	seq uint,
) error {
	ua := s.branch.Load().ownerUA()
	respond := func(status sip.ResponseStatus, hdrs sip.Headers) error {
		res, err := req.NewResponse(status, sip.ResponseOptions{Headers: hdrs})
		if err != nil {
			return errors.Wrap(err)
		}
		return errors.Wrap(tx.SendResponse(ctx, res))
	}
	if ua.isClosed() {
		return nil
	}
	msg := req.Message()
	if requiresTag(msg.Headers, "100rel") {
		return errors.Wrap(respond(sip.ResponseStatusBadExtension, make(sip.Headers).Set(header.Unsupported{"100rel"})))
	}
	target, err := dialogcore.PeerContact(msg.Headers)
	if err != nil {
		return errors.Wrap(respond(sip.ResponseStatusBadRequest, nil))
	}
	if len(msg.Body) == 0 {
		return errors.Wrap(respond(sip.ResponseStatusNotAcceptableHere, nil))
	}
	offer, err := reInviteBody(msg.Body, msg.Headers)
	if err != nil {
		return errors.Wrap(respond(sip.ResponseStatusBadRequest, nil))
	}
	slot, status := s.reInvite.beginRemote(seq)
	if status != 0 {
		var hdrs sip.Headers
		if status == sip.ResponseStatusServerInternalError {
			const maxRetrySeconds = 10
			delay := time.Duration(rand.IntN(maxRetrySeconds+1)) * time.Second //nolint:gosec // SIP backoff jitter is not security-sensitive
			hdrs = make(sip.Headers).Set(&header.RetryAfter{Delay: delay})
		}
		return errors.Wrap(respond(status, hdrs))
	}

	appCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ua.opts.InviteServerTiming.TimeL())
	wireCtx, endWire := context.WithCancel(context.WithoutCancel(ctx))
	replayCtx, stopReplay := context.WithCancel(wireCtx)
	snapshot := req.Clone().(*sip.RequestEnvelope) //nolint:forcetypeassert // Clone preserves the concrete type
	in := &IncomingReInvite{
		sess: s, offer: offer, req: snapshot,
		tx: tx, slot: slot, seq: seq, trgt: target,
		ctx: appCtx, cancel: cancel, decided: make(chan struct{}),
		wireCtx: wireCtx, endWire: endWire, finished: make(chan struct{}), stop: make(chan context.Context, 1),
		replayCtx: replayCtx, stopReplay: stopReplay,
	}
	dialogcore.RetainInboundExchange(ctx)
	release, admitted := ua.trackReInviteWork(in)
	if !admitted {
		in.endReInviteWire()
		return nil
	}
	canceled := ua.attachReInviteResponder(in)
	returned := make(chan struct{})
	go func() { //nolint:contextcheck // waits on the exchange's decision and wire scopes
		defer release()
		defer in.stopReplay()
		in.awaitDecision(returned)
	}()
	go func() {
		defer close(returned)
		if canceled {
			// A CANCEL claimed this transaction before the responder
			// attached: decide 487 without ever running the application.
			in.cancelPending(in.wireCtx) //nolint:contextcheck // the decision belongs to the detached wire scope
		} else if appCtx.Err() == nil {
			ua.opts.OnReInvite(appCtx, in)
		}
	}()
	return nil
}

// attachReInviteResponder binds the admitted responder to its retained
// wire record and reports whether a CANCEL already claimed the
// transaction. The record is mutated only when it still belongs to this
// exact transaction.
func (ua *UserAgent) attachReInviteResponder(in *IncomingReInvite) (canceled bool) {
	k := in.tx.Key()

	ua.mu.Lock()
	defer ua.mu.Unlock()

	r := ua.inReInviteWires[k]
	if r == nil || r.tx != in.tx {
		return false
	}
	r.in = in
	return r.canceled
}

func (ua *UserAgent) lookupReInviteCancel(key sip.ServerTransactionKey) *inReInviteWire {
	ua.mu.Lock()
	r := ua.inReInviteWires[key]
	ua.mu.Unlock()
	// The transaction may have terminated before its watcher removed the entry.
	if r != nil && r.tx.State() == sip.TransactionStateTerminated {
		return nil
	}
	return r
}

// cancelPending competes for the final decision using a wire context
// independent of the application scope that a winning 487 cancels.
func (in *IncomingReInvite) cancelPending(ctx context.Context) {
	_ = in.finish(ctx, sip.ResponseStatusRequestTerminated, Body{})
}

func (in *IncomingReInvite) stopReInvite(ctx context.Context) {
	if ctx == nil || ctx.Err() != nil {
		in.endReInviteWire()
		return
	}
	select {
	case in.stop <- ctx:
	default:
	}
	in.cancel()
}

func (in *IncomingReInvite) endReInviteWire() {
	in.endWire()
	in.cancel()
	if in.reserveFinal() {
		in.sess.reInvite.finish(in.slot)
		dialogcore.FinishInboundExchange(in.wireCtx)
		close(in.finished)
	}
}

func (in *IncomingReInvite) awaitDecision(returned <-chan struct{}) {
	closing := dialogcore.CloseStarted(in.sess.Dialog())
	decide := in.ctx.Done()
	decided := in.decided
	ua := in.sess.branch.Load().ownerUA()
	for {
		select {
		case <-in.finished:
			return
		case <-in.wireCtx.Done():
			return
		case budget := <-in.stop:
			in.cancelPending(budget)
		case <-closing:
			in.stopReplay()
			in.cancel()
			closing = nil
			// Shutdown supplies an earlier shared budget of its own.
			if !ua.isClosed() {
				in.cancelPending(in.wireCtx)
			}
		case <-decided:
			decided, decide, returned = nil, nil, nil
		case <-returned:
			in.declineUndecided()
			decide, returned = nil, nil
		case <-decide:
			in.declineUndecided()
			decide, returned = nil, nil
		}
	}
}

func (in *IncomingReInvite) declineUndecided() {
	select {
	case <-dialogcore.CloseStarted(in.sess.Dialog()):
		return
	default:
	}
	// The handler's decision budget may already have expired.
	_ = in.finish(in.wireCtx, sip.ResponseStatusNotAcceptableHere, Body{})
}

// Accept sends a 200 OK with a nonempty answer and commits any peer
// target refresh only after the send succeeds. It does not wait for
// ACK. An already canceled ctx or an invalid answer
// leaves the offer undecided. Once the send starts, its result wins
// over caller cancellation. A final decision cannot be retried, even if
// sending fails; later calls return [ErrResponseFinal].
func (in *IncomingReInvite) Accept(ctx context.Context, answer Body) error {
	return errors.Wrap(in.finish(ctx, sip.ResponseStatusOK, answer))
}

// Decline sends a 488 Not Acceptable Here. It returns [ErrResponseFinal]
// if a final decision has already won.
func (in *IncomingReInvite) Decline(ctx context.Context) error {
	return errors.Wrap(in.finish(ctx, sip.ResponseStatusNotAcceptableHere, Body{}))
}

func (in *IncomingReInvite) reserveFinal() bool {
	if !in.final.CompareAndSwap(false, true) {
		return false
	}
	close(in.decided)
	return true
}

func (in *IncomingReInvite) finish(ctx context.Context, status sip.ResponseStatus, body Body) error {
	if in.final.Load() {
		return errors.Wrap(NewResponseFinalError())
	}

	ua := in.sess.branch.Load().ownerUA()
	var opts sip.ResponseOptions
	if status.IsSuccessful() {
		if len(body.Data) == 0 {
			return errors.Wrap(NewInvalidRequestError("empty re-INVITE answer"))
		}
		answer, err := normalizeBody(body)
		if err != nil {
			return errors.Wrap(err)
		}
		opts.Headers = make(sip.Headers).Set(header.Contact{{URI: ua.inviteContact()}}).
			CopyFrom(answer.Headers, "Content-Type")
		opts.Body = answer.Body
	}

	res, err := in.req.NewResponse(status, opts)
	if err != nil {
		return errors.Wrap(err)
	}
	if err := ctx.Err(); err != nil {
		return errors.Wrap(NewCanceledError(err))
	}
	if err := in.wireCtx.Err(); err != nil {
		return errors.Wrap(NewCanceledError(err))
	}
	if status != sip.ResponseStatusRequestTerminated {
		if ua.isClosed() {
			return errors.Wrap(NewResponseFinalError())
		}
		select {
		case <-dialogcore.CloseStarted(in.sess.Dialog()):
			return errors.Wrap(NewResponseFinalError())
		default:
		}
	}
	if !in.reserveFinal() {
		return errors.Wrap(NewResponseFinalError())
	}
	if status == sip.ResponseStatusRequestTerminated {
		in.cancel()
	} else {
		defer in.cancel()
	}
	trackAck, releaseHold := in.sess.reInvite.holdRmtBoundary(in.seq)

	budget := ua.opts.InviteServerTiming.TimeL()
	callerCtx, stop := linkReInviteWire(ctx, in.wireCtx)
	defer stop()
	sendCtx, stopSend := context.WithTimeout(callerCtx, budget)
	defer stopSend()
	if !status.IsSuccessful() {
		return errors.Wrap(in.finishRejected(sendCtx, res, budget, releaseHold))
	}

	dlg := in.sess.Dialog()
	var acked <-chan struct{}
	var untrack, unbindAck func()
	var atSend uint
	refreshed, err := dialogcore.SendReInviteSuccess(sendCtx, dlg, in.trgt, func(ctx context.Context) error {
		acked, untrack = dialogcore.TrackReInviteAck(dlg, in.seq)
		trackAck(acked)
		unbindAck = in.bindLegacyAck(dlg)
		return errors.Wrap(sendReInviteRes(ctx, in.wireCtx, in.tx, res, budget, func() {
			atSend = in.sess.reInvite.remoteWatermark()
			stageAdvertisedContact(dlg, res.Message().Headers)
		}))
	})
	in.sess.reInvite.finish(in.slot)
	release := func() {
		if untrack != nil {
			unbindAck()
			untrack()
		}
		releaseHold()
		dialogcore.FinishInboundExchange(in.wireCtx)
	}
	if err != nil {
		release()
		close(in.finished)
		return errors.Wrap(err)
	}
	go func() { //nolint:contextcheck // the ACK window outlives the caller's decision context
		defer close(in.finished)
		defer release()
		in.watchAccepted(res, acked, refreshed, atSend)
	}()
	return nil
}

//nolint:contextcheck // Timer G is revocable by UA, but must not inherit the caller
func (in *IncomingReInvite) finishRejected(
	ctx context.Context,
	res *sip.ResponseEnvelope,
	budget time.Duration,
	releaseHold func(),
) error {
	wireCtx, stopWire := context.WithCancel(in.wireCtx)
	err := sendReInviteRes(ctx, wireCtx, in.tx, res, budget, nil)
	in.sess.reInvite.finish(in.slot)
	dialogcore.FinishInboundExchange(in.wireCtx)
	if err != nil {
		stopWire()
		releaseHold()
		close(in.finished)
		return errors.Wrap(err)
	}
	// Once the authoritative first send finished, the replay is useful
	// only while the dialog remains live.
	unlink := context.AfterFunc(in.replayCtx, stopWire)
	if in.replayCtx.Err() != nil {
		stopWire()
	}
	go func() {
		defer close(in.finished)
		defer releaseHold()
		defer unlink()
		defer stopWire()
		in.watchRejected(wireCtx)
	}()
	return nil
}

func (in *IncomingReInvite) bindLegacyAck(dlg *dialogcore.Dialog) func() {
	tx, ok := in.tx.(interface {
		BindAckHandler(h sip.InboundRequestHandler) func()
	})
	if !ok {
		return func() {}
	}
	return tx.BindAckHandler(sip.InboundRequestHandlerFunc(func(_ context.Context, req *sip.RequestEnvelope) {
		if req == nil || req.Message() == nil {
			return
		}
		if cseq, _ := req.Message().Headers.CSeq(); cseq != nil && cseq.SeqNum == in.seq {
			dialogcore.DispatchDialogAck(dlg, req)
		}
	}))
}

func (in *IncomingReInvite) watchRejected(ctx context.Context) {
	txDone, unbind := watchReInviteTxState(in.tx, sip.TransactionStateConfirmed, sip.TransactionStateTerminated)
	defer unbind()

	timing := in.sess.branch.Load().ownerUA().opts.InviteServerTiming
	tmr := time.NewTimer(timing.TimeH())
	defer tmr.Stop()
	select {
	case <-txDone:
	case <-dialogcore.CloseStarted(in.sess.Dialog()):
	case <-ctx.Done():
	case <-tmr.C:
	}
}

func (in *IncomingReInvite) watchAccepted(res *sip.ResponseEnvelope, acked <-chan struct{}, refreshed bool, atSend uint) {
	dlg := in.sess.Dialog()
	closing := dialogcore.CloseStarted(dlg)
	timing := in.sess.branch.Load().ownerUA().opts.InviteServerTiming
	ctx, cancel := context.WithTimeout(in.replayCtx, timing.TimeL())
	defer cancel()
	txDone, unbind := watchReInviteTxState(in.tx, sip.TransactionStateTerminated)
	defer unbind()

	cap2 := timing.T2
	if cap2 <= 0 {
		cap2 = sip.T2
	}
	interval := min(timing.TimeA(), cap2)
	tick := time.NewTimer(interval)
	defer tick.Stop()

replay:
	for {
		select {
		case <-acked:
			return
		case <-closing:
			return
		case <-txDone:
			break replay
		case <-ctx.Done():
			break replay
		case <-tick.C:
			// A ready tick can win even when an exchange has already ended.
			select {
			case <-acked:
				return
			case <-closing:
				return
			case <-txDone:
				break replay
			case <-ctx.Done():
				break replay
			default:
			}
			_ = in.tx.SendResponse(ctx, res)
			interval = min(2*interval, cap2)
			tick.Reset(interval)
		}
	}

	// The built-in transaction arms L before the first send, but its
	// callback can still race our deadline. Allow it one T1 to publish
	// the transition, without using our own deadline as expiry evidence.
	if _, builtIn := in.tx.(*sip.InviteServerTransaction); builtIn && in.tx.State() != sip.TransactionStateTerminated && !srvTxNormalTimedOut(in.tx) {
		grace := time.NewTimer(timing.TimeA())
		defer grace.Stop()
		select {
		case <-acked:
			return
		case <-closing:
			return
		case <-in.wireCtx.Done():
			return
		case <-txDone:
		case <-grace.C:
		}
	}
	if !srvTxNormalTimedOut(in.tx) || (refreshed && in.sess.reInvite.remoteWatermark() > atSend) {
		return
	}
	select {
	case <-acked:
		return
	case <-closing:
		return
	default:
	}
	in.sess.closeAfterReInvite(in.wireCtx, nil, timing.TimeC()+timing.TimeM())
}

// watchReInviteTxState observes one terminal boundary even when the transition
// happened before the observer was bound.
func watchReInviteTxState(tx sip.Transaction, states ...sip.TransactionState) (<-chan struct{}, func()) {
	done := make(chan struct{})
	signal := sync.OnceFunc(func() { close(done) })
	unbind := tx.BindStateHandler(sip.TransactionStateHandlerFunc(func(_ context.Context, _, to sip.TransactionState) {
		if slices.Contains(states, to) {
			signal()
		}
	}))
	if slices.Contains(states, tx.State()) {
		signal()
	}
	return done, unbind
}

type reInviteSendKey struct{}

// commitFirstReInviteSend records the first-send result, snapshotting the
// offer watermark only once the transport accepted the response.
func commitFirstReInviteSend(slot *inviteSendResult, onSent func(), err error) {
	if err == nil && onSent != nil {
		onSent()
	}
	slot.commit(errors.Wrap(err))
}

// sendReInviteRes distinguishes a queued transaction trigger from
// the first response actually sent through its transport.
func sendReInviteRes(
	ctx, wireParent context.Context,
	tx sip.ServerTransaction,
	res *sip.ResponseEnvelope,
	budget time.Duration,
	onSent func(),
) error {
	tp, ok := tx.Transport().(sip.OutboundResponseInterceptorChain)
	if !ok {
		return errors.Wrap(sip.NewNoTransportError("cannot observe re-INVITE response send"))
	}

	// The FSM retains this context for Timer G. Leave enough time for
	// Timer H after the first send, independently of the callback. The
	// interceptor applies ctx only to the exact first attempt.
	slot := &inviteSendResult{res: res, sig: make(chan struct{})}
	const (
		sending   = 1
		abandoned = 2
	)
	var phase atomic.Uint32
	wireBase := context.WithValue(wireParent, reInviteSendKey{}, slot)
	wireCtx, stopWire := context.WithTimeout(wireBase, 2*budget)
	unbindSend := tp.UseOutboundResponseInterceptor(sip.OutboundResponseInterceptorFunc(func(
		wire context.Context,
		next sip.ResponseSender,
		res *sip.ResponseEnvelope,
		opts ...sip.SendResponseOptions,
	) error {
		current, ok := sip.ServerTransactionFromContext(wire)
		if res != slot.res || wire.Value(reInviteSendKey{}) != slot || !ok || !current.Key().Equal(tx.Key()) || slot.done.Load() {
			return errors.Wrap(next.SendResponse(wire, res, opts...))
		}
		if err := ctx.Err(); err != nil {
			slot.commit(errors.Wrap(err))
			return errors.Wrap(err)
		}
		if !phase.CompareAndSwap(0, sending) {
			return errors.Wrap(ctx.Err()) // the wait abandoned the queued send
		}
		deadline, _ := ctx.Deadline()
		firstCtx, stop := context.WithDeadline(wire, deadline)
		defer stop()
		unhook := context.AfterFunc(ctx, stop)
		defer unhook()
		err := next.SendResponse(firstCtx, res, opts...)
		commitFirstReInviteSend(slot, onSent, errors.Wrap(err))
		return errors.Wrap(err)
	}))
	var pending, sent bool
	defer func() {
		if pending {
			// A queued trigger can enter the chain after our caller
			// hung up. Keep the guard until the fixed wire deadline
			// (also enforced by the built-in transport's writes).
			context.AfterFunc(wireCtx, unbindSend)
			return
		}
		unbindSend()
		if !sent {
			stopWire()
		}
	}()
	failed := make(chan error, 1)
	unbindErr := tx.BindErrorHandler(sip.ErrorHandlerFunc(func(errCtx context.Context, err error) {
		if errCtx.Value(reInviteSendKey{}) == slot {
			select {
			case failed <- errors.Wrap(err):
			default:
			}
		}
	}))
	defer unbindErr()

	if err := tx.SendResponse(wireCtx, res); err != nil {
		return errors.Wrap(preferObservedSendErr(slot, errors.Wrap(err)))
	}
	var sendErr error
	select {
	case <-slot.sig:
	case sendErr = <-failed:
	case <-ctx.Done():
		if !phase.CompareAndSwap(0, abandoned) {
			// Once dispatched, only the transport result can settle the
			// send. A custom transport that ignores cancellation and the
			// deadline can delay this wait.
			<-slot.sig
		}
	}
	select {
	case <-slot.sig:
		if err := slot.err.Load(); err != nil {
			return errors.Wrap(*err)
		}
		sent = true
		return nil
	default:
	}
	if sendErr != nil {
		return errors.Wrap(sendErr)
	}
	pending = true
	return errors.Wrap(NewCanceledError(ctx.Err()))
}

// preferObservedSendErr preserves the error observed by the actual
// transport send when a concurrent termination makes the FSM return a
// later trigger error: the queued transport-error trigger runs after
// the termination and its action-not-allowed would mask the real
// failure. Unobserved FSM errors are returned unchanged.
func preferObservedSendErr(slot *inviteSendResult, err error) error {
	if observed := slot.err.Load(); observed != nil {
		return errors.Wrap(*observed)
	}
	return errors.Wrap(err)
}
