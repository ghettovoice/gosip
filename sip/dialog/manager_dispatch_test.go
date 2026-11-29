package dialog_test

import (
	"context"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/internal/testutil/siptest"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/transport"
)

// peerMsg is one datagram outcome read by the wire peer.
type peerMsg struct {
	msg sip.Message
	src netip.AddrPort
	err error
}

// wirePeer is a raw loopback UDP endpoint driving a managed dialog from
// the network side: it writes rendered requests to an element listener
// and parses inbound datagrams itself, so it can delay, retransmit, or
// suppress responses at will. A single pump goroutine reads the socket
// once and classifies datagrams into typed queues, so concurrent test
// helpers can never consume a message meant for another reader.
type wirePeer struct {
	conn  *net.UDPConn
	addr  netip.AddrPort
	reqCh chan peerMsg
	resCh chan peerMsg
}

func newWirePeer(tb testing.TB) *wirePeer {
	tb.Helper()

	conn := udpListener(tb)
	udp, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok {
		tb.Fatalf("peer listener addr type = %T, want *net.UDPAddr", conn.LocalAddr())
	}

	p := &wirePeer{
		conn:  conn,
		addr:  udp.AddrPort(),
		reqCh: make(chan peerMsg, 64),
		resCh: make(chan peerMsg, 64),
	}
	go p.pump()
	return p
}

// pump reads every inbound datagram once and routes it by message type
// until the socket closes.
func (p *wirePeer) pump() {
	for {
		buf := make([]byte, 1<<16)
		n, src, err := p.conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			return
		}

		msg, err := sip.ParseMessage(buf[:n])
		if err != nil {
			continue
		}

		got := peerMsg{msg: msg, src: src}
		if _, ok := msg.(*sip.Request); ok {
			p.reqCh <- got
		} else {
			p.resCh <- got
		}
	}
}

// next dequeues one queued message within the timeout; it reports a
// timeout error rather than failing so helper goroutines can use it.
func (p *wirePeer) next(q chan peerMsg, timeout time.Duration) peerMsg {
	tmr := time.NewTimer(timeout)
	defer tmr.Stop()
	select {
	case got := <-q:
		return got
	case <-tmr.C:
		return peerMsg{err: os.ErrDeadlineExceeded}
	}
}

// send renders msg to the element listening on dst.
func (p *wirePeer) send(tb testing.TB, msg *sip.Request, dst netip.AddrPort) {
	tb.Helper()

	if _, err := p.conn.WriteToUDPAddrPort([]byte(msg.Render()), dst); err != nil {
		tb.Fatalf("peer send %v error = %v, want nil", msg.Method, err)
	}
}

// recvReq returns the next inbound request within the timeout.
func (p *wirePeer) recvReq(timeout time.Duration) peerMsg {
	return p.next(p.reqCh, timeout)
}

// recvRes returns the next inbound response carrying callID within the
// timeout, skipping requests and responses for other calls so stale
// transaction retransmissions cannot satisfy a later assertion.
func (p *wirePeer) recvRes(timeout time.Duration, callID string) peerMsg {
	deadline := time.Now().Add(timeout)
	for {
		got := p.next(p.resCh, time.Until(deadline))
		if got.err != nil {
			return got
		}

		res := got.msg.(*sip.Response)
		if cid, ok := res.Headers.CallID(); ok && string(cid) == callID {
			return got
		}
	}
}

// reply renders a 200 response to req and sends it to src.
func (p *wirePeer) reply(req *sip.Request, src netip.AddrPort) error {
	res, err := req.NewResponse(sip.ResponseStatusOK)
	if err != nil {
		return err
	}

	_, err = p.conn.WriteToUDPAddrPort([]byte(res.Render()), src)
	return err
}

// readRes parses the next inbound response carrying callID.
func (p *wirePeer) readRes(tb testing.TB, callID string) *sip.Response {
	tb.Helper()

	got := p.recvRes(5*time.Second, callID)
	if got.err != nil {
		tb.Fatalf("peer read error = %v, want a %s response datagram", got.err, callID)
	}
	return got.msg.(*sip.Response)
}

// tryRead waits briefly for an unexpected datagram.
func (p *wirePeer) tryRead(tb testing.TB) (sip.Message, bool) {
	tb.Helper()

	tmr := time.NewTimer(200 * time.Millisecond)
	defer tmr.Stop()
	select {
	case got := <-p.reqCh:
		return got.msg, true
	case got := <-p.resCh:
		return got.msg, true
	case <-tmr.C:
		return nil, false
	}
}

// sameReq reports whether two parsed requests belong to the same
// transaction: identical Call-ID, top Via branch, and CSeq. A client
// transaction on unreliable transport retransmits such a request until
// its response is absorbed, which is lawful wire behavior.
func sameReq(a, b *sip.Request) bool {
	if a.Method != b.Method {
		return false
	}

	if cid, ok := a.Headers.CallID(); !ok {
		return false
	} else if oid, ok := b.Headers.CallID(); !ok || cid != oid {
		return false
	}

	av, _ := a.Headers.FirstVia()
	bv, _ := b.Headers.FirstVia()
	if av == nil || bv == nil {
		return false
	}

	ab, _ := av.Branch()
	bb, _ := bv.Branch()
	if ab != bb {
		return false
	}

	ac, _ := a.Headers.CSeq()
	bc, _ := b.Headers.CSeq()
	return ac != nil && bc != nil && ac.SeqNum == bc.SeqNum
}

