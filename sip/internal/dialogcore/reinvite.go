package dialogcore

import (
	"context"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

// CheckReInviteReady reports whether the dialog currently admits a
// managed re-INVITE: a live, confirmed, actively registered dialog that
// is neither closing nor staging its confirmation and whose initial INVITE
// exchange is fully acknowledged. It returns [ErrInvalidState] on a
// non-sendable dialog and [ErrTerminated] after the terminal commit.
func CheckReInviteReady(dlg *Dialog) error {
	dlg.mu.Lock()
	defer dlg.mu.Unlock()
	return dlg.reInviteReadyLocked()
}

// reInviteReadyLocked layers the initial-ACK boundary over the shared
// re-INVITE admission: a UAS dialog must have received the matching ACK,
// and an ACK-pending UAC must have sent its initial ACK. It must be
// called with d.mu held.
func (d *Dialog) reInviteReadyLocked() error {
	if err := d.reInviteAdmitLocked(); err != nil {
		return err
	}
	if (d.role == RoleUAS && d.recvAck == nil) || (d.ackPending && !d.ackDone) {
		return errors.Wrap(newInvalidStateErr("dialog is awaiting its initial ACK"))
	}
	return nil
}

// StartReInvite sends one managed in-dialog re-INVITE through the dialog's
// shared first-send gate: local CSeq allocation and the first wire send
// are serialized with ordinary sends and the close exchange's BYE, and
// the gate is released once the first transport send returns, including
// on send errors — the exchange never waits for the INVITE final response.
// Admission runs inside the gate and before any CSeq is consumed with the
// same readiness rules as [CheckReInviteReady]. The returned transaction
// is the exact registered first attempt even when its first send failed,
// so callers can classify an ambiguous outcome; once a transaction exists
// no further candidate is tried and no oversized-transport fallback
// creates a second transaction. ctx governs admission through registration;
// wireCtx governs the started transaction's sends, including retransmissions.
//
// The contact becomes the request's sole Contact field, cloned before
// exposure. It returns [ErrInvalidMessage] for an invalid contact URI or
// options, [ErrInvalidState] on a detached, unconfirmed, closing, or
// unacknowledged dialog, and [ErrTerminated] after the terminal commit.
//
//nolint:contextcheck // a nil caller context normalizes to a background wait
func StartReInvite(
	ctx, wireCtx context.Context,
	dlg *Dialog,
	opts RequestOptions,
	contact *sip.URI,
) (route ReInviteRoute, tx sip.ClientTransaction, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if wireCtx == nil {
		wireCtx = ctx
	}
	if contact == nil || !contact.IsValid() {
		return route, nil, errors.Wrap(newInvalidMsgErr("invalid contact URI"))
	}
	if u, ok := contact.Clone().(*sip.URI); ok {
		contact = u
	}

	select {
	case dlg.sendGate <- struct{}{}:
	case <-dlg.done:
		return route, nil, errors.Wrap(newTerminatedErr())
	case <-ctx.Done():
		return route, nil, errors.Wrap(ctx.Err())
	}
	defer func() { <-dlg.sendGate }()

	dlg.mu.Lock()
	serr := dlg.reInviteReadyLocked()
	if serr == nil {
		serr = ctx.Err()
	}
	if serr == nil && len(opts.Body) == 0 {
		serr = errors.Wrap(newInvalidMsgErr("missing re-INVITE offer"))
	}
	var req *sip.Request
	var seq uint
	var timing sip.TimingConfig
	if serr == nil {
		route = dlg.routeLocked()
		req, serr = route.prepareReq(sip.RequestMethodInvite, opts)
	}
	if serr == nil {
		timing = dlg.timing
		seq, serr = dlg.nextLocCSeqLocked()
	}
	dlg.mu.Unlock()
	if serr != nil {
		return route, nil, errors.Wrap(serr)
	}

	req.Headers.Set(header.Contact{{URI: contact}})
	env := finishReq(req, seq, route.routes)

	tx, err = startReInviteTx(ctx, wireCtx, dlg, env, timing)
	if err != nil {
		return route, tx, errors.Wrap(err)
	}
	return route, tx, nil
}

// startReInviteTx produces the request attempts and starts the first
// usable client transaction without any size-driven transport switch:
// the oversized fallback inside RequestAttempt.DoStateful can register a
// second transaction for one logical send, which a re-INVITE must never
// do. Retries apply only to candidates that created no transaction; the
// first transaction is returned even when its first send failed.
func startReInviteTx(
	ctx, wireCtx context.Context,
	dlg *Dialog,
	req *sip.RequestEnvelope,
	timing sip.TimingConfig,
) (sip.ClientTransaction, error) {
	attempts, err := dlg.elm.ProduceRequestAttempts(ctx, req)
	if err != nil {
		return nil, errors.Wrap(err)
	}

	var last error
	for att := range attempts {
		if att.IsRFC2543Fallback() {
			continue
		}
		tp, ok := dlg.elm.LookupTransport(att.Addr.Transport)
		if !ok {
			last = sip.NewNoTransportError()
			continue
		}
		// ProduceRequestAttempts owns a separate envelope per candidate,
		// and no later candidate is touched once a transaction exists.
		att.Request.PrepareVia(tp.Metadata().Proto, sip.Addr{})
		tx, err := dlg.elm.NewClientTransaction(ctx, att.Request, tp, sip.ClientTransactionOptions{Timing: timing})
		if tx == nil {
			last = err
			continue
		}
		if err != nil {
			return tx, errors.Wrap(err)
		}
		if err := ctx.Err(); err != nil {
			_ = tx.Terminate(context.WithoutCancel(ctx), err)
			return tx, errors.Wrap(err)
		}
		return tx, errors.Wrap(tx.Start(sip.ContextWithTransaction(wireCtx, tx)))
	}
	if last == nil {
		last = errors.ErrorfWrap("dialog %v send produced no transaction", req.Message().Method)
	}
	return nil, errors.Wrap(last)
}

// reInviteBinding is the exact managed inbound re-INVITE endpoint of a
// dialog: the server transaction timing override and the receiver hook
// one accepted inbound INVITE is delivered to. The hook arguments are
// the validated request envelope, the receiving server transaction, and
// the INVITE's CSeq number; it runs outside every dialog and registry
// lock.
type reInviteBinding struct {
	timing sip.TimingConfig
	recv   func(context.Context, *sip.RequestEnvelope, sip.ServerTransaction, uint) error
}

// BindReInvite installs the dialog's managed inbound re-INVITE endpoint,
// replacing any previous binding wholesale. It must run before the
// session route publication makes the dialog reachable; on an already
// terminated dialog nothing is installed. The returned unbind removes
// only this exact binding — a later replacement survives it.
func BindReInvite(
	dlg *Dialog,
	timing sip.TimingConfig,
	recv func(context.Context, *sip.RequestEnvelope, sip.ServerTransaction, uint) error,
) (unbind func()) {
	binding := &reInviteBinding{timing: timing, recv: recv}

	dlg.mu.Lock()
	if !dlg.termSet {
		dlg.reInvite = binding
	}
	dlg.mu.Unlock()

	return func() {
		dlg.mu.Lock()
		if dlg.reInvite == binding {
			dlg.reInvite = nil
		}
		dlg.mu.Unlock()
	}
}

// ReInviteServerTiming snapshots the binding's server transaction timing
// override, or the zero config when no inbound re-INVITE endpoint is
// bound.
func ReInviteServerTiming(dlg *Dialog) sip.TimingConfig {
	dlg.mu.Lock()
	defer dlg.mu.Unlock()
	if dlg.reInvite == nil {
		return sip.TimingConfig{}
	}
	return dlg.reInvite.timing
}

// TrackReInviteAck registers a close-only waiter for the ACK of one
// managed re-INVITE exchange keyed by its INVITE CSeq number, created
// before the first 2xx leaves. The channel closes exactly once when the
// matching ACK is dispatched; release drops only this registration so a
// superseded tracker cannot remove its replacement. A duplicate
// registration for the same number reports the current channel and a
// noop release. On a terminated dialog nothing is installed: the
// reported channel stays open — no ACK is coming — and the release is a
// noop.
func TrackReInviteAck(dlg *Dialog, seq uint) (acked <-chan struct{}, release func()) {
	dlg.mu.Lock()
	if dlg.termSet {
		dlg.mu.Unlock()
		return make(chan struct{}), func() {}
	}
	if dlg.reInviteAcks == nil {
		dlg.reInviteAcks = make(map[uint]chan struct{})
	}
	if cur, ok := dlg.reInviteAcks[seq]; ok {
		dlg.mu.Unlock()
		return cur, func() {}
	}
	ch := make(chan struct{})
	dlg.reInviteAcks[seq] = ch
	dlg.mu.Unlock()

	// The channel equality check alone makes the release idempotent and
	// registration-specific: a re-registered number carries a fresh
	// channel, so a stale release can never delete its replacement.
	return ch, func() {
		dlg.mu.Lock()
		if cur, ok := dlg.reInviteAcks[seq]; ok && cur == ch {
			delete(dlg.reInviteAcks, seq)
		}
		dlg.mu.Unlock()
	}
}

// DispatchDialogAck consumes a matching ACK on a confirmed dialog.
// The initial UAS ACK records the handshake; a re-INVITE ACK closes only
// its own tracker. Neither path changes CSeq or creates a transaction.
func DispatchDialogAck(dlg *Dialog, req *sip.RequestEnvelope) bool {
	if req == nil || req.Message() == nil {
		return false
	}
	msg := req.Message()
	if msg.Method != sip.RequestMethodAck {
		return false
	}

	cseq, err := reqCSeq(msg)
	if err != nil {
		return false
	}
	id, err := IDFromRequest(msg)
	if err != nil || id != dlg.id {
		return false
	}

	dlg.mu.Lock()
	defer dlg.mu.Unlock()
	if dlg.state != StateConfirmed {
		return false
	}
	// Preserve the initial UAS handshake even if a tracker was staged
	// for its CSeq. On a UAC, the peer's CSeq is independent of ours.
	if dlg.role == RoleUAS && cseq.SeqNum == dlg.cseqNum {
		dlg.recordAckLocked(req)
		dlg.maybeDrainLocked()
		return true
	}
	if acked, ok := dlg.reInviteAcks[cseq.SeqNum]; ok {
		select {
		case <-acked:
		default:
			close(acked)
		}
		return true
	}
	return false
}

// ReInviteElement returns the dialog's immutable outbound element: the
// element managed re-INVITE sends and their stateless ACKs leave through.
func ReInviteElement(dlg *Dialog) *sip.Element { return dlg.elm }

// ReInviteTiming snapshots the dialog's effective timing configuration.
func ReInviteTiming(dlg *Dialog) sip.TimingConfig {
	dlg.mu.Lock()
	defer dlg.mu.Unlock()
	return dlg.timing
}

// MatchReInviteResponse reports whether res is a correlated response of
// the re-INVITE exchange owned by tx on the given routing snapshot: the
// dialog Call-ID and role-relative tags (response-local in From,
// remote in To), exactly one typed CSeq whose method is INVITE and whose
// number equals the transaction request's, and the top Via branch of the
// transaction's exact INVITE key. Deliberately no whole-message
// validation or key derivation: a malformed answer or Contact must still
// be correlated so the exchange can ACK it.
func MatchReInviteResponse(route ReInviteRoute, tx sip.ClientTransaction, res *sip.ResponseEnvelope) bool {
	if tx == nil || res == nil || res.Message() == nil {
		return false
	}
	msg := res.Message()
	if !msg.Status.IsValid() {
		return false
	}

	callID, err := singleCallID(msg.Headers)
	if err != nil || callID != route.id.CallID {
		return false
	}
	from, err := singleFrom(msg.Headers)
	if err != nil {
		return false
	}
	fromTag, ok, err := tagParam(from.Params)
	if err != nil || !ok || fromTag != route.id.LocalTag {
		return false
	}
	to, err := singleTo(msg.Headers)
	if err != nil {
		return false
	}
	toTag, ok, err := tagParam(to.Params)
	if err != nil || !ok || toTag != route.id.RemoteTag {
		return false
	}

	hs := msg.Headers.Get("CSeq")
	if len(hs) != 1 {
		return false
	}
	cseq, ok := hs[0].(*header.CSeq)
	if !ok || cseq == nil || cseq.Method != sip.RequestMethodInvite {
		return false
	}
	invSeq, err := reqCSeq(tx.Request().Message())
	if err != nil || cseq.SeqNum != invSeq.SeqNum {
		return false
	}

	via, ok := msg.Headers.FirstVia()
	if !ok || via == nil {
		return false
	}
	branch, _ := via.Branch()
	if !sip.IsRFC3261Branch(branch) {
		return false
	}
	return tx.Key().Equal(sip.ClientTransactionKey{Branch: branch, Method: string(sip.RequestMethodInvite)})
}

// BuildReInviteAck builds the stateless end-to-end ACK for a 2xx of the
// re-INVITE exchange from the immutable routing snapshot: the
// acknowledged INVITE's CSeq number, that INVITE's credential headers
// copied verbatim, and the remote target overridden by a valid refreshed
// target when given. Building never touches the dialog, so a terminated
// or busy dialog cannot block the mandatory ACK. The caller must not log
// the copied credential values.
func BuildReInviteAck(route ReInviteRoute, inv *sip.Request, target *sip.URI) (*sip.RequestEnvelope, error) {
	if inv == nil {
		return nil, errors.Wrap(newInvalidMsgErr("nil re-INVITE request"))
	}
	seq, err := reqCSeq(inv)
	if err != nil {
		return nil, errors.Wrap(err)
	}
	if inv.Method != sip.RequestMethodInvite {
		return nil, errors.Wrap(newInvalidMsgErr("method %q, want INVITE", inv.Method))
	}

	if target != nil {
		route.target = target
	}
	req, err := route.prepareReq(sip.RequestMethodAck, RequestOptions{})
	if err != nil {
		return nil, errors.Wrap(err)
	}
	req.Headers.CopyFrom(inv.Headers, "Authorization", "Proxy-Authorization")
	return finishReq(req, seq.SeqNum, route.routes), nil
}

type (
	inboundReInviteDispatchKey struct{}
	inboundReInviteDispatch    func(context.Context, sip.ServerTransaction, func(context.Context) error) error
)

// WithInboundReInviteDispatch gives the owning UA control over the wire
// scope of a new in-dialog INVITE, even before negotiation is enabled.
func WithInboundReInviteDispatch(
	ctx context.Context,
	dispatch func(context.Context, sip.ServerTransaction, func(context.Context) error) error,
) context.Context {
	return context.WithValue(ctx, inboundReInviteDispatchKey{}, inboundReInviteDispatch(dispatch))
}

// DispatchInboundReInvite runs the manager's first dispatch in the
// owner's wire scope, if this request came through an owning UA.
func DispatchInboundReInvite(ctx context.Context, tx sip.ServerTransaction, recv func(context.Context) error) error {
	if dispatch, ok := ctx.Value(inboundReInviteDispatchKey{}).(inboundReInviteDispatch); ok {
		return errors.Wrap(dispatch(ctx, tx, recv))
	}
	return errors.Wrap(recv(ctx))
}
