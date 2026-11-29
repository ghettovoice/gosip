package useragent_test

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/shared"
	"github.com/ghettovoice/gosip/internal/testutil/siptest"
	"github.com/ghettovoice/gosip/sip"
)

// wireReadTimeout bounds every wire read so a missing response fails fast
// instead of hanging the test until the package timeout.
const wireReadTimeout = 4 * time.Second

// wireElement is an element bound to a real loopback UDP socket.
// addr is the listener address inbound peers must target.
type wireElement struct {
	elm  *sip.Element
	addr netip.AddrPort
}

// newWireElem creates an element serving a tracked connectionless UDP
// transport on a loopback socket via the shared siptest loopback helper.
func newWireElem(tb testing.TB) *wireElement {
	tb.Helper()

	elm, addr := siptest.NewLoopbackUDPElement(tb, sip.UDPMetadata())
	return &wireElement{elm: elm, addr: addr}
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

// observeWireRequest reports the downstream result of each inbound
// request matching method and Call-ID. It binds at the transport edge
// so requests claimed before the component chain — an ACK absorbed by
// its INVITE transaction, for example — still produce a signal.
func observeWireRequest(tb testing.TB, elm *sip.Element, method sip.RequestMethod, callID string) <-chan error {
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
