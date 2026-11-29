package useragent

import (
	"context"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/shared"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/internal/testutil/siptest"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/header"
)

// sessTiming keeps the session tests' close exchanges on a short clock
// so gates and budgets resolve quickly, while leaving enough headroom
// for a held BYE to outlive the test's remote-BYE orchestration under
// race-detector load.
var sessTiming = sip.TimingConfig{T1: 100 * time.Millisecond}

// peerReq is one request datagram read by the wire peer, kept with its
// source address so the test can answer it by hand.
type peerReq struct {
	req *sip.Request
	src netip.AddrPort
	err error
}

// recvReq waits for the next inbound request carrying callID within the
// read budget. It reports errors instead of failing so helper goroutines
// can use it; only one reader may be active on the socket at a time.
func (p *sessPeer) recvReq(callID string) peerReq {
	deadline := time.Now().Add(sessReadTimeout)
	for {
		if err := p.conn.SetReadDeadline(deadline); err != nil {
			return peerReq{err: err}
		}
		buf := make([]byte, 64*1024)
		n, src, err := p.conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			return peerReq{err: err}
		}
		msg, err := sip.ParseMessage(buf[:n])
		if err != nil {
			continue
		}
		req, ok := msg.(*sip.Request)
		if !ok {
			continue
		}
		if cid, ok := req.Headers.CallID(); !ok || string(cid) != callID {
			continue
		}
		return peerReq{req: req, src: src}
	}
}

// respond renders a response to req and sends it back to src.
func (p *sessPeer) respond(req *sip.Request, src netip.AddrPort, sts sip.ResponseStatus) error {
	res, err := req.NewResponse(sts)
	if err != nil {
		return err
	}
	_, err = p.conn.WriteToUDPAddrPort([]byte(shared.Render(res)), src)
	return err
}

// collectReqs drains inbound request datagrams for d and returns them in
// arrival order; used for silence and retransmission assertions.
func (p *sessPeer) collectReqs(d time.Duration) []*sip.Request {
	deadline := time.Now().Add(d)
	var reqs []*sip.Request
	for {
		if err := p.conn.SetReadDeadline(deadline); err != nil {
			return reqs
		}
		buf := make([]byte, 64*1024)
		n, _, err := p.conn.ReadFrom(buf)
		if err != nil {
			return reqs
		}
		msg, err := sip.ParseMessage(buf[:n])
		if err != nil {
			continue
		}
		if req, ok := msg.(*sip.Request); ok {
			reqs = append(reqs, req)
		}
	}
}

