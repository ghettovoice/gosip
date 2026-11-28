package useragent_test

import (
	"bytes"
	"context"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/shared"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/internal/testutil/siptest"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/useragent"
)

// inviteWireTimeout bounds every wire wait so a missing datagram fails the
// test quickly instead of hanging until the package timeout.
const inviteWireTimeout = 6 * time.Second

// fastInviteTiming shrinks every RFC timer the INVITE exchange derives from
// T1, so Timer M — the response-observation window an accepted outgoing
// INVITE keeps open — resolves in a few seconds. T1 stays large enough for
// the response to clear an instrumented, heavily parallel inbound pipeline
// before the client transaction times out at 64*T1.
var fastInviteTiming = sip.TimingConfig{T1: 50 * time.Millisecond, T4: 100 * time.Millisecond}

// replayInviteTiming widens Timer M — the window an accepted INVITE client
// transaction keeps observing duplicate 2xx responses — to nine and a half
// seconds, so a replay arriving after a whole mid-test session close still
// lands inside it under race-instrumented load.
var replayInviteTiming = sip.TimingConfig{T1: 150 * time.Millisecond, T4: 100 * time.Millisecond}

// scriptPeer is a raw loopback UDP peer: its read loop queues every parsed
// request datagram with the datagram's source, so test steps can wait for the
// exact request they want and reply from the recorded address.
type scriptPeer struct {
	conn *net.UDPConn
	reqs chan scriptPeerReq
}

// scriptPeerReq is one received request datagram with its reply address.
type scriptPeerReq struct {
	env *sip.RequestEnvelope
	src netip.AddrPort
}

func newScriptPeer(tb testing.TB) *scriptPeer {
	tb.Helper()

	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		tb.Fatalf("script peer listen: %v", err)
	}
	p := &scriptPeer{conn: conn, reqs: make(chan scriptPeerReq, 64)}
	go p.readLoop()
	tb.Cleanup(func() { conn.Close() })
	return p
}

func (p *scriptPeer) readLoop() {
	buf := make([]byte, 64*1024)
	for {
		n, src, err := p.conn.ReadFrom(buf)
		if err != nil {
			return
		}
		msg, err := sip.ParseMessage(buf[:n])
		if err != nil {
			continue
		}
		req, ok := msg.(*sip.Request)
		if !ok {
			continue
		}
		udpAddr, ok := src.(*net.UDPAddr)
		if !ok {
			continue
		}
		select {
		case p.reqs <- scriptPeerReq{env: sip.NewRequestEnvelope(req), src: udpAddr.AddrPort()}:
		default:
		}
	}
}

// addr returns the peer's bound loopback address.
func (p *scriptPeer) addr() netip.AddrPort {
	return p.conn.LocalAddr().(*net.UDPAddr).AddrPort()
}

// next waits for a received request matching match, skipping retransmissions
// and unrelated traffic.
func (p *scriptPeer) next(tb testing.TB, name string, match func(*sip.Request) bool) scriptPeerReq {
	tb.Helper()
	return p.nextIn(tb, name, match, inviteWireTimeout)
}

// nextIn is next with a caller-chosen bound: post-cancellation wire work
// crosses more goroutine hops (observer drain, branch confirm, cleanup
// admission), which needs a wider bound under -race load.
func (p *scriptPeer) nextIn(tb testing.TB, name string, match func(*sip.Request) bool, window time.Duration) scriptPeerReq {
	tb.Helper()

	deadline := time.After(window)
	for {
		select {
		case wr := <-p.reqs:
			if match(wr.env.Message()) {
				return wr
			}
		case <-deadline:
			tb.Fatalf("useragent: script peer: no %s within %s", name, window)
		}
	}
}

// send renders res and writes it back to the received datagram's source.
func (p *scriptPeer) send(tb testing.TB, wr scriptPeerReq, res *sip.Response) {
	tb.Helper()

	if _, err := p.conn.WriteTo([]byte(shared.Render(res)), net.UDPAddrFromAddrPort(wr.src)); err != nil {
		tb.Fatalf("useragent: script peer send: %v", err)
	}
}

// forkRes builds a dialog-establishing response to the captured INVITE: the
// response carries the peer's usable Contact and the supplied To tag, body,
// and content type. A nil body produces a bodyless response.
func (p *scriptPeer) forkRes(
	tb testing.TB,
	inv *sip.Request,
	sts sip.ResponseStatus,
	tag string,
	body []byte,
	cntType string,
) *sip.Response {
	tb.Helper()

	hdrs := make(sip.Headers).Set(header.Contact{{URI: uriFor(p.addr())}})
	if len(body) > 0 {
		ct, err := sip.ParseHeader("Content-Type: " + cntType)
		if err != nil {
			tb.Fatalf("parse content type: %v", err)
		}
		hdrs.Set(ct)
	}
	res, err := inv.NewResponse(sts, sip.ResponseOptions{
		LocalTag: tag,
		Headers:  hdrs,
		Body:     body,
	})
	if err != nil {
		tb.Fatalf("inv.NewResponse(%v) error = %v, want nil", sts, err)
	}
	return res
}

// resWithRequire clones res and adds a Require option tag header.
func resWithRequire(tb testing.TB, res *sip.Response, tag string) *sip.Response {
	tb.Helper()
	res.Headers.Append(header.Require{header.OptionTag(tag)})
	return res
}

// untagRes drops the To tag so the response is an untagged provisional.
func untagRes(res *sip.Response) *sip.Response {
	if to, ok := res.Headers.To(); ok && to != nil && to.Params != nil {
		delete(to.Params, "tag")
	}
	return res
}

// reqToTag reads the To tag of a received request.
func reqToTag(req *sip.Request) string {
	to, _ := req.Headers.To()
	if to == nil {
		return ""
	}
	tag, _ := to.Tag()
	return tag
}

// isMethodTag matches a received request by method and dialog To tag.
func isMethodTag(method sip.RequestMethod, tag string) func(*sip.Request) bool {
	return func(req *sip.Request) bool {
		return req.Method.Equal(method) && reqToTag(req) == tag
	}
}

// collectPeerReqs drains the peer's queued requests without blocking.
func (p *scriptPeer) collect() []scriptPeerReq {
	var out []scriptPeerReq
	for {
		select {
		case wr := <-p.reqs:
			out = append(out, wr)
		default:
			return out
		}
	}
}

// countMethodTag counts collected requests by method and To tag.
func countMethodTag(reqs []scriptPeerReq, method sip.RequestMethod, tag string) int {
	var n int
	for _, wr := range reqs {
		if wr.env.Message().Method.Equal(method) && reqToTag(wr.env.Message()) == tag {
			n++
		}
	}
	return n
}

// byeSeqs returns the distinct CSeq numbers of BYE requests for tag in
// reqs: UDP retransmissions of one BYE share its sequence number, so a new
// exchange is identified by a sequence number not seen before.
func byeSeqs(reqs []scriptPeerReq, tag string) map[uint]struct{} {
	seqs := map[uint]struct{}{}
	for _, wr := range reqs {
		req := wr.env.Message()
		if !req.Method.Equal(sip.RequestMethodBye) || reqToTag(req) != tag {
			continue
		}
		if cseq, _ := req.Headers.CSeq(); cseq != nil {
			seqs[cseq.SeqNum] = struct{}{}
		}
	}
	return seqs
}

// assertOnlyByeSeqs fails the test when reqs contains a BYE for tag whose
// CSeq number is not in allowed, i.e. a BYE exchange beyond the known ones.
func assertOnlyByeSeqs(tb testing.TB, reqs []scriptPeerReq, tag string, allowed ...uint) {
	tb.Helper()

	ok := map[uint]struct{}{}
	for _, seq := range allowed {
		ok[seq] = struct{}{}
	}
	for seq := range byeSeqs(reqs, tag) {
		if _, known := ok[seq]; !known {
			tb.Errorf("extra BYE exchange for tag %s with CSeq %d, want only %v", tag, seq, allowed)
		}
	}
}

// newInviteUA builds an agent with the test AOR and the supplied option
// overrides; nil-safe defaults keep construction simple.
func newInviteUA(tb testing.TB, o useragent.Options) *useragent.UserAgent {
	tb.Helper()

	if o.AOR == nil {
		o.AOR = testAOR(tb)
	}
	ua, err := useragent.New(o)
	if err != nil {
		tb.Fatalf("useragent.New() error = %v, want nil", err)
	}
	tb.Cleanup(func() { _ = ua.Close() })
	return ua
}

// scriptNegotiator is a recording offer/answer negotiator. Each callback
// records its dialog ID and payload; per-case hooks drive the scripted
// outcomes.
type scriptNegotiator struct {
	mu             sync.Mutex
	offer          useragent.Body
	offerErr       error
	makeOfferCalls int
	answerErr      error
	answerHook     func(dialog.ID, useragent.Body) (useragent.Body, error)
	makeAnswer     []scriptAnswerCall
	onAnswerErr    error
	onAnswerHook   func(dialog.ID, useragent.Body) error
	onAnswer       []scriptAnswerCall
}

