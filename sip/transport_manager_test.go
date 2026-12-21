package sip_test

import (
	"context"
	"errors"
	"iter"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ghettovoice/gosip/pkg/errclass"
	"github.com/ghettovoice/gosip/sip"
)

type blockingMngTransp struct {
	sip.StdMessageInterceptorChain
	meta           sip.TransportMetadata
	closeStarted   chan struct{}
	releaseClose   chan struct{}
	closeStartOnce sync.Once
}

func newBlockingMngTransp(meta sip.TransportMetadata) *blockingMngTransp {
	return &blockingMngTransp{
		meta:         meta,
		closeStarted: make(chan struct{}),
		releaseClose: make(chan struct{}),
	}
}

func (tp *blockingMngTransp) Metadata() sip.TransportMetadata { return tp.meta }
func (*blockingMngTransp) SendRequest(context.Context, *sip.RequestEnvelope, ...sip.SendRequestOptions) error {
	return nil
}

func (*blockingMngTransp) SendResponse(context.Context, *sip.ResponseEnvelope, ...sip.SendResponseOptions) error {
	return nil
}

func (*blockingMngTransp) Respond(context.Context, *sip.RequestEnvelope, sip.ResponseStatus, ...sip.RespondOptions) error {
	return nil
}

func (*blockingMngTransp) Listen(context.Context, string) (sip.TransportListener, error) {
	return nil, errors.New("listen not supported in test")
}

func (*blockingMngTransp) ListenAddrs() iter.Seq[netip.AddrPort] {
	return func(func(netip.AddrPort) bool) {}
}

func (*blockingMngTransp) MatchSentBy(sip.Addr) bool { return false }
func (tp *blockingMngTransp) Close() error {
	tp.closeStartOnce.Do(func() { close(tp.closeStarted) })
	<-tp.releaseClose
	return nil
}

func TestTransportManager_Close_RejectsConcurrentTrack(t *testing.T) {
	t.Parallel()

	var manager sip.TransportManager
	first := newBlockingMngTransp(sip.UDPMetadata())
	if err := manager.TrackTransport(first); err != nil {
		t.Fatalf("TransportManager.TrackTransport(first) error = %v, want nil", err)
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- manager.Close() }()

	select {
	case <-first.closeStarted:
	case <-time.After(time.Second):
		t.Fatal("TransportManager.Close() did not start closing the tracked transport")
	}

	second := newBlockingMngTransp(sip.TCPMetadata())
	if err := manager.TrackTransport(second); !errors.Is(err, sip.ErrTransportManagerClosed) {
		t.Fatalf("TransportManager.TrackTransport(second) error = %v, want %v", err, sip.ErrTransportManagerClosed)
	}

	close(first.releaseClose)
	if err := <-closeDone; err != nil {
		t.Fatalf("TransportManager.Close() error = %v, want nil", err)
	}
}

var _ sip.Transport = (*blockingMngTransp)(nil)

type spyTransp struct {
	mu           sync.Mutex
	meta         sip.TransportMetadata
	closeErr     error
	listenErr    error
	sendReqErr   error
	sendResErr   error
	respondErr   error
	closeCalls   int
	listenCalls  int
	sendReqCalls int
	sendResCalls int
	respondCalls int

	bindInReqCalls    int
	unbindInReqCalls  int
	bindInResCalls    int
	unbindInResCalls  int
	bindOutReqCalls   int
	unbindOutReqCalls int
	bindOutResCalls   int
	unbindOutResCalls int
}

type spyTranspCounts struct {
	closeCalls   int
	listenCalls  int
	sendReqCalls int
	sendResCalls int
	respondCalls int

	bindInReqCalls    int
	unbindInReqCalls  int
	bindInResCalls    int
	unbindInResCalls  int
	bindOutReqCalls   int
	unbindOutReqCalls int
	bindOutResCalls   int
	unbindOutResCalls int
}