// sameSessTx reports whether two parsed requests belong to the same
// transaction: identical Call-ID, top Via branch, and CSeq. A client
// transaction on unreliable transport retransmits such a request until
// its response is absorbed, which is lawful wire behavior.
func sameSessTx(a, b *sip.Request) bool {
	if a.Method != b.Method {
		return false
	}

	acid, ok := a.Headers.CallID()
	if !ok {
		return false
	}

	bcid, ok := b.Headers.CallID()
	if !ok || acid != bcid {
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

// callIDOf returns the request's Call-ID.
func callIDOf(req *sip.Request) string {
	cid, _ := req.Headers.CallID()
	return string(cid)
}

// newBoundSess builds a confirmed caller-side dialog on elm whose
// remote target points at the peer's socket, registers its session
// branch in the user agent's private manager, and attaches a session.
func newBoundSess(tb testing.TB, ua *UserAgent, elm *sip.Element, peer *sessPeer, callID string, timing sip.TimingConfig) (*Session, *dialog.Dialog) {
	tb.Helper()

	inv := sessInvite(tb, callID)
	inv.Headers.Set(header.Contact{{URI: sessPeerURI(peer.addr, "alice")}})
	res := sessInviteRes(tb, inv, sip.ResponseStatusOK)
	res.Headers.Set(header.Contact{{URI: sessPeerURI(peer.addr, "bob")}})
	dlg, err := dialog.NewUAC(elm, inv, res)
	if err != nil {
		tb.Fatalf("dialog.NewUAC() error = %v, want nil", err)
	}
	branch := newSessBranch(dlg)
	if err := ua.registerBranch(tb.Context(), branch, false); err != nil {
		tb.Fatalf("ua.registerBranch() error = %v, want nil", err)
	}
	sess := newSess(branch, timing)
	if sess.Dialog() != dlg {
		tb.Fatalf("useragent.newSess() attached dialog = %v, want the branch dialog", sess.Dialog())
	}
	return sess, dlg
}

// newBoundUASSess builds a confirmed callee-side dialog on elm from a
// peer INVITE whose Contact is the peer's socket, registers its session
// branch, and attaches a session. The dialog's initial INVITE server
// transaction is never created here, so its BYE gate opens only on a
// matching ACK.
func newBoundUASSess(
	tb testing.TB,
	ua *UserAgent,
	elm *sip.Element,
	peer *sessPeer,
	callID string,
	timing sip.TimingConfig,
) (*Session, *dialog.Dialog) {
	tb.Helper()

	calleeURI := &sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("bob.example.test")}
	inv, err := sip.NewRequest(sip.RequestMethodInvite, calleeURI,
		&sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("alice.example.test")}, calleeURI,
		sip.RequestOptions{CallID: callID, LocalTag: "alice", SeqNum: sessInviteSeq})
	if err != nil {
		tb.Fatalf("sip.NewRequest(INVITE) error = %v, want nil", err)
	}
	inv.Headers.Set(header.Contact{{URI: sessPeerURI(peer.addr, "alice")}})
	res, err := inv.NewResponse(sip.ResponseStatusOK, sip.ResponseOptions{
		LocalTag: "bob",
		Headers:  make(sip.Headers).Set(header.Contact{{URI: sessPeerURI(peer.addr, "bob")}}),
	})
	if err != nil {
		tb.Fatalf("inv.NewResponse() error = %v, want nil", err)
	}
	dlg, err := dialog.NewUAS(elm, inv, res)
	if err != nil {
		tb.Fatalf("dialog.NewUAS() error = %v, want nil", err)
	}
	branch := newSessBranch(dlg)
	if err := ua.registerBranch(tb.Context(), branch, false); err != nil {
		tb.Fatalf("ua.registerBranch() error = %v, want nil", err)
	}
	sess := newSess(branch, timing)
	if sess.Dialog() != dlg {
		tb.Fatalf("useragent.newSess() attached dialog = %v, want the branch dialog", sess.Dialog())
	}
	return sess, dlg
}

// gatePeerBye starts a peer reader that captures the first request for
// callID — the session's local BYE — and holds its response until
// release closes, then answers 200. It returns a channel carrying the
// captured request.
func gatePeerBye(peer *sessPeer, callID string, release <-chan struct{}) chan peerReq {
	byeCh := make(chan peerReq, 1)
	go func() {
		got := peer.recvReq(callID)
		byeCh <- got
		if got.err != nil {
			return
		}
		<-release
		_ = peer.respond(got.req, got.src, sip.ResponseStatusOK)
	}()
	return byeCh
}

// assertSameTxReqs fails when reqs holds a request from a transaction
// other than first's — only retransmissions of the shared exchange are
// lawful after the first send.
func assertSameTxReqs(tb testing.TB, first *sip.Request, reqs []*sip.Request) {
	tb.Helper()

	for _, req := range reqs {
		if !sameSessTx(req, first) {
			tb.Fatalf("peer received %v (Call-ID %s), want only retransmissions of the shared BYE",
				req.Method,
				callIDOf(req),
			)
		}
	}
}

// drainSameTx asserts every already-captured outbound request is a
// retransmission of one of firsts — same-transaction duplicates the
// exchange may legitimately send while its response is in flight.
func drainSameTx(tb testing.TB, fx *inviteMemFixture, firsts ...inviteWireReq) {
	tb.Helper()

	synctest.Wait()
	for {
		select {
		case sent := <-fx.out:
			lawful := false
			for _, first := range firsts {
				if sameSessTx(sent.env.Message(), first.env.Message()) {
					lawful = true
					break
				}
			}
			if !lawful {
				tb.Fatalf("peer received %v (Call-ID %s), want only retransmissions of the shared BYE",
					sent.env.Message().Method,
					callIDOf(sent.env.Message()),
				)
			}
		default:
			return
		}
	}
}

