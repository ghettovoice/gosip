package useragent

import (
	"context"
	"net/netip"
	"sync"
	"testing"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/transport"
)

// termOnStartInviteTx commits the terminal transition while the
// transaction manager is listening but before the UA can bind.
type termOnStartInviteTx struct{ *sip.InviteServerTransaction }

func (tx termOnStartInviteTx) Start(ctx context.Context) error {
	if err := tx.InviteServerTransaction.Start(ctx); err != nil {
		return errors.Wrap(err)
	}
	return errors.Wrap(tx.Terminate(ctx, nil))
}

func TestIncomingInvite_CancelCorrelationExpires(t *testing.T) {
	t.Parallel()

	var in *IncomingInvite
	ua, err := New(Options{
		AOR: sessAOR(t),
		MatchLocalRequest: func(_ context.Context, req *sip.RequestEnvelope) bool {
			return req.URI().Equal(&sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("bob.example.test")})
		},
		OnInvite: func(_ context.Context, got *IncomingInvite) { in = got },
	})
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}
	t.Cleanup(func() { _ = ua.Close() })

	cancelTransactions := 0
	elm := &sip.Element{
		ServerTransactionFactory: sip.ServerTransactionFactoryFunc(func(
			req *sip.RequestEnvelope,
			tp sip.ServerTransport,
			opts ...sip.ServerTransactionOptions,
		) (sip.ServerTransaction, error) {
			if req.Method().Equal(sip.RequestMethodCancel) {
				cancelTransactions++
				return errors.Wrap2(sip.NewServerTransaction(req, tp, opts...))
			}
			tx, err := sip.NewInviteServerTransaction(req, tp, opts...)
			if err != nil {
				return nil, errors.Wrap(err)
			}
			return termOnStartInviteTx{tx}, nil
		}),
	}
	t.Cleanup(func() { _ = elm.Close() })
	tp, err := transport.NewConnLessTransport(sip.UDPMetadata(), transport.TransportOptions{
		PublicAddr: sip.MakeHostAddr("127.0.0.1"),
	})
	if err != nil {
		t.Fatalf("transport.NewConnLessTransport() error = %v, want nil", err)
	}
	if err := elm.TrackTransport(tp); err != nil {
		t.Fatalf("sip.Element.TrackTransport() error = %v, want nil", err)
	}

	ctx := sip.ContextWithElement(t.Context(), elm)
	inv := sip.NewRequestEnvelope(sessInvite(t, "cancel-expiry@example.test")).
		SetTransport(sip.UDPMetadata()).
		SetLocalAddr(netip.MustParseAddrPort("127.0.0.1:5060")).
		SetRemoteAddr(netip.MustParseAddrPort("127.0.0.1:5061"))
	var nextReq *sip.RequestEnvelope
	next := sip.RequestReceiverFunc(func(_ context.Context, req *sip.RequestEnvelope) error {
		nextReq = req
		return nil
	})
	if err := ua.interceptInboundRequest(ctx, next, inv); err != nil || in == nil || nextReq != nil {
		t.Fatalf("INVITE dispatch error = %v, responder = %p, next = %p; want nil, non-nil, nil", err, in, nextReq)
	}
	if got := in.tx.State(); got != sip.TransactionStateTerminated {
		t.Fatalf("INVITE state = %v, want terminated", got)
	}
	key := inviteTxKey{elm: elm, key: in.key}
	loadOwner := func() *IncomingInvite {
		ua.mu.Lock()
		defer ua.mu.Unlock()
		return ua.invites[key]
	}
	if got := loadOwner(); got != nil {
		t.Errorf("CANCEL correlation after terminated dispatch = %p, want nil", got)
	}

	// Simulate a late termination observer: the ownership map still
	// contains the responder, but the transaction is already dead.
	ua.mu.Lock()
	if ua.invites == nil {
		ua.invites = make(map[inviteTxKey]*IncomingInvite)
	}
	ua.invites[key] = in
	ua.mu.Unlock()
	cancelReq, err := sip.NewCancelRequestEnvelope(inv)
	if err != nil {
		t.Fatalf("NewCancelRequestEnvelope() error = %v, want nil", err)
	}
	if err := ua.interceptInboundRequest(ctx, next, cancelReq); err != nil {
		t.Errorf("CANCEL dispatch error = %v, want nil", err)
	}
	if nextReq != cancelReq {
		t.Errorf("next received CANCEL %p, want unchanged request %p", nextReq, cancelReq)
	}
	if cancelTransactions != 0 {
		t.Errorf("CANCEL transaction creations = %d, want 0", cancelTransactions)
	}
	if stale := loadOwner(); stale != nil {
		t.Errorf("CANCEL correlation after lookup = %p, want nil", stale)
	}
}

