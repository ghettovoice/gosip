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
	"github.com/ghettovoice/gosip/internal/testutil/siptest"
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
func newWireTap(tb testing.TB, elm *sip.Element) *wireTap {
	tb.Helper()

	tap := &wireTap{}
	unbind := elm.UseComponent(sip.StdMessageInterceptor{
		OutboundRequestInterceptor:  sip.OutboundRequestInterceptorFunc(tap.outReq),
		OutboundResponseInterceptor: sip.OutboundResponseInterceptorFunc(tap.outRes),
	})
	if unbind == nil {
		tb.Fatal("elm.UseComponent() unbind = nil, want non-nil")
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

// countSrvTxs returns how many live server transactions on
// elm carry method.
func countSrvTxs(elm *sip.Element, method sip.RequestMethod) int {
	var num int
	for tx := range elm.AllServerTransactions() {
		if tx.Request().Method().Equal(method) {
			num++
		}
	}
	return num
}

// assertNoTx fails when elm holds any transaction — client or
// server — for method.
func assertNoTx(tb testing.TB, elm *sip.Element, method sip.RequestMethod) {
	tb.Helper()

	for tx := range elm.AllClientTransactions() {
		if tx.Request().Method().Equal(method) {
			tb.Fatalf("unexpected %v client transaction %v", method, tx.Key())
		}
	}
	for tx := range elm.AllServerTransactions() {
		if tx.Request().Method().Equal(method) {
			tb.Fatalf("unexpected %v server transaction %v", method, tx.Key())
		}
	}
}

// newPortedUDPElem mirrors siptest.NewLoopbackUDPElement but
// advertises the host:0 public-address placeholder: the transport
// merges the listener's real port into every Via sent-by, so responses
// to element-originated requests route back by address alone — the
// realistically configured counterpart for tests whose two real
// elements exchange requests.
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
			tb.Errorf("elm.Close() error = %v, want nil", err)
		}
	})

	tp, err := transport.NewConnLessTransport(meta, transport.TransportOptions{
		PublicAddr: sip.MakeHostPortAddr(host, 0),
	})
	if err != nil {
		tb.Fatalf("transport.NewConnLessTransport() error = %v, want nil", err)
	}
	if err := elm.TrackTransport(tp); err != nil {
		tb.Fatalf("elm.TrackTransport() error = %v, want nil", err)
	}
	lis, err := elm.Listen(tb.Context(), "UDP", host+":0")
	if err != nil {
		tb.Fatalf("elm.Listen() error = %v, want nil", err)
	}

	srvDone := make(chan error, 1)
	go func() {
		srvDone <- lis.Serve(context.WithoutCancel(tb.Context()))
	}()
	tb.Cleanup(func() {
		if err := lis.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			tb.Errorf("lis.Close() error = %v, want nil", err)
		}
		select {
		case err := <-srvDone:
			if err != nil &&
				!errors.Is(err, net.ErrClosed) &&
				!errors.Is(err, context.Canceled) &&
				!errors.Is(err, transport.ErrTransportClosed) &&
				!errors.Is(err, transport.ErrNetworkClosed) {
				tb.Errorf("lis.Serve() error = %v, want transport closed", err)
			}
		case <-time.After(cleanupTimeout):
			tb.Error("lis.Serve() did not stop within the cleanup timeout")
		}
	})

	return elm, lis.LocalAddr()
}

