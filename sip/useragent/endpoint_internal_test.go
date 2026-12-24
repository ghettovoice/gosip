package useragent

import (
	"bytes"
	"context"
	"iter"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/transport"
)

type endpointTransport struct {
	sip.StdMessageInterceptorChain

	meta            sip.TransportMetadata
	mu              sync.Mutex
	sendCalls       int
	listenCalls     int
	listenErrs      []error
	listeners       []*endpointListener
	serveCalls      int
	transportCloses int
	listenerCloses  int
	serveStarted    chan struct{}
	serveControl    chan error
	serveDone       chan error
}

func newEndpointTransport(meta sip.TransportMetadata) *endpointTransport {
	return &endpointTransport{
		meta:         meta,
		serveStarted: make(chan struct{}, 2),
		serveControl: make(chan error, 1),
		serveDone:    make(chan error, 2),
	}
}

func (tp *endpointTransport) SendRequest(context.Context, *sip.RequestEnvelope, ...sip.SendRequestOptions) error {
	tp.mu.Lock()
	tp.sendCalls++
	tp.mu.Unlock()
	return nil
}

func (tp *endpointTransport) SendResponse(context.Context, *sip.ResponseEnvelope, ...sip.SendResponseOptions) error {
	return nil
}

func (tp *endpointTransport) Respond(context.Context, *sip.RequestEnvelope, sip.ResponseStatus, ...sip.RespondOptions) error {
	return nil
}

func (tp *endpointTransport) Metadata() sip.TransportMetadata { return tp.meta }

func (tp *endpointTransport) Close() error {
	tp.mu.Lock()
	tp.transportCloses++
	listeners := append([]*endpointListener(nil), tp.listeners...)
	tp.mu.Unlock()
	for _, lis := range listeners {
		_ = lis.Close()
	}
	return nil
}

func (tp *endpointTransport) Listen(_ context.Context, addr string) (sip.TransportListener, error) {
	tp.mu.Lock()
	defer tp.mu.Unlock()

	idx := tp.listenCalls
	tp.listenCalls++
	if idx < len(tp.listenErrs) && tp.listenErrs[idx] != nil {
		return nil, tp.listenErrs[idx]
	}
	lis := &endpointListener{tp: tp, addr: addr}
	tp.listeners = append(tp.listeners, lis)
	return lis, nil
}

func (*endpointTransport) ListenAddrs() iter.Seq[netip.AddrPort] {
	return func(func(netip.AddrPort) bool) {}
}

func (tp *endpointTransport) MatchSentBy(sip.Addr) bool { return false }

type endpointTransportCounters struct {
	sendCalls       int
	listenCalls     int
	serveCalls      int
	transportCloses int
	listenerCloses  int
}

func (tp *endpointTransport) counters() endpointTransportCounters {
	tp.mu.Lock()
	defer tp.mu.Unlock()
	return endpointTransportCounters{
		sendCalls:       tp.sendCalls,
		listenCalls:     tp.listenCalls,
		serveCalls:      tp.serveCalls,
		transportCloses: tp.transportCloses,
		listenerCloses:  tp.listenerCloses,
	}
}

type blockedListenTransport struct {
	*endpointTransport
	entered chan struct{}
	once    sync.Once
}

func (tp *blockedListenTransport) Listen(ctx context.Context, addr string) (sip.TransportListener, error) {
	tp.once.Do(func() { close(tp.entered) })
	<-ctx.Done()
	return nil, ctx.Err()
}

type endpointListener struct {
	tp   *endpointTransport
	addr string
}

func (lis *endpointListener) Metadata() sip.TransportMetadata { return lis.tp.meta }

func (lis *endpointListener) LocalAddr() netip.AddrPort {
	return netip.MustParseAddrPort("127.0.0.1:5060")
}

func (lis *endpointListener) Serve(ctx context.Context) error {
	lis.tp.mu.Lock()
	lis.tp.serveCalls++
	lis.tp.mu.Unlock()
	lis.tp.serveStarted <- struct{}{}

	select {
	case err := <-lis.tp.serveControl:
		lis.tp.serveDone <- err
		return err
	case <-ctx.Done():
		lis.tp.serveDone <- ctx.Err()
		return ctx.Err()
	}
}

func (lis *endpointListener) Close() error {
	lis.tp.mu.Lock()
	lis.tp.listenerCloses++
	lis.tp.mu.Unlock()
	return nil
}

