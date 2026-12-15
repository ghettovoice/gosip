package useragent

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/util"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
)

// InviteHandler handles an initial INVITE request claimed by the user
// agent on the receiving element's inbound chain. The handler is
// invoked once per admitted initial INVITE server transaction; it may
// answer immediately through the retained [IncomingInvite] or keep the
// responder and decide later, until a final response commits the
// exchange, a matching CANCEL or the owning user agent ends it, or the
// transaction terminates.
type InviteHandler func(context.Context, *IncomingInvite)

// RingingOptions carries the optional [IncomingInvite.Ringing] inputs.
type RingingOptions struct {
	// Body is a generic informational payload for the 180 response. It
	// is not offer/answer state: [IncomingInvite] never records it as a
	// media answer preview.
	Body Body
}

// ProgressOptions carries the optional [IncomingInvite.Progress]
// inputs.
type ProgressOptions struct {
	// Body is the session-progress payload; on an INVITE carrying an
	// offer it becomes the branch's provisional answer preview and must
	// match every later preview and final answer.
	Body Body
}

// IncomingInvite is the retained responder an [Options.OnInvite] handler
// receives for one initial INVITE exchange. It owns the provisional and
// final response path of the admitted INVITE server transaction:
// [IncomingInvite.Ringing] and [IncomingInvite.Progress] send 180/183
// provisionals that may be repeated freely, while
// [IncomingInvite.Decline] commits the single authoritative final
// decision, as does [IncomingInvite.Accept], whose accepting 2xx
// publishes the confirmed session. All responses share one generated To
// tag; the first tagged provisional establishes an early dialog branch
// before it is exposed on the wire.
//
// A CANCEL matched to the exchange's INVITE transaction ends it with
// 487 when no final was committed yet and notifies the bound
// [IncomingInvite.OnCancel] observers exactly once.
type IncomingInvite struct {
	// ua is the owning user agent; elm is the element that received the
	// INVITE. req is the wire envelope still owned by the dispatching
	// element, and tx is the INVITE server transaction admitted for it.
	ua  *UserAgent
	elm *sip.Element
	req *sip.RequestEnvelope
	tx  sip.ServerTransaction
	// key is the actual INVITE server transaction key the CANCEL
	// correlation retains under the receiving element.
	key   sip.ServerTransactionKey
	toTag string

	// ctx is the exchange scope: it is canceled when the responder is
	// released by a committed final, transaction termination, or the
	// owning agent's seal.
	ctx    context.Context //nolint:containedctx // the exchange scope is owned by the responder for its retained lifetime
	cancel context.CancelFunc

	// offer is the detached INVITE body captured at dispatch; hasOffer
	// records whether the INVITE carried one, so a provisional answer
	// on an offerless exchange can be rejected before the wire.
	offer    Body
	hasOffer bool

	// sendMu is the response send slot: it serializes every actual UAS
	// response send of this exchange — provisionals, the declined final,
	// the cancel 487, and the graceful-shutdown final — so a send can
	// never overtake another on the wire. The final gate is rechecked
	// inside it, and setup or negotiation callbacks never run under it.
	sendMu sync.Mutex
	// preview records the first answer sent by a successful bodied
	// Progress; it is written and read under sendMu only, since the
	// send slot is the sole serialization point for provisional sends.
	// previewOK mirrors hasPreview atomically so the acceptance path can
	// decide whether answer generation is needed without taking the
	// slot; the under-slot recheck stays authoritative.
	preview    Body
	hasPreview bool
	previewOK  atomic.Bool
	// earlyExposed is sticky under sendMu: after any provisional reaches
	// the wire, a later provisional failure cannot retire its route.
	earlyExposed bool
	// sendErr records the transaction error observed while a response
	// send is in flight: it is the fallback for failures the transaction
	// reports through its error pipeline without touching the wire send
	// itself, such as a closed transport rejecting the send upfront.
	sendErr atomic.Pointer[error]
	// sendSlot points to the wire-send result of the response currently
	// holding the send slot. The transaction FSM queues its transport
	// failure event and may hand the drain to a concurrent trigger —
	// timers and request retransmissions fire on their own goroutines —
	// so the send's caller cannot rely on the error pipeline for a
	// synchronous result. The dispatch binds an outbound response
	// interceptor on the transaction's transport instead: it observes
	// the actual send's return value in the send's own call stack.
	sendSlot atomic.Pointer[inviteSendResult]

	// finMu is the short final-decision gate. It is never held across
	// a send, callback, or other blocking work.
	finMu sync.Mutex
	final bool

	// estMu serializes branch selection, early registration, and
	// provisional rollback. Callers do not take it under sendMu.
	estMu  sync.Mutex
	branch *sessBranch
	// earlyReady bridges establishment and send admission without nesting
	// estMu under sendMu. A failed first send revokes this branch before
	// releasing the send slot; the next establishment retires its route.
	earlyReady atomic.Pointer[sessBranch]

	// cancelMu protects the CANCEL observer list and its single
	// notification commit; subscribers bound after notification fire
	// immediately outside the lock.
	cancelMu       sync.Mutex
	cancelSubs     []func()
	cancelNotified bool

	// unbind drops the transaction send-error observation bound by the
	// dispatch. released and unbind are protected by ua.mu: release marks
	// the handle and consumes the bound unbind under the same lock, so a
	// seal landing before the dispatch publishes the unbind can never be
	// lost; setUnbind instead runs a late unbind immediately on a
	// released handle.
	released    bool
	unbind      func()
	releaseOnce sync.Once
	// gracefulSend carries the drain's send context committed by
	// releaseInboundGraceful before the release runs; an empty slot
	// marks a release that must not touch the wire.
	gracefulSend atomic.Pointer[context.Context]
}