// expectOnlyRetransmits drains the peer's queues for dur: the only
// acceptable inbound traffic is a retransmission of first — the same
// request repeated by the shared close transaction until the peer's
// response is absorbed. Any other message fails the test.
func (p *wirePeer) expectOnlyRetransmits(tb testing.TB, first *sip.Request, dur time.Duration) {
	tb.Helper()

	tmr := time.NewTimer(dur)
	defer tmr.Stop()

	for {
		select {
		case got := <-p.reqCh:
			req, ok := got.msg.(*sip.Request)
			if !ok || !sameReq(req, first) {
				tb.Fatalf("peer received %v after close, want only retransmissions of the shared BYE", got.msg)
			}
		case got := <-p.resCh:
			tb.Fatalf("peer received response %v after close, want only BYE retransmissions", got.msg.(*sip.Response).Status)
		case <-tmr.C:
			return
		}
	}
}

// serve answers every inbound request with 200 until ctx ends. It runs
// on its own goroutine so it can race test traffic.
func (p *wirePeer) serve(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case got := <-p.reqCh:
			if got.err != nil {
				return
			}

			req := got.msg.(*sip.Request)
			if req.Method == sip.RequestMethodAck || req.Method == sip.RequestMethodCancel {
				continue
			}

			_ = p.reply(req, got.src)
		}
	}
}

// pairEnv wires one shared manager onto two live loopback UDP elements
// and keeps them with their listen addresses.
type pairEnv struct {
	mng          *dialog.Manager
	elmA, elmB   *sip.Element
	addrA, addrB netip.AddrPort
}

// managedPair builds the wired pair.
func managedPair(tb testing.TB) pairEnv {
	tb.Helper()

	elmA, addrA := siptest.NewLoopbackUDPElement(tb, sip.UDPMetadata())
	elmB, addrB := siptest.NewLoopbackUDPElement(tb, sip.UDPMetadata())
	mng := &dialog.Manager{}
	elmA.UseComponent(mng)
	elmB.UseComponent(mng)
	return pairEnv{mng, elmA, elmB, addrA, addrB}
}

// peerURI renders addr as the peer's SIP URI with the given user.
func peerURI(addr netip.AddrPort, user string) *sip.URI {
	return &sip.URI{
		User: sip.MakeUserInfo(user),
		Addr: sip.MakeHostPortAddr(addr.Addr().String(), addr.Port()),
	}
}

// managedUAS builds a confirmed callee-side dialog on elm whose remote
// target points at the peer's socket, so the dialog's own outbound
// requests reach the peer. When bindTx is set, the initial INVITE
// server transaction is created on elm through a stateful 200 with the
// given timing, so registration binds it for ACK and Timer L
// observation; the 200 answer itself is sent to a discard address.
func managedUAS(
	tb testing.TB,
	elm *sip.Element,
	elmAddr netip.AddrPort,
	peer *wirePeer,
	callID string,
	timing sip.TimingConfig,
	bindTx bool,
) *dialog.Dialog {
	tb.Helper()

	calleeURI := &sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("bob.example.test")}
	inv, err := sip.NewRequest(sip.RequestMethodInvite,
		calleeURI,
		&sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("alice.example.test")},
		calleeURI,
		sip.RequestOptions{CallID: callID, LocalTag: "alice", SeqNum: testInviteSeq},
	)
	if err != nil {
		tb.Fatalf("sip.NewRequest(INVITE) error = %v, want nil", err)
	}
	inv.Headers.Set(header.Contact{{URI: peerURI(peer.addr, "alice")}})
	// The Via sent-by is where the endpoint's responses resolve; pin it
	// to the peer's socket so RFC 18.2.2 routing succeeds.
	via, _ := inv.Headers.FirstVia()
	via.Addr = sip.MakeHostPortAddr(peer.addr.Addr().String(), peer.addr.Port())

	res, err := inv.NewResponse(sip.ResponseStatusOK, sip.ResponseOptions{
		LocalTag: "bob",
		Headers:  sip.Headers{"Contact": {header.Contact{{URI: peerURI(peer.addr, "bob")}}}},
	})
	if err != nil {
		tb.Fatalf("inv.NewResponse() error = %v, want nil", err)
	}
	dlg, err := dialog.NewUAS(elm, inv, res)
	if err != nil {
		tb.Fatalf("dialog.NewUAS() error = %v, want nil", err)
	}

	if bindTx {
		invEnv := sip.NewRequestEnvelope(inv).
			SetTransport(sip.UDPMetadata()).
			SetLocalAddr(elmAddr).
			SetRemoteAddr(netip.MustParseAddrPort("127.0.0.1:9"))
		resEnv, err := invEnv.NewResponse(sip.ResponseStatusOK, sip.ResponseOptions{
			LocalTag: "bob",
			Headers:  sip.Headers{"Contact": {header.Contact{{URI: peerURI(peer.addr, "bob")}}}},
		})
		if err != nil {
			tb.Fatalf("invEnv.NewResponse() error = %v, want nil", err)
		}
		if _, err := elm.SendResponseStateful(tb.Context(), invEnv, resEnv, sip.SendResponseStatefulOptions{Timing: timing}); err != nil {
			tb.Fatalf("elm.SendResponseStateful() error = %v, want nil", err)
		}
	}
	return dlg
}

// managedUAC builds a confirmed caller-side dialog on elm whose remote
// target points at the peer's socket.
func managedUAC(tb testing.TB, elm *sip.Element, peer *wirePeer, callID string) *dialog.Dialog {
	tb.Helper()
	return managedUACRoutes(tb, elm, peer, callID, nil)
}

