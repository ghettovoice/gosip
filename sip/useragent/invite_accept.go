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

// AcceptOptions carries the optional [IncomingInvite.Accept] inputs.
type AcceptOptions struct {
	// Body is the accepting 2xx payload: the answer to the INVITE's
	// offer, or — on an offerless INVITE — the local offer the matching
	// ACK must answer. A supplied ContentType is validated even when Data
	// is empty.
	Body Body
	// Negotiator supplies offer/answer callbacks for this acceptance; a
	// nil value falls back to the user agent's [Options.Negotiator].
	Negotiator OfferAnswerNegotiator
}

// Accept answers the inbound INVITE exchange with a 200 and publishes
// the confirmed session: it returns once the accepting send committed,
// without waiting for the peer's ACK. The dialog is routable as soon as
// the send commits — matching ACK and BYE requests resolve through it —
// while the acceptance worker replays the 2xx on the INVITE transaction
// until a matching ACK or the transaction's Timer L stops it.
//
// The final decision is committed before the dialog is exposed: a
// concurrent decline or matching CANCEL that already committed reports
// [ErrResponseFinal]. A committed answer preview — the body of the
// first successful bodied [IncomingInvite.Progress] — is reused as the
// accepting body: an explicit Body conflicting with it fails with
// [ErrInvalidRequest] before the final is reserved, while an omitted
// Body reuses it without calling MakeAnswer again. Negotiator callbacks
// run outside the send slot, and a preview committed while the
// automatic answer was being prepared wins over it.
//
// A failed accepting send reports the actual transport result, discards
// the staged confirmation, and finishes the staged dialog locally —
// never through the graceful BYE path — so no session result or route
// leaks. When a remote BYE already committed the session's termination
// while the send was in flight, Accept returns the session together
// with the committed outcome.
func (in *IncomingInvite) Accept(ctx context.Context, opts ...AcceptOptions) (*Session, error) {
	accOpts := util.LastSliceElem(opts, AcceptOptions{})
	if in.ua.isClosed() {
		return nil, errors.Wrap(NewClosedError())
	}

	// An explicit body is detached and validated up front; every
	// offer/answer callback runs outside the response send slot.
	explicit := len(accOpts.Body.Data) > 0 || accOpts.Body.ContentType != ""
	if explicit {
		if _, err := normalizeBody(accOpts.Body); err != nil {
			return nil, errors.Wrap(err)
		}
	}

	neg := accOpts.Negotiator
	if neg == nil {
		neg = in.ua.opts.Negotiator
	}

	// The automatic answer is prepared before the final reserve: a
	// provisional may occupy the slot meanwhile, so the committed
	// preview is rechecked under it and always wins over the answer
	// computed in parallel. A nil negotiator disables negotiation — the
	// accepting 2xx then carries no synthesized answer.
	var answer Body
	if in.hasOffer && !explicit && !in.previewOK.Load() && neg != nil {
		ans, err := neg.MakeAnswer(ctx, in.acceptDiagID(), in.offer)
		if err != nil {
			return nil, errors.Wrap(err)
		}
		answer = ans
	}

	// Answer selection and the final reserve commit under the send
	// slot; a provisional already inside it either commits its preview
	// first — which wins — or conflicts without reserving anything.
	var finBody Body
	in.sendMu.Lock()
	switch {
	case in.finalDecided():
		in.sendMu.Unlock()
		return nil, errors.Wrap(NewResponseFinalError())
	case in.hasPreview:
		if explicit && !sameAnswer(in.preview, accOpts.Body) {
			in.sendMu.Unlock()
			return nil, errors.Wrap(NewInvalidRequestError("conflicting answer preview"))
		}
		finBody = in.preview
	case explicit:
		finBody = accOpts.Body
	case in.hasOffer:
		finBody = answer
	}
	if !in.commitFinal() {
		in.sendMu.Unlock()
		return nil, errors.Wrap(NewResponseFinalError())
	}
	in.sendMu.Unlock()

	resOpts, err := normalizeBody(finBody)
	if err != nil {
		in.release() //nolint:contextcheck // the release runs on the exchange scope, not the caller ctx
		return nil, errors.Wrap(err)
	}
	res, err := in.newRes(sip.ResponseStatusOK, resOpts, nil)
	if err != nil {
		in.release() //nolint:contextcheck // the release runs on the exchange scope, not the caller ctx
		return nil, errors.Wrap(err)
	}

	branch, registered, err := in.acceptBranch(res)
	if err != nil {
		in.release() //nolint:contextcheck // the release runs on the exchange scope, not the caller ctx
		return nil, errors.Wrap(err)
	}

	var sess *Session
	err = dialogcore.ConfirmUAS(in.req.Message(), res.Message(), branch.dlg, func(*dialogcore.Dialog) error {
		var err error
		sess, err = in.publishAccepted(ctx, res, branch, registered)
		return errors.Wrap(err)
	})
	if err != nil {
		in.release() //nolint:contextcheck // the release runs on the exchange scope, not the caller ctx
		return nil, errors.Wrap(err)
	}

	in.driveAccepted(res, sess.Dialog(), neg, !in.hasOffer && len(finBody.Data) > 0) //nolint:contextcheck // the acceptance worker runs on the invite lifecycle scope, not the caller ctx

	// A raced remote BYE may already own the terminal result. Publish it
	// before returning even if the session's watcher has not run yet.
	if term, committed := dialogcore.TerminalResult(sess.Dialog()); committed {
		sess.finish(errors.Wrap(sessOutcome(term))) //nolint:contextcheck // session termination is lifecycle-owned and has no caller context
		sess.publish()
		return sess, errors.Wrap(term.Error)
	}
	if sess.publish() {
		in.ua.opts.Logger.InfoContext(ctx, "user agent session established", slog.Any("dialog", sess.Dialog()))
	}
	return sess, nil
}