type scriptAnswerCall struct {
	id   dialog.ID
	body useragent.Body
}

func (n *scriptNegotiator) MakeOffer(context.Context) (useragent.Body, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.makeOfferCalls++
	return n.offer, n.offerErr
}

func (n *scriptNegotiator) MakeAnswer(_ context.Context, id dialog.ID, offer useragent.Body) (useragent.Body, error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.makeAnswer = append(n.makeAnswer, scriptAnswerCall{id: id, body: offer})
	if n.answerHook != nil {
		return n.answerHook(id, offer)
	}
	return n.offer, n.answerErr
}

func (n *scriptNegotiator) OnAnswer(_ context.Context, id dialog.ID, answer useragent.Body) error {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.onAnswer = append(n.onAnswer, scriptAnswerCall{id: id, body: answer})
	if n.onAnswerHook != nil {
		return n.onAnswerHook(id, answer)
	}
	return n.onAnswerErr
}

// makeAnswerCount reports how often MakeAnswer ran.
func (n *scriptNegotiator) makeAnswerCount() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.makeAnswer)
}

// onAnswerCount reports how often OnAnswer ran.
func (n *scriptNegotiator) onAnswerCount() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.onAnswer)
}

// onAnswerBody returns the recorded OnAnswer payload of call i.
func (n *scriptNegotiator) onAnswerBody(i int) useragent.Body {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.onAnswer[i].body
}

var (
	testOffer  = useragent.Body{Data: []byte("v=0 test-offer"), ContentType: "application/sdp"}
	testAnswer = useragent.Body{Data: []byte("v=0 test-answer"), ContentType: "application/sdp"}
)

// waitAssert polls cond until it holds or the wire timeout expires.
func waitAssert(tb testing.TB, what string, cond func() bool) {
	tb.Helper()
	waitAssertIn(tb, what, cond, inviteWireTimeout)
}

// waitAssertIn is waitAssert with a caller-chosen bound, for conditions
// gated on a transaction timer (Timer M/Timer D) rather than a wire
// round-trip.
func waitAssertIn(tb testing.TB, what string, cond func() bool, window time.Duration) {
	tb.Helper()

	deadline := time.Now().Add(window)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	tb.Fatalf("%s not satisfied within %s", what, window)
}

// readChan waits for one value from ch within the wire timeout.
func readChan[T any](tb testing.TB, ch <-chan T, name string) T {
	tb.Helper()

	select {
	case v := <-ch:
		return v
	case <-time.After(inviteWireTimeout):
		tb.Fatalf("no %s within %s", name, inviteWireTimeout)
	}

	var zero T
	return zero
}

func TestUserAgent_InviteKeepAll(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	elm, _ := siptest.NewLoopbackUDPElement(t, sip.UDPMetadata())
	ua := newInviteUA(t, useragent.Options{})
	t.Cleanup(elm.UseComponent(ua))

	// The setup hook counts dialog-added invocations and captures the
	// constructed dialogs; a confirmation observer bound inside it counts
	// each dialog's confirmation exactly once.
	var confirmedCount atomic.Int32
	setups := make(chan *dialog.Dialog, 8)
	t.Cleanup(ua.BindDialogHandler(func(_ context.Context, d *dialog.Dialog) {
		setups <- d
		d.BindConfirmedHandler(func(dialog.View) { confirmedCount.Add(1) })
	}))

	progress := make(chan sip.ResponseStatus, 16)
	sessions := make(chan *useragent.Session, 4)
	peer := newScriptPeer(t)

	op, err := ua.Invite(sip.ContextWithElement(ctx, elm), uriFor(peer.addr()), useragent.InviteOptions{
		Timing: fastInviteTiming,
		OnProgress: func(_ context.Context, res *sip.ResponseEnvelope) {
			progress <- res.Status()
		},
		OnSession: func(_ context.Context, s *useragent.Session) {
			sessions <- s
		},
	})
	if err != nil {
		t.Fatalf("ua.Invite() error = %v, want nil", err)
	}

	inv := peer.next(t, "INVITE", func(req *sip.Request) bool {
		return req.Method.Equal(sip.RequestMethodInvite)
	})

	// A bare 100 Trying never surfaces as progress; the untagged 181 does.
	peer.send(t, inv, peer.forkRes(t, inv.env.Message(), sip.ResponseStatusTrying, "", nil, ""))
	peer.send(t, inv, untagRes(peer.forkRes(t, inv.env.Message(), sip.ResponseStatus(181), "", nil, "")))
	if sts := readChan(t, progress, "181 progress"); sts != sip.ResponseStatus(181) {
		t.Fatalf("progress[0] = %v, want 181", sts)
	}

	// Early B (180) and early D (183): each tagged provisional establishes
	// one early branch and runs setup exactly once.
	peer.send(t, inv, peer.forkRes(t, inv.env.Message(), sip.ResponseStatusRinging, "tagB", nil, ""))
	dlgB := readChan(t, setups, "early B setup")
	peer.send(t, inv, peer.forkRes(t, inv.env.Message(), sip.ResponseStatusSessionProgress, "tagD", nil, ""))
	dlgD := readChan(t, setups, "early D setup")

	// The two tagged provisionals surface as progress in wire order.
	if sts := readChan(t, progress, "180 progress"); sts != sip.ResponseStatusRinging {
		t.Fatalf("progress[1] = %v, want 180", sts)
	}
	if sts := readChan(t, progress, "183 progress"); sts != sip.ResponseStatusSessionProgress {
		t.Fatalf("progress[2] = %v, want 183", sts)
	}
	select {
	case sts := <-progress:
		t.Fatalf("unexpected extra progress %v, want none", sts)
	case <-time.After(50 * time.Millisecond):
	}

	// No provisional ever publishes a session.
	if got := len(op.Sessions()); got != 0 {
		t.Fatalf("op.Sessions() len = %d, want 0 while only early dialogs exist", got)
	}

	// B succeeds first; its 200 is sent only after the observer saw the
	// tagged early branch and progress while the send was still pending.
	peer.send(t, inv, peer.forkRes(t, inv.env.Message(), sip.ResponseStatusOK, "tagB", nil, ""))
	ackB := peer.next(t, "ACK for B", isMethodTag(sip.RequestMethodAck, "tagB"))
	sessB := readChan(t, sessions, "B session")

	if got := len(op.Sessions()); got != 1 {
		t.Fatalf("op.Sessions() len = %d, want 1 after B", got)
	}
	// Promotion reuses the early branch's dialog instance.
	if sessB.Dialog() != dlgB {
		t.Error("B session dialog is not the early B dialog, want identical pointer")
	}

	// C succeeds without any early response: a fresh confirmed branch.
	peer.send(t, inv, peer.forkRes(t, inv.env.Message(), sip.ResponseStatusOK, "tagC", nil, ""))
	ackC := peer.next(t, "ACK for C", isMethodTag(sip.RequestMethodAck, "tagC"))
	sessC := readChan(t, sessions, "C session")

	if got := len(op.Sessions()); got != 2 {
		t.Fatalf("op.Sessions() len = %d, want 2 after C", got)
	}
	if sessC.Dialog() == sessB.Dialog() {
		t.Error("B and C sessions share a dialog pointer, want distinct forks")
	}
	if cseqB, _ := ackB.env.Headers().CSeq(); cseqB == nil || cseqB.SeqNum != 1 || !cseqB.Method.Equal(sip.RequestMethodAck) {
		t.Errorf("ACK-B CSeq = %v, want 1 ACK", cseqB)
	}
	if cseqC, _ := ackC.env.Headers().CSeq(); cseqC == nil || cseqC.SeqNum != 1 || !cseqC.Method.Equal(sip.RequestMethodAck) {
		t.Errorf("ACK-C CSeq = %v, want 1 ACK", cseqC)
	}

	// First is the stable first published handle; repeated calls agree.
	first, err := op.First(ctx)
	if err != nil {
		t.Fatalf("op.First() error = %v, want nil", err)
	}
	if first != sessB {
		t.Error("op.First() is not the first published session")
	}
	if again, _ := op.First(ctx); again != sessB {
		t.Error("op.First() changed between calls")
	}

	// Wait resolves at the observation boundary with both sessions alive.
	res, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("op.Wait() error = %v, want nil", err)
	}
	if res == nil || res.Status() != sip.ResponseStatusOK || reqToTagFromRes(res) != "tagB" {
		t.Errorf("op.Wait() response = %v, want first published 200 (tagB)", res)
	}
	// After settle both firstCh and done are closed: First still
	// resolves the stable published handle, never the terminal outcome.
	if again, err := op.First(ctx); err != nil || again != sessB {
		t.Errorf("op.First() after Wait = %v, %v, want first session, nil error", again, err)
	}
	select {
	case <-sessB.Done():
		t.Error("B session closed at Wait resolution, want alive")
	case <-sessC.Done():
		t.Error("C session closed at Wait resolution, want alive")
	default:
	}
	waitChan(t, op.Done(), "op Done")

	// Every branch confirmed exactly once; setup ran only for B and D —
	// C is a first-2xx branch and still passed through the same hook.
	if got := confirmedCount.Load(); got != 2 {
		t.Errorf("confirmed notifications = %d, want 2", got)
	}
	dlgC := readChan(t, setups, "C setup")
	if dlgC != sessC.Dialog() {
		t.Error("C setup dialog is not the published C dialog")
	}
	select {
	case extra := <-setups:
		t.Errorf("unexpected extra setup for dialog %v", extra.ID())
	case <-time.After(50 * time.Millisecond):
	}

	// D retires by the end of response observation.
	select {
	case <-dlgD.Done():
	case <-time.After(inviteWireTimeout):
		t.Error("early D dialog not retired by observation end")
	}

	// Keep-all: no automatic CANCEL or BYE was emitted for any fork.
	for _, wr := range peer.collect() {
		mtd := wr.env.Message().Method
		if mtd.Equal(sip.RequestMethodCancel) || mtd.Equal(sip.RequestMethodBye) {
			t.Errorf("unexpected automatic %s on the wire", mtd)
		}
	}
}

