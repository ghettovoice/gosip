package dialog_test

import (
	"context"
	"encoding/json"
	"iter"
	"math"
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
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
	"github.com/ghettovoice/gosip/sip/internal/siptest"
	"github.com/ghettovoice/gosip/sip/transport"
)

func restoreJSONDialog(t *testing.T, elm *sip.Element, snap *dialog.Snapshot) *dialog.Dialog {
	t.Helper()
	data, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("json.Marshal(dialog.Snapshot) error = %v, want nil", err)
	}
	var decoded dialog.Snapshot
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("json.Unmarshal(dialog.Snapshot) error = %v, want nil", err)
	}
	restored, err := dialog.RestoreDialog(elm, &decoded)
	if err != nil {
		t.Fatalf("dialog.RestoreDialog() error = %v, want nil", err)
	}
	assertSameSnap(t, *snap, *mustSnapshot(t, restored))
	return restored
}

func TestManager_SnapshotIsolation(t *testing.T) {
	t.Parallel()

	t.Run("forks and terminal drain", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, testSnapshotForks)
	})
	t.Run("reentrant unbind", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			var manager dialog.Manager
			dlg, _, prod := recordingRoutes(t, nil)
			if err := manager.RegisterDialog(dlg); err != nil {
				t.Fatalf("dialog.Manager.RegisterDialog() error = %v, want nil", err)
			}
			remove := make(chan struct{})
			removed := make(chan struct{}, 1)
			block := make(chan struct{})
			var calls atomic.Int32
			var unbind func()
			unbind = manager.BindSnapshotHandler(dialog.SnapshotHandlerFunc(func(context.Context, *dialog.Snapshot) {
				calls.Add(1)
				<-remove
				unbind()
				removed <- struct{}{}
				<-block
			}))
			dialogcore.MarkUACAckSent(dlg)
			synctest.Wait()
			if got := calls.Load(); got != 1 {
				t.Fatalf("initial callback count = %d, want 1", got)
			}
			captureInfo(t, dlg, prod)
			close(remove)
			<-removed
			unbind()
			if err := manager.Close(); err != nil {
				t.Fatalf("dialog.Manager.Close() error = %v, want nil", err)
			}
			close(block)
			synctest.Wait()
			if got := calls.Load(); got != 1 {
				t.Fatalf("callback count after queued and future commits = %d, want 1", got)
			}
		})
	})
}

func testSnapshotForks(t *testing.T) {
	fx := newCloseMemPair(t)
	invite, _ := newInvite(t)
	block := make(chan struct{})
	release := sync.OnceFunc(func() { close(block) })
	defer release()
	entered := make(chan struct{})
	slow := make(chan *dialog.Snapshot, 4)
	unbindSlow := fx.mng.BindSnapshotHandler(dialog.SnapshotHandlerFunc(func(_ context.Context, snap *dialog.Snapshot) {
		if snap.ID.RemoteTag == "fork-a" && snap.Revision == 1 {
			close(entered)
			<-block
		}
		slow <- snap
	}))
	defer unbindSlow()
	handler, fast := snapshotRecorder()
	unbindFast := fx.mng.BindSnapshotHandler(handler)
	defer unbindFast()

	start := func(tag string) *dialog.Dialog {
		t.Helper()
		res := newInviteRes(t, invite, sip.ResponseStatusOK, tag)
		res.Headers.Set(header.Contact{{URI: peerURI(fx.peer.addr, "bob")}})
		dlg, err := dialog.NewUAC(fx.elmA, invite, res)
		if err != nil {
			t.Fatalf("dialog.NewUAC(%s) error = %v, want nil", tag, err)
		}
		if err := fx.mng.RegisterDialog(dlg); err != nil {
			t.Fatalf("dialog.Manager.RegisterDialog(%s) error = %v, want nil", tag, err)
		}
		if err := dlg.SendAck(t.Context()); err != nil {
			t.Fatalf("dialog.Dialog.SendAck(%s) error = %v, want nil", tag, err)
		}
		<-fx.tpA.requests
		return dlg
	}
	a := start("fork-a")
	<-entered
	initial := mustSnapshot(t, a)
	first := <-fast
	assertSameSnap(t, *initial, *first)
	if first.RemoteTarget == nil {
		t.Fatal("initial snapshot RemoteTarget = nil, want a mutable target")
	}
	first.RemoteTarget.Addr = sip.MakeHostAddr("evil.example.test")
	assertSameSnap(t, *initial, *mustSnapshot(t, a))
	target := peerURI(fx.addrB, "new")
	if changed, err := dialogcore.RefreshReInviteTarget(t.Context(), a, target); !changed || err != nil {
		t.Fatalf("dialogcore.RefreshReInviteTarget() = (%v, %v), want (true, nil)", changed, err)
	}
	refreshed := mustSnapshot(t, a)
	assertSameSnap(t, *refreshed, *<-fast)
	if err := a.SendAck(t.Context()); err != nil {
		t.Fatalf("Dialog.SendAck() after target refresh error = %v, want nil", err)
	}
	if replay := <-fx.tpA.requests; replay.tx != nil || !initial.RemoteTarget.Equal(replay.req.URI()) {
		t.Fatal("ACK replay did not use the original target and stateless dispatch")
	}
	assertSameSnap(t, *refreshed, *mustSnapshot(t, a))
	b := start("fork-b")
	assertSameSnap(t, *mustSnapshot(t, b), *<-fast)
	synctest.Wait()
	if len(slow) != 1 {
		t.Fatalf("deliveries while fork-a blocked = %d, want 1 for fork-b", len(slow))
	}
	assertSameSnap(t, *mustSnapshot(t, b), *<-slow)

	if !dialogcore.Finish(a, dialogcore.TerminationReasonManagerClosed, nil, nil) {
		t.Fatal("dialogcore.Finish() = false, want terminal commit")
	}
	final := mustSnapshot(t, a)
	if final.State != dialog.StateTerminated || final.Revision != refreshed.Revision+1 {
		t.Fatalf("final snapshot = %+v, want terminated revision %d", final, refreshed.Revision+1)
	}
	assertSameSnap(t, *final, *<-fast)
	lateHandler, late := snapshotRecorder()
	unbindLate := a.BindSnapshotHandler(lateHandler)
	defer unbindLate()
	assertSameSnap(t, *final, *<-late)

	done := make(chan error, 1)
	go func() { done <- errors.Wrap(fx.mng.Shutdown(t.Context())) }()
	bye := <-fx.tpA.requests
	if got := bye.req.Method(); got != sip.RequestMethodBye {
		t.Fatalf("shutdown request method = %v, want BYE", got)
	}
	fx.reply(t, bye)
	if err := <-done; err != nil {
		t.Fatalf("dialog.Manager.Shutdown() error = %v, want nil", err)
	}
	assertSameSnap(t, *mustSnapshot(t, b), *<-fast)
	assertSameSnap(t, *mustSnapshot(t, b), *<-slow)
	release()
	for _, want := range []*dialog.Snapshot{initial, refreshed, final} {
		assertSameSnap(t, *want, *<-slow)
	}
	synctest.Wait()
	if got := len(late) + len(slow) + len(fast); got != 0 {
		t.Fatalf("extra snapshot deliveries = %d, want 0", got)
	}
}

