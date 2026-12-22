package useragent_test

import (
	"bytes"
	"context"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/internal/testutil/dnstest"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/proxy"
	"github.com/ghettovoice/gosip/sip/transport"
	"github.com/ghettovoice/gosip/sip/useragent"
)

// wireTap records detached copies of the requests and responses an
// element sends. It composes like any other component and never claims
// ownership of a message.
type wireTap struct {
	mu      sync.Mutex
	reqs    []*sip.Request
	outRess []*sip.Response
}

// newWireTap mounts a tap on elm so every sent request and sent
// response — stateless sends included — is observed. Inbound responses
// claimed by the transaction layer never reach component interceptors,
// so response assertions belong on the sending element.
func newWireTap(tb testing.TB, elm wireComponentBinder) *wireTap {
	tb.Helper()

	tap := &wireTap{}
	unbind := elm.UseComponent(sip.StdMessageInterceptor{
		OutboundRequestInterceptor:  sip.OutboundRequestInterceptorFunc(tap.outReq),
		OutboundResponseInterceptor: sip.OutboundResponseInterceptorFunc(tap.outRes),
	})
	if unbind == nil {
		tb.Fatal("wireComponentBinder.UseComponent() unbind = nil, want non-nil")
	}
	tb.Cleanup(unbind)
	return tap
}

func (t *wireTap) outReq(
	ctx context.Context,
	next sip.RequestSender,
	req *sip.RequestEnvelope,
	opts ...sip.SendRequestOptions,
) error {
	t.addReq(req.Message())
	return errors.Wrap(next.SendRequest(ctx, req, opts...))
}

func (t *wireTap) outRes(
	ctx context.Context,
	next sip.ResponseSender,
	res *sip.ResponseEnvelope,
	opts ...sip.SendResponseOptions,
) error {
	if msg := res.Message(); msg != nil {
		t.mu.Lock()
		t.outRess = append(t.outRess, msg.Clone().(*sip.Response))
		t.mu.Unlock()
	}
	return errors.Wrap(next.SendResponse(ctx, res, opts...))
}

// addReq records a detached copy of req; proxy route matchers use it to
// log the requests they claimed.
func (t *wireTap) addReq(req *sip.Request) {
	if req == nil {
		return
	}
	t.mu.Lock()
	t.reqs = append(t.reqs, req.Clone().(*sip.Request))
	t.mu.Unlock()
}

func (t *wireTap) getReqs() []*sip.Request {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.reqs)
}

// getOutRess returns the responses the element attempted to send.
func (t *wireTap) getOutRess() []*sip.Response {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.outRess)
}

// findTapReq returns the first recorded request of method, or nil.
func findTapReq(reqs []*sip.Request, method sip.RequestMethod) *sip.Request {
	for _, req := range reqs {
		if req.Method.Equal(method) {
			return req
		}
	}
	return nil
}

// countTapReq returns how many recorded requests use method.
func countTapReq(reqs []*sip.Request, method sip.RequestMethod) int {
	var num int
	for _, req := range reqs {
		if req.Method.Equal(method) {
			num++
		}
	}
	return num
}

// reqCallID extracts the request's Call-ID or fails.
func reqCallID(tb testing.TB, req *sip.Request) string {
	tb.Helper()

	cid, ok := req.Headers.CallID()
	if !ok {
		tb.Fatal("request has no Call-ID header")
	}
	return string(cid)
}

// reqCSeq extracts the request's CSeq pair or fails.
func reqCSeq(tb testing.TB, req *sip.Request) (uint, sip.RequestMethod) {
	tb.Helper()

	cseq, ok := req.Headers.CSeq()
	if !ok || cseq == nil {
		tb.Fatal("request has no CSeq header")
	}
	return cseq.SeqNum, cseq.Method
}

// resHasCallID reports whether res belongs to the Call-ID exchange.
func resHasCallID(res *sip.Response, callID string) bool {
	cid, ok := res.Headers.CallID()
	return ok && string(cid) == callID
}

// wireTxRecorder is a configured endpoint component counting client and
// server transaction admissions by initial method. It exposes transaction
// composition assertions without access to the endpoint's private element.
type wireTxRecorder struct {
	mu      sync.Mutex
	clients []sip.RequestMethod
	servers []sip.RequestMethod
}