// reqToTagFromRes reads the To tag of a response envelope.
func reqToTagFromRes(res *sip.ResponseEnvelope) string {
	to, _ := res.Headers().To()
	if to == nil {
		return ""
	}
	tag, _ := to.Tag()
	return tag
}

func TestUserAgent_InviteAckReplay(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	elm, _ := siptest.NewLoopbackUDPElement(t, sip.UDPMetadata())
	ua := newInviteUA(t, useragent.Options{})
	t.Cleanup(elm.UseComponent(ua))
	peer := newScriptPeer(t)

	op, err := ua.Invite(sip.ContextWithElement(ctx, elm), uriFor(peer.addr()), useragent.InviteOptions{
		Timing: replayInviteTiming,
	})
	if err != nil {
		t.Fatalf("ua.Invite() error = %v, want nil", err)
	}
	inv := peer.next(t, "INVITE", func(req *sip.Request) bool {
		return req.Method.Equal(sip.RequestMethodInvite)
	})

	resB := peer.forkRes(t, inv.env.Message(), sip.ResponseStatusOK, "tagB", nil, "")
	peer.send(t, inv, resB)
	ackB1 := peer.next(t, "ACK for B", isMethodTag(sip.RequestMethodAck, "tagB"))
	sessB := waitSess(t, op, 1)
	peer.send(t, inv, peer.forkRes(t, inv.env.Message(), sip.ResponseStatusOK, "tagC", nil, ""))
	peer.next(t, "ACK for C", isMethodTag(sip.RequestMethodAck, "tagC"))
	waitSess(t, op, 2)

	// Close B while Timer M still keeps response observation open, then
	// replay B's 200: the prepared ACK is re-sent without a new session or
	// another BYE. Terminate blocks until the BYE's final, so the peer
	// answers it from the wire side while the call waits.
	termDone := make(chan error, 1)
	go func() { termDone <- sessB.Terminate(ctx, nil) }()
	byeB := peer.next(t, "BYE for B", isMethodTag(sip.RequestMethodBye, "tagB"))
	peer.send(t, byeB, mustResOK(t, byeB.env.Message()))
	if err := readChan(t, termDone, "Terminate result"); err != nil {
		t.Fatalf("sessB.Terminate() error = %v, want nil", err)
	}
	waitChan(t, sessB.Done(), "B session Done")

	peer.send(t, inv, resB.Clone().(*sip.Response))
	ackB2 := peer.next(t, "replayed ACK for B", isMethodTag(sip.RequestMethodAck, "tagB"))
	if got := len(op.Sessions()); got != 2 {
		t.Fatalf("op.Sessions() len = %d after 200 replay, want 2", got)
	}
	if !sameAck(ackB1.env.Message(), ackB2.env.Message()) {
		t.Error("replayed ACK differs from the prepared ACK")
	}

	// The surviving fork still sends ordinary in-dialog traffic.
	sessC := op.Sessions()[1]
	infoRes := make(chan error, 1)
	go func() {
		res, err := sessC.Request(ctx, sip.RequestMethodInfo)
		if err != nil {
			infoRes <- err
			return
		}
		if res == nil || !res.Status().IsSuccessful() {
			infoRes <- errors.Error("INFO not answered with success")
			return
		}
		infoRes <- nil
	}()
	infoReq := peer.next(t, "INFO for C", isMethodTag(sip.RequestMethodInfo, "tagC"))
	peer.send(t, infoReq, mustResOK(t, infoReq.env.Message()))
	if err := readChan(t, infoRes, "INFO result"); err != nil {
		t.Fatalf("sessC.Request(INFO) error = %v, want nil", err)
	}

	// No second BYE for B ever reaches the wire before observation ends.
	res, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("op.Wait() error = %v, want nil", err)
	}
	if res == nil || res.Status() != sip.ResponseStatusOK {
		t.Fatalf("op.Wait() response = %v, want 200", res)
	}
	byeSeqB, _ := byeB.env.Message().Headers.CSeq()
	assertOnlyByeSeqs(t, peer.collect(), "tagB", byeSeqB.SeqNum)
}

// waitSess returns the nth published session once Sessions reports at
// least n entries.
func waitSess(tb testing.TB, op *useragent.InviteOperation, n int) *useragent.Session {
	tb.Helper()

	deadline := time.Now().Add(inviteWireTimeout)
	for time.Now().Before(deadline) {
		if got := len(op.Sessions()); got >= n {
			return op.Sessions()[n-1]
		}
		time.Sleep(2 * time.Millisecond)
	}
	tb.Fatalf("useragent: fewer than %d sessions within %s", n, inviteWireTimeout)
	return nil
}

// mustResOK builds a 200 response to an in-dialog request.
func mustResOK(tb testing.TB, req *sip.Request) *sip.Response {
	tb.Helper()

	res, err := req.NewResponse(sip.ResponseStatusOK)
	if err != nil {
		tb.Fatalf("useragent: NewResponse(200) error = %v, want nil", err)
	}
	return res
}

// sameAck compares two wire ACKs for everything a prepared ACK fixes:
// method, identity, CSeq, and body — the per-send Via differs by design.
func sameAck(a, b *sip.Request) bool {
	if !a.Method.Equal(b.Method) {
		return false
	}

	if reqToTag(a) != reqToTag(b) {
		return false
	}

	fromA, _ := a.Headers.From()
	fromB, _ := b.Headers.From()
	tagA, _ := fromA.Tag()
	tagB, _ := fromB.Tag()
	if tagA != tagB {
		return false
	}

	cidA, _ := a.Headers.CallID()
	cidB, _ := b.Headers.CallID()
	if cidA != cidB {
		return false
	}

	csA, _ := a.Headers.CSeq()
	csB, _ := b.Headers.CSeq()
	if csA == nil || csB == nil || csA.SeqNum != csB.SeqNum || !csA.Method.Equal(csB.Method) {
		return false
	}

	return bytes.Equal(a.Body, b.Body)
}