func exchangeRestoredInfo(t *testing.T, dlg *dialog.Dialog, peer *wirePeer, spy *outReqSpy) *sip.Request {
	t.Helper()

	done := make(chan error, 1)
	go func() {
		_, err := dlg.DoRequest(t.Context(), sip.RequestMethodInfo)
		done <- err
	}()
	got := peer.recvReq(5 * time.Second)
	info, ok := got.msg.(*sip.Request)
	if got.err != nil || !ok || info.Method != sip.RequestMethodInfo {
		t.Fatalf("peer received %v, %v, want INFO, nil", got.msg, got.err)
	}
	if err := peer.reply(info, got.src); err != nil {
		t.Fatalf("peer INFO 200 send error = %v, want nil", err)
	}
	if err := testutil.WaitResult(t, done, "Dialog.DoRequest(INFO)"); err != nil {
		t.Fatalf("Dialog.DoRequest(INFO) error = %v, want nil", err)
	}
	if sent := spy.requests(); len(sent) == 0 || !sameReq(sent[0], info) {
		t.Fatal("restored INFO did not match the request sent through the bound element")
	}
	return info
}

func TestManager_RestoredDialog_Integration(t *testing.T) {
	t.Parallel()

	t.Run("UAC forks and loose routing", func(t *testing.T) {
		t.Parallel()

		env := managedPair(t)
		peer := newWirePeer(t)
		spy := &outReqSpy{}
		spy.mount(env.elmA)
		manager := env.mng
		fx := newCloseMemPair(t)
		invite, _ := newInvite(t)
		loose := looseRouteURI()
		loose.Addr = sip.MakeHostPortAddr("127.0.0.1", peer.addr.Port())
		capture := func(tag, host string) *dialog.Snapshot {
			t.Helper()
			res := newInviteRes(t, invite, sip.ResponseStatusOK, tag)
			res.Headers.Set(header.Contact{{URI: &sip.URI{Addr: sip.MakeHostAddr(host)}}})
			res.Headers.Set(header.RecordRoute{{URI: strictRouteURI()}, {URI: loose}})
			source, err := dialog.NewUAC(fx.elmA, invite, res)
			if err != nil {
				t.Fatalf("dialog.NewUAC(%s) error = %v, want nil", tag, err)
			}
			if err := source.SendAck(t.Context()); err != nil {
				t.Fatalf("dialog.Dialog.SendAck(%s) error = %v, want nil", tag, err)
			}
			return mustSnapshot(t, source)
		}

		elm := env.elmA
		var other dialog.Manager
		snap := capture("fork-a", "bob.example.test")
		sibling := capture("fork-b", "second.example.test")
		first := restoreJSONDialog(t, elm, snap)
		second := restoreJSONDialog(t, elm, sibling)
		duplicate := restoreJSONDialog(t, elm, snap)
		if _, ok := manager.LookupDialog(snap.ID); ok {
			t.Fatal("dialog.Manager.LookupDialog() before registration found a restored dialog")
		}
		for _, leg := range []*dialog.Dialog{first, second} {
			if err := manager.RegisterDialog(leg); err != nil {
				t.Fatalf("dialog.Manager.RegisterDialog(%v) error = %v, want nil", leg.ID(), err)
			}
		}
		if err := manager.RegisterDialog(duplicate); !errors.Is(err, dialog.ErrDuplicateRegistration) {
			t.Fatalf("dialog.Manager.RegisterDialog(duplicate) error = %v, want dialog.ErrDuplicateRegistration", err)
		}
		if err := other.RegisterDialog(duplicate); err != nil {
			t.Fatalf("other dialog.Manager.RegisterDialog() error = %v, want nil", err)
		}
		if got, ok := manager.LookupDialog(snap.ID); !ok || got != first {
			t.Fatalf("dialog.Manager.LookupDialog() = (%p, %v), want (%p, true)", got, ok, first)
		}
		info := exchangeRestoredInfo(t, first, peer, spy)
		if seq, ok := info.Headers.CSeq(); !ok || seq.SeqNum != 43 {
			t.Fatalf("restored INFO CSeq = %v, want 43", seq)
		}
		if got := first.RemoteTarget(); got == nil || got.Addr.Host() != "bob.example.test" {
			t.Fatalf("restored Dialog.RemoteTarget() = %v, want bob.example.test", got)
		}
		if !snap.RemoteTarget.Equal(info.URI) {
			t.Fatalf("loose INFO URI = %v, want %v", info.URI, snap.RemoteTarget)
		}
		assertRoutes(t, routeHops(info.Headers), []wantRoute{
			{host: "127.0.0.1", port: peer.addr.Port(), flags: []string{"lr"}},
			{host: "192.0.2.10", port: 5060},
		})
		if !manager.UnregisterDialog(first) {
			t.Fatal("dialog.Manager.UnregisterDialog(first) = false, want true")
		}
		if got, ok := manager.LookupDialog(sibling.ID); !ok || got != second {
			t.Fatalf("dialog.Manager.LookupDialog(sibling) = (%p, %v), want (%p, true)", got, ok, second)
		}
		assertSameSnap(t, *sibling, *mustSnapshot(t, second))
		assertSameSnap(t, *snap, *mustSnapshot(t, duplicate))
	})

	t.Run("UAS refreshed strict route and sequence boundaries", func(t *testing.T) {
		t.Parallel()

		env := managedPair(t)
		peer := newWirePeer(t)
		spy := &outReqSpy{}
		spy.mount(env.elmA)
		manager := env.mng
		invite, _ := newInvite(t)
		strict := peerURI(peer.addr, "edge")
		invite.Headers.Set(header.RecordRoute{{URI: strict}, {URI: looseRouteURI()}})
		source, err := dialog.NewUAS(newElem(t), invite, newInviteRes(t, invite, sip.ResponseStatusOK, "bob"))
		if err != nil {
			t.Fatalf("dialog.NewUAS() error = %v, want nil", err)
		}
		ack := sip.NewRequestEnvelope(newDiagReq(t, source.ID(), sip.RequestMethodAck, testInviteSeq))
		if !dialogcore.DispatchDialogAck(source, ack) {
			t.Fatal("dialogcore.DispatchDialogAck() = false, want true")
		}

		if err := manager.RegisterDialog(source); err != nil {
			t.Fatalf("dialog.Manager.RegisterDialog(source) error = %v, want nil", err)
		}
		if err := source.ValidateRequest(newDiagReq(t, source.ID(), sip.RequestMethodOptions, 50)); err != nil {
			t.Fatalf("source dialog.Dialog.ValidateRequest(50) error = %v, want nil", err)
		}
		target := &sip.URI{Addr: sip.MakeHostPortAddr("192.0.2.99", 5070)}
		if changed, err := dialogcore.RefreshReInviteTarget(t.Context(), source, target); !changed || err != nil {
			t.Fatalf("dialogcore.RefreshReInviteTarget() = (%v, %v), want (true, nil)", changed, err)
		}
		snap := mustSnapshot(t, source)
		if !manager.UnregisterDialog(source) {
			t.Fatal("dialog.Manager.UnregisterDialog(source) = false, want true")
		}
		elm := env.elmA
		restored := restoreJSONDialog(t, elm, snap)
		if err := manager.RegisterDialog(restored); err != nil {
			t.Fatalf("dialog.Manager.RegisterDialog(restored) error = %v, want nil", err)
		}
		stale := newDiagReq(t, restored.ID(), sip.RequestMethodOptions, 49)
		if err := restored.ValidateRequest(stale); !errors.Is(err, dialog.ErrCSeqOutOfOrder) {
			t.Fatalf("restored dialog.Dialog.ValidateRequest(49) error = %v, want dialog.ErrCSeqOutOfOrder", err)
		}
		assertSameSnap(t, *snap, *mustSnapshot(t, restored))
		info := exchangeRestoredInfo(t, restored, peer, spy)
		if !strict.Equal(info.URI) {
			t.Fatalf("strict INFO URI = %v, want %v", info.URI, strict)
		}
		assertRoutes(t, routeHops(info.Headers), []wantRoute{
			{host: "192.0.2.20", port: 5060, flags: []string{"lr"}},
			{host: "192.0.2.99", port: 5070},
		})
		if !manager.UnregisterDialog(restored) {
			t.Fatal("dialog.Manager.UnregisterDialog(restored) = false, want true")
		}
		snap.LocalCSeq = math.MaxUint32
		exhausted := restoreJSONDialog(t, elm, snap)
		if err := manager.RegisterDialog(exhausted); err != nil {
			t.Fatalf("dialog.Manager.RegisterDialog(exhausted) error = %v, want nil", err)
		}
		before := len(spy.requests())
		if req, err := exhausted.DoRequest(t.Context(), sip.RequestMethodInfo); req != nil || !errors.Is(err, dialog.ErrCSeqExhausted) {
			t.Fatalf("exhausted Dialog.DoRequest(INFO) = (%p, %v), want (nil, dialog.ErrCSeqExhausted)", req, err)
		}
		if got := len(spy.requests()); got != before {
			t.Errorf("sends after exhaustion = %d, want %d", got, before)
		}
		assertSameSnap(t, *snap, *mustSnapshot(t, exhausted))
	})
}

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