// inviteTxKey is the CANCEL-correlation ownership key: the receiving
// element plus the actual INVITE server transaction key.
type inviteTxKey struct {
	elm *sip.Element
	key sip.ServerTransactionKey
}

// inviteSendWait is the backstop bound for observing one wire send's
// outcome. A queued send trigger drains promptly once another FSM pump
// holds the transaction, so reaching the bound means the send never
// reached the transport chain.
const inviteSendWait = 5 * time.Second

// inviteSendResult records the wire-send outcome of the single response
// holding the exchange's send slot. The bound outbound interceptor
// commits the actual send's return value inside the send's own call
// stack — the transaction FSM may run the queued send trigger on a
// concurrent timer or request pump, so the result can land after
// SendResponse returns — and sig closes once on that commit. The first
// commit wins because a retransmission of the same envelope can only
// start after the original send returned: the transaction stores the
// retransmitted response after its send completes.
type inviteSendResult struct {
	res  *sip.ResponseEnvelope
	sig  chan struct{}
	err  atomic.Pointer[error]
	done atomic.Bool
}

// commit records the send's outcome and closes the result signal
// exactly once.
func (r *inviteSendResult) commit(err error) {
	if r.done.CompareAndSwap(false, true) {
		if err != nil {
			r.err.Store(&err)
		}
		close(r.sig)
	}
}

// wait blocks until the send's outcome is committed, the caller or the
// released exchange scope ends, or the backstop bound expires. The
// bound only covers a send that never reached the transport chain —
// rejected before the interceptor could run — since a queued trigger
// drains promptly once another pump holds the FSM.
func (r *inviteSendResult) wait(ctx, rel context.Context) bool {
	tmr := time.NewTimer(inviteSendWait)
	defer tmr.Stop()
	select {
	case <-r.sig:
		return true
	case <-ctx.Done():
	case <-rel.Done():
	case <-tmr.C:
	}
	// A commit racing the wake still wins: the result is authoritative.
	select {
	case <-r.sig:
		return true
	default:
		return false
	}
}

// Request returns an immutable snapshot of the inbound INVITE: handlers
// never mutate the envelope still owned by the dispatching element.
func (in *IncomingInvite) Request() *sip.RequestEnvelope {
	return in.req.Clone().(*sip.RequestEnvelope) //nolint:forcetypeassert // Clone preserves the concrete type
}

// Ringing sends a 180 provisional response on the INVITE transaction.
// The first provisional establishes the early dialog branch and
// publishes its route before the tagged response is exposed; every
// provisional of the exchange shares one generated To tag. A call after
// the final decision fails with [ErrResponseFinal], and a sealed user
// agent reports [ErrClosed].
func (in *IncomingInvite) Ringing(ctx context.Context, opts ...RingingOptions) error {
	o := util.LastSliceElem(opts, RingingOptions{})
	return errors.Wrap(in.provisional(ctx, sip.ResponseStatusRinging, o.Body, false))
}