func newSpyTransp(meta sip.TransportMetadata) *spyTransp {
	return &spyTransp{meta: meta}
}

func (s *spyTransp) Metadata() sip.TransportMetadata {
	return s.meta
}

func (s *spyTransp) SendRequest(context.Context, *sip.RequestEnvelope, ...sip.SendRequestOptions) error {
	s.mu.Lock()
	s.sendReqCalls++
	err := s.sendReqErr
	s.mu.Unlock()

	return err
}

func (s *spyTransp) SendResponse(context.Context, *sip.ResponseEnvelope, ...sip.SendResponseOptions) error {
	s.mu.Lock()
	s.sendResCalls++
	err := s.sendResErr
	s.mu.Unlock()

	return err
}

func (s *spyTransp) Respond(context.Context, *sip.RequestEnvelope, sip.ResponseStatus, ...sip.RespondOptions) error {
	s.mu.Lock()
	s.respondCalls++
	err := s.respondErr
	s.mu.Unlock()

	return err
}

func (s *spyTransp) Listen(context.Context, string) (sip.TransportListener, error) {
	s.mu.Lock()
	s.listenCalls++
	err := s.listenErr
	s.mu.Unlock()

	return nil, err
}

func (*spyTransp) ListenAddrs() iter.Seq[netip.AddrPort] {
	return func(func(netip.AddrPort) bool) {}
}

func (*spyTransp) MatchSentBy(sip.Addr) bool { return false }
func (s *spyTransp) Close() error {
	s.mu.Lock()
	s.closeCalls++
	err := s.closeErr
	s.mu.Unlock()

	return err
}

func (s *spyTransp) UseInboundRequestInterceptor(sip.InboundRequestInterceptor) func() {
	s.mu.Lock()
	s.bindInReqCalls++
	s.mu.Unlock()

	var once sync.Once

	return func() {
		once.Do(func() {
			s.mu.Lock()
			s.unbindInReqCalls++
			s.mu.Unlock()
		})
	}
}

func (s *spyTransp) UseInboundResponseInterceptor(sip.InboundResponseInterceptor) func() {
	s.mu.Lock()
	s.bindInResCalls++
	s.mu.Unlock()

	var once sync.Once

	return func() {
		once.Do(func() {
			s.mu.Lock()
			s.unbindInResCalls++
			s.mu.Unlock()
		})
	}
}

func (s *spyTransp) UseOutboundRequestInterceptor(sip.OutboundRequestInterceptor) func() {
	s.mu.Lock()
	s.bindOutReqCalls++
	s.mu.Unlock()

	var once sync.Once

	return func() {
		once.Do(func() {
			s.mu.Lock()
			s.unbindOutReqCalls++
			s.mu.Unlock()
		})
	}
}

func (s *spyTransp) UseOutboundResponseInterceptor(sip.OutboundResponseInterceptor) func() {
	s.mu.Lock()
	s.bindOutResCalls++
	s.mu.Unlock()

	var once sync.Once

	return func() {
		once.Do(func() {
			s.mu.Lock()
			s.unbindOutResCalls++
			s.mu.Unlock()
		})
	}
}

func (s *spyTransp) UseMessageInterceptor(interceptor sip.MessageInterceptor) func() {
	if interceptor == nil {
		return func() {}
	}

	unbinds := []func(){
		s.UseInboundRequestInterceptor(interceptor),
		s.UseInboundResponseInterceptor(interceptor),
		s.UseOutboundRequestInterceptor(interceptor),
		s.UseOutboundResponseInterceptor(interceptor),
	}

	return func() {
		for _, fn := range unbinds {
			if fn != nil {
				fn()
			}
		}
	}
}