func TestUserAgent_InviteOfferIn2xx(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	elm, _ := siptest.NewLoopbackUDPElement(t, sip.UDPMetadata())
	neg := &scriptNegotiator{}
	ua := newInviteUA(t, useragent.Options{Negotiator: neg})
	t.Cleanup(elm.UseComponent(ua))
	peer := newScriptPeer(t)

	op, err := ua.Invite(sip.ContextWithElement(ctx, elm), uriFor(peer.addr()), useragent.InviteOptions{
		Timing:    replayInviteTiming,
		Offerless: true,
	})
	if err != nil {
		t.Fatalf("ua.Invite() error = %v, want nil", err)
	}
	inv := peer.next(t, "INVITE", func(req *sip.Request) bool {
		return req.Method.Equal(sip.RequestMethodInvite)
	})
	if body := inv.env.Message().Body; len(body) > 0 {
		t.Fatalf("offerless INVITE body = %q, want empty", body)
	}

	neg.answerHook = func(dialog.ID, useragent.Body) (useragent.Body, error) {
		return testAnswer, nil
	}
	resB := peer.forkRes(t, inv.env.Message(), sip.ResponseStatusOK, "tagB", testOffer.Data, testOffer.ContentType)
	peer.send(t, inv, resB)

	// The ACK carries the negotiated answer for the branch's offer.
	ack := peer.next(t, "ACK for B", isMethodTag(sip.RequestMethodAck, "tagB"))
	sess := waitSess(t, op, 1)
	if !bytes.Equal(ack.env.Message().Body, testAnswer.Data) {
		t.Fatalf("ACK body = %q, want negotiated answer %q", ack.env.Message().Body, testAnswer.Data)
	}
	if ct, ok := ack.env.Headers().ContentType(); !ok || ct.RenderValue() != testAnswer.ContentType {
		t.Errorf("ACK Content-Type = %v, want %q", ct, testAnswer.ContentType)
	}
	if got := neg.makeAnswerCount(); got != 1 {
		t.Fatalf("MakeAnswer calls = %d, want 1", got)
	}
	if got := neg.onAnswerCount(); got != 0 {
		t.Fatalf("OnAnswer calls = %d, want 0 for offer-in-2xx", got)
	}
	if id := neg.makeAnswerID(0); id != sess.Dialog().ID() {
		t.Errorf("MakeAnswer dialog ID = %v, want branch dialog ID %v", id, sess.Dialog().ID())
	}
	if offer := neg.makeAnswerBody(0); !bytes.Equal(offer.Data, testOffer.Data) {
		t.Errorf("MakeAnswer offer = %q, want %q", offer.Data, testOffer.Data)
	}

	// A 200 replay resends the identical prepared ACK without
	// renegotiating: MakeAnswer still ran exactly once.
	peer.send(t, inv, resB.Clone().(*sip.Response))
	ack2 := peer.next(t, "replayed ACK for B", isMethodTag(sip.RequestMethodAck, "tagB"))
	if !sameAck(ack.env.Message(), ack2.env.Message()) {
		t.Error("replayed ACK differs from the prepared ACK")
	}
	if got := neg.makeAnswerCount(); got != 1 {
		t.Fatalf("MakeAnswer calls after replay = %d, want 1", got)
	}

	if res, err := op.Wait(ctx); err != nil || res == nil || res.Status() != sip.ResponseStatusOK {
		t.Fatalf("op.Wait() = %v, %v, want 200 nil", res, err)
	}
}

// makeAnswerID returns the dialog ID MakeAnswer recorded at call i.
func (n *scriptNegotiator) makeAnswerID(i int) dialog.ID {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.makeAnswer[i].id
}

// makeAnswerBody returns the offer MakeAnswer recorded at call i.
func (n *scriptNegotiator) makeAnswerBody(i int) useragent.Body {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.makeAnswer[i].body
}