// managedUACRoutes builds a confirmed caller-side dialog like
// managedUAC, but the establishing response also carries the given
// Record-Route hops so managed sends leave Route fields on the wire.
func managedUACRoutes(tb testing.TB, elm *sip.Element, peer *wirePeer, callID string, rr header.RecordRoute) *dialog.Dialog {
	tb.Helper()

	callerURI := &sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("alice.example.test")}
	calleeURI := &sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("bob.example.test")}
	inv, err := sip.NewRequest(sip.RequestMethodInvite, calleeURI, callerURI, calleeURI, sip.RequestOptions{
		CallID:   callID,
		LocalTag: "alice", SeqNum: testInviteSeq,
	})
	if err != nil {
		tb.Fatalf("sip.NewRequest(INVITE) error = %v, want nil", err)
	}
	inv.Headers.Set(header.Contact{{URI: peerURI(peer.addr, "alice")}})
	res, err := inv.NewResponse(sip.ResponseStatusOK, sip.ResponseOptions{
		LocalTag: "bob",
		Headers:  sip.Headers{"Contact": {header.Contact{{URI: peerURI(peer.addr, "bob")}}}},
	})
	if err != nil {
		tb.Fatalf("inv.NewResponse() error = %v, want nil", err)
	}
	if len(rr) > 0 {
		res.Headers.Set(rr)
	}
	dlg, err := dialog.NewUAC(elm, inv, res)
	if err != nil {
		tb.Fatalf("dialog.NewUAC() error = %v, want nil", err)
	}
	return dlg
}

// wireDiagReq builds an in-dialog request as the element sees it from
// the dialog's remote endpoint: From carries the remote tag, To the
// local tag, Call-ID and CSeq the dialog's.
func wireDiagReq(tb testing.TB, id dialog.ID, method sip.RequestMethod, seq uint, body []byte) *sip.Request {
	tb.Helper()

	opts := sip.RequestOptions{
		CallID:    id.CallID,
		LocalTag:  id.RemoteTag,
		RemoteTag: id.LocalTag,
		SeqNum:    seq,
		RPort:     true,
	}
	if len(body) > 0 {
		opts.Body = body
		opts.Headers = sip.Headers{"Content-Type": {&header.ContentType{Type: "text", Subtype: "plain"}}}
	}

	req, err := sip.NewRequest(method,
		&sip.URI{Addr: sip.MakeHostAddr("target.example.test")},
		&sip.URI{Addr: sip.MakeHostAddr("from.example.test")},
		&sip.URI{Addr: sip.MakeHostAddr("to.example.test")},
		opts,
	)
	if err != nil {
		tb.Fatalf("sip.NewRequest(%v) error = %v, want nil", method, err)
	}
	return req
}

// reqSink records the inbound requests that reach it — those the
// manager passed through to the rest of the chain. The optional hook
// answers the request; the sink claims it otherwise so the element
// sends no rejection. It mounts as the inbound half of a
// [sip.StdMessageInterceptor].
type reqSink struct {
	mu   sync.Mutex
	reqs []*sip.Request
	on   func(context.Context, *sip.RequestEnvelope) error
}

func (s *reqSink) intercept(ctx context.Context, _ sip.RequestReceiver, req *sip.RequestEnvelope) error {
	s.mu.Lock()
	s.reqs = append(s.reqs, req.Message())
	on := s.on
	s.mu.Unlock()

	if on != nil {
		return errors.Wrap(on(ctx, req))
	}
	return nil
}

// setOn replaces the request hook; the interceptor reads it under the
// same mutex so updates race neither with reads nor with each other.
func (s *reqSink) setOn(fn func(context.Context, *sip.RequestEnvelope) error) {
	s.mu.Lock()
	s.on = fn
	s.mu.Unlock()
}

// mount installs the sink after the manager on elm.
func (s *reqSink) mount(elm *sip.Element) {
	elm.UseComponent(sip.StdMessageInterceptor{
		InboundRequestInterceptor: sip.InboundRequestInterceptorFunc(s.intercept),
	})
}

// methods returns the recorded request methods in arrival order.
func (s *reqSink) methods() []sip.RequestMethod {
	s.mu.Lock()
	defer s.mu.Unlock()

	mtds := make([]sip.RequestMethod, 0, len(s.reqs))
	for _, req := range s.reqs {
		mtds = append(mtds, req.Method)
	}
	return mtds
}

