package dialog_test

import (
	"context"
	"net/netip"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/transport"
)

// closeMemSend is one request handed to the capture transport together
// with the client transaction that owns the exchange.
type closeMemSend struct {
	req *sip.RequestEnvelope
	tx  sip.ClientTransaction
}

// closeMemTransport captures outbound requests with the client
// transaction bound to their send context and outbound responses, in
// place of a real wire. The embedded base still supplies the transport
// metadata and interceptor lists inbound admission reuses.
type closeMemTransport struct {
	sip.Transport
	requests  chan closeMemSend
	responses chan *sip.ResponseEnvelope
	// onSend, when non-nil, runs inside the send after the capture: a
	// test can hold the wire or fail the send inline, and its result is
	// what the caller observes.
	onSend func(closeMemSend) error
}

// SendRequest captures a clone of req with the client transaction bound
// to its send context.
func (tp *closeMemTransport) SendRequest(ctx context.Context, req *sip.RequestEnvelope, _ ...sip.SendRequestOptions) error {
	tx, _ := sip.ClientTransactionFromContext(ctx)
	sent := closeMemSend{req: req.Clone().(*sip.RequestEnvelope), tx: tx}
	tp.requests <- sent
	if tp.onSend != nil {
		return tp.onSend(sent)
	}
	return nil
}

// SendResponse captures the response the element resolves for an
// inbound request.
func (tp *closeMemTransport) SendResponse(_ context.Context, res *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
	tp.responses <- res
	return nil
}

// closeMemPair is a managed dialog pair wired entirely in memory: two
// bare elements share one manager, outbound traffic lands in capture
// transports, and inbound requests are admitted synchronously on elmB.
type closeMemPair struct {
	pairEnv
	tpA, tpB *closeMemTransport
	baseB    *transport.ConnLessTransport
	peer     *wirePeer
}

// newCloseMemPair builds the in-memory pair: elmA/.1:5060 and
// elmB/.1:5061 share one manager and each track a connectionless base
// transport with a matching public address; peer is a pseudo wirePeer
// carrying only the remote address the dialog fixtures resolve to.
func newCloseMemPair(tb testing.TB) *closeMemPair {
	tb.Helper()

	addrA := netip.MustParseAddrPort("127.0.0.1:5060")
	addrB := netip.MustParseAddrPort("127.0.0.1:5061")

	elmA, elmB := &sip.Element{}, &sip.Element{}
	mng := &dialog.Manager{}
	tb.Cleanup(func() {
		if err := elmA.Close(); err != nil {
			tb.Errorf("sip.Element.Close() error = %v, want nil", err)
		}
		if err := elmB.Close(); err != nil {
			tb.Errorf("sip.Element.Close() error = %v, want nil", err)
		}
	})
	elmA.UseComponent(mng)
	elmB.UseComponent(mng)

	newSide := func(addr netip.AddrPort) (*transport.ConnLessTransport, *closeMemTransport) {
		base, err := transport.NewConnLessTransport(sip.UDPMetadata(), transport.TransportOptions{
			PublicAddr: sip.MakeHostPortAddr(addr.Addr().String(), addr.Port()),
		})
		if err != nil {
			tb.Fatalf("transport.NewConnLessTransport() error = %v, want nil", err)
		}
		return base, &closeMemTransport{
			Transport: base,
			requests:  make(chan closeMemSend, 16),
			responses: make(chan *sip.ResponseEnvelope, 16),
		}
	}
	_, tpA := newSide(addrA)
	baseB, tpB := newSide(addrB)
	if err := elmA.TrackTransport(tpA); err != nil {
		tb.Fatalf("sip.Element.TrackTransport() on elmA error = %v, want nil", err)
	}
	if err := elmB.TrackTransport(tpB); err != nil {
		tb.Fatalf("sip.Element.TrackTransport() on elmB error = %v, want nil", err)
	}

	return &closeMemPair{
		pairEnv: pairEnv{mng, elmA, elmB, addrA, addrB},
		tpA:     tpA,
		tpB:     tpB,
		baseB:   baseB,
		peer:    &wirePeer{addr: netip.MustParseAddrPort("127.0.0.1:5062")},
	}
}

// accept delivers req to the manager through elmB's inbound chain as if
// it came from the peer: the synchronous admission returns after the
// dialog core processed it.
func (fx *closeMemPair) accept(tb testing.TB, req *sip.Request) {
	tb.Helper()

	ingress := sip.InterceptInboundRequest(
		slices.Collect(fx.baseB.InboundRequestInterceptors.All()),
		sip.RequestReceiverFunc(func(context.Context, *sip.RequestEnvelope) error {
			return errors.Error("unhandled request")
		}),
	)
	env := sip.NewRequestEnvelope(req).
		SetTransport(sip.UDPMetadata()).
		SetLocalAddr(fx.addrB).
		SetRemoteAddr(fx.peer.addr)
	ctx := sip.ContextWithTransport(sip.ContextWithElement(tb.Context(), fx.elmB), fx.tpB)
	if err := ingress.RecvRequest(ctx, env); err != nil {
		tb.Fatalf("inbound RecvRequest(%v) error = %v, want nil", req.Method, err)
	}
}

// reply answers a captured outbound request with a stateful 200 through
// its own client transaction.
func (fx *closeMemPair) reply(tb testing.TB, sent closeMemSend) {
	tb.Helper()

	if sent.tx == nil {
		tb.Fatal("captured send carried no client transaction")
	}
	res, err := sent.req.NewResponse(sip.ResponseStatusOK)
	if err != nil {
		tb.Fatalf("NewResponse(200) error = %v, want nil", err)
	}
	if err := sent.tx.RecvResponse(tb.Context(), res); err != nil {
		tb.Fatalf("sip.ClientTransaction.RecvResponse() error = %v, want nil", err)
	}
}

// drainRequests returns every already-captured outbound request without
// waiting.
func (fx *closeMemPair) drainRequests() []closeMemSend {
	var out []closeMemSend
	for {
		select {
		case sent := <-fx.tpA.requests:
			out = append(out, sent)
		case sent := <-fx.tpB.requests:
			out = append(out, sent)
		default:
			return out
		}
	}
}

// quiet asserts no outbound request is left in the capture channels
// beyond tolerated duplicates of firsts — same-transaction
// retransmissions a settled wire exchange may already have sent.
func (fx *closeMemPair) quiet(tb testing.TB, what string, firsts ...*sip.Request) {
	tb.Helper()

	synctest.Wait()
	for _, sent := range fx.drainRequests() {
		req := sent.req.Message()
		lawful := false
		for _, first := range firsts {
			if sameReq(req, first) {
				lawful = true
				break
			}
		}
		if !lawful {
			tb.Fatalf("%s: outbound %v, want quiet", what, req.Method)
		}
	}
}