func (s *spyTransp) counts() spyTranspCounts {
	s.mu.Lock()
	defer s.mu.Unlock()

	return spyTranspCounts{
		closeCalls:   s.closeCalls,
		listenCalls:  s.listenCalls,
		sendReqCalls: s.sendReqCalls,
		sendResCalls: s.sendResCalls,
		respondCalls: s.respondCalls,

		bindInReqCalls:    s.bindInReqCalls,
		unbindInReqCalls:  s.unbindInReqCalls,
		bindInResCalls:    s.bindInResCalls,
		unbindInResCalls:  s.unbindInResCalls,
		bindOutReqCalls:   s.bindOutReqCalls,
		unbindOutReqCalls: s.unbindOutReqCalls,
		bindOutResCalls:   s.bindOutResCalls,
		unbindOutResCalls: s.unbindOutResCalls,
	}
}

type testMsgInceptor struct {
	inReq  sip.InboundRequestInterceptor
	inRes  sip.InboundResponseInterceptor
	outReq sip.OutboundRequestInterceptor
	outRes sip.OutboundResponseInterceptor
}

func (m testMsgInceptor) InterceptInboundRequest(
	ctx context.Context,
	next sip.RequestReceiver,
	req *sip.RequestEnvelope,
) error {
	return m.inReq.InterceptInboundRequest(ctx, next, req)
}

func (m testMsgInceptor) InterceptInboundResponse(
	ctx context.Context,
	next sip.ResponseReceiver,
	res *sip.ResponseEnvelope,
) error {
	return m.inRes.InterceptInboundResponse(ctx, next, res)
}

func (m testMsgInceptor) InterceptOutboundRequest(
	ctx context.Context,
	next sip.RequestSender,
	req *sip.RequestEnvelope,
	opts ...sip.SendRequestOptions,
) error {
	return m.outReq.InterceptOutboundRequest(ctx, next, req, opts...)
}

func (m testMsgInceptor) InterceptOutboundResponse(
	ctx context.Context,
	next sip.ResponseSender,
	res *sip.ResponseEnvelope,
	opts ...sip.SendResponseOptions,
) error {
	return m.outRes.InterceptOutboundResponse(ctx, next, res, opts...)
}

func newTestReq(tb testing.TB, tp sip.TransportProto) *sip.Request {
	tb.Helper()

	ruri := &sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("example.com")}
	furi := &sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("example.com")}
	turi := &sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("example.com")}

	req, err := sip.NewRequest(sip.RequestMethodInvite, ruri, furi, turi, sip.RequestOptions{Transport: tp})
	if err != nil {
		tb.Fatalf("NewRequest() error = %v, want nil", err)
	}

	return req
}

func newTestReqEnvelope(tb testing.TB, tp sip.TransportProto) *sip.RequestEnvelope {
	tb.Helper()

	return sip.NewRequestEnvelope(newTestReq(tb, tp)).
		SetTransport(testTpMeta(tp)).
		SetLocalAddr(netip.MustParseAddrPort("127.0.0.1:5060")).
		SetRemoteAddr(netip.MustParseAddrPort("127.0.0.1:5070"))
}

func newTestResEnvelope(tb testing.TB, tp sip.TransportProto) *sip.ResponseEnvelope {
	tb.Helper()

	req := newTestReq(tb, tp)

	res, err := req.NewResponse(sip.ResponseStatusOK)
	if err != nil {
		tb.Fatalf("Request.NewResponse() error = %v, want nil", err)
	}

	return sip.NewResponseEnvelope(res).
		SetTransport(testTpMeta(tp)).
		SetLocalAddr(netip.MustParseAddrPort("127.0.0.1:5060")).
		SetRemoteAddr(netip.MustParseAddrPort("127.0.0.1:5070"))
}