// Progress sends a 183 provisional response on the INVITE transaction.
// On an INVITE carrying an offer a nonempty body becomes the branch's
// answer preview: the first successful send records it, an identical
// repeat stays legal, and a conflicting second preview fails with
// [ErrInvalidRequest] before anything is sent. A bodied Progress on an
// offerless INVITE is likewise rejected with [ErrInvalidRequest].
func (in *IncomingInvite) Progress(ctx context.Context, opts ...ProgressOptions) error {
	o := util.LastSliceElem(opts, ProgressOptions{})
	return errors.Wrap(in.provisional(ctx, sip.ResponseStatusSessionProgress, o.Body, true))
}

// Decline sends a final non-2xx response and commits the exchange's
// single authoritative final decision. Status must be final and not
// successful; anything else fails with [ErrInvalidRequest]. The first
// final decision wins: a concurrent or later final fails with
// [ErrResponseFinal], and once the decision is committed no provisional
// may overtake it on the wire.
func (in *IncomingInvite) Decline(ctx context.Context, status sip.ResponseStatus) error {
	if in.ua.isClosed() {
		return errors.Wrap(NewClosedError())
	}
	if !status.IsFinal() || status.IsSuccessful() {
		return errors.Wrap(NewInvalidRequestError("invalid decline status %d", status))
	}
	// The final gate outranks the canceled exchange scope: a release
	// that committed a final cancels in.ctx, so a losing caller must
	// report ErrResponseFinal, not ErrClosed, while the agent runs.
	if !in.commitFinal() {
		return errors.Wrap(NewResponseFinalError())
	}
	if in.ctx.Err() != nil {
		return errors.Wrap(NewClosedError())
	}

	res, err := in.newRes(status, dialog.RequestOptions{}, nil)
	if err != nil {
		in.release() //nolint:contextcheck // the release runs on the exchange scope, not the caller ctx
		return errors.Wrap(err)
	}

	in.sendMu.Lock()
	err = in.sendInviteRes(ctx, res)
	in.sendMu.Unlock()

	in.release() //nolint:contextcheck // the release runs on the exchange scope, not the caller ctx
	return errors.Wrap(err)
}

// OnCancel binds fn to the exchange's single CANCEL notification. It
// fires once when a matching CANCEL is claimed — also when the final
// decision already committed and only the CANCEL's own 200 is sent — and
// a late binding is invoked immediately.
func (in *IncomingInvite) OnCancel(fn func()) {
	if fn == nil {
		return
	}

	in.cancelMu.Lock()
	if !in.cancelNotified {
		in.cancelSubs = append(in.cancelSubs, fn)
		in.cancelMu.Unlock()
		return
	}
	in.cancelMu.Unlock()

	fn()
}

// provisional sends one 1xx response through the shared responder path:
// validation and early-branch establishment run first, then the send
// slot serializes the wire send under a rechecked final gate.
func (in *IncomingInvite) provisional(ctx context.Context, sts sip.ResponseStatus, body Body, answer bool) error {
	if in.ua.isClosed() {
		return errors.Wrap(NewClosedError())
	}

	opts, err := normalizeBody(body)
	if err != nil {
		return errors.Wrap(err)
	}

	if answer && len(opts.Body) > 0 && !in.hasOffer {
		return errors.Wrap(NewInvalidRequestError("provisional answer without INVITE offer"))
	}

	if in.finalDecided() {
		return errors.Wrap(NewResponseFinalError())
	}
	if in.ctx.Err() != nil {
		return errors.Wrap(NewClosedError())
	}

	res, err := in.newRes(sts, opts, nil)
	if err != nil {
		return errors.Wrap(err)
	}

	// Establishment runs outside the send slot: setup handlers and the
	// route registration may block and must never serialize sends.
	branch, err := in.ensureEarly(res)
	if err != nil {
		return errors.Wrap(err)
	}
	branch, err = in.lockEarlySend(res, branch)
	if err != nil {
		return errors.Wrap(err)
	}

	if answer && len(opts.Body) > 0 && in.hasPreview && !sameAnswer(in.preview, body) {
		in.sendMu.Unlock()
		return errors.Wrap(NewInvalidRequestError("conflicting answer preview"))
	}
	sendErr := in.sendInviteRes(ctx, res)
	if sendErr == nil {
		in.earlyExposed = true
	}
	if sendErr == nil && answer && len(opts.Body) > 0 && !in.hasPreview {
		// Commit the first preview only after its send succeeded; the
		// normalized body is already detached by normalizeBody.
		in.preview = Body{Data: opts.Body, ContentType: body.ContentType}
		in.hasPreview = true
		in.previewOK.Store(true)
	}
	retire := sendErr != nil && !in.earlyExposed && in.earlyReady.CompareAndSwap(branch, nil)
	in.sendMu.Unlock()

	if retire {
		in.estMu.Lock()
		// A successor may already have performed the retirement.
		if in.branch == branch {
			in.retireEarlyLocked()
		}
		in.estMu.Unlock()
	}
	return errors.Wrap(sendErr)
}