// mountComp mounts comp on elm and fails when the element refuses.
func mountComp(tb testing.TB, elm *sip.Element, comp sip.ElementComponent) {
	tb.Helper()

	if unbind := elm.UseComponent(comp); unbind == nil {
		tb.Fatal("elm.UseComponent() unbind = nil, want non-nil")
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
		tb.Fatalf("Accept() error = %v, want nil", got.err)
	}
	if got.sess == nil || got.sess.Dialog() == nil {
		tb.Fatal("Accept() session = nil, want a routable session")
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
		{"CallerCloses", true},
		{"CalleeCloses", false},
	} {
		t.Run(tc.name, func(t *testing.T) { //nolint:paralleltest // wire timers flake under -race load
			ctx := t.Context()

			elmA, addrA := newPortedUDPElem(t, sip.UDPMetadata())
			elmB, addrB := newPortedUDPElem(t, sip.UDPMetadata())
			tapA := newWireTap(t, elmA)
			tapB := newWireTap(t, elmB)

			negB := &scriptNegotiator{offer: inviteAnswer}
			accepted := make(chan acceptResult, 1)
			uaB := newInviteUA(t, useragent.Options{
				Contact:    uriFor(addrB),
				Negotiator: negB,
				OnInvite: func(_ context.Context, in *useragent.IncomingInvite) {
					go func() {
						sess, err := in.Accept(ctx)
						accepted <- acceptResult{sess: sess, err: err}
					}()
				},
			})
			mountComp(t, elmB, uaB)

			negA := &scriptNegotiator{offer: inviteOffer}
			uaA := newInviteUA(t, useragent.Options{
				Contact:    uriFor(addrA),
				Negotiator: negA,
			})
			mountComp(t, elmA, uaA)

			op, err := uaA.Invite(sip.ContextWithElement(ctx, elmA), uriFor(addrB), useragent.InviteOptions{
				Timing: fastInviteTiming,
			})
			if err != nil {
				t.Fatalf("Invite() error = %v, want nil", err)
			}
			sessA, err := op.First(ctx)
			if err != nil {
				t.Fatalf("op.First() error = %v, want nil", err)
			}
			if sessA == nil || sessA.Dialog() == nil {
				t.Fatal("op.First() session = nil, want a confirmed session")
			}
			got := testutil.WaitResult(t, accepted, "accepted session")
			if got.err != nil {
				t.Fatalf("Accept() error = %v, want nil", got.err)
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
			assertNoTx(t, elmA, sip.RequestMethodAck)
			assertNoTx(t, elmB, sip.RequestMethodAck)
			waitChan(t, sessB.Dialog().Acknowledged(), "sessB.Dialog().Acknowledged()")

			// Whichever role closes, the BYE leaves through one client
			// exchange and is answered by exactly one server transaction
			// on the peer's element.
			var closer, other *useragent.Session
			var closerTap, otherTap *wireTap
			var otherElm *sip.Element
			if tc.callerCloses {
				closer, other, closerTap, otherTap, otherElm = sessA, sessB, tapA, tapB, elmB
			} else {
				closer, other, closerTap, otherTap, otherElm = sessB, sessA, tapB, tapA, elmA
			}
			var termCnt atomic.Int32
			termCh := make(chan error, 1)
			other.BindTerminatedHandler(func(err error) {
				termCnt.Add(1)
				termCh <- err
			})
			if err := closer.Terminate(ctx, nil); err != nil {
				t.Fatalf("Terminate() error = %v, want nil", err)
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
			if got := countSrvTxs(otherElm, sip.RequestMethodBye); got != 1 {
				t.Fatalf("BYE server transactions on the peer element = %d, want 1", got)
			}
		})
	}
}

// TestUserAgent_DialogProxyFallthrough_Integration proves inbound dispatch order on
// a composed element: with the proxy mounted after the agent, a foreign
// tagged INVITE passes through the manager and the agent claims to reach
// the proxy unchanged — no locally generated 481 — while an owned
// in-dialog BYE lands on the dialog and never reaches the proxy. The
// second arm repeats the proof with a standalone dialog.Manager mounted
// directly and no user agent at all.
//
//nolint:paralleltest // real UDP exchanges with millisecond transaction timers flake under -race load
func TestUserAgent_DialogProxyFallthrough_Integration(t *testing.T) {
	ctx := t.Context()

	peer := newRawPeer(t)
	down := newRawPeer(t)

	// Arm 1: user agent mounted, proxy after it.
	elmA, addrA := siptest.NewLoopbackUDPElement(t, sip.UDPMetadata())
	gotIn := make(chan *useragent.IncomingInvite, 1)
	ua := newInviteUA(t, useragent.Options{
		Contact: uriFor(addrA),
		OnInvite: func(_ context.Context, in *useragent.IncomingInvite) {
			gotIn <- in
		},
	})
	mountComp(t, elmA, ua)
	claimsA := &wireTap{}
	mountComp(t, elmA, newFallthroughProxy(t, peerAddr(down), claimsA))

	// A foreign tagged INVITE is claimed by neither the dialog manager
	// nor the agent: the proxy takes it and forwards it untouched.
	fr1 := newTaggedInviteReq(t, uriFor(addrA), uriFor(peerAddr(peer)), "foreign-ua")
	fr1ID := reqCallID(t, fr1.Message())
	sendReq(t, peer, addrA, fr1)
	fwd, fwdSrc := readReq(t, down)
	if mtd := fwd.Method(); !mtd.Equal(sip.RequestMethodInvite) {
		t.Fatalf("proxied method = %v, want INVITE", mtd)
	}
	if got := reqCallID(t, fwd.Message()); got != fr1ID {
		t.Fatalf("proxied Call-ID = %q, want %q", got, fr1ID)
	}
	if got := reqToTag(fwd.Message()); got != "foreign-ua" {
		t.Fatalf("proxied To tag = %q, want %q", got, "foreign-ua")
	}
	respondUDP(t, down, fwd.Message(), fwdSrc, sip.ResponseStatusBusyHere)
	// A non-2xx final makes the proxy's INVITE client transaction emit the
	// hop-by-hop ACK itself (RFC 3261): read it off so the stale datagram
	// cannot poison this peer's next read.
	readTxAck(t, down, fr1ID)
	// The upstream answer is the proxied downstream 486; a locally
	// generated 481 for this Call-ID fails the test on sight.
	readResMatching(t, peer, "proxied INVITE decline", func(res *sip.Response) bool {
		if resHasCallID(res, fr1ID) && res.Status.Equal(sip.ResponseStatusCallTransactionDoesNotExist) {
			t.Fatalf("local 481 for the foreign INVITE, want fallthrough to the proxy")
		}
		return res.Status.Equal(sip.ResponseStatusBusyHere) && resHasCallID(res, fr1ID)
	})

	// A live session belongs to the agent's own dialog manager.
	inv := newInviteReq(t, uriFor(addrA), uriFor(peerAddr(peer)))
	sendReq(t, peer, addrA, inv)
	in := waitIncoming(t, gotIn)
	sess := mustAcceptInvite(ctx, t, in)
	id := sess.Dialog().ID()
	invSeqNum := inviteSeq(t, inv)
	sendReq(t, peer, addrA, newDiagReq(t, uriFor(addrA), id, sip.RequestMethodAck, invSeqNum))
	waitChan(t, sess.Dialog().Acknowledged(), "sess.Dialog().Acknowledged()")

	// An owned BYE reaches the dialog and is answered statefully; it is
	// never offered to the proxy.
	sendReq(t, peer, addrA, newDiagReq(t, uriFor(addrA), id, sip.RequestMethodBye, invSeqNum+1))
	readResMatching(t, peer, "owned BYE response", func(res *sip.Response) bool {
		return res.Status.Equal(sip.ResponseStatusOK) && resCSeqIsBye(res) && resHasCallID(res, id.CallID)
	})
	waitChan(t, sess.Done(), "sess.Done()")

	claimed := claimsA.getReqs()
	if len(claimed) != 1 {
		t.Fatalf("proxy claimed %d requests, want exactly the foreign INVITE", len(claimed))
	}
	if mtd := claimed[0].Method; !mtd.Equal(sip.RequestMethodInvite) || reqCallID(t, claimed[0]) != fr1ID {
		t.Fatalf("proxy claimed %v %q, want INVITE %q", mtd, reqCallID(t, claimed[0]), fr1ID)
	}

	// Arm 2: standalone dialog.Manager and proxy, no user agent.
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

	claimed = claimsC.getReqs()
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
	elmB      *sip.Element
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

	elmA, addrA := newPortedUDPElem(tb, sip.UDPMetadata())
	elmB, addrB := newPortedUDPElem(tb, sip.UDPMetadata())
	leg.elmB = elmB
	leg.tapA = newWireTap(tb, elmA)
	// The 487 marker signals the callee's INVITE server transaction
	// answered the CANCEL — a concrete event in place of polling the
	// outbound response tap.
	unbindOut := elmB.UseComponent(sip.StdMessageInterceptor{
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
	})
	if unbindOut == nil {
		tb.Fatal("elmB.UseComponent() unbind = nil, want non-nil")
	}
	tb.Cleanup(unbindOut)

	uaB := newInviteUA(tb, useragent.Options{
		Contact: uriFor(addrB),
		OnInvite: func(_ context.Context, in *useragent.IncomingInvite) {
			in.OnCancel(func() { close(leg.canceled) })
			leg.gotIn <- in
		},
	})
	mountComp(tb, elmB, uaB)
	uaB.BindDialogHandler(func(_ context.Context, d *dialog.Dialog) { leg.uasEarly <- d })

	uaA := newInviteUA(tb, useragent.Options{Contact: uriFor(addrA)})
	mountComp(tb, elmA, uaA)

	op, err := uaA.Invite(sip.ContextWithElement(tb.Context(), elmA), uriFor(addrB), useragent.InviteOptions{
		Timing: earlyMediaTiming,
		Offer:  inviteOffer,
		OnEarlyMedia: func(_ context.Context, d *dialog.Dialog, b useragent.Body) {
			leg.uacEarly <- d
			leg.uacBody <- b
		},
	})
	if err != nil {
		tb.Fatalf("Invite() error = %v, want nil", err)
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
		tb.Fatalf("Progress() error = %v, want nil", err)
	}
	uacD = testutil.WaitResult(tb, leg.uacEarly, "caller early-media dialog")
	body := testutil.WaitResult(tb, leg.uacBody, "caller early-media body")
	if !bytes.Equal(body.Data, inviteAnswer.Data) || body.ContentType != inviteAnswer.ContentType {
		tb.Fatalf("early media body = %+v, want %+v", body, inviteAnswer)
	}
	uasD = testutil.WaitResult(tb, leg.uasEarly, "callee early dialog")

	if v := uacD.View(); v.State != dialog.StateEarly {
		tb.Fatalf("caller early dialog state = %v, want %v", v.State, dialog.StateEarly)
	}
	if v := uasD.View(); v.State != dialog.StateEarly {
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
	t.Run("CancelReleasesEarlyMedia", func(t *testing.T) { //nolint:paralleltest // wire timers flake under -race load
		ctx := t.Context()

		leg := newEarlyMediaLeg(t)
		_, uacD, uasD := leg.holdEarly(t)

		if err := leg.op.Cancel(ctx); err != nil {
			t.Fatalf("Cancel() error = %v, want nil", err)
		}
		if _, err := leg.op.Wait(ctx); !errors.Is(err, useragent.ErrCanceled) {
			t.Fatalf("op.Wait() error = %v, want %v", err, useragent.ErrCanceled)
		}
		if _, err := leg.op.First(ctx); !errors.Is(err, useragent.ErrCanceled) {
			t.Fatalf("op.First() error = %v, want %v", err, useragent.ErrCanceled)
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
		if got := countSrvTxs(leg.elmB, sip.RequestMethodCancel); got != 1 {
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
	t.Run("AcceptPromotesSameDialog", func(t *testing.T) { //nolint:paralleltest // wire timers flake under -race load
		ctx := t.Context()

		leg := newEarlyMediaLeg(t)
		in, uacD, uasD := leg.holdEarly(t)

		sessB := mustAcceptInvite(ctx, t, in)
		sessA, err := leg.op.First(ctx)
		if err != nil {
			t.Fatalf("op.First() error = %v, want nil", err)
		}
		if sessA == nil || sessA.Dialog() == nil {
			t.Fatal("op.First() session = nil, want a confirmed session")
		}

		// The very dialogs the media stand-ins opened are the sessions'
		// dialogs — promoted in place, never rebound.
		if sessA.Dialog() != uacD {
			t.Fatal("caller session dialog is not the early-media dialog, want the same binding")
		}
		if sessB.Dialog() != uasD {
			t.Fatal("callee session dialog is not the early dialog, want the same binding")
		}
		if v := uacD.View(); v.State != dialog.StateConfirmed {
			t.Fatalf("caller dialog state = %v, want %v", v.State, dialog.StateConfirmed)
		}
		if v := uasD.View(); v.State != dialog.StateConfirmed {
			t.Fatalf("callee dialog state = %v, want %v", v.State, dialog.StateConfirmed)
		}
		if got := leg.op.Sessions(); len(got) != 1 || got[0] != sessA {
			t.Fatalf("Sessions() = %d sessions, want exactly the published one", len(got))
		}

		var termCnt atomic.Int32
		termCh := make(chan error, 1)
		sessB.BindTerminatedHandler(func(err error) {
			termCnt.Add(1)
			termCh <- err
		})
		if err := sessA.Terminate(ctx, nil); err != nil {
			t.Fatalf("Terminate() error = %v, want nil", err)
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

// TestUserAgent_InviteSharedIngress_Integration proves the agent-owned dialog
// manager is shared across every element the agent is mounted on: an
// owned in-dialog BYE arriving on element B is routed to the session
// established through element A and answered by B's server transaction,
// while outbound session requests keep originating from A.
//
//nolint:paralleltest // real UDP exchanges with millisecond transaction timers flake under -race load
func TestUserAgent_InviteSharedIngress_Integration(t *testing.T) {
	ctx := t.Context()

	elmA, addrA := newPortedUDPElem(t, sip.UDPMetadata())
	elmB, addrB := newPortedUDPElem(t, sip.UDPMetadata())
	tapA := newWireTap(t, elmA)
	tapB := newWireTap(t, elmB)

	gotIn := make(chan *useragent.IncomingInvite, 1)
	ua := newInviteUA(t, useragent.Options{
		Contact:  uriFor(addrA),
		OnInvite: func(_ context.Context, in *useragent.IncomingInvite) { gotIn <- in },
	})
	mountComp(t, elmA, ua)
	mountComp(t, elmB, ua)

	// The peer establishes the session through element A only.
	peer := newRawPeer(t)
	invite := newInviteReq(t, uriFor(addrA), uriFor(peerAddr(peer)))
	sendReq(t, peer, addrA, invite)
	in := waitIncoming(t, gotIn)
	sess := mustAcceptInvite(ctx, t, in)
	id := sess.Dialog().ID()
	invSeqNum := inviteSeq(t, invite)
	sendReq(t, peer, addrA, newDiagReq(t, uriFor(addrA), id, sip.RequestMethodAck, invSeqNum))
	waitChan(t, sess.Dialog().Acknowledged(), "sess.Dialog().Acknowledged()")

	// Session.Request originates from the dialog's own element A even
	// though the agent is also mounted on B.
	type infoOutcome struct {
		res *sip.ResponseEnvelope
		err error
	}
	infoCh := make(chan infoOutcome, 1)
	go func() {
		res, err := sess.Request(ctx, sip.RequestMethodInfo)
		infoCh <- infoOutcome{res: res, err: err}
	}()
	infoReq, infoSrc := readReq(t, peer)
	if mtd := infoReq.Method(); !mtd.Equal(sip.RequestMethodInfo) {
		t.Fatalf("peer received %v, want INFO", mtd)
	}
	respondUDP(t, peer, infoReq.Message(), infoSrc, sip.ResponseStatusOK)
	if got := testutil.WaitResult(t, infoCh, "sess.Request result"); got.err != nil {
		t.Fatalf("sess.Request(INFO) error = %v, want nil", got.err)
	} else if sts := got.res.Status(); !sts.Equal(sip.ResponseStatusOK) {
		t.Fatalf("INFO response status = %v, want %v", sts, sip.ResponseStatusOK)
	}
	if findTapReq(tapA.getReqs(), sip.RequestMethodInfo) == nil {
		t.Fatal("outbound INFO not observed on element A")
	}
	if got := len(tapB.getReqs()); got != 0 {
		t.Fatalf("%d outbound requests on element B, want 0 — the dialog stays bound to A", got)
	}

	// The remote BYE arrives on element B preserving dialog identity and
	// remote CSeq: the shared manager claims it there and B's server
	// transaction answers.
	var termCnt atomic.Int32
	termCh := make(chan error, 1)
	sess.BindTerminatedHandler(func(err error) {
		termCnt.Add(1)
		termCh <- err
	})
	bye := newDiagReq(t, uriFor(addrB), id, sip.RequestMethodBye, invSeqNum+1)
	byeKey, err := sip.MakeServerTransactionKey(bye.Message())
	if err != nil {
		t.Fatalf("sip.MakeServerTransactionKey() error = %v, want nil", err)
	}
	sendReq(t, peer, addrB, bye)
	readResMatching(t, peer, "BYE response via B", func(res *sip.Response) bool {
		return res.Status.Equal(sip.ResponseStatusOK) && resCSeqIsBye(res) && resHasCallID(res, id.CallID)
	})
	if _, ok := elmB.LoadServerTransaction(byeKey); !ok {
		t.Fatal("BYE server transaction missing on element B, want the 200 sent through it")
	}
	if _, ok := elmA.LoadServerTransaction(byeKey); ok {
		t.Fatal("BYE server transaction created on element A, want ingress on B only")
	}

	waitChan(t, sess.Done(), "sess.Done()")
	if err := testutil.WaitResult(t, termCh, "termination outcome"); err != nil {
		t.Fatalf("termination outcome = %v, want nil", err)
	}
	if got := termCnt.Load(); got != 1 {
		t.Fatalf("terminated handler calls = %d, want 1", got)
	}
}