func (r *wireTxRecorder) HandleClientTransaction(_ context.Context, tx sip.ClientTransaction) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clients = append(r.clients, tx.Request().Method())
}

func (r *wireTxRecorder) HandleServerTransaction(_ context.Context, tx sip.ServerTransaction) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.servers = append(r.servers, tx.Request().Method())
}

func (r *wireTxRecorder) clientCount(method sip.RequestMethod) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	var num int
	for _, got := range r.clients {
		if got.Equal(method) {
			num++
		}
	}
	return num
}

func (r *wireTxRecorder) serverCount(method sip.RequestMethod) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	var num int
	for _, got := range r.servers {
		if got.Equal(method) {
			num++
		}
	}
	return num
}

func (r *wireTxRecorder) assertNoTx(tb testing.TB, method sip.RequestMethod) {
	tb.Helper()
	if got := r.clientCount(method) + r.serverCount(method); got != 0 {
		tb.Fatalf("%v transaction admissions = %d, want none", method, got)
	}
}

// newPortedUDPElem mirrors [siptest.NewLoopbackUDPElement] but advertises the
// host:0 public-address placeholder: the transport merges the listener's real
// port into every Via sent-by, so responses to element-originated requests
// route back by address alone — the realistically configured counterpart for
// tests whose two real elements exchange requests.
func newPortedUDPElem(tb testing.TB, meta sip.TransportMetadata) (*sip.Element, netip.AddrPort) {
	tb.Helper()

	const host = "127.0.0.1"
	const cleanupTimeout = 10 * time.Second

	elm := &sip.Element{
		DNSResolver: dnstest.StubResolver{
			LookupIPFunc: func(context.Context, string, string) ([]net.IP, error) {
				return []net.IP{net.ParseIP(host)}, nil
			},
		},
	}
	tb.Cleanup(func() {
		if err := elm.Close(); err != nil {
			tb.Errorf("sip.Element.Close() error = %v, want nil", err)
		}
	})

	tp, err := transport.NewConnLessTransport(meta, transport.TransportOptions{
		PublicAddr: sip.MakeHostPortAddr(host, 0),
	})
	if err != nil {
		tb.Fatalf("transport.NewConnLessTransport() error = %v, want nil", err)
	}
	if err := elm.TrackTransport(tp); err != nil {
		tb.Fatalf("sip.Element.TrackTransport() error = %v, want nil", err)
	}
	lis, err := elm.Listen(tb.Context(), "UDP", host+":0")
	if err != nil {
		tb.Fatalf("sip.Element.Listen() error = %v, want nil", err)
	}

	srvDone := make(chan error, 1)
	go func() {
		srvDone <- lis.Serve(context.WithoutCancel(tb.Context()))
	}()
	tb.Cleanup(func() {
		if err := lis.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			tb.Errorf("sip.TransportListener.Close() error = %v, want nil", err)
		}
		select {
		case err := <-srvDone:
			if err != nil &&
				!errors.Is(err, net.ErrClosed) &&
				!errors.Is(err, context.Canceled) &&
				!errors.Is(err, transport.ErrTransportClosed) &&
				!errors.Is(err, transport.ErrNetworkClosed) {
				tb.Errorf("sip.TransportListener.Serve() error = %v, want transport closed", err)
			}
		case <-time.After(cleanupTimeout):
			tb.Error("sip.TransportListener.Serve() did not stop within the cleanup timeout")
		}
	})

	return elm, lis.LocalAddr()
}

// mountComp mounts comp on elm and fails when the element refuses.
func mountComp(tb testing.TB, elm *sip.Element, comp sip.ElementComponent) {
	tb.Helper()

	if unbind := elm.UseComponent(comp); unbind == nil {
		tb.Fatal("sip.Element.UseComponent() unbind = nil, want non-nil")
	}
}