// lockEarlySend returns with the send slot held and an admitted branch.
// A provisional queued behind a failed send must re-establish its route
// before it can send; neither setup nor route retirement needs sendMu.
func (in *IncomingInvite) lockEarlySend(res *sip.ResponseEnvelope, branch *sessBranch) (*sessBranch, error) {
	for {
		in.sendMu.Lock()
		if in.finalDecided() {
			in.sendMu.Unlock()
			return nil, errors.Wrap(NewResponseFinalError())
		}
		if in.earlyReady.Load() == branch {
			return branch, nil
		}
		in.sendMu.Unlock()

		var err error
		branch, err = in.ensureEarly(res)
		if err != nil {
			return nil, errors.Wrap(err)
		}
	}
}

// commitFinal marks the exchange's single final decision under the short
// gate and reports whether this call won it. The gate is never held
// across sends or callbacks.
func (in *IncomingInvite) commitFinal() bool {
	in.finMu.Lock()
	defer in.finMu.Unlock()

	if in.final {
		return false
	}

	in.final = true
	return true
}

// finalDecided reports whether a final decision was already committed.
func (in *IncomingInvite) finalDecided() bool {
	in.finMu.Lock()
	defer in.finMu.Unlock()
	return in.final
}

// sendInviteRes sends one already-built response through the INVITE
// server transaction and returns the actual send outcome. The
// transaction FSM queues its send trigger, so SendResponse may return
// before a concurrent pump runs the wire send; the response's send
// result slot waits — bounded — for the bound outbound interceptor to
// commit the real send's outcome, and falls back to the transaction
// error pipeline only when the send never reached the transport chain.
// It must be called with the send slot held.
func (in *IncomingInvite) sendInviteRes(ctx context.Context, res *sip.ResponseEnvelope) error {
	slot := &inviteSendResult{res: res, sig: make(chan struct{})}
	in.sendErr.Store(nil)
	in.sendSlot.Store(slot)
	err := in.tx.SendResponse(ctx, res)
	if err != nil {
		in.sendSlot.Store(nil)
		return errors.Wrap(err)
	}
	sent := slot.wait(ctx, in.ctx)
	in.sendSlot.Store(nil)

	switch {
	case sent:
		if e := slot.err.Load(); e != nil {
			return errors.Wrap(*e)
		}
	case ctx.Err() != nil:
		return errors.Wrap(NewCanceledError(ctx.Err()))
	case in.ctx.Err() != nil:
		// The exchange was released while the send sat queued: it will
		// never reach the wire, so report the released responder.
		if e := in.sendErr.Swap(nil); e != nil {
			return errors.Wrap(*e)
		}
		return errors.Wrap(NewClosedError())
	default:
		// The wait bound expired without a committed send: fall back to
		// the transaction error pipeline for the rejected send's cause.
		if e := in.sendErr.Swap(nil); e != nil {
			return errors.Wrap(*e)
		}
		return errors.Wrap(NewCanceledError(context.DeadlineExceeded))
	}
	if in.ua.isClosed() {
		return errors.Wrap(NewClosedError())
	}
	return nil
}