func TestTransportManager_TrackGetUntrack(t *testing.T) {
	t.Parallel()

	var mgr sip.TransportManager

	udp := newSpyTransp(sip.UDPMetadata())
	tcp := newSpyTransp(sip.TCPMetadata())

	if err := mgr.TrackTransport(nil); err == nil {
		t.Fatal("TransportManager.TrackTransport(nil) error = nil, want non-nil")
	}

	if err := mgr.TrackTransport(udp); err != nil {
		t.Fatalf("TransportManager.TrackTransport(udp) error = %v, want nil", err)
	}

	if err := mgr.TrackTransport(tcp); err != nil {
		t.Fatalf("TransportManager.TrackTransport(tcp) error = %v, want nil", err)
	}

	got, ok := mgr.LookupTransport("udp")
	if !ok {
		t.Fatalf("TransportManager.LookupTransport(\"udp\") not found")
	}

	// the manager wraps tracked transports for error classification,
	// so verify identity by delegation instead of equality
	if err := got.SendRequest(t.Context(), newTestReqEnvelope(t, "UDP")); err != nil {
		t.Fatalf("Transport.SendRequest() error = %v, want nil", err)
	}

	if got, want := udp.counts().sendReqCalls, 1; got != want {
		t.Fatalf("udp.SendRequest calls = %v, want %v", got, want)
	}

	if _, ok := mgr.LookupTransport("tls"); ok {
		t.Fatalf("TransportManager.LookupTransport(\"tls\") should not be found")
	}

	tpsCnt := 0
	for range mgr.AllTransports() {
		tpsCnt++
	}

	if got, want := tpsCnt, 2; got != want {
		t.Fatalf("len(TransportManager.AllTransports()) = %v, want %v", got, want)
	}

	if err := mgr.UntrackTransport(nil); err == nil {
		t.Fatal("TransportManager.UntrackTransport(nil) error = nil, want non-nil")
	}

	if err := mgr.UntrackTransport(udp); err != nil {
		t.Fatalf("TransportManager.UntrackTransport(udp) error = %v, want nil", err)
	}

	if _, ok := mgr.LookupTransport("UDP"); ok {
		t.Fatalf("TransportManager.LookupTransport(\"UDP\") should not be found")
	}

	if err := mgr.SendRequest(t.Context(), newTestReqEnvelope(t, "TLS")); !errors.Is(err, sip.ErrNoTransport) {
		t.Fatalf("TransportManager.SendRequest(unknown proto) error = %v, want wraps %v", err, sip.ErrNoTransport)
	}

	if err := mgr.UntrackTransport(udp); err != nil {
		t.Fatalf("TransportManager.UntrackTransport(udp second time) error = %v, want nil", err)
	}
}

func TestTransportManager_TrackTransport_Identity(t *testing.T) {
	t.Parallel()

	var mgr sip.TransportManager
	first := newSpyTransp(sip.UDPMetadata())
	second := newSpyTransp(sip.UDPMetadata())

	if err := mgr.TrackTransport(first); err != nil {
		t.Fatalf("TransportManager.TrackTransport(first) error = %v, want nil", err)
	}
	if err := mgr.TrackTransport(first); err != nil {
		t.Fatalf("TransportManager.TrackTransport(first again) error = %v, want nil", err)
	}
	trackErr := mgr.TrackTransport(second)
	if !errors.Is(trackErr, sip.ErrTransportConflict) {
		t.Fatalf("TransportManager.TrackTransport(second same protocol) error = %v, want %v", trackErr, sip.ErrTransportConflict)
	}
	if !errors.Is(trackErr, sip.ErrClassTransport) {
		t.Fatalf("TransportManager.TrackTransport(second same protocol) error = %v, want transport class", trackErr)
	}
	if !errclass.IsConflict(trackErr) {
		t.Fatalf("TransportManager.TrackTransport(second same protocol) error = %v, want conflict class", trackErr)
	}
	if err := mgr.UntrackTransport(second); !errors.Is(err, sip.ErrTransportConflict) {
		t.Fatalf("TransportManager.UntrackTransport(second same protocol) error = %v, want %v", err, sip.ErrTransportConflict)
	}

	if got, ok := mgr.LookupTransport("UDP"); !ok || got != first {
		t.Fatalf("TransportManager.LookupTransport(UDP) = (%v, %v), want the first instance", got, ok)
	}

	if err := mgr.Close(); err != nil {
		t.Fatalf("TransportManager.Close() error = %v, want nil", err)
	}
	if got := first.counts().closeCalls; got != 1 {
		t.Errorf("first transport close calls = %d, want 1", got)
	}
	if got := second.counts().closeCalls; got != 0 {
		t.Errorf("second transport close calls = %d, want 0", got)
	}
}