func TestSession_ConcurrentTerminate(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fx := newInviteMemFixture(t, Options{})
		ua, elmA := fx.ua, fx.elm
		peer := &sessPeer{addr: memPeerAddr}

		s1, d1 := newBoundSess(t, ua, elmA, peer, "call-conc@example.test", sessTiming)
		s2, d2 := newBoundSess(t, ua, elmA, peer, "call-sib@example.test", sessTiming)

		// Both associations are live in the internal session registry.
		if !ua.sessReg.has(s1) || !ua.sessReg.has(s2) {
			t.Fatal("user agent session registry missing an active association")
		}

		// A subscriber parked inside its callback proves the internal
		// association retires without waiting for public delivery.
		subCh := make(chan error, 1)
		subEntered := make(chan struct{})
		subRelease := make(chan struct{})
		releaseSub := sync.OnceFunc(func() { close(subRelease) })
		defer releaseSub()
		s1.BindTerminatedHandler(func(err error) {
			subCh <- err
			close(subEntered)
			<-subRelease
		})

		// The dialog's own termination event keeps the application
		// cause.
		dTermCh := make(chan dialog.Termination, 1)
		d1.BindTerminatedHandler(func(term dialog.Termination) { dTermCh <- term })

		cause := errors.New("application hangup")
		const callers = 3
		termErrs := make(chan error, callers)
		for range callers {
			go func() { termErrs <- s1.Terminate(t.Context(), cause) }()
		}

		// A timed-out waiter leaves with its own error while the
		// admitted exchange stays in flight.
		ctxT, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		t.Cleanup(cancel)
		waiterErr := make(chan error, 1)
		go func() { waiterErr <- s1.Terminate(ctxT, cause) }()

		got := fx.next(t, sip.RequestMethodBye, d1.ID().RemoteTag)
		if cid := callIDOf(got.env.Message()); cid != "call-conc@example.test" {
			t.Fatalf("outbound BYE Call-ID = %q, want call-conc@example.test", cid)
		}
		synctest.Wait()
		time.Sleep(300 * time.Millisecond)
		if err := testutil.WaitResult(t, waiterErr, "timed out Terminate"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("timed out Terminate() error = %v, want %v", err, context.DeadlineExceeded)
		}

		// A retry after the timed-out waiter joins the same exchange;
		// it must not admit a second BYE.
		retryErr := make(chan error, 1)
		go func() { retryErr <- s1.Terminate(t.Context(), nil) }()
		synctest.Wait()

		// The sibling session stays open and registered.
		select {
		case <-s2.Done():
			t.Fatal("sibling session Done() closed, want still open")
		default:
		}
		if !ua.sessReg.has(s2) {
			t.Fatal("sibling association missing from the session registry")
		}

		feed(t, got, resOK(t, got))
		for range callers {
			if err := testutil.WaitResult(t, termErrs, "concurrent Terminate"); err != nil {
				t.Fatalf("concurrent Terminate() error = %v, want nil", err)
			}
		}
		if err := testutil.WaitResult(t, retryErr, "s1.Terminate() after waiter timeout"); err != nil {
			t.Fatalf("s1.Terminate() after waiter timeout error = %v, want nil", err)
		}
		testutil.WaitClosed(t, s1.Done(), "s1.Done()")

		// Exactly one local BYE exchange went out: only same-transaction
		// retransmissions may remain captured.
		drainSameTx(t, fx, got)

		// The committed result keeps the supplied cause on the dialog's
		// termination event while the session outcome is nil.
		term := testutil.WaitResult(t, dTermCh, "dialog termination event")
		if term.Reason != dialog.TerminationLocalBye {
			t.Fatalf("termination reason = %v, want %v", term.Reason, dialog.TerminationLocalBye)
		}
		if !errors.Is(term.Cause, cause) {
			t.Fatalf("termination cause = %v, want %v", term.Cause, cause)
		}
		if term.Err != nil {
			t.Fatalf("termination Err = %v, want nil", term.Err)
		}
		if err := <-subCh; err != nil {
			t.Fatalf("subscriber outcome = %v, want nil", err)
		}
		waitOpChan(t, subEntered, "blocked session subscriber")

		// While the subscriber is still parked, the internal registry
		// dropped only the closed association.
		if ua.sessReg.has(s1) {
			t.Fatal("closed session still in the registry, want retired")
		}
		if !ua.sessReg.has(s2) {
			t.Fatal("sibling association dropped, want preserved")
		}
		releaseSub()

		// A repeated Terminate returns the committed outcome without
		// another exchange; the sibling is unaffected.
		if err := s1.Terminate(t.Context(), nil); err != nil {
			t.Fatalf("repeated Terminate() error = %v, want nil", err)
		}
		drainSameTx(t, fx, got)

		// The sibling still closes on its own path.
		sibErr := make(chan error, 1)
		go func() { sibErr <- s2.Terminate(t.Context(), nil) }()
		var sibBye inviteWireReq
		for {
			sent := fx.next(t, sip.RequestMethodBye, d2.ID().RemoteTag)
			if callIDOf(sent.env.Message()) == "call-sib@example.test" {
				sibBye = sent
				break
			}
		}
		feed(t, sibBye, resOK(t, sibBye))
		if err := testutil.WaitResult(t, sibErr, "sibling s2.Terminate"); err != nil {
			t.Fatalf("sibling s2.Terminate() error = %v, want nil", err)
		}
		testutil.WaitClosed(t, s2.Done(), "s2.Done()")
		drainSameTx(t, fx, got, sibBye)
	})
}