// waitFor polls cond until it holds or the deadline expires.
func waitFor(tb testing.TB, what string, cond func() bool) {
	tb.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			tb.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// srvTxFor returns the element's first registered server transaction
// for method, or nil once none is registered — terminated transactions
// are dropped by the transaction manager.
func srvTxFor(elm *sip.Element, method sip.RequestMethod) sip.ServerTransaction {
	for tx := range elm.AllServerTransactions() {
		if tx.Request().Method() == method {
			return tx
		}
	}
	return nil
}

// srvTxMethods lists the methods of the element's live server
// transactions.
func srvTxMethods(elm *sip.Element) []sip.RequestMethod {
	mtds := make([]sip.RequestMethod, 0, 4)
	for tx := range elm.AllServerTransactions() {
		mtds = append(mtds, tx.Request().Method())
	}
	return mtds
}

func TestManager_SharedIngress(t *testing.T) {
	t.Parallel()

	env := managedPair(t)
	peer := newWirePeer(t)

	// A confirmed UAS dialog outbound-bound to A registers in the shared
	// manager; its initial INVITE server transaction lives on A.
	uas := managedUAS(t, env.elmA, env.addrA, peer, "call-shared@example.test", sip.TimingConfig{}, true)
	if err := env.mng.RegisterDialog(uas); err != nil {
		t.Fatalf("mng.RegisterDialog() error = %v, want nil", err)
	}
	id := uas.ID()

	var termCnt atomic.Int32
	termCh := make(chan dialog.Termination, 1)
	uas.BindTerminatedHandler(func(term dialog.Termination) {
		termCnt.Add(1)
		select {
		case termCh <- term:
		default:
		}
	})

	// The remote BYE arrives at B: the shared manager resolves the route
	// by dialog ID, and B's own transaction layer answers it.
	bye := wireDiagReq(t, id, sip.RequestMethodBye, 43, nil)
	peer.send(t, bye, env.addrB)
	if res := peer.readRes(t, "call-shared@example.test"); res.Status != sip.ResponseStatusOK {
		t.Fatalf("BYE response status = %v, want %v", res.Status, sip.ResponseStatusOK)
	}
	testutil.WaitClosed(t, uas.Done(), "uas.Done()")

	var term dialog.Termination
	waitFor(t, "terminated event delivery", func() bool {
		select {
		case term = <-termCh:
			return true
		default:
			return false
		}
	})
	if got := termCnt.Load(); got != 1 {
		t.Fatalf("terminated handler calls = %d, want 1", got)
	}
	if term.Reason != dialog.TerminationRemoteBye {
		t.Fatalf("termination reason = %v, want %v", term.Reason, dialog.TerminationRemoteBye)
	}
	if term.Err != nil {
		t.Fatalf("termination Err = %v, want nil", term.Err)
	}
	if _, ok := env.mng.LookupDialog(id); ok {
		t.Fatal("mng.LookupDialog(terminated) = (_, true), want (_, false): route must retire")
	}

	// The BYE's server transaction belongs to B; A carries only the
	// bound initial INVITE transaction.
	if mtds := srvTxMethods(env.elmA); slices.Contains(mtds, sip.RequestMethodBye) {
		t.Fatalf("A server transaction methods = %v, want no BYE", mtds)
	}
	if mtds := srvTxMethods(env.elmB); !slices.Contains(mtds, sip.RequestMethodBye) {
		t.Fatalf("B server transaction methods = %v, want BYE", mtds)
	}

	// A retransmission on the same branch gets the transaction's cached
	// 200 and never reaches the dialog again.
	peer.send(t, bye, env.addrB)
	if res := peer.readRes(t, "call-shared@example.test"); res.Status != sip.ResponseStatusOK {
		t.Fatalf("BYE retransmission response status = %v, want %v", res.Status, sip.ResponseStatusOK)
	}
	if got := termCnt.Load(); got != 1 {
		t.Fatalf("terminated handler calls after retransmit = %d, want 1", got)
	}
}

func TestManager_TransactionFirst(t *testing.T) {
	t.Parallel()

	env := managedPair(t)
	peer := newWirePeer(t)

	// Whatever the manager passes through is recorded and claimed by the
	// sink mounted after it on B.
	sink := &reqSink{}
	sink.mount(env.elmB)

	uas := managedUAS(t, env.elmA, env.addrA, peer, "call-txfirst@example.test", sip.TimingConfig{}, false)
	if err := env.mng.RegisterDialog(uas); err != nil {
		t.Fatalf("mng.RegisterDialog() error = %v, want nil", err)
	}
	id := uas.ID()

	// An unowned tagged request, a CANCEL, and an ACK with a wrong CSeq
	// all fall through to the rest of the chain untouched.
	foreign := wireDiagReq(t, dialog.ID{
		CallID:    "call-foreign@example.test",
		LocalTag:  "x",
		RemoteTag: "y",
	}, sip.RequestMethodBye, 9, nil)
	peer.send(t, foreign, env.addrB)
	peer.send(t, wireDiagReq(t, id, sip.RequestMethodCancel, testInviteSeq, nil), env.addrB)
	peer.send(t, wireDiagReq(t, id, sip.RequestMethodAck, testInviteSeq+5, nil), env.addrB)

	waitFor(t, "pass-through requests", func() bool { return len(sink.methods()) == 3 })
	if diff := cmp.Diff([]sip.RequestMethod{sip.RequestMethodBye, sip.RequestMethodCancel, sip.RequestMethodAck},
		sink.methods()); diff != "" {
		t.Fatalf("pass-through methods mismatch (-want +got):\n%s", diff)
	}

	// A non-2xx ACK stays with its INVITE server transaction: B answers
	// the INVITE 486 through a transaction, and the matching ACK on the
	// same branch is absorbed before it reaches the manager or sink.
	inv := invCase(func(req *sip.Request) {
		setCallID("call-486@example.test")(req.Headers)
		// rport asks the receiving transport to pin the real source
		// port so the 486 routes back to the peer's listener.
		via, _ := req.Headers.FirstVia()
		via.Params.Set("rport", "")
	})(t)
	sink.setOn(func(ctx context.Context, req *sip.RequestEnvelope) error {
		res, err := req.NewResponse(sip.ResponseStatusBusyHere, sip.ResponseOptions{LocalTag: "t486"})
		if err != nil {
			return err
		}
		_, err = env.elmB.SendResponseStateful(ctx, req, res)
		return err
	})
	peer.send(t, inv, env.addrB)
	if res := peer.readRes(t, "call-486@example.test"); res.Status != sip.ResponseStatusBusyHere {
		t.Fatalf("INVITE response status = %v, want %v", res.Status, sip.ResponseStatusBusyHere)
	}
	via, _ := inv.Headers.FirstVia()
	branch, _ := via.Branch()
	ack486, err := sip.NewRequest(sip.RequestMethodAck,
		inv.URI,
		&sip.URI{Addr: sip.MakeHostAddr("alice.example.test")},
		&sip.URI{Addr: sip.MakeHostAddr("example.test")},
		sip.RequestOptions{
			CallID:    "call-486@example.test",
			LocalTag:  "alice",
			RemoteTag: "t486",
			SeqNum:    testInviteSeq,
			Branch:    branch,
		},
	)
	if err != nil {
		t.Fatalf("sip.NewRequest(ACK) error = %v, want nil", err)
	}
	// The server transaction key carries the Via sent-by alongside the
	// branch, so the ACK must arrive on the INVITE's own Via address.
	ackVia, _ := ack486.Headers.FirstVia()
	ackVia.Addr = via.Addr
	peer.send(t, ack486, env.addrB)

	// The transaction absorbed the ACK: the INVITE transaction moved to
	// Confirmed and no new request reached the sink.
	waitFor(t, "INVITE transaction Confirmed", func() bool {
		for tx := range env.elmB.AllServerTransactions() {
			if tx.Request().Method() == sip.RequestMethodInvite && tx.State() == sip.TransactionStateConfirmed {
				return true
			}
		}
		return false
	})
	if mtds := sink.methods(); len(mtds) != 4 || mtds[3] != sip.RequestMethodInvite {
		t.Fatalf("pass-through methods after ACK = %v, want [... INVITE] with no ACK", mtds)
	}
	sink.setOn(nil)

	// On a live branch with an advanced remote CSeq, a lower CSeq on a
	// fresh transaction gets 500 and does not rewind the counter.
	peer.send(t, wireDiagReq(t, id, sip.RequestMethodRefer, 45, nil), env.addrB)
	if res := peer.readRes(t, "call-txfirst@example.test"); res.Status != sip.ResponseStatusMethodNotAllowed {
		t.Fatalf("REFER response status = %v, want %v", res.Status, sip.ResponseStatusMethodNotAllowed)
	}
	if got := uas.View().RemoteCSeq; got != 45 {
		t.Fatalf("RemoteCSeq after REFER = %d, want 45", got)
	}
	peer.send(t, wireDiagReq(t, id, sip.RequestMethodRefer, 44, nil), env.addrB)
	if res := peer.readRes(t, "call-txfirst@example.test"); res.Status != sip.ResponseStatusServerInternalError {
		t.Fatalf("low-CSeq response status = %v, want %v", res.Status, sip.ResponseStatusServerInternalError)
	}
	if got := uas.View().RemoteCSeq; got != 45 {
		t.Fatalf("RemoteCSeq after rejected request = %d, want 45", got)
	}

	// Detach the still-live route so the element shutdown drain has
	// nothing left to close on the wire.
	if !env.mng.UnregisterDialog(uas) {
		t.Fatal("mng.UnregisterDialog(uas) = false, want true")
	}
}

// observerTransport captures the stateful responses an element emits
// through it, so a test asserts wire results without a socket.
type observerTransport struct {
	sip.Transport
	responses chan *sip.ResponseEnvelope
}

func (tp *observerTransport) SendResponse(_ context.Context, res *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
	tp.responses <- res
	return nil
}

func TestDialog_LifecycleObservers(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		// Two transport-free elements share one manager: the dialog is
		// built on elmA, inbound requests arrive on elmB's tracked
		// connectionless transport, and its stateful answers land in
		// the capture channel.
		elmA, elmB := &sip.Element{}, &sip.Element{}
		mng := &dialog.Manager{}
		t.Cleanup(func() { _ = elmA.Close(); _ = elmB.Close() })
		elmA.UseComponent(mng)
		elmB.UseComponent(mng)
		loc := netip.MustParseAddrPort("127.0.0.1:5060")
		remote := netip.MustParseAddrPort("127.0.0.1:5061")
		base, err := transport.NewConnLessTransport(sip.UDPMetadata(), transport.TransportOptions{})
		if err != nil {
			t.Fatalf("transport.NewConnLessTransport() error = %v, want nil", err)
		}
		tp := &observerTransport{Transport: base, responses: make(chan *sip.ResponseEnvelope, 4)}
		if err := elmB.TrackTransport(tp); err != nil {
			t.Fatalf("elmB.TrackTransport() error = %v, want nil", err)
		}
		ingress := sip.InterceptInboundRequest(
			slices.Collect(base.InboundRequestInterceptors.All()),
			sip.RequestReceiverFunc(func(context.Context, *sip.RequestEnvelope) error {
				return errors.Error("unhandled request")
			}),
		)
		deliver := func(req *sip.Request) {
			env := sip.NewRequestEnvelope(req).
				SetTransport(sip.UDPMetadata()).
				SetLocalAddr(loc).
				SetRemoteAddr(remote)
			ctx := sip.ContextWithTransport(sip.ContextWithElement(t.Context(), elmB), tp)
			if err := ingress.RecvRequest(ctx, env); err != nil {
				t.Fatalf("inbound RecvRequest() error = %v, want nil", err)
			}
		}

		uas := managedUAS(t, elmA, loc, &wirePeer{addr: remote}, "call-observe@example.test", sip.TimingConfig{}, false)
		if err := mng.RegisterDialog(uas); err != nil {
			t.Fatalf("mng.RegisterDialog() error = %v, want nil", err)
		}
		id := uas.ID()

		// Sticky protocol signals before the ACK arrives.
		if got := uas.ReceivedAck(); got != nil {
			t.Fatalf("uas.ReceivedAck() = %v, want nil before ACK", got)
		}
		select {
		case <-uas.Acknowledged():
			t.Fatal("uas.Acknowledged() closed before ACK, want open")
		default:
		}
		select {
		case <-uas.Done():
			t.Fatal("uas.Done() closed on a live dialog, want open")
		default:
		}

		// Lifecycle events serialize in commit order. The confirmation
		// event already committed at construction, so this bind replays
		// it; the blocked handler parks the drain to prove wire
		// progress never waits on an observer.
		var (
			evMu      sync.Mutex
			events    []string
			ackEvents []*sip.RequestEnvelope
		)
		appendEv := func(ev string) {
			evMu.Lock()
			events = append(events, ev)
			evMu.Unlock()
		}
		gate := make(chan struct{})
		release := sync.OnceFunc(func() { close(gate) })
		defer release()
		entered := make(chan struct{}, 1)
		var confirmed []dialog.View
		uas.BindConfirmedHandler(func(v dialog.View) {
			evMu.Lock()
			confirmed = append(confirmed, v)
			events = append(events, "confirmed")
			evMu.Unlock()
			entered <- struct{}{}
			<-gate
		})
		uas.BindAcknowledgedHandler(func(env *sip.RequestEnvelope) {
			evMu.Lock()
			ackEvents = append(ackEvents, env)
			events = append(events, "acknowledged")
			evMu.Unlock()
		})
		uas.BindTerminatedHandler(func(_ dialog.Termination) { appendEv("terminated") })

		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for the confirmation replay")
		}
		if len(confirmed) != 1 || confirmed[0].State != dialog.StateConfirmed {
			t.Fatalf("confirmation replay views = %+v, want one confirmed view", confirmed)
		}

		// The first matching ACK wins; the duplicate with different
		// bytes is observed by no one and updates nothing. Neither ACK
		// creates a transaction on the receiving element.
		deliver(wireDiagReq(t, id, sip.RequestMethodAck, testInviteSeq, []byte("ack-v1")))
		deliver(wireDiagReq(t, id, sip.RequestMethodAck, testInviteSeq, []byte("ack-v2")))
		testutil.WaitClosed(t, uas.Acknowledged(), "uas.Acknowledged()")

		if mtds := srvTxMethods(elmB); len(mtds) != 0 {
			t.Fatalf("B server transaction methods after ACKs = %v, want none", mtds)
		}
		if got := uas.ReceivedAck().Body(); !slices.Equal(got, []byte("ack-v1")) {
			t.Fatalf("ReceivedAck() body = %q, want %q", got, "ack-v1")
		}

		// A remote BYE is answered and committed while the confirmation
		// observer is still blocked: the wire result and Done do not
		// wait.
		deliver(wireDiagReq(t, id, sip.RequestMethodBye, 43, nil))
		if res := testutil.WaitResult(t, tp.responses, "BYE answer").Status(); res != sip.ResponseStatusOK {
			t.Fatalf("BYE response status = %v, want %v", res, sip.ResponseStatusOK)
		}
		testutil.WaitClosed(t, uas.Done(), "uas.Done()")

		// Releasing the observer drains every queued delivery in commit
		// order, each exactly once.
		release()
		synctest.Wait()
		evMu.Lock()
		gotEvents := slices.Clone(events)
		gotAcks := slices.Clone(ackEvents)
		evMu.Unlock()
		if diff := cmp.Diff([]string{"confirmed", "acknowledged", "terminated"}, gotEvents); diff != "" {
			t.Fatalf("lifecycle order mismatch (-want +got):\n%s", diff)
		}
		if len(gotAcks) != 1 {
			t.Fatalf("acknowledged deliveries = %d, want 1", len(gotAcks))
		}

		// The delivered ACK is detached: mutating it does not touch the
		// recorded envelope, and a ReceivedAck caller gets a fresh clone.
		gotAcks[0].WithMessage(func(req *sip.Request) { req.Body[0] = 'X' })
		recv := uas.ReceivedAck()
		recv.WithMessage(func(req *sip.Request) { req.Body[0] = 'Y' })
		if got := uas.ReceivedAck().Body(); !slices.Equal(got, []byte("ack-v1")) {
			t.Fatalf("ReceivedAck() body after mutation = %q, want %q", got, "ack-v1")
		}

		// Late binds replay the identical committed snapshots once.
		var (
			lateMu   sync.Mutex
			lateTerm []dialog.Termination
			lateConf []dialog.View
		)
		uas.BindTerminatedHandler(func(term dialog.Termination) {
			lateMu.Lock()
			lateTerm = append(lateTerm, term)
			lateMu.Unlock()
		})
		uas.BindConfirmedHandler(func(v dialog.View) {
			lateMu.Lock()
			lateConf = append(lateConf, v)
			lateMu.Unlock()
		})
		synctest.Wait()
		lateMu.Lock()
		gotLateTerm := slices.Clone(lateTerm)
		gotLateConf := slices.Clone(lateConf)
		lateMu.Unlock()
		if len(gotLateTerm) != 1 || len(gotLateConf) != 1 {
			t.Fatalf("late replay deliveries = %d terminations, %d confirmations, want one each",
				len(gotLateTerm),
				len(gotLateConf),
			)
		}
		if term := gotLateTerm[0]; term.Reason != dialog.TerminationRemoteBye || term.Err != nil {
			t.Fatalf("late termination replay = %+v, want remote BYE with nil error", term)
		}
		if gotLateConf[0].State != dialog.StateConfirmed {
			t.Fatalf("late confirmation replay state = %v, want %v", gotLateConf[0].State, dialog.StateConfirmed)
		}
	})
}