func TestTransportManager_InterceptorLifecycle(t *testing.T) {
	t.Parallel()

	var mgr sip.TransportManager

	tp := newSpyTransp(sip.UDPMetadata())
	if err := mgr.TrackTransport(tp); err != nil {
		t.Fatalf("TransportManager.TrackTransport(tp) on mgr error = %v, want nil", err)
	}

	inReqUnbind := mgr.UseInboundRequestInterceptor(
		sip.InboundRequestInterceptorFunc(
			func(ctx context.Context, next sip.RequestReceiver, req *sip.RequestEnvelope) error {
				return next.RecvRequest(ctx, req)
			},
		),
	)
	inResUnbind := mgr.UseInboundResponseInterceptor(
		sip.InboundResponseInterceptorFunc(
			func(ctx context.Context, next sip.ResponseReceiver, res *sip.ResponseEnvelope) error {
				return next.RecvResponse(ctx, res)
			},
		),
	)
	outReqUnbind := mgr.UseOutboundRequestInterceptor(
		sip.OutboundRequestInterceptorFunc(
			func(
				ctx context.Context,
				next sip.RequestSender,
				req *sip.RequestEnvelope,
				opts ...sip.SendRequestOptions,
			) error {
				return next.SendRequest(ctx, req, opts...)
			},
		),
	)
	outResUnbind := mgr.UseOutboundResponseInterceptor(
		sip.OutboundResponseInterceptorFunc(
			func(
				ctx context.Context,
				next sip.ResponseSender,
				res *sip.ResponseEnvelope,
				opts ...sip.SendResponseOptions,
			) error {
				return next.SendResponse(ctx, res, opts...)
			},
		),
	)

	c := tp.counts()
	if got, want := c.bindInReqCalls, 1; got != want {
		t.Fatalf("bind inbound request calls = %v, want %v", got, want)
	}

	if got, want := c.bindInResCalls, 1; got != want {
		t.Fatalf("bind inbound response calls = %v, want %v", got, want)
	}

	if got, want := c.bindOutReqCalls, 1; got != want {
		t.Fatalf("bind outbound request calls = %v, want %v", got, want)
	}

	if got, want := c.bindOutResCalls, 1; got != want {
		t.Fatalf("bind outbound response calls = %v, want %v", got, want)
	}

	inReqUnbind()
	inResUnbind()
	outReqUnbind()
	outResUnbind()

	c = tp.counts()
	if got, want := c.unbindInReqCalls, 1; got != want {
		t.Fatalf("unbind inbound request calls = %v, want %v", got, want)
	}

	if got, want := c.unbindInResCalls, 1; got != want {
		t.Fatalf("unbind inbound response calls = %v, want %v", got, want)
	}

	if got, want := c.unbindOutReqCalls, 1; got != want {
		t.Fatalf("unbind outbound request calls = %v, want %v", got, want)
	}

	if got, want := c.unbindOutResCalls, 1; got != want {
		t.Fatalf("unbind outbound response calls = %v, want %v", got, want)
	}

	var mgr2 sip.TransportManager

	preTrackUnbind := mgr2.UseOutboundRequestInterceptor(
		sip.OutboundRequestInterceptorFunc(
			func(
				ctx context.Context,
				next sip.RequestSender,
				req *sip.RequestEnvelope,
				opts ...sip.SendRequestOptions,
			) error {
				return next.SendRequest(ctx, req, opts...)
			},
		),
	)

	tp2 := newSpyTransp(sip.TCPMetadata())
	if err := mgr2.TrackTransport(tp2); err != nil {
		t.Fatalf("TransportManager.TrackTransport(tp2) on mgr2 error = %v, want nil", err)
	}

	if got, want := tp2.counts().bindOutReqCalls, 1; got != want {
		t.Fatalf("pre-track bind outbound request calls = %v, want %v", got, want)
	}

	preTrackUnbind()

	if got, want := tp2.counts().unbindOutReqCalls, 1; got != want {
		t.Fatalf("pre-track unbind outbound request calls = %v, want %v", got, want)
	}
}