// acceptBranch either adopts the registered early branch or reserves the
// direct branch before provisional setup can publish another dialog.
func (in *IncomingInvite) acceptBranch(res *sip.ResponseEnvelope) (*sessBranch, bool, error) {
	in.estMu.Lock()
	defer in.estMu.Unlock()

	if in.ctx.Err() != nil {
		return nil, false, errors.Wrap(NewClosedError())
	}
	in.retireEarlyLocked()
	if in.branch != nil {
		return in.branch, true, nil
	}
	dlg, err := dialog.NewUAS(in.ua.elm, in.req.Message(), res.Message())
	if err != nil {
		return nil, false, errors.Wrap(err)
	}
	in.branch = newSessBranch(dlg)
	return in.branch, false, nil
}

// acceptDiagID derives the dialog identity the exchange will confirm:
// the INVITE's Call-ID and From tag with the exchange's generated local
// tag.
func (in *IncomingInvite) acceptDiagID() dialog.ID {
	var callID, rmt string
	if cid, ok := in.req.Message().Headers.CallID(); ok {
		callID = string(cid)
	}
	if from, ok := in.req.Message().Headers.From(); ok && from != nil {
		rmt, _ = from.Tag()
	}
	return dialog.ID{CallID: callID, LocalTag: in.toTag, RemoteTag: rmt}
}

// acceptTiming returns the timing the accepted dialog's close exchange
// and the 2xx retransmission schedule use: the INVITE transaction's
// adopted timing when the transaction exposes a snapshot, or the user
// agent's INVITE timing otherwise.
func (in *IncomingInvite) acceptTiming() sip.TimingConfig {
	if snap, ok := in.tx.(sip.ServerTransactionSnapshotter); ok {
		if s, err := snap.Snapshot(); err == nil && s != nil {
			return s.Timing
		}
	}
	return in.ua.opts.InviteServerTiming
}

// publishAccepted runs inside the [dialogcore.ConfirmUAS] staging scope: it
// attaches the session, binds the initial INVITE transaction for ACK and Timer
// L observation, registers the route for a first-2xx branch, and sends the
// accepting 2xx through the exchange's response send slot. registered reports
// whether the branch's route is already published by an earlier provisional
// registration.
func (in *IncomingInvite) publishAccepted(
	ctx context.Context,
	res *sip.ResponseEnvelope,
	branch *sessBranch,
	registered bool,
) (*Session, error) {
	// Bind the owner before the session attaches: a direct first-2xx
	// branch reaches this point unregistered, so without the assignment
	// its session would never reach the agent's internal session
	// registry. The assignment is idempotent on the early-promotion
	// path, where provisional registration already set it.
	branch.setOwner(in.ua)
	sess := newSess(branch, in.acceptTiming()) //nolint:contextcheck // the session watcher is lifecycle-owned and has no caller context
	if sess.Dialog() == nil {
		return nil, errors.Wrap(NewClosedError())
	}

	dialogcore.BindUASInvite(branch.dlg, in.tx, errors.Wrap(NewInviteAckTimeoutError()))
	if !registered {
		err := in.ua.registerBranch(in.ctx, branch, true) //nolint:contextcheck // the registration runs on the exchange scope, not the caller ctx
		if err != nil {
			return nil, errors.Wrap(err)
		}
	}

	in.sendMu.Lock()
	sendErr := in.sendInviteRes(ctx, res)
	in.sendMu.Unlock()
	if sendErr == nil {
		// ConfirmUAS still holds publication even if ACK arrived inline.
		stageAdvertisedContact(branch.dlg, res.Message().Headers)
	}
	return sess, errors.Wrap(sendErr)
}