// newRes builds a response sharing the exchange's generated To tag,
// the user agent's Contact, and the request's Record-Route fields in
// wire order — the route set an established early dialog must echo.
func (in *IncomingInvite) newRes(sts sip.ResponseStatus, body dialog.RequestOptions, extra sip.Headers) (*sip.ResponseEnvelope, error) {
	hdrs := make(sip.Headers).Set(header.Contact{{URI: in.ua.inviteContact()}})
	for _, h := range in.req.Message().Headers.Get("Record-Route") {
		hdrs.Append(h.Clone())
	}
	for _, hs := range extra {
		hdrs.Append(hs[0], hs[1:]...)
	}
	if body.ContentType != nil {
		hdrs.Set(body.ContentType)
	}
	res, err := in.req.NewResponse(sts, sip.ResponseOptions{
		LocalTag: in.toTag,
		Headers:  hdrs,
		Body:     body.Body,
	})
	return res, errors.Wrap(err)
}

// ensureEarly constructs and registers the early dialog branch the first tagged
// provisional exposes: [dialog.NewUAS] binds the UAS role from the request and
// the establishing response, then the branch is registered through the owning
// agent — setup handlers and route publication included — before the response
// may be sent. Send admission rechecks the returned branch in case a preceding
// send retired it.
func (in *IncomingInvite) ensureEarly(res *sip.ResponseEnvelope) (*sessBranch, error) {
	in.estMu.Lock()
	defer in.estMu.Unlock()

	if in.finalDecided() {
		return nil, errors.Wrap(NewResponseFinalError())
	}
	if in.ctx.Err() != nil {
		return nil, errors.Wrap(NewClosedError())
	}
	in.retireEarlyLocked()
	if in.branch != nil {
		return in.branch, nil
	}

	dlg, err := dialog.NewUAS(in.elm, in.req.Message(), res.Message())
	if err != nil {
		return nil, errors.Wrap(err)
	}

	branch := newSessBranch(dlg, in.elm)
	if err := in.ua.registerBranch(in.ctx, branch, true); err != nil {
		// A failed registration already sealed the branch and finished
		// the dialog locally; nothing was published.
		return nil, errors.Wrap(err)
	}

	in.branch = branch
	in.earlyReady.Store(branch)
	return branch, nil
}

// retireEarlyLocked discards an early branch whose first send failed.
// The caller must hold estMu and must not pass a direct first-2xx branch.
func (in *IncomingInvite) retireEarlyLocked() {
	branch := in.branch
	if branch == nil || in.earlyReady.Load() == branch {
		return
	}

	// Finish the old route before letting another response establish
	// a replacement with the same dialog ID.
	in.branch = nil
	if branch.sealUnattached() {
		dialogcore.Finish(branch.dlg, dialogcore.TerminationReasonExplicit, nil, nil)
	}
}

// abandonBranch ends the exchange's early branch locally when it is abandoned
// before a session can own it: [dialogcore.Finish] commits the terminal state
// and retires the route without sending a BYE — a public
// [dialogcore.Dialog.Terminate] is never used for internal forced cleanup. A
// branch that already admitted its session is left to the session's own
// lifecycle: the INVITE transaction's termination must not finish a live
// accepted dialog.
func (in *IncomingInvite) abandonBranch() {
	in.estMu.Lock()
	b := in.branch
	in.branch = nil
	in.earlyReady.Store(nil)
	in.estMu.Unlock()

	if b != nil && b.sealUnattached() {
		dialogcore.Finish(b.dlg, dialogcore.TerminationReasonExplicit, nil, nil)
	}
}

// canceled is the claimed-CANCEL outcome: when no final was committed
// yet it wins the final decision with 487 through the same send slot —
// the CANCEL's own 200 uses its separate transaction — and the single
// notification fires either way.
func (in *IncomingInvite) canceled(ctx context.Context) {
	defer in.notifyCancel()
	if !in.commitFinal() {
		return
	}

	res, err := in.newRes(sip.ResponseStatusRequestTerminated, dialog.RequestOptions{}, nil)
	if err == nil {
		in.sendMu.Lock()
		_ = in.sendInviteRes(ctx, res)
		in.sendMu.Unlock()
	}
	in.release() //nolint:contextcheck // the release runs on the exchange scope, not the caller ctx
}