func TestUserAgent_InviteForkFailure(t *testing.T) {
	t.Parallel()

	rejectByTag := func(n *scriptNegotiator, tag string) {
		n.onAnswerHook = func(id dialog.ID, _ useragent.Body) error {
			if id.RemoteTag == tag {
				return errors.Error("answer rejected")
			}
			return nil
		}
	}

	for _, tc := range []struct {
		name    string
		viaProv bool
	}{
		{name: "rejected 2xx direct"},
		{name: "rejected 2xx after provisional", viaProv: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			viaProv := tc.viaProv

			elm, _ := siptest.NewLoopbackUDPElement(t, sip.UDPMetadata())
			neg := &scriptNegotiator{}
			rejectByTag(neg, "tagB")
			ua := newInviteUA(t, useragent.Options{Negotiator: neg})
			t.Cleanup(elm.UseComponent(ua))
			var setupCount atomic.Int32
			t.Cleanup(ua.BindDialogHandler(func(context.Context, *dialog.Dialog) {
				setupCount.Add(1)
			}))
			peer := newScriptPeer(t)

			op, err := ua.Invite(sip.ContextWithElement(ctx, elm), uriFor(peer.addr()),
				useragent.InviteOptions{Timing: replayInviteTiming, Offer: testOffer})
			if err != nil {
				t.Fatalf("ua.Invite() error = %v, want nil", err)
			}
			inv := peer.next(t, "INVITE", func(req *sip.Request) bool {
				return req.Method.Equal(sip.RequestMethodInvite)
			})

			if viaProv {
				peer.send(t, inv, peer.forkRes(t, inv.env.Message(), sip.ResponseStatusSessionProgress, "tagB", nil, ""))
				waitAssert(t, "one early setup", func() bool { return setupCount.Load() == 1 })
			}
			resB := peer.forkRes(t, inv.env.Message(), sip.ResponseStatusOK, "tagB", testAnswer.Data, testAnswer.ContentType)
			peer.send(t, inv, resB)

			// The rejected 2xx is ACKed then BYE'd exactly once; no session
			// is published and the cleanup-only route reruns no setup.
			peer.next(t, "ACK for B", isMethodTag(sip.RequestMethodAck, "tagB"))
			byeB := peer.next(t, "BYE for B", isMethodTag(sip.RequestMethodBye, "tagB"))
			if got := len(op.Sessions()); got != 0 {
				t.Fatalf("op.Sessions() len = %d, want 0 for rejected fork", got)
			}
			wantSetups := int32(0)
			if viaProv {
				wantSetups = 1
			}
			if got := setupCount.Load(); got != wantSetups {
				t.Errorf("setup calls = %d, want %d", got, wantSetups)
			}
			peer.send(t, byeB, mustResOK(t, byeB.env.Message()))

			// A repeated 2xx replays only the ACK — never a second BYE.
			peer.send(t, inv, resB.Clone().(*sip.Response))
			peer.next(t, "replayed ACK for B", isMethodTag(sip.RequestMethodAck, "tagB"))

			// The usable sibling publishes without waiting for B's cleanup.
			peer.send(t, inv, peer.forkRes(t, inv.env.Message(), sip.ResponseStatusOK, "tagC", testAnswer.Data, testAnswer.ContentType))
			peer.next(t, "ACK for C", isMethodTag(sip.RequestMethodAck, "tagC"))
			sessC := waitSess(t, op, 1)
			if got := len(op.Sessions()); got != 1 {
				t.Fatalf("op.Sessions() len = %d, want 1 usable session", got)
			}
			// The BYE exchange is scripted, so Terminate must not hold the
			// test body until the peer answers.
			termRes := make(chan error, 1)
			go func() { termRes <- sessC.Terminate(ctx, nil) }()
			byeC := peer.next(t, "BYE for C", isMethodTag(sip.RequestMethodBye, "tagC"))
			peer.send(t, byeC, mustResOK(t, byeC.env.Message()))
			if err := testutil.WaitResult(t, termRes, "sessC.Terminate result"); err != nil {
				t.Fatalf("sessC.Terminate() error = %v, want nil", err)
			}

			if _, err := op.Wait(ctx); err != nil {
				t.Fatalf("op.Wait() error = %v, want nil after a usable fork", err)
			}
			if n := countMethodTag(peer.collect(), sip.RequestMethodBye, "tagB"); n > 0 {
				t.Errorf("extra BYEs for B after replay = %d, want 0", n)
			}
		})
	}

	t.Run("transient ack failure retries on replay", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		elm, _ := siptest.NewLoopbackUDPElement(t, sip.UDPMetadata())
		ua := newInviteUA(t, useragent.Options{})
		t.Cleanup(elm.UseComponent(ua))

		// Fail exactly the first ACK wire send; the 2xx replay retries the
		// prepared ACK and publishes once, without renegotiating.
		var failed atomic.Bool
		t.Cleanup(elm.UseComponent(sip.OutboundRequestInterceptorFunc(func(ctx context.Context, next sip.RequestSender, req *sip.RequestEnvelope, opts ...sip.SendRequestOptions) error {
			if req.Method().Equal(sip.RequestMethodAck) && failed.CompareAndSwap(false, true) {
				return errors.Error("injected transient send failure")
			}
			return next.SendRequest(ctx, req, opts...)
		})))
		peer := newScriptPeer(t)

		op, err := ua.Invite(sip.ContextWithElement(ctx, elm), uriFor(peer.addr()),
			useragent.InviteOptions{Timing: replayInviteTiming})
		if err != nil {
			t.Fatalf("ua.Invite() error = %v, want nil", err)
		}
		inv := peer.next(t, "INVITE", func(req *sip.Request) bool {
			return req.Method.Equal(sip.RequestMethodInvite)
		})

		resB := peer.forkRes(t, inv.env.Message(), sip.ResponseStatusOK, "tagB", nil, "")
		peer.send(t, inv, resB)
		waitAssert(t, "first ACK send failed", failed.Load)
		if got := len(op.Sessions()); got != 0 {
			t.Fatalf("op.Sessions() len = %d after failed ACK, want 0", got)
		}

		peer.send(t, inv, resB.Clone().(*sip.Response))
		peer.next(t, "retried ACK for B", isMethodTag(sip.RequestMethodAck, "tagB"))
		waitSess(t, op, 1)

		if _, err := op.Wait(ctx); err != nil {
			t.Fatalf("op.Wait() error = %v, want nil", err)
		}
	})

	t.Run("bye waits for held ack and info is gated", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		elm, _ := siptest.NewLoopbackUDPElement(t, sip.UDPMetadata())
		ua := newInviteUA(t, useragent.Options{})
		t.Cleanup(elm.UseComponent(ua))

		// Hold the first ACK send inside the transport chain until the
		// test releases the barrier.
		holdAck := make(chan struct{})
		var ackHeld atomic.Bool
		t.Cleanup(elm.UseComponent(sip.OutboundRequestInterceptorFunc(func(ctx context.Context, next sip.RequestSender, req *sip.RequestEnvelope, opts ...sip.SendRequestOptions) error {
			if req.Method().Equal(sip.RequestMethodAck) && ackHeld.CompareAndSwap(false, true) {
				<-holdAck
			}
			return next.SendRequest(ctx, req, opts...)
		})))
		dlgs := make(chan *dialog.Dialog, 4)
		t.Cleanup(ua.BindDialogHandler(func(_ context.Context, d *dialog.Dialog) { dlgs <- d }))
		peer := newScriptPeer(t)

		_, err := ua.Invite(sip.ContextWithElement(ctx, elm), uriFor(peer.addr()),
			useragent.InviteOptions{Timing: fastInviteTiming})
		if err != nil {
			t.Fatalf("ua.Invite() error = %v, want nil", err)
		}
		inv := peer.next(t, "INVITE", func(req *sip.Request) bool {
			return req.Method.Equal(sip.RequestMethodInvite)
		})
		peer.send(t, inv, peer.forkRes(t, inv.env.Message(), sip.ResponseStatusOK, "tagB", nil, ""))
		dlgB := readChan(t, dlgs, "B setup")
		waitAssert(t, "ACK send held", ackHeld.Load)

		// An ordinary in-dialog request is rejected while the initial ACK
		// is pending — before it can consume a CSeq number.
		if _, err := dlgB.Request(ctx, sip.RequestMethodInfo); err == nil {
			t.Error("dlgB.Request(INFO) = nil error, want rejection while ACK pending")
		} else if !errors.Is(err, dialog.ErrInvalidState) {
			t.Errorf("dlgB.Request(INFO) error = %v, want dialog.ErrInvalidState", err)
		}

		// A termination started on the registered branch emits no BYE
		// until the ACK send succeeds, then exactly one.
		termDone := make(chan error, 1)
		go func() { termDone <- dlgB.Terminate(ctx, nil) }()
		var drained []scriptPeerReq
	loop:
		for {
			select {
			case wr := <-peer.reqs:
				if wr.env.Message().Method.Equal(sip.RequestMethodBye) {
					t.Fatal("BYE emitted while the initial ACK was held")
				}
				drained = append(drained, wr)
			case <-time.After(200 * time.Millisecond):
				break loop
			}
		}
		for _, wr := range drained {
			select {
			case peer.reqs <- wr:
			default:
			}
		}

		close(holdAck)
		peer.next(t, "ACK for B", isMethodTag(sip.RequestMethodAck, "tagB"))
		byeB := peer.next(t, "BYE for B", isMethodTag(sip.RequestMethodBye, "tagB"))
		peer.send(t, byeB, mustResOK(t, byeB.env.Message()))
		if err := readChan(t, termDone, "Terminate result"); err != nil {
			t.Errorf("dlgB.Terminate() error = %v, want nil", err)
		}
		// Any further BYE for tagB may only be a UDP retransmission of the
		// same exchange; a new distinct BYE (next CSeq) must not appear.
		byeSeq, _ := byeB.env.Message().Headers.CSeq()
		assertOnlyByeSeqs(t, peer.collect(), "tagB", byeSeq.SeqNum)
	})

	t.Run("declined and exhausted outcomes stay inspectable", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct {
			name   string
			status sip.ResponseStatus
		}{
			{"486 decline", sip.ResponseStatusBusyHere},
			{"503 exhaustion", sip.ResponseStatusServiceUnavailable},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				ctx := t.Context()
				elm, _ := siptest.NewLoopbackUDPElement(t, sip.UDPMetadata())
				ua := newInviteUA(t, useragent.Options{})
				t.Cleanup(elm.UseComponent(ua))
				peer := newScriptPeer(t)

				op, err := ua.Invite(sip.ContextWithElement(ctx, elm), uriFor(peer.addr()),
					useragent.InviteOptions{Timing: fastInviteTiming})
				if err != nil {
					t.Fatalf("ua.Invite() error = %v, want nil", err)
				}
				inv := peer.next(t, "INVITE", func(req *sip.Request) bool {
					return req.Method.Equal(sip.RequestMethodInvite)
				})
				peer.send(t, inv, peer.forkRes(t, inv.env.Message(), tc.status, "tagB", nil, ""))

				sess, err := op.First(ctx)
				if sess != nil || err == nil {
					t.Fatalf("op.First() = %v, %v, want nil and a failure", sess, err)
				}
				if tc.status == sip.ResponseStatusBusyHere && !errors.Is(err, useragent.ErrInviteDeclined) {
					t.Errorf("op.First() error = %v, want ErrInviteDeclined", err)
				}

				// Repeated Wait calls each return a detached snapshot of the
				// same terminal response.
				res1, err1 := op.Wait(ctx)
				res2, err2 := op.Wait(ctx)
				if res1 == nil || res2 == nil || res1 == res2 {
					t.Fatalf("op.Wait() responses = %p, %p, want detached snapshots", res1, res2)
				}
				if res1.Status() != tc.status || res2.Status() != tc.status {
					t.Errorf("op.Wait() statuses = %v, %v, want %v", res1.Status(), res2.Status(), tc.status)
				}
				if err1 == nil || err2 == nil {
					t.Errorf("op.Wait() errors = %v, %v, want failures", err1, err2)
				}
				if tc.status == sip.ResponseStatusBusyHere && !errors.Is(err1, useragent.ErrInviteDeclined) {
					t.Errorf("op.Wait() error = %v, want ErrInviteDeclined", err1)
				}
				if got := len(op.Sessions()); got != 0 {
					t.Errorf("op.Sessions() len = %d, want 0", got)
				}
			})
		}
	})

	// An exchange whose every 2xx fork is unusable still ACKs each
	// response and terminates the cleanup dialog, then settles as
	// ErrInviteNoUsableSession with the terminal response inspectable.
	t.Run("all unusable forks settle inspectably", func(t *testing.T) {
		t.Parallel()

		run := func(t *testing.T, uaOpts useragent.Options, invOpts useragent.InviteOptions,
			resBody []byte, resCT string,
		) {
			t.Helper()

			ctx := t.Context()
			elm, _ := siptest.NewLoopbackUDPElement(t, sip.UDPMetadata())
			ua := newInviteUA(t, uaOpts)
			t.Cleanup(elm.UseComponent(ua))
			peer := newScriptPeer(t)

			op, err := ua.Invite(sip.ContextWithElement(ctx, elm), uriFor(peer.addr()), invOpts)
			if err != nil {
				t.Fatalf("ua.Invite() error = %v, want nil", err)
			}
			inv := peer.next(t, "INVITE", func(req *sip.Request) bool {
				return req.Method.Equal(sip.RequestMethodInvite)
			})
			peer.send(t, inv, peer.forkRes(t, inv.env.Message(), sip.ResponseStatusOK, "tagB", resBody, resCT))

			// The unusable fork is still ACKed — without an answer body —
			// then torn down with a single BYE.
			ackB := peer.next(t, "ACK for B", isMethodTag(sip.RequestMethodAck, "tagB"))
			if body := ackB.env.Message().Body; len(body) > 0 {
				t.Errorf("cleanup ACK body = %q, want empty", body)
			}
			byeB := peer.next(t, "BYE for B", isMethodTag(sip.RequestMethodBye, "tagB"))
			peer.send(t, byeB, mustResOK(t, byeB.env.Message()))

			sess, err := op.First(ctx)
			if sess != nil {
				t.Fatalf("op.First() session = %v, want nil", sess)
			}
			if !errors.Is(err, useragent.ErrInviteNoUsableSession) {
				t.Errorf("op.First() error = %v, want ErrInviteNoUsableSession", err)
			}

			res1, err1 := op.Wait(ctx)
			res2, err2 := op.Wait(ctx)
			if res1 == nil || res2 == nil || res1 == res2 {
				t.Fatalf("op.Wait() responses = %p, %p, want detached snapshots", res1, res2)
			}
			if res1.Status() != sip.ResponseStatusOK {
				t.Errorf("op.Wait() status = %v, want 200 OK", res1.Status())
			}
			if !errors.Is(err1, useragent.ErrInviteNoUsableSession) ||
				!errors.Is(err2, useragent.ErrInviteNoUsableSession) {
				t.Errorf("op.Wait() errors = %v, %v, want ErrInviteNoUsableSession", err1, err2)
			}
			if got := len(op.Sessions()); got != 0 {
				t.Errorf("op.Sessions() len = %d, want 0", got)
			}
		}

		// Offered INVITE whose single 2xx answer is rejected by the
		// negotiator.
		t.Run("rejected answer", func(t *testing.T) {
			t.Parallel()

			neg := &scriptNegotiator{}
			rejectByTag(neg, "tagB")
			run(t,
				useragent.Options{Negotiator: neg},
				useragent.InviteOptions{Timing: fastInviteTiming, Offer: testOffer},
				testAnswer.Data,
				testAnswer.ContentType,
			)
		})

		// Bodyless INVITE without a negotiator cannot answer the remote
		// offer carried in the 2xx, so the fork is unusable.
		t.Run("unanswered remote offer", func(t *testing.T) {
			t.Parallel()
			run(t,
				useragent.Options{},
				useragent.InviteOptions{Timing: fastInviteTiming},
				testOffer.Data,
				testOffer.ContentType,
			)
		})
	})
}

