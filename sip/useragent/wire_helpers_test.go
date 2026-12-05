package useragent_test

import (
	"context"
	"iter"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/shared"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/transport"
	"github.com/ghettovoice/gosip/sip/useragent"
)

// wireReadTimeout bounds every wire read so a missing response fails fast
// instead of hanging the test until the package timeout.
const wireReadTimeout = 4 * time.Second

// fixedPacketListenConfig hands one prebound UDP socket to the transport's
// first listener bind. The socket is transport-owned after the successful
// handoff, so endpoint startup discovers the same port the test used when
// configuring a local Contact.
type fixedPacketListenConfig struct {
	pc   net.PacketConn
	used atomic.Bool
}

func (c *fixedPacketListenConfig) Listen(context.Context, string, string) (net.Listener, error) {
	return nil, errors.Error("packet-only test listener")
}

func (c *fixedPacketListenConfig) ListenPacket(_ context.Context, _, _ string) (net.PacketConn, error) {
	if !c.used.CompareAndSwap(false, true) {
		return nil, errors.Error("test listener already used")
	}
	return c.pc, nil
}

func newWireUDPBase(tb testing.TB, meta sip.TransportMetadata) (sip.Transport, netip.AddrPort) {
	tb.Helper()

	udpAddr, err := net.ResolveUDPAddr("udp", "127.0.0.1:0")
	if err != nil {
		tb.Fatalf("net.ResolveUDPAddr() error = %v, want nil", err)
	}
	pc, err := net.ListenUDP("udp", udpAddr)
	if err != nil {
		tb.Fatalf("net.ListenUDP() error = %v, want nil", err)
	}
	base, err := transport.NewConnLessTransport(meta, transport.TransportOptions{
		PublicAddr:   sip.MakeHostPortAddr("127.0.0.1", 0),
		ListenConfig: &fixedPacketListenConfig{pc: pc},
	})
	if err != nil {
		_ = pc.Close()
		tb.Fatalf("transport.NewConnLessTransport() error = %v, want nil", err)
	}
	return base, pc.LocalAddr().(*net.UDPAddr).AddrPort()
}

// wireUATransport wraps a connectionless UDP transport so a test can
// observe the managed listener address chosen by endpoint startup and
// install transport-edge observers through the public endpoint fixture.
type wireUATransport struct {
	sip.Transport
	listenAddr chan netip.AddrPort

	inMu          sync.RWMutex
	inboundSealed bool
	inReqs        []*wireInboundEntry
}

type wireInboundEntry struct{ interceptor sip.InboundRequestInterceptor }

// bindInboundObserver registers the transport-edge hook before endpoint
// startup. The hook consults the mutable observer list when traffic
// arrives, so black-box fixtures can still attach observers after Start
// even though serving listeners snapshot the real interceptor chain.
func (tp *wireUATransport) bindInboundObserver() {
	tp.Transport.UseInboundRequestInterceptor(sip.InboundRequestInterceptorFunc(func(
		ctx context.Context,
		next sip.RequestReceiver,
		req *sip.RequestEnvelope,
	) error {
		return tp.runInboundObservers(ctx, next, req, 0)
	}))
}

func (tp *wireUATransport) runInboundObservers(
	ctx context.Context,
	next sip.RequestReceiver,
	req *sip.RequestEnvelope,
	index int,
) error {
	tp.inMu.RLock()
	if index >= len(tp.inReqs) {
		tp.inMu.RUnlock()
		return errors.Wrap(next.RecvRequest(ctx, req))
	}
	entry := tp.inReqs[index]
	tp.inMu.RUnlock()
	return errors.Wrap(entry.interceptor.InterceptInboundRequest(ctx, sip.RequestReceiverFunc(func(ctx context.Context, req *sip.RequestEnvelope) error {
		return tp.runInboundObservers(ctx, next, req, index+1)
	}), req))
}

func (tp *wireUATransport) Listen(ctx context.Context, addr string) (sip.TransportListener, error) {
	tp.inMu.Lock()
	tp.inboundSealed = true
	tp.inMu.Unlock()
	lis, err := tp.Transport.Listen(ctx, addr)
	if err == nil {
		select {
		case tp.listenAddr <- lis.LocalAddr():
		default:
		}
	}
	return lis, errors.Wrap(err)
}

func (tp *wireUATransport) UseInboundRequestInterceptor(interceptor sip.InboundRequestInterceptor) (unbind func()) {
	tp.inMu.Lock()
	if !tp.inboundSealed {
		tp.inMu.Unlock()
		return tp.Transport.UseInboundRequestInterceptor(interceptor)
	}
	entry := &wireInboundEntry{interceptor: interceptor}
	tp.inReqs = append(tp.inReqs, entry)
	tp.inMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			tp.inMu.Lock()
			defer tp.inMu.Unlock()
			for i, got := range tp.inReqs {
				if got == entry {
					tp.inReqs = append(tp.inReqs[:i], tp.inReqs[i+1:]...)
					return
				}
			}
		})
	}
}