// recvFinalRes returns the next inbound final response carrying callID
// within the timeout, skipping provisionals, requests, and responses for
// other calls so neither an automatic 100 Trying nor a stale transaction
// retransmission can satisfy a later assertion.
func (p *wirePeer) recvFinalRes(timeout time.Duration, callID string) peerMsg {
	deadline := time.Now().Add(timeout)
	for {
		got := p.next(p.resCh, time.Until(deadline))
		if got.err != nil {
			return got
		}

		res := got.msg.(*sip.Response)
		if cid, ok := res.Headers.CallID(); ok && string(cid) == callID && res.Status.IsFinal() {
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

// readFinalRes parses the next inbound final response carrying callID.
func (p *wirePeer) readFinalRes(tb testing.TB, callID string) *sip.Response {
	tb.Helper()

	got := p.recvFinalRes(5*time.Second, callID)
	if got.err != nil {
		tb.Fatalf("peer read error = %v, want a %s response datagram", got.err, callID)
	}
	return got.msg.(*sip.Response)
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
// given timing and returned with the dialog, so registration can
// observe it for ACK and Timer L evidence; the 200 answer itself is
// sent to a discard address.
func managedUAS(
	tb testing.TB,
	elm *sip.Element,
	elmAddr netip.AddrPort,
	peer *wirePeer,
	callID string,
	timing sip.TimingConfig,
	bindTx bool,
) (*dialog.Dialog, sip.ServerTransaction) {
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
		tb.Fatalf("sip.Request.NewResponse() error = %v, want nil", err)
	}
	dlg, err := dialog.NewUAS(elm, inv, res)
	if err != nil {
		tb.Fatalf("NewUAS() error = %v, want nil", err)
	}

	var tx sip.ServerTransaction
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
			tb.Fatalf("sip.RequestEnvelope.NewResponse() error = %v, want nil", err)
		}
		tx, err = elm.SendResponseStateful(tb.Context(), invEnv, resEnv, sip.SendResponseStatefulOptions{Timing: timing})
		if err != nil {
			tb.Fatalf("sip.Element.SendResponseStateful() error = %v, want nil", err)
		}
	}
	return dlg, tx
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
		tb.Fatalf("sip.Request.NewResponse() error = %v, want nil", err)
	}
	if len(rr) > 0 {
		res.Headers.Set(rr)
	}
	dlg, err := dialog.NewUAC(elm, inv, res)
	if err != nil {
		tb.Fatalf("NewUAC() error = %v, want nil", err)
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

// reqSink records the inbound requests that reach it — those the manager passed
// through to the rest of the chain. The optional hook answers the request; the
// sink claims it otherwise so the element sends no rejection. It mounts as the
// inbound half of a [sip.StdMessageInterceptor].
type reqSink struct {
	mu   sync.Mutex
	reqs []*sip.Request
	on   func(context.Context, *sip.RequestEnvelope) error
	seen chan struct{}
}

func (s *reqSink) intercept(ctx context.Context, _ sip.RequestReceiver, req *sip.RequestEnvelope) error {
	s.mu.Lock()
	s.reqs = append(s.reqs, req.Message())
	if s.seen != nil {
		select {
		case s.seen <- struct{}{}:
		default:
		}
	}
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

// inviteSrvTx returns the element's first registered INVITE server
// transaction, or nil once none is registered — terminated transactions
// are dropped by the transaction manager.
func inviteSrvTx(elm *sip.Element) sip.ServerTransaction {
	for tx := range elm.AllServerTransactions() {
		if tx.Request().Method() == sip.RequestMethodInvite {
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

func TestManager_SharedIngress_Integration(t *testing.T) {
	t.Parallel()

	env := managedPair(t)
	peer := newWirePeer(t)

	// A confirmed UAS dialog outbound-bound to A registers in the shared
	// manager; its initial INVITE server transaction lives on A.
	uas, tx := managedUAS(t, env.elmA, env.addrA, peer, "call-shared@example.test", sip.TimingConfig{}, true)
	if err := env.mng.RegisterDialog(uas, dialog.RegisterOptions{InitialServerInviteTransaction: tx}); err != nil {
		t.Fatalf("Manager.RegisterDialog() error = %v, want nil", err)
	}
	id := uas.ID()

	var termCnt atomic.Int32
	termCh := make(chan dialog.Termination, 1)
	uas.BindEventHandler(dialog.EventHandlerFunc(func(ev dialog.Event) {
		if ev, ok := ev.(dialog.TerminatedEvent); ok {
			termCnt.Add(1)
			select {
			case termCh <- ev.Termination:
			default:
			}
		}
	}))

	// The remote BYE arrives at B: the shared manager resolves the route
	// by dialog ID, and B's own transaction layer answers it.
	bye := wireDiagReq(t, id, sip.RequestMethodBye, 43, nil)
	peer.send(t, bye, env.addrB)
	if res := peer.readFinalRes(t, "call-shared@example.test"); res.Status != sip.ResponseStatusOK {
		t.Fatalf("BYE response status = %v, want %v", res.Status, sip.ResponseStatusOK)
	}
	testutil.WaitClosed(t, uas.Done(), "uas.Done()")

	term := testutil.WaitResult(t, termCh, "terminated event delivery")
	if got := termCnt.Load(); got != 1 {
		t.Fatalf("terminated handler calls = %d, want 1", got)
	}
	if term.Reason != dialog.TerminationReasonRemoteBye {
		t.Fatalf("termination reason = %v, want %v", term.Reason, dialog.TerminationReasonRemoteBye)
	}
	if term.Error != nil {
		t.Fatalf("term.Error = %v, want nil", term.Error)
	}
	if _, ok := env.mng.LookupDialog(id); ok {
		t.Fatal("Manager.LookupDialog(terminated) = (_, true), want (_, false): route must retire")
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
	if res := peer.readFinalRes(t, "call-shared@example.test"); res.Status != sip.ResponseStatusOK {
		t.Fatalf("BYE retransmission response status = %v, want %v", res.Status, sip.ResponseStatusOK)
	}
	if got := termCnt.Load(); got != 1 {
		t.Fatalf("terminated handler calls after retransmit = %d, want 1", got)
	}
}

func TestManager_TransactionFirst_Integration(t *testing.T) {
	t.Parallel()

	env := managedPair(t)
	peer := newWirePeer(t)

	// Whatever the manager passes through is recorded and claimed by the
	// sink mounted after it on B.
	sink := &reqSink{seen: make(chan struct{}, 8)}
	sink.mount(env.elmB)

	uas, _ := managedUAS(t, env.elmA, env.addrA, peer, "call-txfirst@example.test", sip.TimingConfig{}, false)
	if err := env.mng.RegisterDialog(uas); err != nil {
		t.Fatalf("Manager.RegisterDialog() error = %v, want nil", err)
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

	for range 3 {
		testutil.WaitResult(t, sink.seen, "pass-through request")
	}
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
	if res := peer.readFinalRes(t, "call-486@example.test"); res.Status != sip.ResponseStatusBusyHere {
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
	invTx := inviteSrvTx(env.elmB)
	if invTx == nil {
		t.Fatal("INVITE server transaction not registered")
	}
	confirmed := make(chan struct{}, 1)
	t.Cleanup(invTx.BindStateHandler(sip.TransactionStateHandlerFunc(func(_ context.Context, _, to sip.TransactionState) {
		if to == sip.TransactionStateConfirmed {
			select {
			case confirmed <- struct{}{}:
			default:
			}
		}
	})))
	peer.send(t, ack486, env.addrB)

	// The transaction absorbed the ACK: the INVITE transaction moved to
	// Confirmed and no new request reached the sink.
	testutil.WaitClosed(t, confirmed, "INVITE transaction Confirmed")
	if mtds := sink.methods(); len(mtds) != 4 || mtds[3] != sip.RequestMethodInvite {
		t.Fatalf("pass-through methods after ACK = %v, want [... INVITE] with no ACK", mtds)
	}
	sink.setOn(nil)

	// On a live branch with an advanced remote CSeq, a lower CSeq on a
	// fresh transaction gets 500 and does not rewind the counter.
	peer.send(t, wireDiagReq(t, id, sip.RequestMethodRefer, 45, nil), env.addrB)
	if res := peer.readFinalRes(t, "call-txfirst@example.test"); res.Status != sip.ResponseStatusMethodNotAllowed {
		t.Fatalf("REFER response status = %v, want %v", res.Status, sip.ResponseStatusMethodNotAllowed)
	}
	if got := uas.RemoteCSeq(); got != 45 {
		t.Fatalf("RemoteCSeq after REFER = %d, want 45", got)
	}
	peer.send(t, wireDiagReq(t, id, sip.RequestMethodRefer, 44, nil), env.addrB)
	if res := peer.readFinalRes(t, "call-txfirst@example.test"); res.Status != sip.ResponseStatusServerInternalError {
		t.Fatalf("low-CSeq response status = %v, want %v", res.Status, sip.ResponseStatusServerInternalError)
	}
	if got := uas.RemoteCSeq(); got != 45 {
		t.Fatalf("RemoteCSeq after rejected request = %d, want 45", got)
	}

	// Detach the still-live route so the element shutdown drain has
	// nothing left to close on the wire.
	if !env.mng.UnregisterDialog(uas) {
		t.Fatal("Manager.UnregisterDialog(uas) = false, want true")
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
			t.Fatalf("sip.Element.TrackTransport() on elmB error = %v, want nil", err)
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

		uas, _ := managedUAS(t, elmA, loc, &wirePeer{addr: remote}, "call-observe@example.test", sip.TimingConfig{}, false)
		if err := mng.RegisterDialog(uas); err != nil {
			t.Fatalf("Manager.RegisterDialog() error = %v, want nil", err)
		}
		id := uas.ID()

		// Sticky protocol signals before the ACK arrives.
		if got := uas.ReceivedAck(); got != nil {
			t.Fatalf("Dialog.ReceivedAck() = %v, want nil before ACK", got)
		}
		select {
		case <-uas.Acknowledged():
			t.Fatal("Dialog.Acknowledged() closed before ACK, want open")
		default:
		}
		select {
		case <-uas.Done():
			t.Fatal("Dialog.Done() closed on a live dialog, want open")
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
		var confirmed []dialog.Snapshot
		uas.BindEventHandler(dialog.EventHandlerFunc(func(ev dialog.Event) {
			switch ev := ev.(type) {
			case dialog.ConfirmedEvent:
				evMu.Lock()
				confirmed = append(confirmed, ev.Snapshot)
				events = append(events, "confirmed")
				evMu.Unlock()
				entered <- struct{}{}
				<-gate
			case dialog.AcknowledgedEvent:
				evMu.Lock()
				ackEvents = append(ackEvents, ev.Ack)
				events = append(events, "acknowledged")
				evMu.Unlock()
			case dialog.TerminatedEvent:
				appendEv("terminated")
			}
		}))

		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for the confirmation replay")
		}
		if len(confirmed) != 1 || confirmed[0].State != dialog.StateConfirmed {
			t.Fatalf("confirmation replay snapshots = %+v, want one confirmed snapshot", confirmed)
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
			lateConf []dialog.Snapshot
		)
		uas.BindEventHandler(dialog.EventHandlerFunc(func(ev dialog.Event) {
			lateMu.Lock()
			switch ev := ev.(type) {
			case dialog.ConfirmedEvent:
				lateConf = append(lateConf, ev.Snapshot)
			case dialog.TerminatedEvent:
				lateTerm = append(lateTerm, ev.Termination)
			}
			lateMu.Unlock()
		}))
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
		if term := gotLateTerm[0]; term.Reason != dialog.TerminationReasonRemoteBye || term.Error != nil {
			t.Fatalf("late termination replay = %+v, want remote BYE with nil error", term)
		}
		if gotLateConf[0].State != dialog.StateConfirmed {
			t.Fatalf("late confirmation replay state = %v, want %v", gotLateConf[0].State, dialog.StateConfirmed)
		}
	})
}

func TestDialog_InboundRequestFallbacks_Integration(t *testing.T) {
	t.Parallel()

	env := managedPair(t)
	peer := newWirePeer(t)

	// A dialog with no observers at all still answers and terminates.
	uas, _ := managedUAS(t, env.elmA, env.addrA, peer, "call-fallback@example.test", sip.TimingConfig{}, false)
	if err := env.mng.RegisterDialog(uas); err != nil {
		t.Fatalf("Manager.RegisterDialog() error = %v, want nil", err)
	}
	id := uas.ID()

	// A known but unsupported method gets 405 with Allow; an
	// unrecognized one gets 501.
	peer.send(t, wireDiagReq(t, id, sip.RequestMethodRefer, 43, nil), env.addrB)
	res := peer.readFinalRes(t, "call-fallback@example.test")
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
	if res = peer.readFinalRes(t, "call-fallback@example.test"); res.Status != sip.ResponseStatusNotImplemented {
		t.Fatalf("X-FROB response status = %v, want %v", res.Status, sip.ResponseStatusNotImplemented)
	}

	peer.send(t, wireDiagReq(t, id, sip.RequestMethodBye, 45, nil), env.addrB)
	if res = peer.readFinalRes(t, "call-fallback@example.test"); res.Status != sip.ResponseStatusOK {
		t.Fatalf("BYE response status = %v, want %v", res.Status, sip.ResponseStatusOK)
	}
	testutil.WaitClosed(t, uas.Done(), "uas.Done()")

	// The route retired with the terminal commit: a further in-dialog
	// request falls through to the element's own rejection.
	if _, ok := env.mng.LookupDialog(id); ok {
		t.Fatal("Manager.LookupDialog(terminated) = (_, true), want (_, false): route must retire")
	}
	peer.send(t, wireDiagReq(t, id, sip.RequestMethodBye, 46, nil), env.addrB)
	if res = peer.readFinalRes(t, "call-fallback@example.test"); res.Status != sip.ResponseStatusServiceUnavailable {
		t.Fatalf("post-termination BYE status = %v, want %v fall-through rejection",
			res.Status, sip.ResponseStatusServiceUnavailable)
	}
}

// outReqSpy records the requests sent through an element's transports. It
// mounts as the outbound half of a [sip.StdMessageInterceptor].
type outReqSpy struct {
	mu   sync.Mutex
	reqs []*sip.Request
}

func (s *outReqSpy) intercept(
	ctx context.Context,
	next sip.RequestSender,
	req *sip.RequestEnvelope,
	opts ...sip.SendRequestOptions,
) error {
	s.mu.Lock()
	s.reqs = append(s.reqs, req.Message())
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
	mtds := make([]sip.RequestMethod, 0, len(s.reqs))
	for _, req := range s.reqs {
		mtds = append(mtds, req.Method)
	}
	return mtds
}

// requests returns the recorded requests in send order.
func (s *outReqSpy) requests() []*sip.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.reqs)
}

func TestDialog_DoRequest_Integration(t *testing.T) {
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
		t.Fatalf("Manager.RegisterDialog() error = %v, want nil", err)
	}
	id := uac.ID()

	// A fresh matching INFO arriving on B is answered statefully on B.
	peer.send(t, wireDiagReq(t, id, sip.RequestMethodInfo, 43, nil), env.addrB)
	got := peer.recvFinalRes(5*time.Second, id.CallID)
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

	// Dialog.DoRequest sends an ordinary request out through the
	// constructor-bound element.
	type reqOutcome struct {
		res *sip.ResponseEnvelope
		err error
	}
	outCh := make(chan reqOutcome, 1)
	body := []byte("v=0")
	extra := &header.Any{Name: "X-Test", Value: "one"}
	opts := dialog.RequestOptions{
		MaxForwards: 12,
		RPort:       true,
		Headers:     make(sip.Headers).Set(extra, &header.ContentType{Type: "application", Subtype: "sdp"}),
		Body:        body,
	}
	go func() {
		res, err := uac.DoRequest(t.Context(), sip.RequestMethodInfo, opts)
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
	if got := uac.State(); got != dialog.StateConfirmed {
		t.Fatalf("Dialog.State() during INFO = %v, want %v", got, dialog.StateConfirmed)
	}
	if got := uac.LocalCSeq(); got != cseq.SeqNum {
		t.Fatalf("Dialog.LocalCSeq() during INFO = %d, want %d", got, cseq.SeqNum)
	}
	if got := uac.RemoteTarget(); !wantTarget.Equal(got) {
		t.Fatalf("Dialog.RemoteTarget() during INFO = %v, want %v", got, wantTarget)
	}
	if err := peer.reply(info, gotReq.src); err != nil {
		t.Fatalf("peer INFO 200 send error = %v, want nil", err)
	}

	out := <-outCh
	if out.err != nil {
		t.Fatalf("Dialog.DoRequest(INFO) error = %v, want nil", out.err)
	}
	if out.res == nil || out.res.Status() != sip.ResponseStatusOK {
		t.Fatalf("Dialog.DoRequest(INFO) status = %v, want %v", out.res, sip.ResponseStatusOK)
	}
	body[0], extra.Value = 'X', "changed"
	for _, msg := range append(spyA.requests(), info) {
		if got := hdrVals(t, msg.Headers, "X-Test"); !slices.Equal(got, []string{"one"}) {
			t.Errorf("INFO X-Test = %v, want [one]", got)
		}
		if ct, ok := msg.Headers.ContentType(); !ok || ct.RenderValue() != "application/sdp" {
			t.Errorf("INFO Content-Type = %v, want application/sdp", ct)
		}
		if got, ok := msg.Headers.MaxForwards(); !ok || got != 12 {
			t.Errorf("INFO Max-Forwards = %v, want 12", got)
		}
		if got, ok := msg.Headers.ContentLength(); !ok || got != 3 || string(msg.Body) != "v=0" {
			t.Errorf("INFO length/body = %v/%q, want 3/v=0", got, msg.Body)
		}
	}

	// Only A's transports sent requests; B saw none — the managed send
	// leaves through the constructor-bound element regardless of where
	// the matching inbound traffic arrived.
	mtdsA := spyA.methods()
	if len(mtdsA) == 0 {
		t.Fatal("A outbound request methods = [], want the managed INFO")
	}
	via, _ := spyA.requests()[0].Headers.FirstVia()
	if val, ok := via.Params.Last("rport"); !ok || val != "" {
		t.Errorf("outbound INFO rport = %q, %v, want empty, true", val, ok)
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
		t.Fatal("Manager.UnregisterDialog(uac) = false, want true")
	}
	if _, err := uac.DoRequest(t.Context(), sip.RequestMethodInfo); !errors.Is(err, dialog.ErrInvalidState) {
		t.Fatalf("Dialog.DoRequest() after detach error = %v, want %v", err, dialog.ErrInvalidState)
	}
	// The already settled INFO transaction may still emit lawful
	// retransmissions on the same branch; a rejected send must add no
	// new transaction to the wire, so every send the spy saw is that
	// same exchange.
	for _, sent := range spyA.requests() {
		if !sameReq(sent, info) {
			t.Fatalf("A outbound %v after detach, want only INFO retransmissions", sent.Method)
		}
	}
	if mtds := spyB.methods(); len(mtds) != 0 {
		t.Fatalf("B outbound request methods after detach = %v, want none", mtds)
	}
	if got := uac.LocalCSeq(); got != testInviteSeq+1 {
		t.Fatalf("LocalCSeq after rejected send = %d, want %d (no allocation)", got, testInviteSeq+1)
	}
	if got := uac.State(); got != dialog.StateConfirmed {
		t.Fatalf("dialog state after detach = %v, want %v", got, dialog.StateConfirmed)
	}
	select {
	case <-uac.Done():
		t.Fatal("Dialog.Done() closed on a live detached dialog, want open")
	default:
	}
}

// waitMemReq captures the first outbound memory-send carrying the wanted
// method, discarding retransmissions of earlier sends.
func waitMemReq(tb testing.TB, ch chan closeMemSend, method sip.RequestMethod) closeMemSend {
	tb.Helper()

	for {
		sent := testutil.WaitResult(tb, ch, "outbound "+string(method))
		if sent.req.Message().Method == method {
			return sent
		}
	}
}

// reInviteOffer is the fixture SDP offer body and its MIME type.
func reInviteOffer() ([]byte, *header.ContentType) {
	ct := &header.ContentType{Type: "application", Subtype: "sdp"}
	return []byte("v=0\r\no=alice 1 1 IN IP4 127.0.0.1\r\ns=-\r\n"), ct
}

func TestManagedReInvite_FirstSend(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fx := newCloseMemPair(t)

		uac := managedUAC(t, fx.elmA, fx.peer, "call-reinvite-first@example.test")
		if err := fx.mng.RegisterDialog(uac); err != nil {
			t.Fatalf("Manager.RegisterDialog() error = %v, want nil", err)
		}
		before := uac.LocalCSeq()

		// The INVITE wire send parks on releaseInv inside the transport,
		// so the shared first-send gate is observably held while a
		// queued ordinary send must wait behind it.
		releaseInv := make(chan struct{})
		release := sync.OnceFunc(func() { close(releaseInv) })
		defer release()
		fx.tpA.onSend = func(sent closeMemSend) error {
			if sent.req.Message().Method == sip.RequestMethodInvite {
				<-releaseInv
			}
			return nil
		}

		body, ct := reInviteOffer()
		contact := peerURI(fx.addrA, "alice")
		type startOutcome struct {
			tx  sip.ClientTransaction
			err error
		}
		startCh := make(chan startOutcome, 1)
		go func() {
			_, tx, err := dialogcore.StartReInvite(
				t.Context(),
				uac,
				dialog.RequestOptions{
					Body:    body,
					Headers: make(sip.Headers).Set(ct),
				},
				contact,
				func(ctx context.Context, attempts iter.Seq[*sip.RequestAttempt], timing sip.TimingConfig) (sip.ClientTransaction, error) {
					for att := range attempts {
						// The first attempt is the prepared re-INVITE
						// itself: a tagged in-dialog INVITE with exactly
						// one typed Contact and the next local CSeq.
						req := att.Request.Message()
						if req.Method != sip.RequestMethodInvite {
							t.Errorf("first attempt method = %v, want INVITE", req.Method)
						}
						from, _ := req.Headers.From()
						if tag, _ := from.Tag(); tag != "alice" {
							t.Errorf("re-INVITE From tag = %q, want %q", tag, "alice")
						}
						to, _ := req.Headers.To()
						if tag, _ := to.Tag(); tag != "bob" {
							t.Errorf("re-INVITE To tag = %q, want %q", tag, "bob")
						}
						if cid, _ := req.Headers.CallID(); string(cid) != "call-reinvite-first@example.test" {
							t.Errorf("re-INVITE Call-ID = %q, want %q", cid, "call-reinvite-first@example.test")
						}
						contacts := req.Headers.Get("Contact")
						if len(contacts) != 1 {
							t.Errorf("re-INVITE Contact count = %d, want 1", len(contacts))
						} else if _, ok := contacts[0].(header.Contact); !ok {
							t.Errorf("re-INVITE Contact type = %T, want header.Contact", contacts[0])
						}
						for c := range req.Headers.Contacts() {
							if u, ok := c.URI.(*sip.URI); !ok || u == nil || u.Addr.Host() != contact.Addr.Host() {
								t.Errorf("re-INVITE Contact URI = %v, want host %q", c.URI, contact.Addr.Host())
							}
						}
						cseq, ok := req.Headers.CSeq()
						if !ok {
							t.Error("re-INVITE missing CSeq")
						} else if cseq.Method != sip.RequestMethodInvite || cseq.SeqNum != before+1 {
							t.Errorf("re-INVITE CSeq = %+v, want %d INVITE", cseq, before+1)
						}
						if len(req.Body) == 0 {
							t.Error("re-INVITE body empty, want the offer")
						}
						if got, ok := req.Headers.ContentType(); !ok || got == nil || got.String() != ct.String() {
							t.Errorf("re-INVITE Content-Type = %v, want %v", got, ct)
						}
						return att.DoStateful(ctx, sip.ClientTransactionOptions{Timing: timing})
					}
					return nil, errors.ErrorWrap("test expected a request attempt")
				},
			)
			startCh <- startOutcome{tx, err}
		}()

		// The very first packet off the transport is the re-INVITE
		// itself, sent with a fresh branch.
		sent := testutil.WaitResult(t, fx.tpA.requests, "outbound re-INVITE")
		req := sent.req.Message()
		if req.Method != sip.RequestMethodInvite {
			t.Fatalf("first outbound method = %v, want INVITE", req.Method)
		}
		via, _ := req.Headers.FirstVia()
		branch, _ := via.Branch()
		if !sip.IsRFC3261Branch(branch) {
			t.Errorf("re-INVITE Via branch = %q, want RFC 3261 branch", branch)
		}

		// The INVITE first send is still parked on the wire. An ordinary
		// INFO launched now must queue behind the shared first-send
		// gate: no capture and no CSeq allocation while it is held.
		infoErr := make(chan error, 1)
		go func() {
			_, err := uac.DoRequest(t.Context(), sip.RequestMethodInfo)
			infoErr <- err
		}()
		synctest.Wait()
		select {
		case early := <-fx.tpA.requests:
			t.Fatalf("outbound %v while the re-INVITE send is held, want none", early.req.Message().Method)
		default:
		}
		if got := uac.LocalCSeq(); got != before+1 {
			t.Fatalf("LocalCSeq while the re-INVITE send is held = %d, want %d (INFO not allocated)", got, before+1)
		}

		// Releasing the wire completes the re-INVITE start without
		// waiting for its final response, and the queued INFO then
		// leaves first, with the BYE after it: first sends stay in
		// allocation order.
		release()
		outcome := testutil.WaitResult(t, startCh, "dialogcore.StartReInvite")
		if outcome.err != nil {
			t.Fatalf("dialogcore.StartReInvite() error = %v, want nil", outcome.err)
		}
		tx := outcome.tx
		if tx == nil {
			t.Fatal("dialogcore.StartReInvite() tx = nil, want client transaction")
		}

		sentInfo := waitMemReq(t, fx.tpA.requests, sip.RequestMethodInfo)
		if cseq, _ := sentInfo.req.Message().Headers.CSeq(); cseq.SeqNum != before+2 {
			t.Errorf("INFO CSeq = %+v, want %d", cseq, before+2)
		}
		infoVia, _ := sentInfo.req.Message().Headers.FirstVia()
		if infoBranch, _ := infoVia.Branch(); infoBranch == branch {
			t.Errorf("INFO Via branch = %q, want fresh branch different from the re-INVITE", infoBranch)
		}
		fx.reply(t, sentInfo)
		if err := testutil.WaitResult(t, infoErr, "uac.DoRequest(INFO)"); err != nil {
			t.Fatalf("Dialog.DoRequest(INFO) error = %v, want nil", err)
		}

		termErr := make(chan error, 1)
		go func() { termErr <- uac.Terminate(t.Context(), nil) }()
		sentBye := waitMemReq(t, fx.tpA.requests, sip.RequestMethodBye)
		if cseq, _ := sentBye.req.Message().Headers.CSeq(); cseq.SeqNum != before+3 {
			t.Errorf("BYE CSeq = %+v, want %d", cseq, before+3)
		}
		fx.reply(t, sentBye)
		if err := testutil.WaitResult(t, termErr, "uac.Terminate"); err != nil {
			t.Fatalf("Dialog.Terminate() error = %v, want nil", err)
		}

		// The re-INVITE transaction never saw a final response yet was
		// never blocked or canceled by the later sends.
		if last := tx.LastResponse(); last != nil {
			t.Errorf("re-INVITE tx last response = %v, want nil (final withheld)", last.Status())
		}
	})
}

// allowList renders the response's Allow header values as a flat method
// list.
func allowList(tb testing.TB, res *sip.Response) []string {
	tb.Helper()

	vals := hdrVals(tb, res.Headers, "Allow")
	allow := make([]string, 0, len(vals))
	for _, v := range vals {
		allow = append(allow, strings.Split(v, ", ")...)
	}
	return allow
}

func TestManagedReInviteDispatch_Request(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fx := newCloseMemPair(t)

		// The sink claims whatever the manager passes through, so a
		// foreign request is observable instead of erroring the chain.
		sink := &reqSink{seen: make(chan struct{}, 8)}
		sink.mount(fx.elmB)

		// The dialog is outbound-bound to A while every inbound request
		// arrives at B: the manager routes by identity regardless of the
		// receiving element, and the server transaction must belong to B.
		uas, _ := managedUAS(t, fx.elmA, fx.addrA, fx.peer, "call-reinvin@example.test", sip.TimingConfig{}, false)
		if err := fx.mng.RegisterDialog(uas); err != nil {
			t.Fatalf("Manager.RegisterDialog() error = %v, want nil", err)
		}
		id := uas.ID()

		type invocation struct {
			tx  sip.ServerTransaction
			seq uint
		}
		var (
			mu    sync.Mutex
			calls []invocation
		)
		callCount := func() int {
			mu.Lock()
			defer mu.Unlock()
			return len(calls)
		}
		timing := sip.TimingConfig{T1: 123 * time.Millisecond, Time100: time.Hour}
		unbind := dialogcore.BindReInvite(uas, timing, func(ctx context.Context, _ *sip.RequestEnvelope, tx sip.ServerTransaction, seq uint) error {
			mu.Lock()
			calls = append(calls, invocation{tx, seq})
			mu.Unlock()
			return errors.Wrap(tx.Respond(ctx, sip.ResponseStatusOK))
		})

		// A valid managed re-INVITE reaches the hook with the receiving
		// element's own transaction, the configured timing, and the
		// validated CSeq number.
		invReq := wireDiagReq(t, id, sip.RequestMethodInvite, testInviteSeq+1, nil)
		fx.accept(t, invReq)
		if res := testutil.WaitResult(t, fx.tpB.responses, "re-INVITE answer"); res.Status() != sip.ResponseStatusOK {
			t.Fatalf("re-INVITE response status = %v, want %v", res.Status(), sip.ResponseStatusOK)
		}
		if got := callCount(); got != 1 {
			t.Fatalf("re-INVITE hook calls = %d, want 1", got)
		}
		mu.Lock()
		inv := calls[0]
		mu.Unlock()
		if inv.seq != testInviteSeq+1 {
			t.Errorf("hook seq = %d, want %d", inv.seq, testInviteSeq+1)
		}
		if inv.tx == nil {
			t.Fatal("hook tx = nil, want the receiving server transaction")
		}
		wantKey, err := sip.MakeServerTransactionKey(invReq)
		if err != nil {
			t.Fatalf("sip.MakeServerTransactionKey() error = %v, want nil", err)
		}
		if !inv.tx.Key().Equal(wantKey) {
			t.Errorf("hook tx key = %v, want exact request key %v", inv.tx.Key(), wantKey)
		}
		gotB, ok := fx.elmB.LookupServerTransaction(wantKey)
		if !ok || gotB != inv.tx {
			t.Errorf("B LookupServerTransaction() = %v, %v, want the exact hook transaction", gotB, ok)
		}
		if gotA, ok := fx.elmA.LookupServerTransaction(wantKey); ok {
			t.Errorf("A LookupServerTransaction() = %v, true, want no transaction on the dialog's outbound element", gotA)
		}
		snapshotter, ok := inv.tx.(sip.ServerTransactionSnapshotter)
		if !ok {
			t.Fatal("hook tx does not expose snapshots, want ServerTransactionSnapshotter")
		}
		snap, err := snapshotter.Snapshot()
		if err != nil {
			t.Fatalf("sip.ServerTransactionSnapshotter.Snapshot() error = %v, want nil", err)
		}
		if snap.Timing != timing {
			t.Errorf("tx timing = %+v, want configured %+v", snap.Timing, timing)
		}

		// Lower and equal CSeq on new managed INVITE transactions are
		// answered 500 without reaching the hook.
		for _, seq := range []uint{testInviteSeq + 1, testInviteSeq} {
			fx.accept(t, wireDiagReq(t, id, sip.RequestMethodInvite, seq, nil))
			res := testutil.WaitResult(t, fx.tpB.responses, "stale re-INVITE answer")
			if res.Status() != sip.ResponseStatusServerInternalError {
				t.Errorf("re-INVITE CSeq %d response status = %v, want %v", seq, res.Status(), sip.ResponseStatusServerInternalError)
			}
		}
		if got := callCount(); got != 1 {
			t.Errorf("re-INVITE hook calls after stale sends = %d, want 1", got)
		}

		// With the binding installed, a rejected ordinary send
		// advertises INVITE in Allow.
		fx.accept(t, wireDiagReq(t, id, sip.RequestMethodInfo, testInviteSeq+2, nil))
		res405 := testutil.WaitResult(t, fx.tpB.responses, "INFO answer")
		if res405.Status() != sip.ResponseStatusMethodNotAllowed {
			t.Fatalf("INFO response status = %v, want %v", res405.Status(), sip.ResponseStatusMethodNotAllowed)
		}
		if allow := allowList(t, res405.Message()); !slices.Contains(allow, "INVITE") {
			t.Errorf("bound 405 Allow = %v, want INVITE advertised", allow)
		}

		// After unbind the same dialog answers INVITE itself with 405
		// and no INVITE in Allow; the hook never runs again.
		unbind()
		fx.accept(t, wireDiagReq(t, id, sip.RequestMethodInvite, testInviteSeq+3, nil))
		resUnb := testutil.WaitResult(t, fx.tpB.responses, "unbound re-INVITE answer")
		if resUnb.Status() != sip.ResponseStatusMethodNotAllowed {
			t.Fatalf("unbound re-INVITE response status = %v, want %v", resUnb.Status(), sip.ResponseStatusMethodNotAllowed)
		}
		if allow := allowList(t, resUnb.Message()); slices.Contains(allow, "INVITE") {
			t.Errorf("unbound 405 Allow = %v, want no INVITE", allow)
		}
		if got := callCount(); got != 1 {
			t.Errorf("re-INVITE hook calls after unbind = %d, want 1", got)
		}

		// A foreign-tag request never reaches the dialog at all: the
		// manager passes it down the chain.
		foreign := id
		foreign.LocalTag = "mallory"
		fx.accept(t, wireDiagReq(t, foreign, sip.RequestMethodInvite, testInviteSeq+4, nil))
		testutil.WaitResult(t, sink.seen, "foreign request pass-through")
		if mtds := sink.methods(); !slices.Contains(mtds, sip.RequestMethodInvite) {
			t.Errorf("sink methods = %v, want the foreign INVITE passed through", mtds)
		}
		if got := callCount(); got != 1 {
			t.Errorf("re-INVITE hook calls after foreign send = %d, want 1", got)
		}
	})
}

func TestManagedReInviteDispatch_Ack(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fx := newCloseMemPair(t)
		sink := &reqSink{seen: make(chan struct{}, 8)}
		sink.mount(fx.elmB)

		uas, _ := managedUAS(t, fx.elmB, fx.addrB, fx.peer, "call-reinvack@example.test", sip.TimingConfig{}, false)
		if err := fx.mng.RegisterDialog(uas); err != nil {
			t.Fatalf("Manager.RegisterDialog() error = %v, want nil", err)
		}
		id := uas.ID()
		before := observedState(uas)

		const seqX, seqY = 100, 101
		ackedX, releaseX := dialogcore.TrackReInviteAck(uas, seqX)
		defer releaseX()
		ackedY, releaseY := dialogcore.TrackReInviteAck(uas, seqY)
		defer releaseY()

		// The exact ACK closes only its own tracker: the other tracked
		// exchange and the initial ACK signal stay open.
		fx.accept(t, wireDiagReq(t, id, sip.RequestMethodAck, seqX, nil))
		testutil.WaitClosed(t, ackedX, "tracked ACK x")
		select {
		case <-ackedY:
			t.Fatal("tracked ACK y closed by the x ACK, want open")
		default:
		}
		select {
		case <-uas.Acknowledged():
			t.Fatal("Dialog.Acknowledged() on uas closed by a re-INVITE ACK, want open")
		default:
		}

		// A duplicate has no effect; wrong CSeq or foreign tags fall
		// through to the rest of the chain.
		fx.accept(t, wireDiagReq(t, id, sip.RequestMethodAck, seqX, nil))
		fx.accept(t, wireDiagReq(t, id, sip.RequestMethodAck, 102, nil))
		foreign := id
		foreign.RemoteTag = "mallory"
		fx.accept(t, wireDiagReq(t, foreign, sip.RequestMethodAck, seqY, nil))
		synctest.Wait()
		select {
		case <-ackedY:
			t.Fatal("tracked ACK y closed by a foreign ACK, want open")
		default:
		}
		if mtds := sink.methods(); len(mtds) != 2 {
			t.Errorf("sink methods = %v, want exactly the unmatched ACK pair", mtds)
		}

		// No ACK produced a response, a transaction, or sequence work.
		select {
		case res := <-fx.tpB.responses:
			t.Errorf("response after ACKs = %v, want none", res.Status())
		default:
		}
		if mtds := srvTxMethods(fx.elmB); len(mtds) != 0 {
			t.Errorf("B server transaction methods after ACKs = %v, want none", mtds)
		}
		if after := observedState(uas); after.LocalCSeq != before.LocalCSeq || after.RemoteCSeq != before.RemoteCSeq {
			t.Errorf("CSeq after ACK = %d/%d, want %d/%d",
				after.LocalCSeq, after.RemoteCSeq,
				before.LocalCSeq, before.RemoteCSeq,
			)
		}

		// The initial ACK keeps its once-only semantics on the shared
		// dispatch: the first bytes win, the duplicate is absorbed. Even
		// a tracker staged on the colliding initial number stays open —
		// the handshake ACK is never swallowed by an exchange tracker.
		ackedInit, releaseInit := dialogcore.TrackReInviteAck(uas, testInviteSeq)
		defer releaseInit()
		fx.accept(t, wireDiagReq(t, id, sip.RequestMethodAck, testInviteSeq, []byte("ack-v1")))
		fx.accept(t, wireDiagReq(t, id, sip.RequestMethodAck, testInviteSeq, []byte("ack-v2")))
		testutil.WaitClosed(t, uas.Acknowledged(), "uas.Acknowledged()")
		if got := uas.ReceivedAck().Body(); !slices.Equal(got, []byte("ack-v1")) {
			t.Errorf("ReceivedAck() body = %q, want %q", got, "ack-v1")
		}
		select {
		case <-ackedInit:
			t.Error("colliding initial-number tracker closed by the handshake ACK, want open")
		default:
		}

		// The UAC role recognizes only its tracked exchanges: the
		// initial-INVITE number falls through, its own tracked ACK
		// closes.
		uac := managedUAC(t, fx.elmA, fx.peer, "call-reinvack-uac@example.test")
		if err := fx.mng.RegisterDialog(uac); err != nil {
			t.Fatalf("Manager.RegisterDialog(uac) error = %v, want nil", err)
		}
		uacID := uac.ID()
		ackedU, releaseU := dialogcore.TrackReInviteAck(uac, 200)
		defer releaseU()

		fx.accept(t, wireDiagReq(t, uacID, sip.RequestMethodAck, testInviteSeq, nil))
		synctest.Wait()
		select {
		case <-ackedU:
			t.Fatal("UAC tracked ACK closed by the initial number, want open")
		default:
		}
		fx.accept(t, wireDiagReq(t, uacID, sip.RequestMethodAck, 200, nil))
		testutil.WaitClosed(t, ackedU, "UAC tracked ACK")
		if mtds := sink.methods(); len(mtds) != 3 {
			t.Errorf("sink methods = %v, want the UAC initial-number ACK passed through", mtds)
		}
	})
}