// mustAcceptInvite drives Accept on its own goroutine — as an
// application would — and returns the published session.
func mustAcceptInvite(ctx context.Context, tb testing.TB, in *useragent.IncomingInvite) *useragent.Session {
	tb.Helper()

	acceptCh := make(chan acceptResult, 1)
	go func() {
		sess, err := in.Accept(ctx)
		acceptCh <- acceptResult{sess: sess, err: err}
	}()
	got := testutil.WaitResult(tb, acceptCh, "Accept result")
	if got.err != nil {
		tb.Fatalf("IncomingInvite.Accept() error = %v, want nil", got.err)
	}
	if got.sess == nil || got.sess.Dialog() == nil {
		tb.Fatal("IncomingInvite.Accept() session = nil, want a routable session")
	}
	return got.sess
}

// newTaggedInviteReq builds an INVITE carrying both dialog tags: to the
// receiving element it looks like an in-dialog request belonging to a
// dialog it never established.
func newTaggedInviteReq(tb testing.TB, ruri, contact *sip.URI, toTag string) *sip.RequestEnvelope {
	tb.Helper()

	caller := &sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("voip.test")}
	callee := &sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("voip.test")}
	req, err := sip.NewRequest(sip.RequestMethodInvite, ruri, caller, callee, sip.RequestOptions{
		RemoteTag: toTag,
		RPort:     true,
	})
	if err != nil {
		tb.Fatalf("sip.NewRequest(INVITE tagged) error = %v, want nil", err)
	}
	req.Headers.Set(header.Contact{{URI: contact}})
	return sip.NewRequestEnvelope(req)
}

// readTxAck reads datagrams until the transaction-level ACK for callID
// arrives: the INVITE client transaction emits the ACK itself on a non-2xx
// final response, while the INVITE's own retransmissions may interleave.
func readTxAck(tb testing.TB, pc net.PacketConn, callID string) {
	tb.Helper()

	deadline := time.Now().Add(wireReadTimeout)
	for time.Now().Before(deadline) {
		if err := pc.SetReadDeadline(deadline); err != nil {
			tb.Fatalf("set read deadline: %v", err)
		}
		buf := make([]byte, 64*1024)
		num, _, err := pc.ReadFrom(buf)
		if err != nil {
			tb.Fatalf("no transaction ACK for %q within %s", callID, wireReadTimeout)
		}
		parsed, err := sip.ParseMessage(buf[:num])
		if err != nil {
			continue
		}
		req, ok := parsed.(*sip.Request)
		if !ok {
			continue // in-flight response datagram
		}
		if req.Method.Equal(sip.RequestMethodAck) && reqCallID(tb, req) == callID {
			return
		}
	}
	tb.Fatalf("no transaction ACK for %q within %s", callID, wireReadTimeout)
}

// earlyMediaTiming shrinks Timer D alongside T1/T4: a cancelled INVITE
// client transaction only reaches Terminated — which releases the
// caller's early dialog — after Timer D, and its 32-second default far
// exceeds the wire window.
var earlyMediaTiming = sip.TimingConfig{
	T1:    50 * time.Millisecond,
	T4:    100 * time.Millisecond,
	TimeD: 200 * time.Millisecond,
}

// newFallthroughProxy builds a stateful proxy whose single route claims
// every request the upstream components left unclaimed and forwards it
// to the downstream peer at dst. claims records each request the route
// accepted. ServedDomains makes the proxy responsible for the loopback
// RURI domain so the route resolver controls the target plan — without
// it the RFC predetermined-target rule forwards to the RURI itself.
func newFallthroughProxy(tb testing.TB, dst netip.AddrPort, claims *wireTap) *proxy.Proxy {
	tb.Helper()

	prx, err := proxy.New([]proxy.Route{{
		Name: "fallthrough",
		MatchRequest: func(_ context.Context, req *sip.RequestEnvelope) bool {
			claims.addReq(req.Message())
			return true
		},
		ResolveRequestTargets: func(context.Context, *sip.RequestEnvelope) (proxy.TargetPlan, error) {
			return proxy.TargetPlan{Groups: [][]proxy.Target{{{URI: uriFor(dst)}}}}, nil
		},
	}}, proxy.Options{ServedDomains: []string{"127.0.0.1"}})
	if err != nil {
		tb.Fatalf("proxy.New() error = %v, want nil", err)
	}
	tb.Cleanup(func() { _ = prx.Close() })
	return prx
}