// driveAccepted spawns the acceptance worker: it replays the original
// 2xx on the INVITE transaction beginning at the accepted timing's
// TimeA, doubling intervals up to T2, until the matching sticky
// acknowledgment, the transaction's normal Timer L expiry, or a
// committed termination stops it. The worker never infers the ACK from
// transaction state. A late offer carried by the accepting body is
// answered by the first matching ACK, whose detached body the worker
// consumes once through the negotiator.
//
//nolint:gocognit // the worker select fans out over every stop signal
func (in *IncomingInvite) driveAccepted(
	res *sip.ResponseEnvelope,
	dlg *dialogcore.Dialog,
	neg OfferAnswerNegotiator,
	lateOffer bool,
) {
	in.ua.mu.Lock()
	if in.ua.closed {
		in.ua.mu.Unlock()
		return
	}
	in.ua.workers.Add(1)
	in.ua.mu.Unlock()

	go func() {
		defer in.ua.workers.Done()

		ctx := in.ctx
		timing := in.acceptTiming()
		cap2 := timing.T2
		if cap2 <= 0 {
			cap2 = sip.T2
		}
		interval := timing.TimeA()
		acked := dlg.Acknowledged()

		var txCloseOnce sync.Once
		txDone := make(chan struct{})
		unbindTx := in.tx.BindStateHandler(sip.TransactionStateHandlerFunc(func(_ context.Context, _, to sip.TransactionState) {
			if to == sip.TransactionStateTerminated {
				txCloseOnce.Do(func() { close(txDone) })
			}
		}))
		defer unbindTx()
		// A transaction that already terminated fires no later state.
		if in.tx.State() == sip.TransactionStateTerminated {
			txCloseOnce.Do(func() { close(txDone) })
		}

		retxStop := time.NewTimer(timing.TimeL())
		defer retxStop.Stop()

		// Phase 1: replay the original 2xx until the matching ACK, a
		// committed termination, or the TimeL deadline stops the
		// schedule.
		var expired bool
	retx:
		for {
			tick := time.NewTimer(interval)
			select {
			case <-tick.C:
				_ = in.tx.SendResponse(ctx, res)
				if next := 2 * interval; next < cap2 {
					interval = next
				} else {
					interval = cap2
				}
				tick.Stop()
			case <-acked:
				tick.Stop()
				in.consumeAcceptAck(dlg, neg, lateOffer)
				return
			case <-retxStop.C:
				tick.Stop()
				expired = true
				break retx
			case <-txDone:
				tick.Stop()
				break retx
			case <-ctx.Done():
				tick.Stop()
				break retx
			case <-dlg.Done():
				tick.Stop()
				return
			}
		}

		// Phase 2: no matching ACK ever arrived. Await the captured
		// transaction's normal Timer L expiry — forced or error
		// termination never opens the close gate — then request the
		// shared close exchange, which joins any close already waiting.
		// The released exchange scope cancels exactly when the captured
		// transaction terminates, so the ctx.Done case re-checks the
		// same Timer L evidence instead of racing the txDone signal.
		for {
			select {
			case <-acked:
				in.consumeAcceptAck(dlg, neg, lateOffer)
				return
			case <-txDone:
				if expired || srvTxNormalTimedOut(in.tx) {
					_ = dlg.Terminate(context.WithoutCancel(ctx), nil)
				}
				return
			case <-ctx.Done():
				if expired || srvTxNormalTimedOut(in.tx) {
					_ = dlg.Terminate(context.WithoutCancel(ctx), nil)
				}
				return
			case <-dlg.Done():
				return
			}
		}
	}()
}

// consumeAcceptAck hands the detached first matching ACK's answer to
// the negotiator exactly once when the accepting 2xx carried the local
// offer. A rejected answer starts the bounded local close — the gate
// this ACK just opened lets one BYE out.
func (in *IncomingInvite) consumeAcceptAck(dlg *dialogcore.Dialog, neg OfferAnswerNegotiator, lateOffer bool) {
	if !lateOffer || neg == nil {
		return
	}
	env := dlg.ReceivedAck()
	if env == nil {
		return
	}
	ans, err := msgBody(env.Message().Body, env.Message().Headers)
	if err != nil {
		return
	}
	if err := neg.OnAnswer(in.ctx, dlg.ID(), ans); err != nil {
		_ = dlg.Terminate(context.WithoutCancel(in.ctx), nil)
	}
}

// srvTxNormalTimedOut reports whether tx is the built-in INVITE server
// transaction that terminated by its normal Timer L expiry; forced or
// error termination is never close-gate evidence.
func srvTxNormalTimedOut(tx sip.ServerTransaction) bool {
	if itx, ok := tx.(interface{ AcceptedExpired() bool }); ok {
		return itx.AcceptedExpired()
	}
	return false
}