func newEndpointTestUA(tb testing.TB, opts Options) *UserAgent {
	tb.Helper()

	ua, err := New(mustEndpointURI(tb, "sip:alice@example.com"), opts)
	if err != nil {
		tb.Fatalf("New() error = %v, want nil", err)
	}
	return ua
}

func TestUserAgent_EndpointStart(t *testing.T) {
	t.Parallel()

	tp := newEndpointTransport(sip.UDPMetadata())
	ua := newEndpointTestUA(t, Options{
		Listeners:  []ListenerConfig{{Protocol: "UDP", Address: "127.0.0.1:0"}},
		Transports: []sip.Transport{tp},
	})
	t.Cleanup(func() { _ = ua.Close() })

	canceledCtx, cancelCanceled := context.WithCancel(t.Context())
	cancelCanceled()
	if err := ua.Start(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("UserAgent.Start(canceled) error = %v, want %v", err, context.Canceled)
	}
	if got := tp.counters().listenCalls; got != 0 {
		t.Fatalf("transport listen calls after canceled Start = %d, want 0", got)
	}

	startCtx, cancelStart := context.WithCancel(t.Context())
	if err := ua.Start(startCtx); err != nil {
		t.Fatalf("UserAgent.Start() error = %v, want nil", err)
	}
	if err := ua.Start(t.Context()); !errors.Is(err, ErrStarted) {
		t.Fatalf("duplicate UserAgent.Start() error = %v, want %v", err, ErrStarted)
	}
	testutil.WaitClosed(t, tp.serveStarted, "managed listener Serve")

	cancelStart()
	select {
	case err := <-tp.serveDone:
		t.Fatalf("listener Serve ended after startup context cancellation with %v, want live", err)
	default:
	}

	if err := ua.Close(); err != nil {
		t.Fatalf("UserAgent.Close() error = %v, want nil", err)
	}
	if err := testutil.WaitResult(t, tp.serveDone, "managed listener Serve stop"); !errors.Is(err, context.Canceled) {
		t.Fatalf("listener Serve error = %v, want %v", err, context.Canceled)
	}
}

func TestUserAgent_EndpointStartRollback(t *testing.T) {
	t.Parallel()

	bindErr := errors.New("controlled bind failure")
	udpTP := newEndpointTransport(sip.UDPMetadata())
	tcpTP := newEndpointTransport(sip.TCPMetadata())
	udpTP.listenErrs = []error{nil, bindErr}
	comp := &recordingComponent{}
	var logs bytes.Buffer
	ua := newEndpointTestUA(t, Options{
		Logger: slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Listeners: []ListenerConfig{
			{Protocol: "UDP", Address: "127.0.0.1:0"},
			{Protocol: "UDP", Address: "127.0.0.1:1"},
		},
		Transports: []sip.Transport{udpTP, tcpTP},
		Components: []sip.ElementComponent{comp},
	})
	t.Cleanup(func() { _ = ua.Close() })

	err := ua.Start(t.Context())
	if !errors.Is(err, bindErr) {
		t.Fatalf("UserAgent.Start() error = %v, want %v", err, bindErr)
	}
	if got := logs.String(); !strings.Contains(got, `"msg":"user agent startup rolled back"`) || !strings.Contains(got, "controlled bind failure") {
		t.Errorf("startup log = %q, want rollback and bind failure", got)
	}
	udpCounters := udpTP.counters()
	if udpCounters.serveCalls != 0 {
		t.Fatalf("UDP listener Serve calls = %d, want 0", udpCounters.serveCalls)
	}
	if udpCounters.transportCloses != 1 {
		t.Fatalf("UDP transport closes = %d, want 1", udpCounters.transportCloses)
	}
	if udpCounters.listenerCloses != 1 {
		t.Fatalf("UDP listener closes = %d, want 1", udpCounters.listenerCloses)
	}
	tcpCounters := tcpTP.counters()
	if tcpCounters.transportCloses != 1 || tcpCounters.listenerCloses != 0 {
		t.Fatalf("TCP resource closes = transport %d listeners %d, want 1 and 0", tcpCounters.transportCloses, tcpCounters.listenerCloses)
	}
	if comp.closes != 1 {
		t.Fatalf("component closes = %d, want 1", comp.closes)
	}
	if err := ua.Start(t.Context()); !errors.Is(err, ErrClosed) {
		t.Fatalf("UserAgent.Start() after rollback error = %v, want %v", err, ErrClosed)
	}
}