// TestUserAgent_InviteLoopback_Integration proves the end-to-end INVITE composition
// between two user agents on real loopback UDP elements — nothing but
// the two agents mounted: the opaque offer/answer exchange, inverse
// dialog identifiers, the ACK reusing the original INVITE CSeq without
// its own transaction, and exactly one stateful BYE exchange whichever
// role closes.
//
//nolint:paralleltest // real UDP exchanges with millisecond transaction timers flake under -race load
func TestUserAgent_InviteLoopback_Integration(t *testing.T) {
	for _, tc := range []struct {
		name         string
		callerCloses bool
	}{
		{"caller closes", true},
		{"callee closes", false},
	} {
		t.Run(tc.name, func(t *testing.T) { //nolint:paralleltest // wire timers flake under -race load
			ctx := t.Context()

			txrA, txrB := &wireTxRecorder{}, &wireTxRecorder{}

			negB := &scriptNegotiator{offer: inviteAnswer}
			accepted := make(chan acceptResult, 1)
			endpointB := newWireUAWithLocContact(t, nil, useragent.Options{
				Negotiator: negB,
				OnInvite: func(_ context.Context, in *useragent.IncomingInvite) {
					go func() {
						sess, err := in.Accept(ctx)
						accepted <- acceptResult{sess: sess, err: err}
					}()
				},
				Components: []sip.ElementComponent{txrB},
			})
			addrB := endpointB.addr
			tapB := newWireTap(t, endpointB.elm)

			negA := &scriptNegotiator{offer: inviteOffer}
			endpointA := newWireUAWithLocContact(t, nil, useragent.Options{
				Negotiator: negA,
				Components: []sip.ElementComponent{txrA},
			})
			tapA := newWireTap(t, endpointA.elm)
			uaA := endpointA.ua

			op, err := uaA.DoInvite(ctx, uriFor(addrB), useragent.InviteOptions{
				Timing: fastInviteTiming,
			})
			if err != nil {
				t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
			}
			sessA, err := op.First(ctx)
			if err != nil {
				t.Fatalf("InviteOperation.First() error = %v, want nil", err)
			}
			if sessA == nil || sessA.Dialog() == nil {
				t.Fatal("InviteOperation.First() session = nil, want a confirmed session")
			}
			got := testutil.WaitResult(t, accepted, "accepted session")
			if got.err != nil {
				t.Fatalf("IncomingInvite.Accept() error = %v, want nil", got.err)
			}
			sessB := got.sess

			// The opaque offer crossed the wire verbatim into the
			// callee's negotiator; the opaque answer came back to the
			// caller's.
			wireInvite := findTapReq(tapA.getReqs(), sip.RequestMethodInvite)
			if wireInvite == nil {
				t.Fatal("no outbound INVITE observed on the caller element")
			}
			if !bytes.Equal(wireInvite.Body, inviteOffer.Data) {
				t.Fatalf("wire INVITE body = %q, want the opaque offer %q",
					wireInvite.Body, inviteOffer.Data)
			}
			if got := negB.makeAnswerCount(); got != 1 {
				t.Fatalf("MakeAnswer calls = %d, want 1", got)
			}
			if got := negA.onAnswerCount(); got != 1 {
				t.Fatalf("OnAnswer calls = %d, want 1", got)
			}
			if ans := negA.onAnswerBody(0); !bytes.Equal(ans.Data, inviteAnswer.Data) ||
				ans.ContentType != inviteAnswer.ContentType {
				t.Fatalf("OnAnswer body = %+v, want %+v", ans, inviteAnswer)
			}

			// Each side's session dialog mirrors the other's identity.
			idA, idB := sessA.Dialog().ID(), sessB.Dialog().ID()
			if idA.CallID == "" || idA.CallID != idB.CallID ||
				idA.LocalTag != idB.RemoteTag || idA.RemoteTag != idB.LocalTag {
				t.Fatalf("dialog IDs not inverse: caller %+v, callee %+v", idA, idB)
			}

			// The UAC ACK reused the INVITE's CSeq and never created a
			// transaction on either element.
			wireAck := findTapReq(tapA.getReqs(), sip.RequestMethodAck)
			if wireAck == nil {
				t.Fatal("no outbound ACK observed on the caller element")
			}
			invSeq, _ := reqCSeq(t, wireInvite)
			ackSeq, ackMtd := reqCSeq(t, wireAck)
			if ackSeq != invSeq || !ackMtd.Equal(sip.RequestMethodAck) {
				t.Fatalf("ACK CSeq = %d %v, want %d ACK", ackSeq, ackMtd, invSeq)
			}
			txrA.assertNoTx(t, sip.RequestMethodAck)
			txrB.assertNoTx(t, sip.RequestMethodAck)
			waitChan(t, sessB.Dialog().Acknowledged(), "sessB.Dialog().Acknowledged()")

			// Whichever role closes, the BYE leaves through one client
			// exchange and is answered by exactly one server transaction
			// on the peer's element.
			var closer, other *useragent.Session
			var closerTap, otherTap *wireTap
			var otherTxr *wireTxRecorder
			if tc.callerCloses {
				closer, other, closerTap, otherTap, otherTxr = sessA, sessB, tapA, tapB, txrB
			} else {
				closer, other, closerTap, otherTap, otherTxr = sessB, sessA, tapB, tapA, txrA
			}
			var termCnt atomic.Int32
			termCh := make(chan error, 1)
			other.BindEventHandler(useragent.SessionEventHandlerFunc(func(ev useragent.SessionEvent) {
				term, ok := ev.(useragent.SessionTerminatedEvent)
				if !ok {
					return
				}
				termCnt.Add(1)
				termCh <- term.Error
			}))
			if err := closer.Terminate(ctx, nil); err != nil {
				t.Fatalf("Session.Terminate() on closer error = %v, want nil", err)
			}
			waitChan(t, closer.Done(), "closer sess.Done()")
			waitChan(t, other.Done(), "other sess.Done()")
			if err := testutil.WaitResult(t, termCh, "termination outcome"); err != nil {
				t.Fatalf("termination outcome = %v, want nil", err)
			}
			if got := termCnt.Load(); got != 1 {
				t.Fatalf("terminated handler calls = %d, want 1", got)
			}

			if got := countTapReq(closerTap.getReqs(), sip.RequestMethodBye); got < 1 {
				t.Fatal("no outbound BYE observed on the closing element")
			}
			var bye200s int
			for _, res := range otherTap.getOutRess() {
				if resCSeqIsBye(res) && res.Status.Equal(sip.ResponseStatusOK) {
					bye200s++
				}
			}
			if bye200s < 1 {
				t.Fatal("no stateful 200 for BYE observed on the answering element")
			}
			if got := otherTxr.serverCount(sip.RequestMethodBye); got != 1 {
				t.Fatalf("BYE server transactions on the peer element = %d, want 1", got)
			}
		})
	}
}