func TestTransportManager_UseMessageInterceptor_BindsAll(t *testing.T) {
	t.Parallel()

	var mgr sip.TransportManager

	tp := newSpyTransp(sip.UDPMetadata())
	if err := mgr.TrackTransport(tp); err != nil {
		t.Fatalf("TransportManager.TrackTransport(tp) error = %v, want nil", err)
	}

	unbind := mgr.UseMessageInterceptor(testMsgInceptor{
		inReq: sip.InboundRequestInterceptorFunc(
			func(ctx context.Context, next sip.RequestReceiver, req *sip.RequestEnvelope) error {
				return next.RecvRequest(ctx, req)
			},
		),
		outRes: sip.OutboundResponseInterceptorFunc(
			func(
				ctx context.Context,
				next sip.ResponseSender,
				res *sip.ResponseEnvelope,
				opts ...sip.SendResponseOptions,
			) error {
				return next.SendResponse(ctx, res, opts...)
			},
		),
	})

	c := tp.counts()
	if got, want := c.bindInReqCalls+c.bindInResCalls+c.bindOutReqCalls+c.bindOutResCalls, 4; got != want {
		t.Fatalf("total bind calls = %v, want %v", got, want)
	}

	unbind()

	c = tp.counts()
	if got, want := c.unbindInReqCalls+c.unbindInResCalls+c.unbindOutReqCalls+c.unbindOutResCalls, 4; got != want {
		t.Fatalf("total unbind calls = %v, want %v", got, want)
	}
}