func TestUserAgent_EndpointRuntimeError(t *testing.T) {
	t.Parallel()

	serveErr := errors.New("controlled serve failure")
	errCh := make(chan error, 1)
	tp := newEndpointTransport(sip.UDPMetadata())
	ua := newEndpointTestUA(t, Options{
		Listeners:  []ListenerConfig{{Protocol: "UDP", Address: "127.0.0.1:0"}},
		Transports: []sip.Transport{tp},
		OnRuntimeError: func(_ context.Context, err error) {
			errCh <- err
		},
	})
	t.Cleanup(func() { _ = ua.Close() })

	if err := ua.Start(t.Context()); err != nil {
		t.Fatalf("UserAgent.Start() error = %v, want nil", err)
	}
	testutil.WaitClosed(t, tp.serveStarted, "managed listener Serve")
	tp.serveControl <- serveErr

	got := testutil.WaitResult(t, errCh, "endpoint runtime error")
	if !errors.Is(got, serveErr) {
		t.Fatalf("OnRuntimeError error = %v, want %v", got, serveErr)
	}
}

// newEndpointMemFixture builds a started endpoint whose outbound wire is the
// socket-free memory transport used by the INVITE protocol fixtures.
func newEndpointMemFixture(tb testing.TB, o Options) *inviteMemFixture {
	tb.Helper()

	fx := newPendingEndpointMemFixture(tb, o)
	if err := fx.ua.Start(tb.Context()); err != nil {
		tb.Fatalf("UserAgent.Start() error = %v, want nil", err)
	}
	return fx
}

func newPendingEndpointMemFixture(tb testing.TB, o Options) *inviteMemFixture {
	tb.Helper()

	base, err := transport.NewConnLessTransport(sip.UDPMetadata(), transport.TransportOptions{
		PublicAddr: sip.MakeHostPortAddr(memLocAddr.Addr().String(), memLocAddr.Port()),
	})
	if err != nil {
		tb.Fatalf("transport.NewConnLessTransport() error = %v, want nil", err)
	}
	fx := &inviteMemFixture{out: make(chan inviteWireReq, 32), base: base}
	fx.tp = &inviteMemTransp{Transport: base}
	fx.tp.send = fx.captureSend

	o.Transports = []sip.Transport{fx.tp}
	if o.Contact == nil {
		o.Contact = inviteAttemptTarget(memLocAddr)
	}
	fx.ua = newInviteAttemptUA(tb, o)
	fx.elm = fx.ua.elm
	tb.Cleanup(func() { _ = fx.ua.Close() })
	return fx
}

func TestUserAgent_RestoreLifecycle(t *testing.T) {
	t.Parallel()
	t.Run("startup and graceful shutdown", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, testRestoreStartup)
	})
	for _, action := range []string{"close", "shutdown", "bind failure", "cancel startup"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()

			tp := newEndpointTransport(sip.UDPMetadata())
			bindErr := errors.New("controlled bind failure")
			tp.listenErrs = []error{bindErr}
			blocked := &blockedListenTransport{endpointTransport: tp, entered: make(chan struct{})}
			opts := Options{
				Listeners:  []ListenerConfig{{Protocol: "UDP", Address: "127.0.0.1:0"}},
				Transports: []sip.Transport{tp},
			}
			if action == "cancel startup" {
				opts.Transports[0] = blocked
			}
			ua := newEndpointTestUA(t, opts)
			t.Cleanup(func() { _ = ua.Close() })
			snap := restoreSnap(t, ua)
			sess, err := ua.RestoreSession(t.Context(), snap)
			if err != nil {
				t.Fatalf("UserAgent.RestoreSession(before Start) error = %v, want nil", err)
			}
			switch action {
			case "close":
				if err := ua.Close(); err != nil {
					t.Fatalf("UserAgent.Close() error = %v, want nil", err)
				}
			case "shutdown":
				if err := ua.Shutdown(t.Context()); err != nil {
					t.Fatalf("UserAgent.Shutdown() error = %v, want nil", err)
				}
			case "bind failure":
				if err := ua.Start(t.Context()); !errors.Is(err, bindErr) {
					t.Fatalf("UserAgent.Start() error = %v, want %v", err, bindErr)
				}
			case "cancel startup":
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- ua.Start(ctx) }()
				testutil.WaitClosed(t, blocked.entered, "blocked listener")
				if _, err := ua.RestoreSession(ctx, snap); !errors.Is(err, ErrNotStarted) {
					t.Fatalf("UserAgent.RestoreSession(during Start) error = %v, want ErrNotStarted", err)
				}
				cancel()
				if err := testutil.WaitResult(t, done, "startup rollback"); !errors.Is(err, context.Canceled) {
					t.Fatalf("UserAgent.Start() error = %v, want context.Canceled", err)
				}
			}
			testutil.WaitClosed(t, sess.Done(), "restored session retirement")
			if _, ok := ua.dlgMng.LookupDialog(snap.Dialog.ID); ok || ua.sessReg.has(sess) {
				t.Fatal("restored route or session survived endpoint teardown")
			}
			if got := tp.counters().sendCalls; got != 0 {
				t.Fatalf("transport sends = %d, want 0", got)
			}
			if _, err := ua.RestoreSession(t.Context(), snap); !errors.Is(err, ErrClosed) {
				t.Fatalf("UserAgent.RestoreSession(after teardown) error = %v, want ErrClosed", err)
			}
		})
	}
}