func TestUserAgent_InviteEarlyMedia(t *testing.T) {
	t.Parallel()

	t.Run("preview gates and final matching", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		elm, _ := siptest.NewLoopbackUDPElement(t, sip.UDPMetadata())
		neg := &scriptNegotiator{}
		ua := newInviteUA(t, useragent.Options{Negotiator: neg})
		t.Cleanup(elm.UseComponent(ua))

		type earlyMedia struct {
			dlg  *dialog.Dialog
			body useragent.Body
			sess int
		}
		medias := make(chan earlyMedia, 8)
		peer := newScriptPeer(t)

		var op *useragent.InviteOperation
		op, err := ua.Invite(sip.ContextWithElement(ctx, elm), uriFor(peer.addr()), useragent.InviteOptions{
			Timing: replayInviteTiming,
			Offer:  testOffer,
			OnEarlyMedia: func(_ context.Context, d *dialog.Dialog, b useragent.Body) {
				medias <- earlyMedia{dlg: d, body: b, sess: len(op.Sessions())}
			},
		})
		if err != nil {
			t.Fatalf("ua.Invite() error = %v, want nil", err)
		}
		inv := peer.next(t, "INVITE", func(req *sip.Request) bool {
			return req.Method.Equal(sip.RequestMethodInvite)
		})

		// A valid tagged 183 with an answer delivers the first preview on
		// the exact early dialog while no session exists yet.
		ansB := useragent.Body{Data: []byte("v=0 answer-B"), ContentType: "application/sdp"}
		res183B := peer.forkRes(t, inv.env.Message(), sip.ResponseStatusSessionProgress, "tagB", ansB.Data, ansB.ContentType)
		peer.send(t, inv, res183B)
		em := readChan(t, medias, "B early media")
		if diff := cmp.Diff(ansB, em.body); diff != "" {
			t.Errorf("early media body mismatch (-want +got):\n%s", diff)
		}
		if em.sess != 0 {
			t.Errorf("op.Sessions() inside OnEarlyMedia = %d, want 0", em.sess)
		}
		dlgB := em.dlg

		// Repeats and ineligible previews never invoke the callback.
		peer.send(t, inv, res183B.Clone().(*sip.Response))
		peer.send(t, inv, resWithRequire(t,
			peer.forkRes(t, inv.env.Message(), sip.ResponseStatusSessionProgress, "tagE", ansB.Data, ansB.ContentType), "100rel"))
		peer.send(t, inv, untagRes(peer.forkRes(t, inv.env.Message(), sip.ResponseStatusSessionProgress, "", ansB.Data, ansB.ContentType)))
		peer.send(t, inv, peer.forkRes(t, inv.env.Message(), sip.ResponseStatusSessionProgress, "tagF", nil, ""))
		select {
		case m := <-medias:
			t.Fatalf("unexpected early media %+v, want none", m)
		case <-time.After(150 * time.Millisecond):
		}

		// A distinct tagged fork gets its own preview.
		ansD := useragent.Body{Data: []byte("v=0 answer-D"), ContentType: "application/sdp"}
		peer.send(t, inv, peer.forkRes(t, inv.env.Message(), sip.ResponseStatusSessionProgress, "tagD", ansD.Data, ansD.ContentType))
		emD := readChan(t, medias, "D early media")
		if !bytes.Equal(emD.body.Data, ansD.Data) {
			t.Errorf("D early media body = %q, want %q", emD.body.Data, ansD.Data)
		}
		if emD.dlg == dlgB {
			t.Error("D early media carries B's dialog, want isolated fork")
		}

		// A 2xx matching B's preview publishes on the same dialog with one
		// OnAnswer; D's conflicting final is ACKed then BYE'd.
		peer.send(t, inv, peer.forkRes(t, inv.env.Message(), sip.ResponseStatusOK, "tagB", ansB.Data, ansB.ContentType))
		peer.next(t, "ACK for B", isMethodTag(sip.RequestMethodAck, "tagB"))
		sessB := waitSess(t, op, 1)
		if sessB.Dialog() != dlgB {
			t.Error("B session dialog is not the preview's dialog")
		}
		if got := neg.onAnswerCount(); got != 1 {
			t.Fatalf("OnAnswer calls = %d, want 1", got)
		}
		if got := neg.onAnswerBody(0); !bytes.Equal(got.Data, ansB.Data) {
			t.Errorf("OnAnswer body = %q, want %q", got.Data, ansB.Data)
		}

		peer.send(t, inv, peer.forkRes(t, inv.env.Message(), sip.ResponseStatusOK, "tagD",
			[]byte("v=0 different-answer"), "application/sdp"))
		peer.next(t, "ACK for D", isMethodTag(sip.RequestMethodAck, "tagD"))
		byeD := peer.next(t, "BYE for D", isMethodTag(sip.RequestMethodBye, "tagD"))
		peer.send(t, byeD, mustResOK(t, byeD.env.Message()))
		if got := len(op.Sessions()); got != 1 {
			t.Fatalf("op.Sessions() len = %d, want 1 (B only)", got)
		}
		if got := neg.onAnswerCount(); got != 1 {
			t.Errorf("OnAnswer calls = %d after D's mismatched final, want 1", got)
		}

		// A 183 arriving after confirmation creates no new preview.
		peer.send(t, inv, res183B.Clone().(*sip.Response))
		select {
		case m := <-medias:
			t.Fatalf("early media after confirmation %+v, want none", m)
		case <-time.After(150 * time.Millisecond):
		}

		if _, err := op.Wait(ctx); err != nil {
			t.Fatalf("op.Wait() error = %v, want nil", err)
		}
	})

	t.Run("blocked preview does not stall protocol", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		elm, _ := siptest.NewLoopbackUDPElement(t, sip.UDPMetadata())
		ua := newInviteUA(t, useragent.Options{})
		t.Cleanup(elm.UseComponent(ua))

		releaseMedia := make(chan struct{})
		mediaSeen := make(chan struct{})
		sessions := make(chan *useragent.Session, 4)
		peer := newScriptPeer(t)

		var op *useragent.InviteOperation
		op, err := ua.Invite(sip.ContextWithElement(ctx, elm), uriFor(peer.addr()), useragent.InviteOptions{
			Timing: replayInviteTiming,
			Offer:  testOffer,
			OnEarlyMedia: func(context.Context, *dialog.Dialog, useragent.Body) {
				close(mediaSeen)
				<-releaseMedia
			},
			OnSession: func(_ context.Context, s *useragent.Session) { sessions <- s },
		})
		if err != nil {
			t.Fatalf("ua.Invite() error = %v, want nil", err)
		}
		inv := peer.next(t, "INVITE", func(req *sip.Request) bool {
			return req.Method.Equal(sip.RequestMethodInvite)
		})

		peer.send(t, inv, peer.forkRes(t, inv.env.Message(), sip.ResponseStatusSessionProgress, "tagB",
			testAnswer.Data, testAnswer.ContentType))
		waitChan(t, mediaSeen, "early media")
		// With the preview callback blocked, ACK, publication, and Wait
		// still complete; OnSession is delivered only after the release.
		peer.send(t, inv, peer.forkRes(t, inv.env.Message(), sip.ResponseStatusOK, "tagB",
			testAnswer.Data, testAnswer.ContentType))
		peer.next(t, "ACK for B", isMethodTag(sip.RequestMethodAck, "tagB"))
		waitAssert(t, "session published", func() bool { return len(op.Sessions()) == 1 })
		if _, err := op.Wait(ctx); err != nil {
			t.Fatalf("op.Wait() error = %v, want nil", err)
		}
		select {
		case <-sessions:
			t.Fatal("OnSession delivered while OnEarlyMedia was blocked")
		case <-time.After(150 * time.Millisecond):
		}
		close(releaseMedia)
		readChan(t, sessions, "OnSession after release")
	})
}