func TestDialog_InboundRequestFallbacks(t *testing.T) {
	t.Parallel()

	env := managedPair(t)
	peer := newWirePeer(t)

	// A dialog with no observers at all still answers and terminates.
	uas := managedUAS(t, env.elmA, env.addrA, peer, "call-fallback@example.test", sip.TimingConfig{}, false)
	if err := env.mng.RegisterDialog(uas); err != nil {
		t.Fatalf("mng.RegisterDialog() error = %v, want nil", err)
	}
	id := uas.ID()

	// A known but unsupported method gets 405 with Allow; an
	// unrecognized one gets 501.
	peer.send(t, wireDiagReq(t, id, sip.RequestMethodRefer, 43, nil), env.addrB)
	res := peer.readRes(t, "call-fallback@example.test")
	if res.Status != sip.ResponseStatusMethodNotAllowed {
		t.Fatalf("REFER response status = %v, want %v", res.Status, sip.ResponseStatusMethodNotAllowed)
	}
	allowVals := hdrVals(t, res.Headers, "Allow")
	allow := make([]string, 0, len(allowVals))
	for _, vals := range allowVals {
		allow = append(allow, strings.Split(vals, ", ")...)
	}
	if !slices.Contains(allow, "BYE") {
		t.Fatalf("405 Allow header = %v, want BYE advertised", allow)
	}
	peer.send(t, wireDiagReq(t, id, "X-FROB", 44, nil), env.addrB)
	if res = peer.readRes(t, "call-fallback@example.test"); res.Status != sip.ResponseStatusNotImplemented {
		t.Fatalf("X-FROB response status = %v, want %v", res.Status, sip.ResponseStatusNotImplemented)
	}

	peer.send(t, wireDiagReq(t, id, sip.RequestMethodBye, 45, nil), env.addrB)
	if res = peer.readRes(t, "call-fallback@example.test"); res.Status != sip.ResponseStatusOK {
		t.Fatalf("BYE response status = %v, want %v", res.Status, sip.ResponseStatusOK)
	}
	testutil.WaitClosed(t, uas.Done(), "uas.Done()")

	// The route retired with the terminal commit: a further in-dialog
	// request falls through to the element's own rejection.
	waitFor(t, "route retirement", func() bool {
		_, ok := env.mng.LookupDialog(id)
		return !ok
	})
	peer.send(t, wireDiagReq(t, id, sip.RequestMethodBye, 46, nil), env.addrB)
	if res = peer.readRes(t, "call-fallback@example.test"); res.Status != sip.ResponseStatusServiceUnavailable {
		t.Fatalf("post-termination BYE status = %v, want %v fall-through rejection",
			res.Status, sip.ResponseStatusServiceUnavailable)
	}
}