func TestTransportManager_Delegation(t *testing.T) {
	t.Parallel()

	t.Run("send request by proto and default", func(t *testing.T) {
		t.Parallel()

		var mgr sip.TransportManager

		udp := newSpyTransp(sip.UDPMetadata())
		tcp := newSpyTransp(sip.TCPMetadata())

		if err := mgr.TrackTransport(udp); err != nil {
			t.Fatalf("TransportManager.TrackTransport(udp) error = %v, want nil", err)
		}

		if err := mgr.TrackTransport(tcp); err != nil {
			t.Fatalf("TransportManager.TrackTransport(tcp) error = %v, want nil", err)
		}

		if err := mgr.SendRequest(t.Context(), newTestReqEnvelope(t, "TCP")); err != nil {
			t.Fatalf("TransportManager.SendRequest(tcp) error = %v, want nil", err)
		}

		if err := mgr.SendRequest(t.Context(), newTestReqEnvelope(t, "TLS")); !errors.Is(err, sip.ErrNoTransport) {
			t.Fatalf("TransportManager.SendRequest(unknown proto) error = %v, want wraps %v", err, sip.ErrNoTransport)
		}

		if got, want := tcp.counts().sendReqCalls, 1; got != want {
			t.Fatalf("tcp.SendRequest calls = %v, want %v", got, want)
		}

		if got, want := udp.counts().sendReqCalls, 0; got != want {
			t.Fatalf("udp.SendRequest calls = %v, want %v", got, want)
		}
	})

	t.Run("send response by proto and default", func(t *testing.T) {
		t.Parallel()

		var mgr sip.TransportManager

		udp := newSpyTransp(sip.UDPMetadata())
		tcp := newSpyTransp(sip.TCPMetadata())

		if err := mgr.TrackTransport(udp); err != nil {
			t.Fatalf("TransportManager.TrackTransport(udp) error = %v, want nil", err)
		}

		if err := mgr.TrackTransport(tcp); err != nil {
			t.Fatalf("TransportManager.TrackTransport(tcp) error = %v, want nil", err)
		}

		if err := mgr.SendResponse(t.Context(), newTestResEnvelope(t, "TCP")); err != nil {
			t.Fatalf("TransportManager.SendResponse(tcp) error = %v, want nil", err)
		}

		if err := mgr.SendResponse(t.Context(), newTestResEnvelope(t, "TLS")); !errors.Is(err, sip.ErrNoTransport) {
			t.Fatalf("TransportManager.SendResponse(unknown proto) error = %v, want wraps %v", err, sip.ErrNoTransport)
		}

		if got, want := tcp.counts().sendResCalls, 1; got != want {
			t.Fatalf("tcp.SendResponse calls = %v, want %v", got, want)
		}

		if got, want := udp.counts().sendResCalls, 0; got != want {
			t.Fatalf("udp.SendResponse calls = %v, want %v", got, want)
		}
	})

	t.Run("listen and serve by proto and default", func(t *testing.T) {
		t.Parallel()

		var mgr sip.TransportManager

		udp := newSpyTransp(sip.UDPMetadata())
		tcp := newSpyTransp(sip.TCPMetadata())

		if err := mgr.TrackTransport(udp); err != nil {
			t.Fatalf("TransportManager.TrackTransport(udp) error = %v, want nil", err)
		}

		if err := mgr.TrackTransport(tcp); err != nil {
			t.Fatalf("TransportManager.TrackTransport(tcp) error = %v, want nil", err)
		}

		if _, err := mgr.Listen(t.Context(), "TCP", "127.0.0.1:5080"); err != nil {
			t.Fatalf("TransportManager.Listen(tcp) error = %v, want nil", err)
		}

		if _, err := mgr.Listen(t.Context(), "TLS", "127.0.0.1:5081"); !errors.Is(err, sip.ErrNoTransport) {
			t.Fatalf("TransportManager.Listen(unknown proto) error = %v, want wraps %v", err, sip.ErrNoTransport)
		}

		if got, want := tcp.counts().listenCalls, 1; got != want {
			t.Fatalf("tcp.Listen calls = %v, want %v", got, want)
		}

		if got, want := udp.counts().listenCalls, 0; got != want {
			t.Fatalf("udp.Listen calls = %v, want %v", got, want)
		}
	})

	t.Run("returns ErrNoTransport without tracked and default transport", func(t *testing.T) {
		t.Parallel()

		var mgr sip.TransportManager

		if err := mgr.SendRequest(t.Context(), newTestReqEnvelope(t, "UDP")); !errors.Is(err, sip.ErrNoTransport) {
			t.Fatalf("TransportManager.SendRequest() error = %v, want wraps %v", err, sip.ErrNoTransport)
		}

		if err := mgr.SendResponse(t.Context(), newTestResEnvelope(t, "UDP")); !errors.Is(err, sip.ErrNoTransport) {
			t.Fatalf("TransportManager.SendResponse() error = %v, want wraps %v", err, sip.ErrNoTransport)
		}

		if _, err := mgr.Listen(t.Context(), "UDP", "127.0.0.1:5090"); !errors.Is(err, sip.ErrNoTransport) {
			t.Fatalf("TransportManager.Listen() error = %v, want wraps %v", err, sip.ErrNoTransport)
		}
	})
}

func TestTransportManager_Respond_DelegatesToTransport(t *testing.T) {
	t.Parallel()

	var mgr sip.TransportManager

	tp := newSpyTransp(sip.UDPMetadata())
	if err := mgr.TrackTransport(tp); err != nil {
		t.Fatalf("TransportManager.TrackTransport(tp) error = %v, want nil", err)
	}

	if err := mgr.Respond(t.Context(), newTestReqEnvelope(t, "UDP"), sip.ResponseStatusOK); err != nil {
		t.Fatalf("TransportManager.Respond() error = %v, want nil", err)
	}

	if got, want := tp.counts().respondCalls, 1; got != want {
		t.Fatalf("tp.Respond calls = %v, want %v", got, want)
	}
}

