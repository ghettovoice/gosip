package dialogcore

import (
	"context"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/util"
	"github.com/ghettovoice/gosip/sip"
)

// Only the original UAC leg retains replay material. Restored dialogs
// have acknowledgment evidence but never credentials or prepared messages.
type initialAckState struct {
	credentials sip.Headers
	prepared    *sip.RequestEnvelope
}

func (d *Dialog) prepareInitialAckLocked(opts ...RequestOptions) error {
	ack := d.initialAck
	if ack != nil && ack.prepared != nil {
		if len(opts) != 0 {
			return errors.Wrap(newInvalidStateErr("initial ACK already prepared"))
		}
		return nil
	}
	if d.state == StateTerminated {
		return errors.Wrap(newTermErr())
	}
	if ack == nil || d.role != RoleUAC || d.state != StateConfirmed {
		return errors.Wrap(newInvalidStateErr("ACK requires the original confirmed UAC dialog"))
	}
	route := d.routeLocked()
	req, err := route.prepareReq(sip.RequestMethodAck, util.LastSliceElem(opts, RequestOptions{}))
	if err != nil {
		return errors.Wrap(err)
	}
	req.Headers.CopyFrom(ack.credentials, "Authorization", "Proxy-Authorization")
	ack.prepared = finishReq(req, d.cseqNum, route.routes)
	ack.credentials = nil
	return nil
}

// PrepareManagedAck freezes the branch's initial ACK before session staging.
func PrepareManagedAck(d *Dialog, opts RequestOptions) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return errors.Wrap(d.prepareInitialAckLocked(opts))
}

// ManagedAckCopy returns a detached ACK without recording a handoff.
func ManagedAckCopy(d *Dialog) (*sip.RequestEnvelope, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.initialAck == nil || d.initialAck.prepared == nil {
		return nil, errors.Wrap(newInvalidStateErr("initial ACK not prepared"))
	}
	return d.initialAck.clone(), nil
}

func (a *initialAckState) clone() *sip.RequestEnvelope {
	return a.prepared.Clone().(*sip.RequestEnvelope) //nolint:forcetypeassert // the concrete type is fixed by construction
}

func (d *Dialog) standaloneAck(opts ...RequestOptions) (*sip.RequestEnvelope, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ackPending || d.sessPub.owner != nil {
		return nil, errors.Wrap(newInvalidStateErr("managed dialog owns its initial ACK"))
	}
	if err := d.prepareInitialAckLocked(opts...); err != nil {
		return nil, errors.Wrap(err)
	}
	return d.initialAck.clone(), nil
}

// SendAck sends the initial INVITE 2xx ACK on a standalone UAC.
// The first valid preparation freezes the options, routing and original
// INVITE credentials even if sending fails. Omit options to retry or to
// replay on the same leg after a repeated 2xx, even after termination.
// Each options-free replay requests another send; calls are not coalesced.
// Supplying options after preparation returns [ErrInvalidState].
// The first successful stateless handoff records acknowledgment, not peer
// receipt. Restored dialogs cannot send or replay the initial ACK.
// Managed INVITE operations own their ACK sends and reject this method,
// including after their dialog is restored into a managed session.
func (d *Dialog) SendAck(ctx context.Context, opts ...RequestOptions) error {
	env, err := d.standaloneAck(opts...)
	if err != nil {
		return errors.Wrap(err)
	}

	atts, err := d.produceReqAttempts(ctx, env, sip.LookupMessageAddrsOptions{StableDNSRecordsOrder: true})
	if err != nil {
		return errors.Wrap(err)
	}
	var errs []error
	for att := range atts {
		if att == nil || att.IsRFC2543Fallback() {
			continue
		}
		err := att.DoStateless(ctx)
		if err == nil {
			MarkUACAckSent(d)
			return nil
		}
		errs = append(errs, err)
		if stopAckAttempts(ctx, err) {
			break
		}
	}
	if len(errs) == 0 {
		return errors.Wrap(sip.NewNoAddressError())
	}
	return errors.JoinPrefixWrap("send ACK errors:", errs...)
}

// Match Element.SendRequestStateless's default candidate policy.
func stopAckAttempts(ctx context.Context, err error) bool {
	if errors.Is(err, ctx.Err()) || errors.Is(err, sip.ErrElementClosed) ||
		errors.Is(err, sip.ErrTransportManagerClosed) || errors.Is(err, sip.ErrTransactionManagerClosed) {
		return true
	}
	if attempt, ok := errors.AsType[*sip.RequestAttemptError](err); ok && attempt.Terminal {
		return true
	}
	return sip.IsMessageError(err) && !errors.Is(err, sip.ErrMessageBodyTooLarge) && !errors.Is(err, sip.ErrMessageTooLarge)
}

// MatchAck reports whether req is the wire ACK for this dialog's initial
// INVITE 2xx: an exact ACK request line and CSeq method, the dialog's
// role-relative identity, and the original INVITE CSeq number. Only a
// confirmed UAS dialog recognizes an ACK; the check reads state and
// mutates nothing, in particular the remote CSeq baseline — an ACK
// carries the acknowledged request's number, not the next one.
func (d *Dialog) MatchAck(req *sip.Request) bool {
	if req == nil || req.Method != sip.RequestMethodAck {
		return false
	}

	cseq, err := reqCSeq(req)
	if err != nil || cseq.SeqNum != d.cseqNum {
		return false
	}

	id, err := IDFromRequest(req)
	if err != nil || id != d.id {
		return false
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	return d.role == RoleUAS && d.state == StateConfirmed
}