// outReqSpy records the requests sent through an element's transports.
// It mounts as the outbound half of a [sip.StdMessageInterceptor].
type outReqSpy struct {
	mu   sync.Mutex
	mtds []sip.RequestMethod
}

func (s *outReqSpy) intercept(
	ctx context.Context,
	next sip.RequestSender,
	req *sip.RequestEnvelope,
	opts ...sip.SendRequestOptions,
) error {
	s.mu.Lock()
	s.mtds = append(s.mtds, req.Message().Method)
	s.mu.Unlock()
	return errors.Wrap(next.SendRequest(ctx, req, opts...))
}

// mount installs the spy on elm's outbound request chain.
func (s *outReqSpy) mount(elm *sip.Element) {
	elm.UseComponent(sip.StdMessageInterceptor{
		OutboundRequestInterceptor: sip.OutboundRequestInterceptorFunc(s.intercept),
	})
}

// methods returns the recorded request methods in send order.
func (s *outReqSpy) methods() []sip.RequestMethod {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.mtds)
}

func TestDialog_Request(t *testing.T) {
	t.Parallel()

	env := managedPair(t)
	peer := newWirePeer(t)

	// Both elements spy on the requests their own transports send; only
	// the dialog's constructor element may carry the managed send.
	spyA, spyB := &outReqSpy{}, &outReqSpy{}
	spyA.mount(env.elmA)
	spyB.mount(env.elmB)

	// A confirmed UAC dialog bound outbound to A, with a loose
	// Record-Route hop resolving back to the peer so the wire request
	// carries the dialog's Route while still reaching the peer.
	routeURI := peerURI(peer.addr, "edge")
	routeURI.Params = make(header.Values).Set("lr", "")
	uac := managedUACRoutes(t, env.elmA, peer, "call-request@example.test", header.RecordRoute{{URI: routeURI}})
	if err := env.mng.RegisterDialog(uac); err != nil {
		t.Fatalf("mng.RegisterDialog() error = %v, want nil", err)
	}
	id := uac.ID()

	// A fresh matching INFO arriving on B is answered statefully on B.
	peer.send(t, wireDiagReq(t, id, sip.RequestMethodInfo, 43, nil), env.addrB)
	got := peer.recvRes(5*time.Second, id.CallID)
	if got.err != nil {
		t.Fatalf("peer response read error = %v, want the INFO response", got.err)
	}
	res := got.msg.(*sip.Response)
	if res.Status != sip.ResponseStatusMethodNotAllowed {
		t.Fatalf("INFO response status = %v, want %v", res.Status, sip.ResponseStatusMethodNotAllowed)
	}
	if got.src != env.addrB {
		t.Fatalf("INFO response source = %v, want B's listener %v", got.src, env.addrB)
	}
	allowVals := hdrVals(t, res.Headers, "Allow")
	allow := make([]string, 0, len(allowVals))
	for _, vals := range allowVals {
		allow = append(allow, strings.Split(vals, ", ")...)
	}
	if !slices.Contains(allow, "BYE") {
		t.Fatalf("405 Allow header = %v, want BYE advertised", allow)
	}

	// Dialog.Request sends an ordinary request out through the
	// constructor-bound element.
	type reqOutcome struct {
		res *sip.ResponseEnvelope
		err error
	}
	outCh := make(chan reqOutcome, 1)
	go func() {
		res, err := uac.Request(t.Context(), sip.RequestMethodInfo)
		outCh <- reqOutcome{res: res, err: err}
	}()

	gotReq := peer.recvReq(5 * time.Second)
	if gotReq.err != nil {
		t.Fatalf("peer request read error = %v, want the managed INFO", gotReq.err)
	}
	info, ok := gotReq.msg.(*sip.Request)
	if !ok || info.Method != sip.RequestMethodInfo {
		t.Fatalf("peer request = %v, want INFO", gotReq.msg)
	}
	if cid, ok := info.Headers.CallID(); !ok || string(cid) != id.CallID {
		t.Fatalf("INFO Call-ID = %q, want %q", cid, id.CallID)
	}
	from, _ := info.Headers.From()
	if tag, _ := from.Tag(); tag != id.LocalTag {
		t.Fatalf("INFO From tag = %q, want local tag %q", tag, id.LocalTag)
	}
	to, _ := info.Headers.To()
	if tag, _ := to.Tag(); tag != id.RemoteTag {
		t.Fatalf("INFO To tag = %q, want remote tag %q", tag, id.RemoteTag)
	}
	wantTarget := peerURI(peer.addr, "bob")
	if ruri, ok := info.URI.(*sip.URI); !ok || ruri == nil || !ruri.Equal(wantTarget) {
		t.Fatalf("INFO Request-URI = %v, want remote target %v", info.URI, wantTarget)
	}
	hop, ok := info.Headers.FirstRoute()
	if !ok {
		t.Fatal("INFO Route missing, want the dialog's loose route hop")
	}
	if ru, ok := hop.URI.(*sip.URI); !ok || ru == nil || !ru.LR() {
		t.Fatalf("INFO Route hop = %v, want a loose-routing hop", hop.URI)
	}
	cseq, _ := info.Headers.CSeq()
	if cseq == nil || cseq.SeqNum != testInviteSeq+1 || cseq.Method != sip.RequestMethodInfo {
		t.Fatalf("INFO CSeq = %v, want %d INFO", cseq, testInviteSeq+1)
	}
	if err := peer.reply(info, gotReq.src); err != nil {
		t.Fatalf("peer INFO 200 send error = %v, want nil", err)
	}

	out := <-outCh
	if out.err != nil {
		t.Fatalf("uac.Request(INFO) error = %v, want nil", out.err)
	}
	if out.res == nil || out.res.Status() != sip.ResponseStatusOK {
		t.Fatalf("uac.Request(INFO) status = %v, want %v", out.res, sip.ResponseStatusOK)
	}

	// Only A's transports sent requests; B saw none — the managed send
	// leaves through the constructor-bound element regardless of where
	// the matching inbound traffic arrived.
	mtdsA := spyA.methods()
	if len(mtdsA) == 0 {
		t.Fatal("A outbound request methods = [], want the managed INFO")
	}
	for _, mtd := range mtdsA {
		if mtd != sip.RequestMethodInfo {
			t.Fatalf("A outbound request methods = %v, want only INFO sends", mtdsA)
		}
	}
	if mtds := spyB.methods(); len(mtds) != 0 {
		t.Fatalf("B outbound request methods = %v, want none", mtds)
	}

	// Detach keeps the dialog live but rejects further managed sends
	// before any sequence number or wire traffic is produced.
	if !env.mng.UnregisterDialog(uac) {
		t.Fatal("mng.UnregisterDialog(uac) = false, want true")
	}
	if _, err := uac.Request(t.Context(), sip.RequestMethodInfo); !errors.Is(err, dialog.ErrInvalidState) {
		t.Fatalf("uac.Request() after detach error = %v, want %v", err, dialog.ErrInvalidState)
	}
	// The already settled INFO transaction may still emit lawful
	// retransmissions on the same branch; a rejected send must add no new
	// transaction to the wire.
	quiet := time.NewTimer(500 * time.Millisecond)
	t.Cleanup(func() { quiet.Stop() })
	for quietActive := true; quietActive; {
		select {
		case got := <-peer.reqCh:
			req, ok := got.msg.(*sip.Request)
			if !ok || !sameReq(req, info) {
				t.Fatalf("peer received %v after detach, want only INFO retransmissions", got.msg)
			}
		case got := <-peer.resCh:
			t.Fatalf("peer received response %v after detach, want silence", got.msg.(*sip.Response).Status)
		case <-quiet.C:
			quietActive = false
		}
	}
	if got := uac.View().LocalCSeq; got != testInviteSeq+1 {
		t.Fatalf("LocalCSeq after rejected send = %d, want %d (no allocation)", got, testInviteSeq+1)
	}
	if v := uac.View(); v.State != dialog.StateConfirmed {
		t.Fatalf("dialog state after detach = %v, want %v", v.State, dialog.StateConfirmed)
	}
	select {
	case <-uac.Done():
		t.Fatal("uac.Done() closed on a live detached dialog, want open")
	default:
	}
}