func TestTransportManager_Close_ClosedGuards(t *testing.T) {
	t.Parallel()

	closeErr := errors.New("close boom")

	var mgr sip.TransportManager

	udp := newSpyTransp(sip.UDPMetadata())
	tcp := newSpyTransp(sip.TCPMetadata())
	tcp.closeErr = closeErr

	if err := mgr.TrackTransport(udp); err != nil {
		t.Fatalf("TransportManager.TrackTransport(udp) error = %v, want nil", err)
	}

	if err := mgr.TrackTransport(tcp); err != nil {
		t.Fatalf("TransportManager.TrackTransport(tcp) error = %v, want nil", err)
	}

	var err error
	if err = mgr.Close(); err == nil {
		t.Fatal("TransportManager.Close() error = nil, want non-nil")
	}

	if !strings.Contains(err.Error(), closeErr.Error()) {
		t.Fatalf("TransportManager.Close() error = %v, want contain %q", err, closeErr)
	}

	if got, want := udp.counts().closeCalls, 1; got != want {
		t.Fatalf("udp.Close calls = %v, want %v", got, want)
	}

	if got, want := tcp.counts().closeCalls, 1; got != want {
		t.Fatalf("tcp.Close calls = %v, want %v", got, want)
	}

	if !strings.Contains(err.Error(), closeErr.Error()) {
		t.Fatalf("TransportManager.Close() error = %v, want contain %q", err, closeErr)
	}

	if got, want := udp.counts().closeCalls, 1; got != want {
		t.Fatalf("udp.Close calls after second close = %v, want %v", got, want)
	}

	if got, want := tcp.counts().closeCalls, 1; got != want {
		t.Fatalf("tcp.Close calls after second close = %v, want %v", got, want)
	}

	if err := mgr.TrackTransport(newSpyTransp(sip.TLSMetadata())); !errors.Is(err, sip.ErrTransportManagerClosed) {
		t.Fatalf("TransportManager.TrackTransport() when closed error = %v, want wraps %v", err, sip.ErrTransportManagerClosed)
	}

	if err := mgr.UntrackTransport(udp); !errors.Is(err, sip.ErrTransportManagerClosed) {
		t.Fatalf("TransportManager.UntrackTransport() when closed error = %v, want wraps %v", err, sip.ErrTransportManagerClosed)
	}

	if err := mgr.SendRequest(t.Context(), newTestReqEnvelope(t, "UDP")); !errors.Is(err, sip.ErrTransportManagerClosed) {
		t.Fatalf("TransportManager.SendRequest() when closed error = %v, want wraps %v", err, sip.ErrTransportManagerClosed)
	}

	if err := mgr.SendResponse(t.Context(), newTestResEnvelope(t, "UDP")); !errors.Is(err, sip.ErrTransportManagerClosed) {
		t.Fatalf("TransportManager.SendResponse() when closed error = %v, want wraps %v", err, sip.ErrTransportManagerClosed)
	}

	if err := mgr.Respond(t.Context(), newTestReqEnvelope(t, "UDP"), sip.ResponseStatusOK); !errors.Is(err, sip.ErrTransportManagerClosed) {
		t.Fatalf("TransportManager.Respond() when closed error = %v, want wraps %v", err, sip.ErrTransportManagerClosed)
	}

	if _, err := mgr.Listen(t.Context(), "UDP", "127.0.0.1:5090"); !errors.Is(err, sip.ErrTransportManagerClosed) {
		t.Fatalf("TransportManager.Listen() when closed error = %v, want wraps %v", err, sip.ErrTransportManagerClosed)
	}
}