func TestSession_RemoteBye(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newInviteMemFixture(t, Options{})
		ua, elmA := fx.ua, fx.elm

		sess, dlg := newBoundSess(t, ua, elmA, &sessPeer{addr: memPeerAddr}, "call-remote@example.test", sessTiming)

		var termCnt atomic.Int32
		termCh := make(chan error, 1)
		sess.BindTerminatedHandler(func(err error) {
			termCnt.Add(1)
			termCh <- err
		})

		// Every stateful inbound answer lands in the capture: the
		// remote BYE's 200 and its retransmitted twin.
		responses := make(chan *sip.ResponseEnvelope, 4)
		fx.tp.sendRes = func(_ context.Context, res *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
			responses <- res
			return nil
		}

		// The local BYE goes out without a fed response, so the
		// session close stays in flight while a remote BYE arrives.
		termErr := make(chan error, 1)
		go func() { termErr <- sess.Terminate(t.Context(), nil) }()
		got := fx.next(t, sip.RequestMethodBye, dlg.ID().RemoteTag)
		if got.tx == nil {
			t.Fatal("captured local BYE transaction = nil, want a stateful send")
		}

		// The remote BYE is answered statefully and wins the terminal
		// commit; its same-transaction retransmission gets the
		// transaction's cached 200 without another termination.
		bye := sip.NewRequestEnvelope(sessDiagReq(t, dlg.ID(), sip.RequestMethodBye, 43)).
			SetTransport(sip.UDPMetadata()).
			SetLocalAddr(memLocAddr).
			SetRemoteAddr(memPeerAddr)
		fx.deliver(t, bye)
		if got := testutil.WaitResult(t, responses, "remote BYE answer").Status(); got != sip.ResponseStatusOK {
			t.Fatalf("remote BYE response status = %v, want %v", got, sip.ResponseStatusOK)
		}
		fx.deliver(t, bye.Clone().(*sip.RequestEnvelope))
		if got := testutil.WaitResult(t, responses, "remote BYE retransmission answer").Status(); got != sip.ResponseStatusOK {
			t.Fatalf("remote BYE retransmission status = %v, want %v", got, sip.ResponseStatusOK)
		}

		if err := <-termErr; err != nil {
			t.Fatalf("sess.Terminate() error = %v, want nil (committed remote BYE)", err)
		}
		testutil.WaitClosed(t, sess.Done(), "sess.Done()")
		if err := <-termCh; err != nil {
			t.Fatalf("subscriber outcome = %v, want nil", err)
		}
		if ua.sessReg.has(sess) {
			t.Fatal("terminated session still in the registry, want retired")
		}

		// Done is closed for late waiters, and a late termination
		// binding replays the identical committed outcome once.
		select {
		case <-sess.Done():
		default:
			t.Fatal("late sess.Done() still open, want closed")
		}
		lateCh := make(chan error, 1)
		sess.BindTerminatedHandler(func(err error) { lateCh <- err })
		if err := testutil.WaitResult(t, lateCh, "late termination replay"); err != nil {
			t.Fatalf("late subscriber outcome = %v, want nil", err)
		}

		// The stranded local BYE's transaction died with the close;
		// nothing may leave after the remote win.
		synctest.Wait()
		fx.quiet(t, "after remote BYE won")
		if got := termCnt.Load(); got != 1 {
			t.Fatalf("termination deliveries = %d, want 1", got)
		}
	})
}