// shutdownFinal sends the best-effort final of a graceful drain through
// the same send slot, when the exchange still has no committed final.
func (in *IncomingInvite) shutdownFinal(ctx context.Context) {
	if !in.commitFinal() {
		return
	}

	res, err := in.newRes(sip.ResponseStatusTemporarilyUnavailable, dialog.RequestOptions{}, nil)
	if err != nil {
		return
	}

	in.sendMu.Lock()
	_ = in.sendInviteRes(ctx, res)
	in.sendMu.Unlock()
}

// notifyCancel fires the bound CANCEL observers exactly once, outside
// the subscription lock.
func (in *IncomingInvite) notifyCancel() {
	in.cancelMu.Lock()
	if in.cancelNotified {
		in.cancelMu.Unlock()
		return
	}
	in.cancelNotified = true
	subs := in.cancelSubs
	in.cancelSubs = nil
	in.cancelMu.Unlock()

	for _, fn := range subs {
		fn()
	}
}

// releaseInbound is the tracked-handle release: a natural release
// sends nothing.
func (in *IncomingInvite) releaseInbound() {
	in.release()
}

// releaseInboundGraceful is the graceful-drain release: the committed
// send context lets a pending exchange still answer a best-effort final
// while the send budget lasts. The first commit wins — a release that
// already ran ignores a late context.
func (in *IncomingInvite) releaseInboundGraceful(ctx context.Context) {
	if ctx != nil {
		in.gracefulSend.CompareAndSwap(nil, &ctx)
	}
	in.release() //nolint:contextcheck // the send ctx travels through gracefulSend: the Once-serialized release may run on another stack
}

// release drops the inbound registration exactly once. It answers the
// graceful-shutdown final when a drain send context was committed, then
// cancels the exchange scope, detaches the send-error observer, finishes
// an abandoned early branch, and unregisters the handle — including on
// a committed final, which is why the final flag outranks the canceled
// scope while the agent still runs.
func (in *IncomingInvite) release() {
	in.releaseOnce.Do(func() {
		ua := in.ua
		ua.mu.Lock()
		in.released = true
		unbind := in.unbind
		in.unbind = nil
		ua.mu.Unlock()

		if p := in.gracefulSend.Load(); p != nil {
			in.shutdownFinal(*p)
		}
		in.cancel()
		// unbind runs outside the lock: it must never run under ua.mu.
		if unbind != nil {
			unbind()
		}
		in.abandonBranch()

		// The registration stays in the map through cleanup so a
		// concurrent seal snapshot still sees the handle and serializes
		// on this Once; only then is the entry removed.
		ua.mu.Lock()
		delete(ua.inbounds, in)
		ua.mu.Unlock()
	})
}

// setUnbind publishes the dispatch's send-error-observation unbind. A
// bind can synchronously replay — or a seal can release the handle —
// before this call lands; on a released handle the late unbind runs
// immediately instead of being dropped.
func (in *IncomingInvite) setUnbind(unbind func()) {
	in.ua.mu.Lock()
	if !in.released {
		in.unbind = unbind
		in.ua.mu.Unlock()
		return
	}
	in.ua.mu.Unlock()

	unbind()
}

// requiresTag reports whether the request's Require header demands the
// option tag — compared case-insensitively as RFC 3261 option tags are.
func requiresTag(hdrs sip.Headers, tag string) bool {
	for t := range hdrs.RequireOptions() {
		if util.EqualFold(string(t), tag) {
			return true
		}
	}
	return false
}