// TestUserAgent_DialogProxyFallthrough_Integration proves inbound dispatch
// order on a standalone composed element: a foreign tagged INVITE passes
// through the dialog manager to the proxy unchanged, while an owned
// in-dialog BYE lands on the dialog and never reaches the proxy. Owned
// user-agent/proxy endpoint composition is covered by the endpoint wire
// integration task.
//
//nolint:paralleltest // real UDP exchanges with millisecond transaction timers flake under -race load
func TestUserAgent_DialogProxyFallthrough_Integration(t *testing.T) {
	peer := newRawPeer(t)
	down := newRawPeer(t)

	// Standalone [dialog.Manager] and proxy, no user agent.
	elmC, addrC := newPortedUDPElem(t, sip.UDPMetadata())
	mng := &dialog.Manager{}
	mountComp(t, elmC, mng)
	claimsC := &wireTap{}
	mountComp(t, elmC, newFallthroughProxy(t, peerAddr(down), claimsC))
	sd := newStandaloneDiag(t, elmC, mng, addrC, peerAddr(peer))

	fr2 := newTaggedInviteReq(t, uriFor(addrC), uriFor(peerAddr(peer)), "foreign-std")
	fr2ID := reqCallID(t, fr2.Message())
	sendReq(t, peer, addrC, fr2)
	fwd2, fwdSrc2 := readReq(t, down)
	if mtd := fwd2.Method(); !mtd.Equal(sip.RequestMethodInvite) {
		t.Fatalf("proxied method = %v, want INVITE", mtd)
	}
	if got := reqCallID(t, fwd2.Message()); got != fr2ID {
		t.Fatalf("proxied Call-ID = %q, want %q", got, fr2ID)
	}
	if got := reqToTag(fwd2.Message()); got != "foreign-std" {
		t.Fatalf("proxied To tag = %q, want %q", got, "foreign-std")
	}
	respondUDP(t, down, fwd2.Message(), fwdSrc2, sip.ResponseStatusBusyHere)
	readTxAck(t, down, fr2ID)
	readResMatching(t, peer, "proxied INVITE decline #2", func(res *sip.Response) bool {
		if resHasCallID(res, fr2ID) && res.Status.Equal(sip.ResponseStatusCallTransactionDoesNotExist) {
			t.Fatalf("local 481 for the foreign INVITE, want fallthrough to the proxy")
		}
		return res.Status.Equal(sip.ResponseStatusBusyHere) && resHasCallID(res, fr2ID)
	})

	sendReq(t, peer, addrC, newInDiagBye(t, uriFor(addrC), sd.ID(), 55))
	readResMatching(t, peer, "standalone BYE response", func(res *sip.Response) bool {
		return res.Status.Equal(sip.ResponseStatusOK) && resCSeqIsBye(res) && resHasCallID(res, sd.ID().CallID)
	})
	waitChan(t, sd.Done(), "sd.Done()")

	claimed := claimsC.getReqs()
	if len(claimed) != 1 {
		t.Fatalf("proxy claimed %d requests, want exactly the foreign INVITE", len(claimed))
	}
	if mtd := claimed[0].Method; !mtd.Equal(sip.RequestMethodInvite) || reqCallID(t, claimed[0]) != fr2ID {
		t.Fatalf("proxy claimed %v %q, want INVITE %q", mtd, reqCallID(t, claimed[0]), fr2ID)
	}
}