// cancelTxCount returns the number of distinct CANCEL transactions seen on
// the wire: retransmitted CANCELs share branch and CSeq, so counting unique
// pairs counts exchanges rather than datagrams.
func cancelTxCount(reqs []scriptPeerReq) int {
	type key struct {
		branch string
		cseq   uint
	}
	seen := map[key]struct{}{}
	for _, wr := range reqs {
		req := wr.env.Message()
		if !req.Method.Equal(sip.RequestMethodCancel) {
			continue
		}
		via, _ := req.Headers.FirstVia()
		branch, _ := via.Branch()
		var seq uint
		if cseq, _ := req.Headers.CSeq(); cseq != nil {
			seq = cseq.SeqNum
		}
		seen[key{branch: branch, cseq: seq}] = struct{}{}
	}
	return len(seen)
}

// assertNoForeignWire fails when anything but an INVITE retransmission
// appears on the wire during the window — the check a waiter-context or a
// rejected Cancel must not drive protocol work.
func assertNoForeignWire(tb testing.TB, peer *scriptPeer, window time.Duration) {
	tb.Helper()
	timer := time.NewTimer(window)
	defer timer.Stop()
	for {
		select {
		case wr := <-peer.reqs:
			if !wr.env.Message().Method.Equal(sip.RequestMethodInvite) {
				tb.Fatalf("useragent: %s datagram appeared without an operation cancellation",
					wr.env.Message().Method)
			}
		case <-timer.C:
			return
		}
	}
}

// newTermBarrier mounts a client-transaction handler that binds a state
// handler counting Terminated deliveries on INVITE transactions: exactly
// one delivery proves the operation's observer bindings released once when
// the transaction window closed, and the channel double-signals a leaked
// duplicate.
func newTermBarrier(tb testing.TB, elm *sip.Element) *atomic.Int32 {
	tb.Helper()

	var count atomic.Int32
	tb.Cleanup(elm.UseComponent(sip.ClientTransactionHandlerFunc(func(_ context.Context, tx sip.ClientTransaction) {
		if tx.Type() != sip.TransactionTypeClientInvite {
			return
		}
		tx.BindStateHandler(sip.TransactionStateHandlerFunc(func(_ context.Context, _, to sip.TransactionState) {
			if to == sip.TransactionStateTerminated {
				count.Add(1)
			}
		}))
	})))
	return &count
}

// runCancelPending drives one canceled-still-pending INVITE exchange:
// a provisional establishes an early branch, the cancellation commits,
// the single eligible CANCEL goes out, and a racing 2xx fork is ACKed
// then BYEd without ever publishing. parentCancel picks the operation's
// creation context over the explicit Cancel call.
func runCancelPending(t *testing.T, parentCancel bool) {
	t.Helper()

	ctx := t.Context()
	elm, _ := siptest.NewLoopbackUDPElement(t, sip.UDPMetadata())
	ua := newInviteUA(t, useragent.Options{})
	t.Cleanup(elm.UseComponent(ua))
	termCount := newTermBarrier(t, elm)

	setups := make(chan *dialog.Dialog, 8)
	t.Cleanup(ua.BindDialogHandler(func(_ context.Context, d *dialog.Dialog) { setups <- d }))
	sessions := make(chan *useragent.Session, 4)
	peer := newScriptPeer(t)

	opCtx := ctx
	cancelParent := func() {}
	if parentCancel {
		var c context.CancelFunc
		opCtx, c = context.WithCancel(ctx)
		cancelParent = c
	}
	op, err := ua.Invite(sip.ContextWithElement(opCtx, elm), uriFor(peer.addr()), useragent.InviteOptions{
		// replayInviteTiming keeps Timer F open long enough for the
		// cancel-then-fork sequence to land while the INVITE
		// transaction is still pending under race-instrumented load.
		Timing:    replayInviteTiming,
		OnSession: func(_ context.Context, s *useragent.Session) { sessions <- s },
	})
	if err != nil {
		t.Fatalf("ua.Invite() error = %v, want nil", err)
	}
	inv := peer.next(t, "INVITE", func(req *sip.Request) bool {
		return req.Method.Equal(sip.RequestMethodInvite)
	})
	peer.send(t, inv, peer.forkRes(t, inv.env.Message(), sip.ResponseStatusRinging, "tagB", nil, ""))
	dlgB := readChan(t, setups, "early B dialog setup")

	// A waiter's canceled context only rejects its own wait, and a Cancel
	// call whose ctx is already done is rejected without committing: the
	// wire must stay quiet except for INVITE retransmissions.
	waiterCtx, waiterCancel := context.WithCancel(ctx)
	waiterCancel()
	if _, err := op.Wait(waiterCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("op.Wait(canceled waiter ctx) error = %v, want context.Canceled", err)
	}
	deadCtx, deadCancel := context.WithCancel(ctx)
	deadCancel()
	if err := op.Cancel(deadCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("op.Cancel(canceled ctx) error = %v, want context.Canceled", err)
	}
	assertNoForeignWire(t, peer, 200*time.Millisecond)

	// The commit is idempotent: repeated cancels change nothing.
	if parentCancel {
		cancelParent()
		cancelParent()
	} else {
		if err := op.Cancel(ctx); err != nil {
			t.Fatalf("op.Cancel() error = %v, want nil", err)
		}
		if err := op.Cancel(ctx); err != nil {
			t.Fatalf("op.Cancel() second call error = %v, want nil", err)
		}
	}
	const postCancelWindow = 3 * inviteWireTimeout
	cnc := peer.nextIn(t, "CANCEL", func(req *sip.Request) bool {
		return req.Method.Equal(sip.RequestMethodCancel)
	}, postCancelWindow)

	// A new fork racing the cancellation commit gets ACK then BYE through
	// the cleanup path: no setup, no OnSession, no Session.
	peer.send(t, inv, peer.forkRes(t, inv.env.Message(), sip.ResponseStatusOK, "tagC", nil, ""))
	peer.nextIn(t, "ACK for C", isMethodTag(sip.RequestMethodAck, "tagC"), postCancelWindow)
	byeC := peer.nextIn(t, "BYE for C", isMethodTag(sip.RequestMethodBye, "tagC"), postCancelWindow)
	peer.send(t, byeC, mustResOK(t, byeC.env.Message()))
	if got := len(op.Sessions()); got != 0 {
		t.Fatalf("op.Sessions() len = %d, want 0 — a canceled operation publishes nothing", got)
	}

	// The element's pending-INVITE CANCEL completed the exchange: answer
	// it, then answer the INVITE transaction's own final.
	peer.send(t, cnc, mustResOK(t, cnc.env.Message()))
	peer.send(t, inv, peer.forkRes(t, inv.env.Message(), sip.ResponseStatusRequestTerminated, "tagB", nil, ""))

	waitChanIn(t, op.Done(), "operation terminal outcome", 2*replayInviteTiming.TimeM())
	if res, err := op.Wait(ctx); !errors.Is(err, useragent.ErrCanceled) || res != nil {
		t.Fatalf("op.Wait() = (%v, %v), want (nil, useragent.ErrCanceled)", res, err)
	}
	if sess, err := op.First(ctx); sess != nil || !errors.Is(err, useragent.ErrCanceled) {
		t.Fatalf("op.First() = (%v, %v), want (nil, useragent.ErrCanceled)", sess, err)
	}
	waitChanIn(t, dlgB.Done(), "early B dialog terminal result", 2*replayInviteTiming.TimeM())
	waitAssertIn(t, "exactly one INVITE transaction termination", func() bool {
		return termCount.Load() == 1
	}, 2*replayInviteTiming.TimeM())
	select {
	case extra := <-setups:
		t.Fatalf("cleanup-only racing fork ran public dialog setup: %v", extra.ID())
	case <-time.After(150 * time.Millisecond):
	}
	select {
	case extra := <-sessions:
		t.Fatalf("canceled operation delivered OnSession: %v", extra.Dialog())
	case <-time.After(150 * time.Millisecond):
	}

	// The one CANCEL peer.next already consumed counts too.
	reqs := append(peer.collect(), cnc)
	if got := cancelTxCount(reqs); got != 1 {
		t.Errorf("distinct CANCEL transactions = %d, want exactly one", got)
	}
	assertOnlyByeSeqs(t, reqs, "tagB")
	byeCSeq, _ := byeC.env.Message().Headers.CSeq()
	assertOnlyByeSeqs(t, reqs, "tagC", byeCSeq.SeqNum)
}