// dispatchInvite claims one initial untagged INVITE: it admits and
// starts the INVITE server transaction, retains CANCEL-correlation
// ownership under the receiving element and the actual transaction key,
// and hands the retained responder to [Options.OnInvite]. A request
// requiring unsupported reliable provisionals is answered 420 before the
// responder is ever exposed. Retransmissions are absorbed by the
// transaction match and never reach the handler twice.
func (ua *UserAgent) dispatchInvite(ctx context.Context, elm *sip.Element, req *sip.RequestEnvelope) error {
	tp, ok := elm.LookupTransportForRequest(req)
	if !ok {
		return errors.Wrap(NewInvalidRequestError("no transport for inbound INVITE"))
	}

	tx, err := startInboundTx(ctx, elm, req, tp, sip.ServerTransactionOptions{
		Timing: ua.opts.InviteServerTiming,
	})
	if err != nil {
		return errors.Wrap(err)
	}
	if tx == nil {
		return nil
	}

	in := &IncomingInvite{
		ua:    ua,
		elm:   elm,
		req:   req,
		tx:    tx,
		key:   tx.Key(),
		toTag: sip.GenerateTag(0),
	}
	in.ctx, in.cancel = context.WithCancel(ctx)
	if offer, err := msgBody(req.Message().Body, req.Message().Headers); err == nil && len(offer.Data) > 0 {
		// A body without a usable Content-Type is not an offer: it is
		// simply unavailable for provisional-answer validation.
		in.offer = offer
		in.hasOffer = true
	}

	release, admitted := ua.trackInbound(in)
	if !admitted {
		in.cancel()
		return errors.Wrap(NewClosedError())
	}
	// The worker slot belongs to the handler invocation; a retained
	// responder never holds it past the handler's return.
	defer ua.workers.Done()

	// CANCEL correlation is retained before the responder is exposed and
	// survives the final response: ownership drops only when the INVITE
	// transaction terminates. The termination binding lives with the
	// transaction — it is never part of the released unbind — so a late
	// CANCEL on a terminated exchange falls through as a miss.
	ua.trackInvite(elm, in.key, in)
	onTerminated := func() {
		ua.untrackInvite(elm, in.key, in)
		release()
	}
	tx.BindStateHandler(sip.TransactionStateHandlerFunc(func(_ context.Context, _, to sip.TransactionState) {
		if to == sip.TransactionStateTerminated {
			onTerminated()
		}
	}))
	// The transaction reports wire-send failures only through its error
	// pipeline — asynchronously, possibly on a concurrent FSM pump — so
	// the actual send's outcome is observed through an outbound response
	// interceptor bound on the transaction's own transport: it runs
	// inside the send's call stack and attributes the outcome by
	// envelope identity to the response holding the send slot. The
	// bound transaction error handler stays as the fallback observation
	// for a send rejected before it reached the transport chain.
	unbindSend := tp.UseOutboundResponseInterceptor(sip.OutboundResponseInterceptorFunc(func(
		ctx context.Context,
		next sip.ResponseSender,
		res *sip.ResponseEnvelope,
		opts ...sip.SendResponseOptions,
	) error {
		slot := in.sendSlot.Load()
		sendErr := next.SendResponse(ctx, res, opts...)
		if slot != nil && slot.res == res {
			slot.commit(errors.Wrap(sendErr))
		}
		return errors.Wrap(sendErr)
	}))
	unbindErr := tx.BindErrorHandler(sip.ErrorHandlerFunc(func(_ context.Context, err error) {
		wrapped := errors.Wrap(err)
		in.sendErr.Store(&wrapped)
	}))
	in.setUnbind(func() {
		unbindErr()
		unbindSend()
	})

	// A transaction that reached Terminated between Start and these
	// binds fired its last transition before the state handler existed:
	// pending states are drained live once any handler is bound, so the
	// bound handler above never observes it. Check once after the
	// unbind is published and retire the ownership directly.
	if tx.State() == sip.TransactionStateTerminated {
		onTerminated()
	}

	// RFC 3262 reliable provisionals are unsupported: a required 100rel
	// is rejected with a stateful 420 before the responder is exposed.
	// A merely Supported 100rel changes nothing — the tag is ignored.
	if requiresTag(req.Message().Headers, "100rel") {
		if !in.commitFinal() {
			return nil
		}
		res, err := in.newRes(
			sip.ResponseStatusBadExtension,
			dialog.RequestOptions{},
			make(sip.Headers).Set(header.Unsupported{header.OptionTag("100rel")}),
		)
		if err == nil {
			in.sendMu.Lock()
			_ = in.sendInviteRes(in.ctx, res) //nolint:contextcheck // the rejection send belongs to the exchange scope, not the dispatch ctx
			in.sendMu.Unlock()
		}
		in.release() //nolint:contextcheck // the release runs on the exchange scope, not the caller ctx
		return nil
	}

	ua.opts.OnInvite(sip.ContextWithTransaction(in.ctx, tx), in) //nolint:contextcheck // the handler runs on the exchange-owned scope, not the caller ctx
	return nil
}