// earlyMediaLeg bundles the two-element loopback fixture for the
// early-media cases: caller element A runs the outgoing operation, callee
// element B holds the incoming invite responder, and each side's early
// dialog is published to a stand-in application channel.
type earlyMediaLeg struct {
	op        *useragent.InviteOperation
	gotIn     chan *useragent.IncomingInvite
	uacEarly  chan *dialog.Dialog
	uacBody   chan useragent.Body
	uasEarly  chan *dialog.Dialog
	canceled  chan struct{}
	invite487 chan struct{}
	txrB      *wireTxRecorder
	tapA      *wireTap
}

// newEarlyMediaLeg mounts both agents and starts the outbound INVITE
// with an opaque offer.
func newEarlyMediaLeg(tb testing.TB) *earlyMediaLeg {
	tb.Helper()

	leg := &earlyMediaLeg{
		gotIn:     make(chan *useragent.IncomingInvite, 1),
		uacEarly:  make(chan *dialog.Dialog, 1),
		uacBody:   make(chan useragent.Body, 1),
		uasEarly:  make(chan *dialog.Dialog, 1),
		canceled:  make(chan struct{}),
		invite487: make(chan struct{}, 1),
	}

	// The 487 marker signals the callee's INVITE server transaction
	// answered the CANCEL — a concrete event in place of polling the
	// outbound response tap.
	out487 := sip.StdMessageInterceptor{
		OutboundResponseInterceptor: sip.OutboundResponseInterceptorFunc(func(
			ctx context.Context,
			next sip.ResponseSender,
			res *sip.ResponseEnvelope,
			opts ...sip.SendResponseOptions,
		) error {
			if res.Status() == sip.ResponseStatusRequestTerminated {
				select {
				case leg.invite487 <- struct{}{}:
				default:
				}
			}
			return errors.Wrap(next.SendResponse(ctx, res, opts...))
		}),
	}

	leg.txrB = &wireTxRecorder{}
	endpointB := newWireUAWithLocContact(tb, nil, useragent.Options{
		OnInvite: func(_ context.Context, in *useragent.IncomingInvite) {
			in.OnCancel(func() { close(leg.canceled) })
			leg.gotIn <- in
		},
		Components: []sip.ElementComponent{out487, leg.txrB},
	})
	addrB := endpointB.addr
	endpointB.ua.BindDialogHandler(useragent.DialogHandlerFunc(func(_ context.Context, d *dialog.Dialog) { leg.uasEarly <- d }))

	endpointA := newWireUAWithLocContact(tb, nil, useragent.Options{})
	leg.tapA = newWireTap(tb, endpointA.elm)
	uaA := endpointA.ua

	op, err := uaA.DoInvite(tb.Context(), uriFor(addrB), useragent.InviteOptions{
		Timing: earlyMediaTiming,
		Offer:  inviteOffer,
		OnEarlyMedia: func(_ context.Context, d *dialog.Dialog, b useragent.Body) {
			leg.uacEarly <- d
			leg.uacBody <- b
		},
	})
	if err != nil {
		tb.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
	}
	leg.op = op
	return leg
}