func TestSession_CrossedBye(t *testing.T) {
	t.Parallel()

	t.Run("held gate", func(t *testing.T) {
		t.Parallel()

		ua := newSessUA(t)
		elmA, addrA := siptest.NewLoopbackUDPElement(t, sip.UDPMetadata())
		if unbind := elmA.UseComponent(ua); unbind == nil {
			t.Fatal("elmA.UseComponent() unbind = nil, want non-nil")
		}
		peer := newSessPeer(t)

		// The UAS gate is held: no ACK arrived and no bound INVITE
		// transaction can expire, so local close parks without a BYE.
		sess, dlg := newBoundUASSess(t, ua, elmA, peer, "call-held@example.test", sessTiming)
		termCh := make(chan error, 1)
		sess.BindTerminatedHandler(func(err error) { termCh <- err })

		termErr := make(chan error, 1)
		go func() { termErr <- sess.Terminate(t.Context(), nil) }()

		// The held gate prevents an outgoing BYE but not an incoming one.
		for _, req := range peer.collectReqs(300 * time.Millisecond) {
			t.Fatalf("peer received %v while the UAS gate was held, want silence", req.Method)
		}
		peer.send(t, sessDiagReq(t, dlg.ID(), sip.RequestMethodBye, sessInviteSeq+1), addrA)
		if res := peer.readRes(t, "call-held@example.test"); res.Status != sip.ResponseStatusOK {
			t.Fatalf("remote BYE response status = %v, want %v", res.Status, sip.ResponseStatusOK)
		}
		if err := <-termErr; err != nil {
			t.Fatalf("sess.Terminate() error = %v, want nil (committed remote BYE)", err)
		}
		if err := <-termCh; err != nil {
			t.Fatalf("subscriber outcome = %v, want nil", err)
		}
		testutil.WaitClosed(t, sess.Done(), "sess.Done()")
	})

	t.Run("gate open", func(t *testing.T) {
		t.Parallel()

		ua := newSessUA(t)
		elmA, addrA := siptest.NewLoopbackUDPElement(t, sip.UDPMetadata())
		if unbind := elmA.UseComponent(ua); unbind == nil {
			t.Fatal("elmA.UseComponent() unbind = nil, want non-nil")
		}
		peer := newSessPeer(t)

		sess, dlg := newBoundUASSess(t, ua, elmA, peer, "call-open@example.test", sessTiming)
		var termCnt atomic.Int32
		termCh := make(chan error, 1)
		sess.BindTerminatedHandler(func(err error) {
			termCnt.Add(1)
			termCh <- err
		})

		// The matching initial ACK opens the BYE gate.
		peer.send(t, sessDiagReq(t, dlg.ID(), sip.RequestMethodAck, sessInviteSeq), addrA)
		testutil.WaitClosed(t, dlg.Acknowledged(), "dlg.Acknowledged()")

		// Local and remote BYE cross: the local exchange goes out, the
		// remote one is still answered statefully, and only one terminal
		// result commits.
		release := make(chan struct{})
		byeCh := gatePeerBye(peer, "call-open@example.test", release)
		termErr := make(chan error, 1)
		go func() { termErr <- sess.Terminate(t.Context(), nil) }()
		got := <-byeCh
		if got.err != nil {
			t.Fatalf("peer BYE read error = %v, want nil", got.err)
		}
		peer.send(t, sessDiagReq(t, dlg.ID(), sip.RequestMethodBye, sessInviteSeq+1), addrA)
		if res := peer.readRes(t, "call-open@example.test"); res.Status != sip.ResponseStatusOK {
			t.Fatalf("crossed BYE response status = %v, want %v", res.Status, sip.ResponseStatusOK)
		}
		if err := <-termErr; err != nil {
			t.Fatalf("sess.Terminate() error = %v, want nil (committed remote BYE)", err)
		}
		if err := <-termCh; err != nil {
			t.Fatalf("subscriber outcome = %v, want nil", err)
		}
		close(release)
		if got := termCnt.Load(); got != 1 {
			t.Fatalf("termination deliveries = %d, want 1", got)
		}
		assertSameTxReqs(t, got.req, peer.collectReqs(300*time.Millisecond))
	})
}