// dispatchInviteCancel matches an inbound CANCEL against an initial INVITE
// or re-INVITE owner: only the receiving element and the actual INVITE
// server transaction key — derived by substituting the request method
// back to INVITE — claim the request. A claimed CANCEL gets its own
// server transaction and a stateful 200 in either final-decision order;
// the 487 decision belongs to the retained responder. A miss — or a
// CANCEL on another element — passes unchanged to the next receiver.
func (ua *UserAgent) dispatchInviteCancel(
	ctx context.Context,
	elm *sip.Element,
	req *sip.RequestEnvelope,
) (claimed bool, err error) {
	key, err := sip.MakeServerTransactionKey(req)
	if err != nil {
		// A CANCEL that cannot even derive a key is not one of ours.
		return false, nil //nolint:nilerr // a keyless CANCEL falls through to the next receiver
	}

	key.Method = string(sip.RequestMethodInvite)
	in := ua.lookupInvite(elm, key)
	var rein *inReInviteWire
	if in == nil {
		rein = ua.lookupReInviteCancel(elm, key)
		if rein == nil {
			return false, nil
		}
	}

	tp, ok := elm.LookupTransportForRequest(req)
	if !ok {
		return true, errors.Wrap(NewInvalidRequestError("no transport for inbound CANCEL"))
	}

	tx, err := startInboundTx(ctx, elm, req, tp, sip.ServerTransactionOptions{
		Timing: ua.opts.InviteServerTiming,
	})
	if err != nil {
		return true, errors.Wrap(err)
	}
	if tx == nil {
		return true, nil
	}
	if err := tx.Respond(sip.ContextWithTransaction(ctx, tx), sip.ResponseStatusOK); err != nil {
		return true, errors.Wrap(err)
	}

	if in != nil {
		in.canceled(ctx)
	} else {
		ua.cancelInboundReInvite(ctx, rein)
	}
	return true, nil
}

// cancelInboundReInvite records the CANCEL on the retained wire even
// when no responder has attached yet, and decides a live responder.
func (ua *UserAgent) cancelInboundReInvite(ctx context.Context, r *inReInviteWire) {
	ua.mu.Lock()
	r.canceled = true
	in := r.in
	ua.mu.Unlock()
	if in != nil {
		in.cancelPending(context.WithoutCancel(ctx))
	}
}

// trackInvite retains CANCEL-correlation ownership of the INVITE server
// transaction key under the receiving element.
func (ua *UserAgent) trackInvite(elm *sip.Element, key sip.ServerTransactionKey, in *IncomingInvite) {
	k := inviteTxKey{elm: elm, key: key}
	for {
		ua.mu.Lock()
		current := ua.invites[k]
		ua.mu.Unlock()
		if in.tx.State() == sip.TransactionStateTerminated ||
			(current != nil && current.tx.State() != sip.TransactionStateTerminated) {
			return
		}
		ua.mu.Lock()
		if ua.invites[k] == current {
			if ua.invites == nil {
				ua.invites = make(map[inviteTxKey]*IncomingInvite)
			}
			ua.invites[k] = in
			ua.mu.Unlock()
			return
		}
		ua.mu.Unlock()
	}
}

// untrackInvite drops the CANCEL-correlation ownership when the owned
// INVITE transaction terminates without removing a replacement owner.
func (ua *UserAgent) untrackInvite(elm *sip.Element, key sip.ServerTransactionKey, in *IncomingInvite) {
	ua.mu.Lock()
	defer ua.mu.Unlock()

	k := inviteTxKey{elm: elm, key: key}
	if ua.invites[k] == in {
		delete(ua.invites, k)
	}
}

// lookupInvite resolves the retained responder owning the INVITE
// transaction key on the receiving element.
func (ua *UserAgent) lookupInvite(elm *sip.Element, key sip.ServerTransactionKey) *IncomingInvite {
	ua.mu.Lock()
	in := ua.invites[inviteTxKey{elm: elm, key: key}]
	ua.mu.Unlock()

	// The terminal transition may have committed before its observer ran.
	if in != nil && in.tx.State() == sip.TransactionStateTerminated {
		ua.untrackInvite(elm, key, in)
		return nil
	}
	return in
}