// holdEarly sends the provisional detached answer and waits until both
// application stand-ins started media on the early dialog; the final
// INVITE decision is still open on return.
func (leg *earlyMediaLeg) holdEarly(tb testing.TB) (in *useragent.IncomingInvite, uacD, uasD *dialog.Dialog) {
	tb.Helper()

	in = waitIncoming(tb, leg.gotIn)
	if err := in.Progress(tb.Context(), useragent.ProgressOptions{Body: inviteAnswer}); err != nil {
		tb.Fatalf("IncomingInvite.Progress() error = %v, want nil", err)
	}
	uacD = testutil.WaitResult(tb, leg.uacEarly, "caller early-media dialog")
	body := testutil.WaitResult(tb, leg.uacBody, "caller early-media body")
	if !bytes.Equal(body.Data, inviteAnswer.Data) || body.ContentType != inviteAnswer.ContentType {
		tb.Fatalf("early media body = %+v, want %+v", body, inviteAnswer)
	}
	uasD = testutil.WaitResult(tb, leg.uasEarly, "callee early dialog")

	if v := uacD.Snapshot(); v.State != dialog.StateEarly {
		tb.Fatalf("caller early dialog state = %v, want %v", v.State, dialog.StateEarly)
	}
	if v := uasD.Snapshot(); v.State != dialog.StateEarly {
		tb.Fatalf("callee early dialog state = %v, want %v", v.State, dialog.StateEarly)
	}
	if got := len(leg.op.Sessions()); got != 0 {
		tb.Fatalf("sessions before the final decision = %d, want 0", got)
	}
	return in, uacD, uasD
}

