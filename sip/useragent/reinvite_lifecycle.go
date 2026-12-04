package useragent

import (
	"context"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
)

// reInviteWork covers protocol work only, never application callbacks.
// A nil stop budget means immediate revocation, not a graceful final.
type reInviteWork interface {
	stopReInvite(ctx context.Context)
	endReInviteWire()
}

func (ua *UserAgent) trackReInviteWork(work reInviteWork) (release func(), admitted bool) {
	ua.mu.Lock()
	if ua.closed || ua.opts.AOR == nil {
		ua.mu.Unlock()
		return nil, false
	}
	if ua.reInviteWorks == nil {
		ua.reInviteWorks = make(map[reInviteWork]struct{})
	}
	ua.reInviteWorks[work] = struct{}{}
	ua.workers.Add(1)
	ua.mu.Unlock()
	return func() {
		ua.mu.Lock()
		delete(ua.reInviteWorks, work)
		ua.mu.Unlock()
		ua.workers.Done()
	}, true
}

// inboundReInviteWire retains the receiving transaction through replay,
// without a negotiation slot or application worker to drain. The
// responder attaches later than the wire record, so a CANCEL that wins
// that race is retained as canceled until attach. Both are guarded by ua.mu.
type inboundReInviteWire struct {
	tx      sip.ServerTransaction
	wireCtx context.Context //nolint:containedctx // the transaction outlives the inbound request
	cancel  context.CancelFunc

	in       *IncomingReInvite
	canceled bool
}

func (r *inboundReInviteWire) endWire() {
	r.cancel()
	_ = r.tx.Terminate(context.WithoutCancel(r.wireCtx), NewClosedError())
}

func (ua *UserAgent) dispatchInboundReInvite(ctx context.Context, tx sip.ServerTransaction, recv func(context.Context) error) error {
	wireCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	r := &inboundReInviteWire{tx: tx, wireCtx: wireCtx, cancel: cancel}
	elm, _ := sip.ElementFromContext(ctx)
	k := inviteTxKey{elm: elm, key: tx.Key()}
	ua.mu.Lock()
	if ua.closed {
		ua.mu.Unlock()
		r.endWire() //nolint:contextcheck // revocation intentionally runs on the detached wire scope
		return nil
	}
	if ua.inboundReInviteWires == nil {
		ua.inboundReInviteWires = make(map[inviteTxKey]*inboundReInviteWire)
	}
	// Element registration prevents two live matching transactions for the
	// same key, so a replacement can only belong to a retired predecessor.
	ua.inboundReInviteWires[k] = r
	ua.mu.Unlock()

	done, unbind := watchReInviteTxState(tx, sip.TransactionStateTerminated)
	go func() {
		defer unbind()
		defer cancel()
		select {
		case <-done:
		case <-wireCtx.Done():
		}
		ua.mu.Lock()
		if ua.inboundReInviteWires[k] == r {
			delete(ua.inboundReInviteWires, k)
		}
		ua.mu.Unlock()
	}()
	if wireCtx.Err() != nil {
		return nil //nolint:nilerr // a wire scope already revoked by the agent's close is not a dispatch failure
	}
	err := recv(wireCtx)
	if err != nil && wireCtx.Err() != nil && ua.isClosed() {
		return nil
	}
	return errors.Wrap(err)
}

// outboundReInviteWire retains one managed outbound re-INVITE
// transaction for revocation at agent close. Retention is not graceful
// work: the transaction retires itself on termination without any
// parked goroutine.
type outboundReInviteWire struct {
	tx  sip.ClientTransaction
	ctx context.Context //nolint:containedctx // detached lifetime: termination must outlive the exchange scope
}

// retainOutboundReInvite registers the exact managed transaction of an
// outbound re-INVITE for wire revocation, or terminates it immediately
// when the agent is already closed. The state listener unbinds itself
// after termination, and a transaction that finished before the binding
// still retires.
func (ua *UserAgent) retainOutboundReInvite(ctx context.Context, tx sip.ClientTransaction) {
	ctx = context.WithoutCancel(ctx)
	r := &outboundReInviteWire{tx: tx, ctx: ctx}
	ua.mu.Lock()
	if ua.closed {
		ua.mu.Unlock()
		_ = tx.Terminate(ctx, NewClosedError())
		return
	}
	if ua.outboundReInviteWires == nil {
		ua.outboundReInviteWires = make(map[*outboundReInviteWire]struct{})
	}
	ua.outboundReInviteWires[r] = struct{}{}
	ua.mu.Unlock()

	released, release := context.WithCancel(ctx)
	retire := func() {
		ua.mu.Lock()
		delete(ua.outboundReInviteWires, r)
		ua.mu.Unlock()
		release()
	}
	unbind := tx.BindStateHandler(sip.TransactionStateHandlerFunc(func(_ context.Context, _, to sip.TransactionState) {
		if to == sip.TransactionStateTerminated {
			retire()
		}
	}))
	context.AfterFunc(released, unbind)
	if tx.State() == sip.TransactionStateTerminated {
		retire()
	}
}

// endReInviteTransactions revokes retained replay and managed outbound
// transactions, even after the application decision or when the request
// never reached a handler.
func (ua *UserAgent) endReInviteTransactions() {
	ua.mu.Lock()
	wires := ua.inboundReInviteWires
	ua.inboundReInviteWires = nil
	outbound := ua.outboundReInviteWires
	ua.outboundReInviteWires = nil
	ua.mu.Unlock()
	for _, r := range wires {
		r.endWire()
	}
	for r := range outbound {
		_ = r.tx.Terminate(r.ctx, NewClosedError())
	}
}

// linkReInviteWire bounds the first send by both its caller and the
// retained wire authorization without giving the caller control of replays.
func linkReInviteWire(ctx, wire context.Context) (context.Context, context.CancelFunc) {
	linked, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(wire, cancel)
	if wire.Err() != nil {
		cancel()
	}
	return linked, func() {
		stop()
		cancel()
	}
}

// closeAfterReInvite starts the existing shared BYE while the wire
// scope still authorizes it. Wait only for admission, not for BYE.
func (s *Session) closeAfterReInvite(ctx context.Context, cause error, budget time.Duration) {
	started := dialogcore.CloseStarted(s.Dialog())
	select {
	case <-started:
		return
	default:
	}
	if ctx.Err() != nil || s.branch.Load().ownerUA().isClosed() {
		return
	}
	closeCtx, cancel := context.WithTimeout(ctx, budget)
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		defer cancel()
		_ = s.Terminate(closeCtx, cause)
	}()
	select {
	case <-started:
	case <-returned:
	case <-closeCtx.Done():
	}
}