func TestSession_TerminatedHandler(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fx := newInviteMemFixture(t, Options{})
		ua, elmA := fx.ua, fx.elm
		peer := &sessPeer{addr: memPeerAddr}

		sess, dlg := newBoundSess(t, ua, elmA, peer, "call-termsub@example.test", sessTiming)
		sibling, _ := newBoundSess(t, ua, elmA, peer, "call-subsib@example.test", sessTiming)

		// One active observer and one bound then unbound twice before
		// termination admission: the removed one is never delivered.
		var cnt1 atomic.Int32
		got1 := make(chan error, 1)
		sess.BindTerminatedHandler(func(err error) {
			cnt1.Add(1)
			got1 <- err
		})
		var cnt2 atomic.Int32
		unbind2 := sess.BindTerminatedHandler(func(error) { cnt2.Add(1) })
		unbind2()
		unbind2()

		// A held observer proves the internal association retires
		// without waiting for public delivery.
		heldEntered := make(chan struct{})
		heldRelease := make(chan struct{})
		releaseHeld := sync.OnceFunc(func() { close(heldRelease) })
		defer releaseHeld()
		heldCh := make(chan error, 1)
		sess.BindTerminatedHandler(func(err error) {
			close(heldEntered)
			<-heldRelease
			heldCh <- err
		})

		// One more bind races the terminal commit: whether it lands
		// before or after, it receives the committed outcome exactly
		// once.
		barrier := make(chan struct{})
		var cnt3 atomic.Int32
		got3 := make(chan error, 1)
		go func() {
			<-barrier
			sess.BindTerminatedHandler(func(err error) {
				cnt3.Add(1)
				got3 <- err
			})
		}()
		close(barrier)

		responses := make(chan *sip.ResponseEnvelope, 4)
		fx.tp.sendRes = func(_ context.Context, res *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
			responses <- res
			return nil
		}

		fx.deliver(t, sip.NewRequestEnvelope(sessDiagReq(t, dlg.ID(), sip.RequestMethodBye, 43)).
			SetTransport(sip.UDPMetadata()).
			SetLocalAddr(memLocAddr).
			SetRemoteAddr(memPeerAddr))
		if res := testutil.WaitResult(t, responses, "remote BYE answer"); res.Status() != sip.ResponseStatusOK {
			t.Fatalf("remote BYE response status = %v, want %v", res.Status(), sip.ResponseStatusOK)
		}
		testutil.WaitClosed(t, sess.Done(), "sess.Done()")

		// A bind after Done replays the same committed outcome once.
		got4 := make(chan error, 1)
		sess.BindTerminatedHandler(func(err error) { got4 <- err })

		for name, ch := range map[string]chan error{"active": got1, "racing": got3, "late": got4} {
			if err := testutil.WaitResult(t, ch, name+" subscriber outcome"); err != nil {
				t.Fatalf("%s subscriber outcome = %v, want nil", name, err)
			}
		}
		for _, cnt := range []*atomic.Int32{&cnt1, &cnt3} {
			if got := cnt.Load(); got != 1 {
				t.Fatalf("termination deliveries = %d, want 1", got)
			}
		}
		if got := cnt2.Load(); got != 0 {
			t.Fatalf("unbound subscriber deliveries = %d, want 0", got)
		}

		// While the held observer is still parked, the association is
		// retired and the active sibling is preserved.
		waitOpChan(t, heldEntered, "held session subscriber")
		if ua.sessReg.has(sess) {
			t.Fatal("closed session still in the registry, want retired")
		}
		if !ua.sessReg.has(sibling) {
			t.Fatal("sibling association dropped, want preserved")
		}
		releaseHeld()
		if err := testutil.WaitResult(t, heldCh, "held subscriber outcome"); err != nil {
			t.Fatalf("held subscriber outcome = %v, want nil", err)
		}

		// An unsuccessful BYE classifies the committed failure once: a
		// timed-out waiter's context error is not stored, and late
		// observers plus a repeated Terminate receive the same
		// ErrSessionByeFailed.
		sf, dFail := newBoundSess(t, ua, elmA, peer, "call-bye-fail@example.test", sessTiming)

		ctxT, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		t.Cleanup(cancel)
		waiterErr := make(chan error, 1)
		go func() { waiterErr <- sf.Terminate(ctxT, nil) }()
		var got inviteWireReq
		for {
			sent := fx.next(t, sip.RequestMethodBye, dFail.ID().RemoteTag)
			if callIDOf(sent.env.Message()) == "call-bye-fail@example.test" {
				got = sent
				break
			}
		}
		synctest.Wait()
		time.Sleep(300 * time.Millisecond)
		if err := testutil.WaitResult(t, waiterErr, "timed out sf.Terminate"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("timed out sf.Terminate() error = %v, want %v", err, context.DeadlineExceeded)
		}
		res, err := got.env.NewResponse(sip.ResponseStatusServerInternalError)
		if err != nil {
			t.Fatalf("BYE NewResponse(500) error = %v, want nil", err)
		}
		feed(t, got, res)

		if err := sf.Terminate(t.Context(), nil); !errors.Is(err, ErrSessionByeFailed) {
			t.Fatalf("repeated sf.Terminate() error = %v, want %v", err, ErrSessionByeFailed)
		}
		lateFail := make(chan error, 1)
		sf.BindTerminatedHandler(func(err error) { lateFail <- err })
		if err := testutil.WaitResult(t, lateFail, "late failure replay"); !errors.Is(err, ErrSessionByeFailed) {
			t.Fatalf("late subscriber outcome = %v, want %v", err, ErrSessionByeFailed)
		}
		drainSameTx(t, fx, got)
	})
}