// TestUserAgent_InviteEarlyMediaLoopback_Integration proves a detached provisional
// answer can carry bidirectional early media on both sides while the
// final decision is held — and that the very same early Dialog object is
// what CANCEL releases or Accept promotes. No RTP is simulated: only
// signaling and lifecycle.
//
//nolint:paralleltest // real UDP exchanges with millisecond transaction timers flake under -race load
func TestUserAgent_InviteEarlyMediaLoopback_Integration(t *testing.T) {
	// Cancel ends the exchange with 487: no confirmed session, no BYE,
	// and the early dialogs both sides held are finished.
	t.Run("cancel releases early media", func(t *testing.T) { //nolint:paralleltest // wire timers flake under -race load
		ctx := t.Context()

		leg := newEarlyMediaLeg(t)
		_, uacD, uasD := leg.holdEarly(t)

		if err := leg.op.Cancel(ctx); err != nil {
			t.Fatalf("InviteOperation.Cancel() error = %v, want nil", err)
		}
		if _, err := leg.op.Wait(ctx); !errors.Is(err, useragent.ErrCanceled) {
			t.Fatalf("InviteOperation.Wait() error = %v, want %v", err, useragent.ErrCanceled)
		}
		if _, err := leg.op.First(ctx); !errors.Is(err, useragent.ErrCanceled) {
			t.Fatalf("InviteOperation.First() error = %v, want %v", err, useragent.ErrCanceled)
		}
		waitChan(t, leg.canceled, "incoming invite OnCancel")

		// Wire truth: exactly one CANCEL left the caller, the claimed
		// 487 left the callee's INVITE server transaction, and no BYE
		// was ever sent.
		// The automatic CANCEL leaves on a detached cleanup scope after the
		// INVITE reaches Proceeding. UDP retransmits can legitimately put
		// more than one CANCEL datagram on the wire, so the logical
		// "exactly one" is proven by the deduplicated server transaction.
		// The outbound tap records the CANCEL before the datagram
		// leaves, so once the callee's OnCancel ran the request is
		// already on the wire — no wait needed.
		if got := countTapReq(leg.tapA.getReqs(), sip.RequestMethodCancel); got < 1 {
			t.Fatalf("outbound CANCELs on the wire = %d, want >= 1", got)
		}
		if got := leg.txrB.serverCount(sip.RequestMethodCancel); got != 1 {
			t.Fatalf("CANCEL server transactions on the callee = %d, want 1", got)
		}
		waitChan(t, leg.invite487, "INVITE 487")
		if got := countTapReq(leg.tapA.getReqs(), sip.RequestMethodBye); got != 0 {
			t.Fatalf("BYE count after cancel = %d, want 0", got)
		}
		if got := len(leg.op.Sessions()); got != 0 {
			t.Fatalf("sessions after cancel = %d, want 0", got)
		}

		// Early media is released with the branch on both ends.
		waitChan(t, uacD.Done(), "uacD.Done()")
		waitChan(t, uasD.Done(), "uasD.Done()")
	})

	// Accept promotes the same early dialogs: the application bindings
	// stay in use and media releases with the session's BYE.
	t.Run("accept promotes same dialog", func(t *testing.T) { //nolint:paralleltest // wire timers flake under -race load
		ctx := t.Context()

		leg := newEarlyMediaLeg(t)
		in, uacD, uasD := leg.holdEarly(t)

		sessB := mustAcceptInvite(ctx, t, in)
		sessA, err := leg.op.First(ctx)
		if err != nil {
			t.Fatalf("InviteOperation.First() error = %v, want nil", err)
		}
		if sessA == nil || sessA.Dialog() == nil {
			t.Fatal("InviteOperation.First() session = nil, want a confirmed session")
		}

		// The very dialogs the media stand-ins opened are the sessions'
		// dialogs — promoted in place, never rebound.
		if sessA.Dialog() != uacD {
			t.Fatal("caller session dialog is not the early-media dialog, want the same binding")
		}
		if sessB.Dialog() != uasD {
			t.Fatal("callee session dialog is not the early dialog, want the same binding")
		}
		if v := uacD.Snapshot(); v.State != dialog.StateConfirmed {
			t.Fatalf("caller dialog state = %v, want %v", v.State, dialog.StateConfirmed)
		}
		if v := uasD.Snapshot(); v.State != dialog.StateConfirmed {
			t.Fatalf("callee dialog state = %v, want %v", v.State, dialog.StateConfirmed)
		}
		if got := leg.op.Sessions(); len(got) != 1 || got[0] != sessA {
			t.Fatalf("InviteOperation.Sessions() = %d sessions, want exactly the published one", len(got))
		}

		var termCnt atomic.Int32
		termCh := make(chan error, 1)
		sessB.BindEventHandler(useragent.SessionEventHandlerFunc(func(ev useragent.SessionEvent) {
			term, ok := ev.(useragent.SessionTerminatedEvent)
			if !ok {
				return
			}
			termCnt.Add(1)
			termCh <- term.Error
		}))
		if err := sessA.Terminate(ctx, nil); err != nil {
			t.Fatalf("Session.Terminate() on sessA error = %v, want nil", err)
		}
		waitChan(t, sessA.Done(), "sessA.Done()")
		waitChan(t, sessB.Done(), "sessB.Done()")
		waitChan(t, uacD.Done(), "uacD.Done()")
		waitChan(t, uasD.Done(), "uasD.Done()")
		if err := testutil.WaitResult(t, termCh, "termination outcome"); err != nil {
			t.Fatalf("termination outcome = %v, want nil", err)
		}
		if got := termCnt.Load(); got != 1 {
			t.Fatalf("terminated handler calls = %d, want 1", got)
		}
	})
}