func TestUserAgent_InviteCancelPending(t *testing.T) {
	t.Parallel()

	t.Run("explicit cancel", func(t *testing.T) {
		t.Parallel()
		runCancelPending(t, false)
	})
	t.Run("creation context", func(t *testing.T) {
		t.Parallel()
		runCancelPending(t, true)
	})

	// An offered exchange that already saw a 183 preview ends through the
	// same single CANCEL: the early branch finishes locally, no session
	// publishes, and no per-tag CANCEL is ever issued. The short Timer D
	// closes the completed INVITE transaction's window quickly.
	t.Run("offered preview", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		timing := sip.TimingConfig{
			T1:    150 * time.Millisecond,
			T4:    100 * time.Millisecond,
			TimeD: 100 * time.Millisecond,
		}

		neg := &scriptNegotiator{}
		elm, _ := siptest.NewLoopbackUDPElement(t, sip.UDPMetadata())
		ua := newInviteUA(t, useragent.Options{Negotiator: neg})
		t.Cleanup(elm.UseComponent(ua))
		newTermBarrier(t, elm)

		setups := make(chan *dialog.Dialog, 8)
		t.Cleanup(ua.BindDialogHandler(func(_ context.Context, d *dialog.Dialog) { setups <- d }))
		medias := make(chan struct{}, 4)
		sessions := make(chan *useragent.Session, 4)
		peer := newScriptPeer(t)

		op, err := ua.Invite(sip.ContextWithElement(ctx, elm), uriFor(peer.addr()), useragent.InviteOptions{
			Timing:       timing,
			Offer:        testOffer,
			OnEarlyMedia: func(context.Context, *dialog.Dialog, useragent.Body) { medias <- struct{}{} },
			OnSession:    func(_ context.Context, s *useragent.Session) { sessions <- s },
		})
		if err != nil {
			t.Fatalf("ua.Invite() error = %v, want nil", err)
		}
		inv := peer.next(t, "INVITE", func(req *sip.Request) bool {
			return req.Method.Equal(sip.RequestMethodInvite)
		})
		peer.send(t,
			inv,
			peer.forkRes(t,
				inv.env.Message(),
				sip.ResponseStatusSessionProgress,
				"tagB",
				testAnswer.Data,
				testAnswer.ContentType,
			),
		)
		dlgB := readChan(t, setups, "early B dialog setup")
		readChan(t, medias, "early media preview")

		if err := op.Cancel(ctx); err != nil {
			t.Fatalf("op.Cancel() error = %v, want nil", err)
		}
		cnc := peer.nextIn(t, "CANCEL", func(req *sip.Request) bool {
			return req.Method.Equal(sip.RequestMethodCancel)
		}, 3*inviteWireTimeout)
		peer.send(t, cnc, mustResOK(t, cnc.env.Message()))
		peer.send(t, inv, peer.forkRes(t, inv.env.Message(), sip.ResponseStatusRequestTerminated, "tagB", nil, ""))

		waitChanIn(t, op.Done(), "operation terminal outcome", 2*timing.TimeM())
		if _, err := op.Wait(ctx); !errors.Is(err, useragent.ErrCanceled) {
			t.Fatalf("op.Wait() error = %v, want useragent.ErrCanceled", err)
		}
		waitChanIn(t, dlgB.Done(), "early B dialog terminal result", 2*timing.TimeM())
		if got := len(op.Sessions()); got != 0 {
			t.Fatalf("op.Sessions() len = %d, want 0", got)
		}
		select {
		case extra := <-sessions:
			t.Fatalf("canceled operation delivered OnSession: %v", extra.Dialog())
		case <-time.After(150 * time.Millisecond):
		}

		// The CANCEL peer.next already consumed counts as the one wire
		// exchange; any second CANCEL would surface in the drain.
		reqs := append(peer.collect(), cnc)
		if got := cancelTxCount(reqs); got != 1 {
			t.Errorf("distinct CANCEL transactions = %d, want exactly one", got)
		}
		assertOnlyByeSeqs(t, reqs, "tagB")
	})
}

// runCancelAfterFirst drives one cancel-after-publication exchange: the
// accepted INVITE transaction is never canceled, a later successful fork
// is ACKed and BYEd through cleanup, and the published session stays
// open and owned by the application. parentCancel picks the operation's
// creation context over the explicit Cancel call.
func runCancelAfterFirst(t *testing.T, parentCancel bool) {
	t.Helper()

	ctx := t.Context()
	elm, _ := siptest.NewLoopbackUDPElement(t, sip.UDPMetadata())
	ua := newInviteUA(t, useragent.Options{})
	t.Cleanup(elm.UseComponent(ua))
	termCount := newTermBarrier(t, elm)

	sessions := make(chan *useragent.Session, 8)
	peer := newScriptPeer(t)

	opCtx := ctx
	cancelParent := func() {}
	if parentCancel {
		var c context.CancelFunc
		opCtx, c = context.WithCancel(ctx)
		cancelParent = c
	}
	op, err := ua.Invite(sip.ContextWithElement(opCtx, elm), uriFor(peer.addr()), useragent.InviteOptions{
		// replayInviteTiming keeps the accepted transaction's Timer M
		// window open long enough for the post-cancel duplicate-2xx
		// replay assertions under race-instrumented load.
		Timing:    replayInviteTiming,
		OnSession: func(_ context.Context, s *useragent.Session) { sessions <- s },
	})
	if err != nil {
		t.Fatalf("ua.Invite() error = %v, want nil", err)
	}
	inv := peer.next(t, "INVITE", func(req *sip.Request) bool {
		return req.Method.Equal(sip.RequestMethodInvite)
	})
	peer.send(t, inv, peer.forkRes(t, inv.env.Message(), sip.ResponseStatusOK, "tagB", nil, ""))
	sessB := readChan(t, sessions, "OnSession B")
	peer.next(t, "ACK for B", isMethodTag(sip.RequestMethodAck, "tagB"))
	waitSess(t, op, 1)

	if parentCancel {
		cancelParent()
		cancelParent()
	} else {
		if err := op.Cancel(ctx); err != nil {
			t.Fatalf("op.Cancel() error = %v, want nil", err)
		}
		if err := op.Cancel(ctx); err != nil {
			t.Fatalf("op.Cancel() second call error = %v, want nil", err)
		}
	}

	// A new fork after the commit gets ACK then BYE; the published fork
	// replays ACK only and stays open; a replay of the cleaned-up fork is
	// ACK only, never a second BYE.
	const postCancelWindow = 3 * inviteWireTimeout
	peer.send(t, inv, peer.forkRes(t, inv.env.Message(), sip.ResponseStatusOK, "tagC", nil, ""))
	peer.nextIn(t, "ACK for C", isMethodTag(sip.RequestMethodAck, "tagC"), postCancelWindow)
	byeC := peer.nextIn(t, "BYE for C", isMethodTag(sip.RequestMethodBye, "tagC"), postCancelWindow)
	peer.send(t, byeC, mustResOK(t, byeC.env.Message()))
	peer.send(t, inv, peer.forkRes(t, inv.env.Message(), sip.ResponseStatusOK, "tagB", nil, ""))
	peer.nextIn(t, "ACK replay for B", isMethodTag(sip.RequestMethodAck, "tagB"), postCancelWindow)
	peer.send(t, inv, peer.forkRes(t, inv.env.Message(), sip.ResponseStatusOK, "tagC", nil, ""))
	peer.nextIn(t, "ACK replay for C", isMethodTag(sip.RequestMethodAck, "tagC"), postCancelWindow)

	// First keeps the published handle even after the cancellation
	// commit; Wait reports the canceled outcome.
	if sess, err := op.First(ctx); err != nil || sess != sessB {
		t.Fatalf("op.First() = (%v, %v), want the published session and nil error", sess, err)
	}
	if _, err := op.Wait(ctx); !errors.Is(err, useragent.ErrCanceled) {
		t.Fatalf("op.Wait() error = %v, want useragent.ErrCanceled", err)
	}
	if got := op.Sessions(); len(got) != 1 || got[0] != sessB {
		t.Fatalf("op.Sessions() = %v, want only the published session", got)
	}
	select {
	case <-sessB.Done():
		t.Fatal("cancellation revoked the already published session")
	default:
	}
	select {
	case extra := <-sessions:
		t.Fatalf("canceled operation delivered OnSession: %v", extra.Dialog())
	case <-time.After(150 * time.Millisecond):
	}

	waitAssertIn(t, "exactly one INVITE transaction termination", func() bool {
		return termCount.Load() == 1
	}, 2*replayInviteTiming.TimeM())
	reqs := peer.collect()
	if got := cancelTxCount(reqs); got != 0 {
		t.Errorf("distinct CANCEL transactions = %d, want none on an accepted transaction", got)
	}
	assertOnlyByeSeqs(t, reqs, "tagB")
	byeCSeq, _ := byeC.env.Message().Headers.CSeq()
	assertOnlyByeSeqs(t, reqs, "tagC", byeCSeq.SeqNum)
}

func TestUserAgent_InviteCancelAfterFirst(t *testing.T) {
	t.Parallel()

	t.Run("explicit cancel", func(t *testing.T) {
		t.Parallel()
		runCancelAfterFirst(t, false)
	})

	t.Run("creation context", func(t *testing.T) {
		t.Parallel()
		runCancelAfterFirst(t, true)
	})
}