func (tp *wireUATransport) UseOutboundRequestInterceptor(interceptor sip.OutboundRequestInterceptor) (unbind func()) {
	return tp.Transport.UseOutboundRequestInterceptor(interceptor)
}

func (tp *wireUATransport) UseOutboundResponseInterceptor(interceptor sip.OutboundResponseInterceptor) (unbind func()) {
	return tp.Transport.UseOutboundResponseInterceptor(interceptor)
}

// wireEndpointElement is a black-box observation surface for a started
// endpoint. It is not the endpoint's private element: component interfaces
// supported by the owned transport are forwarded to transport-edge chains.
type wireEndpointElement struct{ tp *wireUATransport }

func (elm *wireEndpointElement) UseComponent(comp sip.ElementComponent) func() {
	var unbinds []func()
	if interceptor, ok := comp.(sip.InboundRequestInterceptor); ok {
		unbinds = append(unbinds, elm.tp.UseInboundRequestInterceptor(interceptor))
	}
	if interceptor, ok := comp.(sip.OutboundRequestInterceptor); ok {
		unbinds = append(unbinds, elm.tp.UseOutboundRequestInterceptor(interceptor))
	}
	if interceptor, ok := comp.(sip.OutboundResponseInterceptor); ok {
		unbinds = append(unbinds, elm.tp.UseOutboundResponseInterceptor(interceptor))
	}
	return func() {
		for _, unbind := range unbinds {
			unbind()
		}
	}
}

func (elm *wireEndpointElement) AllTransports() iter.Seq[sip.Transport] {
	return func(yield func(sip.Transport) bool) {
		yield(elm.tp)
	}
}

type wireEndpoint struct {
	ua   *useragent.UserAgent
	elm  *wireEndpointElement
	tp   *wireUATransport
	addr netip.AddrPort
}

// newWireUA constructs and starts a user agent endpoint on loopback UDP.
func newWireUA(tb testing.TB, opts useragent.Options) *wireEndpoint {
	tb.Helper()
	return newWireUAWithMetadata(tb, opts, sip.UDPMetadata())
}

// newWireUAWithMetadata constructs and starts a user agent endpoint on a
// loopback connectionless transport with the supplied metadata.
func newWireUAWithMetadata(tb testing.TB, opts useragent.Options, meta sip.TransportMetadata) *wireEndpoint {
	tb.Helper()

	base, _ := newWireUDPBase(tb, meta)
	return newWireUAWithTransport(tb, opts, base, meta.Proto)
}

// newWireUAWithLocalContact starts a UDP endpoint whose Contact explicitly
// names its preselected loopback listener.
func newWireUAWithLocalContact(tb testing.TB, opts useragent.Options) *wireEndpoint {
	tb.Helper()

	base, addr := newWireUDPBase(tb, sip.UDPMetadata())
	if opts.Contact == nil {
		opts.Contact = uriFor(addr)
	}
	return newWireUAWithTransport(tb, opts, base, sip.UDPMetadata().Proto)
}

// newWireUAWithTransport constructs and starts a user agent endpoint on
// the supplied transport with one loopback managed listener.
func newWireUAWithTransport(
	tb testing.TB,
	opts useragent.Options,
	base sip.Transport,
	proto sip.TransportProto,
) *wireEndpoint {
	tb.Helper()

	if opts.AOR == nil {
		opts.AOR = testAOR(tb)
	}
	tp := &wireUATransport{Transport: base, listenAddr: make(chan netip.AddrPort, 1)}
	tp.bindInboundObserver()
	opts.Transports = append([]sip.Transport{tp}, opts.Transports...)
	opts.Listeners = append([]useragent.ListenerOptions{{Protocol: proto, Address: "127.0.0.1:0"}}, opts.Listeners...)
	ua, err := useragent.New(opts)
	if err != nil {
		_ = tp.Close()
		tb.Fatalf("useragent.New() error = %v, want nil", err)
	}
	if err := ua.Start(tb.Context()); err != nil {
		_ = tp.Close()
		tb.Fatalf("ua.Start() error = %v, want nil", err)
	}
	var addr netip.AddrPort
	select {
	case addr = <-tp.listenAddr:
	case <-tb.Context().Done():
		_ = tp.Close()
		tb.Fatalf("ua.Start() did not expose a listener: %v", tb.Context().Err())
	}
	endpoint := &wireEndpoint{ua: ua, elm: &wireEndpointElement{tp: tp}, tp: tp, addr: addr}
	tb.Cleanup(func() { _ = ua.Close() })
	return endpoint
}

// newRawPeer binds an unconnected loopback UDP socket that acts as the
// remote SIP peer in wire tests.
func newRawPeer(tb testing.TB) *net.UDPConn {
	tb.Helper()

	peer, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		tb.Fatalf("useragent: listen UDP peer: %v", err)
	}
	tb.Cleanup(func() { peer.Close() })
	return peer
}

// sendReq renders req and writes it as a single datagram to addr.
func sendReq(tb testing.TB, pc net.PacketConn, addr netip.AddrPort, req *sip.RequestEnvelope) {
	tb.Helper()

	buf := []byte(shared.Render(req.Message()))
	if _, err := pc.WriteTo(buf, net.UDPAddrFromAddrPort(addr)); err != nil {
		tb.Fatalf("useragent: send request: %v", err)
	}
}