func TestIncomingInvite_CancelCorrelationReplacement(t *testing.T) {
	t.Parallel()

	ua, elm := &UserAgent{}, &sip.Element{}
	req := sip.NewRequestEnvelope(sessInvite(t, "cancel-replacement@example.test")).
		SetTransport(sip.UDPMetadata()).
		SetLocalAddr(netip.MustParseAddrPort("127.0.0.1:5060")).
		SetRemoteAddr(netip.MustParseAddrPort("127.0.0.1:5061"))
	tp := &stubSendFailTransp{}
	oldTx, err := sip.NewInviteServerTransaction(req, tp)
	if err != nil {
		t.Fatalf("sip.NewInviteServerTransaction() error = %v, want nil", err)
	}
	replacementTx, err := sip.NewInviteServerTransaction(req, tp)
	if err != nil {
		t.Fatalf("sip.NewInviteServerTransaction() error = %v, want nil", err)
	}
	key := oldTx.Key()
	old, replacement := &IncomingInvite{tx: oldTx}, &IncomingInvite{tx: replacementTx}
	ua.trackInvite(elm, key, old)
	if err := oldTx.Terminate(t.Context(), nil); err != nil {
		t.Fatalf("old INVITE Terminate() error = %v, want nil", err)
	}
	ua.trackInvite(elm, key, replacement)
	ua.untrackInvite(elm, key, old)

	ua.mu.Lock()
	got := ua.invites[inviteTxKey{elm: elm, key: key}]
	ua.mu.Unlock()
	if got != replacement {
		t.Fatalf("CANCEL correlation owner = %p, want replacement %p", got, replacement)
	}

	// A delayed old dispatch must not overwrite the already published
	// replacement, even before its termination fallback runs.
	ua.trackInvite(elm, key, old)
	if got := ua.lookupInvite(elm, key); got != replacement {
		t.Fatalf("CANCEL correlation after stale publication = %p, want replacement %p", got, replacement)
	}
}

type pauseInviteErrBindTx struct {
	*sip.InviteServerTransaction
	binding chan<- struct{}
	resume  <-chan struct{}
}

func (tx pauseInviteErrBindTx) BindErrorHandler(h sip.ErrorHandler) func() {
	close(tx.binding)
	<-tx.resume
	return tx.InviteServerTransaction.BindErrorHandler(h)
}

func TestIncomingInvite_UnsupportedExtensionLosesFinalGate(t *testing.T) {
	t.Parallel()

	ua := newSessUA(t)
	t.Cleanup(func() { _ = ua.Close() })
	binding, resume := make(chan struct{}), make(chan struct{})
	elm := &sip.Element{
		ServerTransactionFactory: sip.ServerTransactionFactoryFunc(func(
			req *sip.RequestEnvelope,
			tp sip.ServerTransport,
			opts ...sip.ServerTransactionOptions,
		) (sip.ServerTransaction, error) {
			tx, err := sip.NewInviteServerTransaction(req, tp, opts...)
			if err != nil {
				return nil, errors.Wrap(err)
			}
			return pauseInviteErrBindTx{tx, binding, resume}, nil
		}),
	}
	t.Cleanup(func() { _ = elm.Close() })
	openBind := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(openBind)
	tp, err := transport.NewConnLessTransport(sip.UDPMetadata(), transport.TransportOptions{
		PublicAddr: sip.MakeHostAddr("127.0.0.1"),
	})
	if err != nil {
		t.Fatalf("transport.NewConnLessTransport() error = %v, want nil", err)
	}
	if err := elm.TrackTransport(tp); err != nil {
		t.Fatalf("sip.Element.TrackTransport() error = %v, want nil", err)
	}
	req := sip.NewRequestEnvelope(sessInvite(t, "unsupported-cancel@example.test")).
		WithMessage(func(r *sip.Request) { r.Headers.Set(header.Require{header.OptionTag("100rel")}) }).
		SetTransport(sip.UDPMetadata()).
		SetLocalAddr(netip.MustParseAddrPort("127.0.0.1:5060")).
		SetRemoteAddr(netip.MustParseAddrPort("127.0.0.1:5061"))
	key, err := sip.MakeServerTransactionKey(req)
	if err != nil {
		t.Fatalf("sip.MakeServerTransactionKey() error = %v, want nil", err)
	}
	dispatched := make(chan error, 1)
	go func() { dispatched <- errors.Wrap(ua.dispatchInvite(t.Context(), elm, req)) }()
	testutil.WaitClosed(t, binding, "UA bind before unsupported-extension final")
	in := ua.lookupInvite(elm, key)
	if in == nil || !in.commitFinal() {
		t.Fatal("CANCEL could not reserve the INVITE final")
	}
	openBind()
	if err := testutil.WaitResult(t, dispatched, "INVITE dispatch"); err != nil {
		t.Fatalf("UserAgent.dispatchInvite() error = %v, want nil", err)
	}
	if err := in.ctx.Err(); err != nil {
		t.Errorf("exchange context error = %v, want nil while CANCEL owns final send", err)
	}
	if res := in.tx.LastResponse(); res != nil && res.Message().Status.IsFinal() {
		t.Errorf("INVITE final status = %v, want no final before the winner sends", res.Message().Status)
	}
}