func testRestoreStartup(t *testing.T) {
	fx := newPendingEndpointMemFixture(t, Options{})
	ua := fx.ua
	ctx := t.Context()
	snap := restoreSnap(t, ua)
	snap.Dialog.RemoteTarget = inviteAttemptTarget(memPeerAddr)
	id := snap.Dialog.ID
	sess, err := ua.RestoreSession(ctx, snap)
	if err != nil {
		t.Fatalf("UserAgent.RestoreSession(before Start) error = %v, want nil", err)
	}
	if got, ok := ua.LookupSession(id); !ok || got != sess {
		t.Fatalf("UserAgent.LookupSession(before Start) = %p, %t, want %p, true", got, ok, sess)
	}
	dlg := sess.Dialog()
	if got, ok := ua.LookupDialog(id); !ok || got != dlg {
		t.Fatalf("UserAgent.LookupDialog(before Start) = %p, %t, want %p, true", got, ok, dlg)
	}
	revisions := make(chan uint64, 1)
	unbind := sess.BindSnapshotHandler(SessionSnapshotHandlerFunc(func(_ context.Context, s *SessionSnapshot) {
		revisions <- s.Dialog.Revision
	}))
	defer unbind()
	if got := <-revisions; got != snap.Dialog.Revision {
		t.Fatalf("Session.BindSnapshotHandler(before Start) revision = %d, want %d", got, snap.Dialog.Revision)
	}
	if _, err := sess.DoRequest(ctx, sip.RequestMethodMessage); !errors.Is(err, ErrNotStarted) {
		t.Fatalf("Session.DoRequest(before Start) error = %v, want ErrNotStarted", err)
	}
	if _, err := sess.DoReInvite(ctx, memOffer); !errors.Is(err, ErrNotStarted) {
		t.Fatalf("Session.DoReInvite(before Start) error = %v, want ErrNotStarted", err)
	}
	if err := sess.Terminate(ctx, nil); !errors.Is(err, ErrNotStarted) {
		t.Fatalf("Session.Terminate(before Start) error = %v, want ErrNotStarted", err)
	}
	if _, err := dlg.DoRequest(ctx, sip.RequestMethodMessage); !errors.Is(err, dialog.ErrInvalidState) {
		t.Fatalf("dialog.Dialog.DoRequest(before Start) error = %v, want dialog.ErrInvalidState", err)
	}
	if got := dlg.LocalCSeq(); got != snap.Dialog.LocalCSeq {
		t.Fatalf("dialog.Dialog.LocalCSeq() before Start = %d, want %d", got, snap.Dialog.LocalCSeq)
	}
	if err := dlg.SendAck(ctx); !errors.Is(err, dialog.ErrInvalidState) {
		t.Fatalf("dialog.Dialog.SendAck(before Start) error = %v, want dialog.ErrInvalidState", err)
	}
	req := sessDiagReq(t, id, sip.RequestMethodBye, snap.Dialog.RemoteCSeq+1)
	if err := dlg.ValidateRequest(req); !errors.Is(err, dialog.ErrInvalidState) {
		t.Fatalf("dialog.Dialog.ValidateRequest(before Start) error = %v, want dialog.ErrInvalidState", err)
	}
	if err := dlg.RecvRequest(ctx, sip.NewRequestEnvelope(req)); !errors.Is(err, dialog.ErrInvalidState) {
		t.Fatalf("dialog.Dialog.RecvRequest(before Start) error = %v, want dialog.ErrInvalidState", err)
	}
	if err := dlg.Terminate(ctx, nil); !errors.Is(err, dialog.ErrInvalidState) {
		t.Fatalf("dialog.Dialog.Terminate(before Start) error = %v, want dialog.ErrInvalidState", err)
	}
	if got := dlg.LocalCSeq(); got != snap.Dialog.LocalCSeq {
		t.Fatalf("dialog.Dialog.LocalCSeq(before Start) = %d, want %d", got, snap.Dialog.LocalCSeq)
	}
	if got := len(fx.out); got != 0 {
		t.Fatalf("transport sends before startup = %d, want 0", got)
	}
	synctest.Wait()
	unbind()
	if got := len(revisions); got != 0 {
		t.Fatalf("additional snapshot deliveries before startup = %d, want 0", got)
	}
	if err := ua.Start(ctx); err != nil {
		t.Fatalf("UserAgent.Start() error = %v, want nil", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := sess.DoRequest(canceled, sip.RequestMethodMessage); !errors.Is(err, context.Canceled) {
		t.Fatalf("Session.DoRequest(canceled) error = %v, want context.Canceled", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := sess.DoRequest(ctx, sip.RequestMethodMessage)
		done <- err
	}()
	msg := fx.next(t, sip.RequestMethodMessage, id.RemoteTag)
	seq, _ := msg.env.Message().Headers.CSeq()
	if want := snap.Dialog.LocalCSeq + 1; seq == nil || seq.SeqNum != want || dlg.LocalCSeq() != want {
		t.Fatalf("MESSAGE CSeq = %v, dialog.Dialog.LocalCSeq() = %d, want %d", seq, dlg.LocalCSeq(), want)
	}
	feed(t, msg, resOK(t, msg))
	if err := <-done; err != nil {
		t.Fatalf("Session.DoRequest(after Start) error = %v, want nil", err)
	}
	go func() { done <- ua.Shutdown(ctx) }()
	bye := fx.next(t, sip.RequestMethodBye, id.RemoteTag)
	if _, err := ua.RestoreSession(ctx, snap); !errors.Is(err, ErrClosed) {
		t.Fatalf("UserAgent.RestoreSession(during Shutdown) error = %v, want ErrClosed", err)
	}
	feed(t, bye, resOK(t, bye))
	if err := <-done; err != nil {
		t.Fatalf("UserAgent.Shutdown() error = %v, want nil", err)
	}
}

func TestUserAgent_EndpointOperationAdmission(t *testing.T) {
	t.Parallel()

	tp := newEndpointTransport(sip.UDPMetadata())
	ua := newEndpointTestUA(t, Options{Transports: []sip.Transport{tp}})
	target := inviteAttemptTarget(memPeerAddr)

	for name, call := range map[string]func() error{
		"DoMessage": func() error {
			op, err := ua.DoMessage(t.Context(), target)
			if op != nil {
				t.Errorf("DoMessage() op = %v, want nil", op)
			}
			return err
		},
		"DoOptions": func() error {
			op, err := ua.DoOptions(t.Context(), target)
			if op != nil {
				t.Errorf("DoOptions() op = %v, want nil", op)
			}
			return err
		},
		"DoInvite": func() error {
			op, err := ua.DoInvite(t.Context(), target)
			if op != nil {
				t.Errorf("DoInvite() op = %v, want nil", op)
			}
			return err
		},
	} {
		if err := call(); !errors.Is(err, ErrNotStarted) {
			t.Errorf("%s before Start error = %v, want %v", name, err, ErrNotStarted)
		}
	}

	if err := ua.Close(); err != nil {
		t.Fatalf("UserAgent.Close() error = %v, want nil", err)
	}
	for name, call := range map[string]func() error{
		"DoMessage": func() error { _, err := ua.DoMessage(t.Context(), target); return err },
		"DoOptions": func() error { _, err := ua.DoOptions(t.Context(), target); return err },
		"DoInvite":  func() error { _, err := ua.DoInvite(t.Context(), target); return err },
	} {
		if err := call(); !errors.Is(err, ErrClosed) {
			t.Errorf("%s after Close error = %v, want %v", name, err, ErrClosed)
		}
	}
	if got := tp.counters().sendCalls; got != 0 {
		t.Fatalf("transport SendRequest calls = %d, want 0", got)
	}
}

func TestUserAgent_EndpointIgnoresForeignElement(t *testing.T) {
	t.Parallel()

	fx := newEndpointMemFixture(t, Options{})
	foreignTP := newEndpointTransport(sip.UDPMetadata())
	foreignElm := &sip.Element{}
	if err := foreignElm.TrackTransport(foreignTP); err != nil {
		t.Fatalf("sip.Element.TrackTransport() error = %v, want nil", err)
	}
	if err := foreignElm.Start(t.Context()); err != nil {
		t.Fatalf("sip.Element.Start() error = %v, want nil", err)
	}
	t.Cleanup(func() { _ = foreignElm.Close() })
	foreignCtx := sip.ContextWithElement(t.Context(), foreignElm)
	target := inviteAttemptTarget(memPeerAddr)

	msgOp, err := fx.ua.DoMessage(foreignCtx, target)
	if err != nil {
		t.Fatalf("UserAgent.DoMessage() error = %v, want nil", err)
	}
	msgReq := fx.next(t, sip.RequestMethodMessage, "")
	msgRes, err := msgReq.env.NewResponse(sip.ResponseStatusOK)
	if err != nil {
		t.Fatalf("MESSAGE NewResponse() error = %v, want nil", err)
	}
	feed(t, msgReq, msgRes)
	if _, err := msgOp.Wait(t.Context()); err != nil {
		t.Fatalf("MessageOperation.Wait() error = %v, want nil", err)
	}

	optsOp, err := fx.ua.DoOptions(foreignCtx, target)
	if err != nil {
		t.Fatalf("UserAgent.DoOptions() error = %v, want nil", err)
	}
	optsReq := fx.next(t, sip.RequestMethodOptions, "")
	optsRes, err := optsReq.env.NewResponse(sip.ResponseStatusOK)
	if err != nil {
		t.Fatalf("OPTIONS NewResponse() error = %v, want nil", err)
	}
	feed(t, optsReq, optsRes)
	if _, err := optsOp.Wait(t.Context()); err != nil {
		t.Fatalf("OptionsOperation.Wait() error = %v, want nil", err)
	}

	sessCh := make(chan *Session, 1)
	invOp, err := fx.ua.DoInvite(foreignCtx, target, InviteOptions{
		Offer: memOffer,
		OnSession: func(_ context.Context, sess *Session) {
			sessCh <- sess
		},
	})
	if err != nil {
		t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
	}
	if invOp == nil {
		t.Fatal("UserAgent.DoInvite() operation = nil, want non-nil")
	}
	invReq := fx.next(t, sip.RequestMethodInvite, "")
	feed(t, invReq, taggedRes(t, invReq, sip.ResponseStatusOK, "foreign-test", memAnswer))
	select {
	case sess := <-sessCh:
		if sess == nil {
			t.Fatal("INVITE session = nil, want non-nil")
		}
	case <-time.After(wireAttemptTimeout):
		t.Fatal("timed out waiting for INVITE session")
	}

	if got := foreignTP.counters().sendCalls; got != 0 {
		t.Fatalf("foreign transport SendRequest calls = %d, want 0", got)
	}
}

func TestUserAgent_EndpointComponentSurface(t *testing.T) {
	t.Parallel()

	ua := any(newEndpointTestUA(t, Options{}))
	if _, ok := ua.(sip.InboundRequestInterceptor); ok {
		t.Fatal("public UserAgent implements sip.InboundRequestInterceptor, want private adapter only")
	}
	if _, ok := ua.(sip.ClientTransactionHandler); ok {
		t.Fatal("public UserAgent implements sip.ClientTransactionHandler, want private adapter only")
	}
	if _, ok := ua.(interface {
		Capabilities() sip.ElementCapabilities
	}); ok {
		t.Fatal("public UserAgent implements capability provider, want private adapter only")
	}
}

func TestUserAgent_EndpointShutdownOrder(t *testing.T) {
	t.Parallel()

	tp := newEndpointTransport(sip.UDPMetadata())
	comp := &recordingComponent{}
	ua := newEndpointTestUA(t, Options{
		Listeners:  []ListenerConfig{{Protocol: "UDP", Address: "127.0.0.1:0"}},
		Transports: []sip.Transport{tp},
		Components: []sip.ElementComponent{comp},
	})
	if err := ua.Start(t.Context()); err != nil {
		t.Fatalf("UserAgent.Start() on ua error = %v, want nil", err)
	}
	testutil.WaitClosed(t, tp.serveStarted, "managed listener Serve")

	peerTP := newEndpointTransport(sip.UDPMetadata())
	peer := newEndpointTestUA(t, Options{Transports: []sip.Transport{peerTP}})
	if err := peer.Start(t.Context()); err != nil {
		t.Fatalf("UserAgent.Start() on peer error = %v, want nil", err)
	}
	t.Cleanup(func() { _ = peer.Close() })

	if err := ua.Shutdown(t.Context()); err != nil {
		t.Fatalf("UserAgent.Shutdown() on ua error = %v, want nil", err)
	}
	if comp.shutdowns != 1 {
		t.Fatalf("component shutdowns = %d, want 1", comp.shutdowns)
	}
	counters := tp.counters()
	if counters.transportCloses != 1 || counters.listenerCloses != 1 {
		t.Fatalf("owned resource closes = transport %d listener %d, want 1 and 1", counters.transportCloses, counters.listenerCloses)
	}
	if err := testutil.WaitResult(t, tp.serveDone, "managed listener Serve stop"); !errors.Is(err, context.Canceled) {
		t.Fatalf("listener Serve error = %v, want %v", err, context.Canceled)
	}
	if _, err := peer.DoMessage(t.Context(), inviteAttemptTarget(memPeerAddr)); err != nil {
		t.Fatalf("UserAgent.DoMessage() on peer error = %v, want nil", err)
	}
	if err := ua.Shutdown(t.Context()); err != nil {
		t.Fatalf("second UserAgent.Shutdown() on ua error = %v, want nil", err)
	}
}

func TestUserAgent_EndpointCloseRace(t *testing.T) {
	t.Parallel()

	t.Run("close before start releases pending resources once", func(t *testing.T) {
		t.Parallel()

		tp := newEndpointTransport(sip.UDPMetadata())
		comp := &recordingComponent{}
		ua := newEndpointTestUA(t, Options{
			Transports: []sip.Transport{tp},
			Components: []sip.ElementComponent{comp},
		})
		for i := range 2 {
			if err := ua.Close(); err != nil {
				t.Fatalf("UserAgent.Close() call %d error = %v, want nil", i+1, err)
			}
		}
		counters := tp.counters()
		if counters.transportCloses != 1 || comp.closes != 1 {
			t.Fatalf("pending closes = transport %d component %d, want 1 and 1", counters.transportCloses, comp.closes)
		}
	})

	t.Run("close cancels blocked startup exactly once", func(t *testing.T) {
		t.Parallel()

		base := newEndpointTransport(sip.UDPMetadata())
		tp := &blockedListenTransport{endpointTransport: base, entered: make(chan struct{})}
		ua := newEndpointTestUA(t, Options{
			Listeners:  []ListenerConfig{{Protocol: "UDP", Address: "127.0.0.1:0"}},
			Transports: []sip.Transport{tp},
		})
		startErr := make(chan error, 1)
		go func() { startErr <- ua.Start(t.Context()) }()
		testutil.WaitClosed(t, tp.entered, "blocked Listen entry")

		closeErr := make(chan error, 1)
		go func() { closeErr <- ua.Close() }()
		if err := testutil.WaitResult(t, closeErr, "ua.Close"); err != nil {
			t.Fatalf("UserAgent.Close() error = %v, want nil", err)
		}
		err := testutil.WaitResult(t, startErr, "blocked ua.Start")
		if !errors.Is(err, context.Canceled) && !errors.Is(err, ErrClosed) {
			t.Fatalf("UserAgent.Start() error = %v, want context.Canceled or %v", err, ErrClosed)
		}
		counters := base.counters()
		if counters.serveCalls != 0 || counters.transportCloses != 1 || counters.listenerCloses != 0 {
			t.Fatalf("blocked startup cleanup = serve %d transport closes %d listener closes %d, want 0, 1, 0",
				counters.serveCalls, counters.transportCloses, counters.listenerCloses)
		}
		if err := ua.Close(); err != nil {
			t.Fatalf("duplicate UserAgent.Close() error = %v, want nil", err)
		}
		if err := ua.Shutdown(t.Context()); err != nil {
			t.Fatalf("UserAgent.Shutdown() after Close error = %v, want nil", err)
		}
	})

	t.Run("close stops serving listener once", func(t *testing.T) {
		t.Parallel()

		tp := newEndpointTransport(sip.UDPMetadata())
		ua := newEndpointTestUA(t, Options{
			Listeners:  []ListenerConfig{{Protocol: "UDP", Address: "127.0.0.1:0"}},
			Transports: []sip.Transport{tp},
		})
		if err := ua.Start(t.Context()); err != nil {
			t.Fatalf("UserAgent.Start() error = %v, want nil", err)
		}
		testutil.WaitClosed(t, tp.serveStarted, "managed listener Serve")
		for i := range 2 {
			if err := ua.Close(); err != nil {
				t.Fatalf("UserAgent.Close() call %d error = %v, want nil", i+1, err)
			}
		}
		counters := tp.counters()
		if counters.transportCloses != 1 || counters.listenerCloses != 1 {
			t.Fatalf("owned closes = transport %d listener %d, want 1 and 1", counters.transportCloses, counters.listenerCloses)
		}
		if err := testutil.WaitResult(t, tp.serveDone, "managed listener Serve stop"); !errors.Is(err, context.Canceled) {
			t.Fatalf("listener Serve error = %v, want %v", err, context.Canceled)
		}
		if _, err := ua.DoMessage(t.Context(), inviteAttemptTarget(memPeerAddr)); !errors.Is(err, ErrClosed) {
			t.Fatalf("late DoMessage() error = %v, want %v", err, ErrClosed)
		}
	})
}

func TestUserAgent_EndpointRejectsElementMount(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		close func(*sip.Element, context.Context) error
	}{
		{name: "foreign close", close: func(elm *sip.Element, _ context.Context) error { return elm.Close() }},
		{name: "foreign shutdown", close: func(elm *sip.Element, ctx context.Context) error { return elm.Shutdown(ctx) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ua := newEndpointTestUA(t, Options{})
			if err := ua.Start(t.Context()); err != nil {
				t.Fatalf("UserAgent.Start() error = %v, want nil", err)
			}
			t.Cleanup(func() { _ = ua.Close() })

			foreign := &sip.Element{}
			unbind := foreign.UseComponent(ua)
			if unbind == nil {
				t.Fatal("sip.Element.UseComponent() unbind = nil, want non-nil")
			}
			if err := tc.close(foreign, t.Context()); err != nil {
				t.Fatalf("foreign lifecycle error = %v, want nil", err)
			}
			if err := ua.admitEndpoint(); err != nil {
				t.Fatalf("UserAgent.admitEndpoint() error = %v, want nil", err)
			}
			unbind()
		})
	}
}

// startLoopbackUA starts ua and serves a kernel-assigned loopback UDP
// listener on its owned element. The listener is closed and joined before
// the user agent closes, and expected shutdown errors are tolerated.
func startLoopbackUA(tb testing.TB, ua *UserAgent) (*sip.Element, netip.AddrPort) {
	tb.Helper()

	if err := ua.Start(tb.Context()); err != nil {
		tb.Fatalf("UserAgent.Start() error = %v, want nil", err)
	}
	tb.Cleanup(func() { _ = ua.Close() })

	elm := ua.elm
	lis, err := elm.Listen(tb.Context(), "UDP", "127.0.0.1:0")
	if err != nil {
		tb.Fatalf("sip.Element.Listen() error = %v, want nil", err)
	}

	done := make(chan error, 1)
	go func() { done <- lis.Serve(context.WithoutCancel(tb.Context())) }()
	tb.Cleanup(func() {
		if err := lis.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			tb.Errorf("sip.TransportListener.Close() error = %v, want nil", err)
		}
		select {
		case err := <-done:
			if err != nil &&
				!errors.Is(err, net.ErrClosed) &&
				!errors.Is(err, context.Canceled) &&
				!errors.Is(err, transport.ErrTransportClosed) &&
				!errors.Is(err, transport.ErrNetworkClosed) {
				tb.Errorf("sip.TransportListener.Serve() error = %v, want transport closed", err)
			}
		case <-time.After(wireAttemptTimeout):
			tb.Error("sip.TransportListener.Serve() did not stop within the wire timeout")
		}
	})

	return elm, lis.LocalAddr()
}