// readReq reads and parses one request datagram, returning the request
// envelope and the datagram source address. Callers must use the returned
// source for replies because the sender's Via may not carry its address.
func readReq(tb testing.TB, pc net.PacketConn) (*sip.RequestEnvelope, netip.AddrPort) {
	tb.Helper()

	if err := pc.SetReadDeadline(time.Now().Add(wireReadTimeout)); err != nil {
		tb.Fatalf("useragent: set read deadline: %v", err)
	}
	var msg sip.Message
	var addr net.Addr
	for {
		buf := make([]byte, 64*1024)
		num, src, err := pc.ReadFrom(buf)
		if err != nil {
			tb.Fatalf("useragent: read request: %v", err)
		}
		parsed, err := sip.ParseMessage(buf[:num])
		if err != nil {
			tb.Fatalf("useragent: parse request: %v", err)
		}
		// Skip in-flight responses: a retransmitted 2xx may still land
		// while the reader waits for the next request datagram.
		if _, ok := parsed.(*sip.Request); ok {
			msg, addr = parsed, src
			break
		}
	}
	req := msg.(*sip.Request)

	udpAddr, ok := addr.(*net.UDPAddr)
	if !ok {
		tb.Fatalf("useragent: read from %T, want *net.UDPAddr", addr)
	}
	return sip.NewRequestEnvelope(req), udpAddr.AddrPort()
}

// readRes reads and parses one response datagram.
func readRes(tb testing.TB, pc net.PacketConn) *sip.ResponseEnvelope {
	tb.Helper()

	if err := pc.SetReadDeadline(time.Now().Add(wireReadTimeout)); err != nil {
		tb.Fatalf("useragent: set read deadline: %v", err)
	}
	buf := make([]byte, 64*1024)
	num, _, err := pc.ReadFrom(buf)
	if err != nil {
		tb.Fatalf("useragent: read response: %v", err)
	}
	msg, err := sip.ParseMessage(buf[:num])
	if err != nil {
		tb.Fatalf("useragent: parse response: %v", err)
	}
	res, ok := msg.(*sip.Response)
	if !ok {
		tb.Fatalf("useragent: read %T, want *sip.Response", msg)
	}
	return sip.NewResponseEnvelope(res)
}

type wireComponentBinder interface {
	UseComponent(comp sip.ElementComponent) func()
}

type wireObserverTarget interface {
	wireComponentBinder
	AllTransports() iter.Seq[sip.Transport]
}

// observeWireRequest reports the downstream result of each inbound
// request matching method and Call-ID. It binds at the transport edge
// so requests claimed before the component chain — an ACK absorbed by
// its INVITE transaction, for example — still produce a signal.
func observeWireRequest(tb testing.TB, elm wireObserverTarget, method sip.RequestMethod, callID string) <-chan error {
	tb.Helper()

	observed := make(chan error, 8)
	for tp := range elm.AllTransports() {
		unbind := tp.UseInboundRequestInterceptor(sip.InboundRequestInterceptorFunc(func(
			ctx context.Context,
			next sip.RequestReceiver,
			req *sip.RequestEnvelope,
		) error {
			// Classify before handing req downstream: a claiming receiver
			// may mutate the envelope it returns.
			matched := req.Method() == method
			if cid, _ := req.Message().Headers.CallID(); string(cid) != callID {
				matched = false
			}
			err := next.RecvRequest(ctx, req)
			if matched {
				select {
				case observed <- errors.Wrap(err):
				default:
				}
			}
			return errors.Wrap(err)
		}))
		tb.Cleanup(unbind)
	}
	return observed
}

// tapDrain asserts that since mark the element sent only responses
// whose status is allowed — transaction retransmissions of an
// already-seen answer — and sent no request at all.
func tapDrain(tb testing.TB, tap *wireTap, mark int, allowed ...sip.ResponseStatus) {
	tb.Helper()

	for _, res := range tap.getOutRess()[mark:] {
		if !slices.Contains(allowed, res.Status) {
			tb.Fatalf("useragent: outbound response status %v, want one of %v", res.Status, allowed)
		}
	}
	if got := len(tap.getReqs()); got != 0 {
		tb.Fatalf("useragent: outbound request attempts = %d, want none", got)
	}
}

// waitChan fails the test when ch is not closed within the wire read
// bound.
func waitChan(tb testing.TB, ch <-chan struct{}, name string) {
	tb.Helper()

	select {
	case <-ch:
	case <-time.After(wireReadTimeout):
		tb.Fatalf("useragent: %s not closed within %s", name, wireReadTimeout)
	}
}

// uriFor builds a SIP URI pointing at a loopback address.
func uriFor(addr netip.AddrPort) *sip.URI {
	return &sip.URI{
		User: sip.MakeUserInfo("bob"),
		Addr: sip.MakeHostPortAddr(addr.Addr().String(), addr.Port()),
	}
}