func TestSession_ManagerShutdownSharesBye(t *testing.T) {
	t.Parallel()

	ua := newSessUA(t)
	elmA, _ := siptest.NewLoopbackUDPElement(t, sip.UDPMetadata())
	if unbind := elmA.UseComponent(ua); unbind == nil {
		t.Fatal("elmA.UseComponent() unbind = nil, want non-nil")
	}
	peer := newSessPeer(t)

	sess, _ := newBoundSess(t, ua, elmA, peer, "call-mgrshare@example.test", sessTiming)
	var termCnt atomic.Int32
	termCh := make(chan error, 1)
	sess.BindTerminatedHandler(func(err error) {
		termCnt.Add(1)
		termCh <- err
	})

	release := make(chan struct{})
	byeCh := gatePeerBye(peer, "call-mgrshare@example.test", release)

	// Session termination and manager shutdown race on one barrier:
	// whoever reaches the dialog first admits the single shared exchange.
	barrier := make(chan struct{})
	var wg sync.WaitGroup
	termErr := make(chan error, 1)
	shutErr := make(chan error, 1)
	wg.Go(func() {
		<-barrier
		termErr <- sess.Terminate(t.Context(), nil)
	})
	wg.Go(func() {
		<-barrier
		shutErr <- ua.dlgMng.Shutdown(t.Context())
	})
	close(barrier)

	// The single admitted BYE reaches the peer while both callers still
	// wait on the shared exchange; releasing the held 200 settles them.
	got := <-byeCh
	if got.err != nil {
		t.Fatalf("peer BYE read error = %v, want nil", got.err)
	}
	close(release)
	wg.Wait()

	if err := <-termErr; err != nil {
		t.Fatalf("sess.Terminate() error = %v, want nil", err)
	}
	if err := <-shutErr; err != nil {
		t.Fatalf("ua.dlgMng.Shutdown() error = %v, want nil", err)
	}
	testutil.WaitClosed(t, sess.Done(), "sess.Done()")
	if err := <-termCh; err != nil {
		t.Fatalf("subscriber outcome = %v, want nil", err)
	}
	if got := termCnt.Load(); got != 1 {
		t.Fatalf("termination deliveries = %d, want 1", got)
	}
	if ua.sessReg.has(sess) {
		t.Fatal("terminated session still in the registry, want retired")
	}
	assertSameTxReqs(t, got.req, peer.collectReqs(300*time.Millisecond))
}
