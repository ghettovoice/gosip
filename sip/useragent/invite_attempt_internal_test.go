package useragent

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

	"github.com/google/go-cmp/cmp"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/shared"
	"github.com/ghettovoice/gosip/internal/testutil/siptest"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/transport"
)

// wireAttemptTimeout bounds every wire wait so a missing datagram fails the
// test quickly instead of hanging until the package timeout.
const wireAttemptTimeout = 4 * time.Second

// newInviteAttemptUA builds an agent with the test address of record and no
// inbound claim; the caller overrides the baseline options it cares about.
func newInviteAttemptUA(tb testing.TB, o Options) *UserAgent {
	tb.Helper()

	if o.AOR == nil {
		o.AOR = &sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("ua.test")}
	}
	ua, err := New(o)
	if err != nil {
		tb.Fatalf("useragent.New() error = %v, want nil", err)
	}
	return ua
}

// inviteAttemptTarget returns a numeric SIP target pointing at addr, so the
// request resolves to the peer without any DNS dependency.
func inviteAttemptTarget(addr netip.AddrPort) *sip.URI {
	return &sip.URI{
		User: sip.MakeUserInfo("bob"),
		Addr: sip.MakeHostPortAddr(addr.Addr().String(), addr.Port()),
	}
}

// newInviteAttemptReq builds the INVITE envelope the attempt runner consumes.
func newInviteAttemptReq(tb testing.TB, ua *UserAgent, target sip.AnyURI) *sip.RequestEnvelope {
	tb.Helper()

	req, err := ua.buildReq(sip.RequestMethodInvite, target, nil, "")
	if err != nil {
		tb.Fatalf("ua.buildReq(INVITE) error = %v, want nil", err)
	}
	return req
}

// seqLocator serves a fixed candidate list per LookupRequestAddrs call. Once
// the scripted sequences run out, the last one repeats, so a logical retry
// always gets its own deterministic candidate order.
type seqLocator struct {
	calls atomic.Int32
	seqs  [][]sip.ResolvedAddr
}

func (l *seqLocator) LookupRequestAddrs(_ context.Context, _ *sip.URI, _ ...sip.LookupMessageAddrsOptions) iter.Seq[sip.ResolvedAddr] {
	n := int(l.calls.Add(1)) - 1
	if n >= len(l.seqs) {
		n = len(l.seqs) - 1
	}
	if n < 0 {
		return func(func(sip.ResolvedAddr) bool) {}
	}
	return slices.Values(l.seqs[n])
}

// newLocatedUDPElem creates an element bound to a loopback UDP socket
// whose request routing is driven by lctr instead of DNS.
func newLocatedUDPElem(tb testing.TB, lctr sip.RemoteServerLocator) *sip.Element {
	tb.Helper()

	elm := &sip.Element{ServerLocator: lctr}
	tb.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(tb.Context()), 10*time.Second)
		defer cancel()
		if err := elm.Shutdown(ctx); err != nil {
			tb.Errorf("elm.Shutdown() error = %v, want nil", err)
		}
	})

	tp, err := transport.NewConnLessTransport(sip.UDPMetadata(), transport.TransportOptions{
		PublicAddr: sip.MakeHostAddr("127.0.0.1"),
	})
	if err != nil {
		tb.Fatalf("transport.NewConnLessTransport() error = %v, want nil", err)
	}
	if err := elm.TrackTransport(tp); err != nil {
		tb.Fatalf("elm.TrackTransport() error = %v, want nil", err)
	}
	lis, err := elm.Listen(tb.Context(), "UDP", "127.0.0.1:0")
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
		case <-time.After(10 * time.Second):
			tb.Error("lis.Serve() did not stop within the cleanup timeout")
		}
	})

	return elm
}

// wirePeer is a raw loopback UDP socket scripted as the remote peer; its
// read loop publishes every parsed request so test steps can wait for the
// exact leg they answer.
type wirePeer struct {
	conn *net.UDPConn
	reqs chan wirePeerReq
}

// wirePeerReq is one received request datagram with its reply address.
type wirePeerReq struct {
	req *sip.Request
	src net.Addr
}

func newWirePeer(tb testing.TB) *wirePeer {
	tb.Helper()

	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		tb.Fatalf("net.ListenUDP() error = %v, want nil", err)
	}

	p := &wirePeer{conn: conn, reqs: make(chan wirePeerReq, 64)}
	go p.readLoop()
	tb.Cleanup(func() { conn.Close() })
	return p
}

func (p *wirePeer) readLoop() {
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
		p.reqs <- wirePeerReq{req: req, src: src}
	}
}

// addr returns the peer's bound loopback address.
func (p *wirePeer) addr() netip.AddrPort {
	return p.conn.LocalAddr().(*net.UDPAddr).AddrPort()
}

// nextInvite waits for the INVITE of the given CSeq number, skipping
// retransmissions, ACKs, and requests of other legs.
func (p *wirePeer) nextInvite(tb testing.TB, seq uint) wirePeerReq {
	tb.Helper()

	deadline := time.After(wireAttemptTimeout)
	for {
		select {
		case wr := <-p.reqs:
			cseq, ok := wr.req.Headers.CSeq()
			if ok && wr.req.Method.Equal(sip.RequestMethodInvite) && cseq.SeqNum == seq {
				return wr
			}
		case <-deadline:
			tb.Fatalf("wire peer: no INVITE with CSeq %d within %s", seq, wireAttemptTimeout)
		}
	}
}

// send renders res and writes it back to the received datagram's source.
func (p *wirePeer) send(tb testing.TB, wr wirePeerReq, res *sip.Response) {
	tb.Helper()

	if _, err := p.conn.WriteTo([]byte(shared.Render(res)), wr.src); err != nil {
		tb.Fatalf("wire peer: send response: %v", err)
	}
}

// wireRes builds a tagged response to the parsed wire request.
func wireRes(tb testing.TB, req *sip.Request, sts sip.ResponseStatus, opts ...sip.ResponseOptions) *sip.Response {
	tb.Helper()

	res, err := req.NewResponse(sts, opts...)
	if err != nil {
		tb.Fatalf("req.NewResponse(%v) error = %v, want nil", sts, err)
	}
	return res
}

// inviteAttemptOutcome carries the runInviteAttempts result off its worker
// goroutine.
type inviteAttemptOutcome struct {
	res *sip.ResponseEnvelope
	err error
}

// runInviteAttemptsAsync runs one logical INVITE send series off the test
// goroutine so peer scripts can drive the wire while it waits.
func runInviteAttemptsAsync(
	ctx context.Context,
	ua *UserAgent,
	elm *sip.Element,
	req *sip.RequestEnvelope,
	timing sip.TimingConfig,
	obs *inviteAttemptObserver,
) <-chan inviteAttemptOutcome {
	out := make(chan inviteAttemptOutcome, 1)
	go func() {
		res, err := ua.runInviteAttempts(ctx, nil, elm, req, timing, obs, nil)
		out <- inviteAttemptOutcome{res: res, err: err}
	}()
	return out
}

// awaitOutcome fails the test when the attempt runner does not settle within
// the wire timeout.
func awaitOutcome(tb testing.TB, ch <-chan inviteAttemptOutcome) inviteAttemptOutcome {
	tb.Helper()
	select {
	case out := <-ch:
		return out
	case <-time.After(wireAttemptTimeout):
		tb.Fatal("runInviteAttempts did not settle within the wire timeout")
		return inviteAttemptOutcome{}
	}
}

// collectAttemptEvts drains the observer into a FIFO slice on a dedicated
// goroutine — the same off-stack consumption the operation coordinator will
// own — until the returned stop closes the observer and reports what was
// admitted.
func collectAttemptEvts(tb testing.TB, obs *inviteAttemptObserver) func() []inviteAttemptEvent {
	tb.Helper()

	collected := make(chan []inviteAttemptEvent, 1)
	go func() {
		var evs []inviteAttemptEvent
		for {
			ev, ok := obs.next(context.WithoutCancel(tb.Context()))
			if !ok {
				break
			}
			evs = append(evs, ev)
		}
		collected <- evs
	}()
	return func() []inviteAttemptEvent {
		obs.close()
		return <-collected
	}
}

// nextAttemptEvt waits for one observer event within the wire timeout.
func nextAttemptEvt(tb testing.TB, obs *inviteAttemptObserver) (inviteAttemptEvent, bool) {
	tb.Helper()

	ctx, cancel := context.WithTimeout(tb.Context(), wireAttemptTimeout)
	defer cancel()
	return obs.next(ctx)
}

// assertAttemptEvtTx verifies an event correlates with the actual attempt:
// the real transaction, its key, and a detached request carrying the same
// branch and INVITE CSeq.
func assertAttemptEvtTx(tb testing.TB, evt inviteAttemptEvent, tx sip.ClientTransaction) {
	tb.Helper()

	if evt.att == nil {
		tb.Fatal("event attempt = nil, want the observed attempt")
	}
	if evt.att.tx != tx {
		tb.Errorf("event transaction = %v, want the actual transaction %v", evt.att.tx, tx)
	}
	if !evt.att.key.Equal(tx.Key()) {
		tb.Errorf("event key = %v, want transaction key %v", evt.att.key, tx.Key())
	}

	if evt.req == nil {
		tb.Fatal("event request = nil, want detached attempt request")
	}

	via, _ := evt.req.Headers().FirstVia()
	if via == nil {
		tb.Fatal("event request has no Via header")
	}
	if branch, _ := via.Branch(); branch != evt.att.key.Branch {
		tb.Errorf("event request Via branch = %q, want attempt key branch %q", branch, evt.att.key.Branch)
	}

	cseq, _ := evt.req.Headers().CSeq()
	if cseq == nil || !cseq.Method.Equal(sip.RequestMethodInvite) {
		tb.Errorf("event request CSeq = %v, want INVITE", cseq)
	}
}

// resEvts filters the response events of evs in arrival order.
func resEvts(evts []inviteAttemptEvent) []inviteAttemptEvent {
	return slices.Collect(func(yield func(inviteAttemptEvent) bool) {
		for _, e := range evts {
			if e.kind == inviteAttemptEvtRes && !yield(e) {
				return
			}
		}
	})
}

// resTag reads the To tag of a response event.
func resTag(evt inviteAttemptEvent) string {
	to, _ := evt.res.Headers().To()
	if to == nil {
		return ""
	}
	tag, _ := to.Tag()
	return tag
}

func TestInviteAttempts_PreStart(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ua := newInviteAttemptUA(t, Options{})
	elm, _ := siptest.NewLoopbackUDPElement(t, sip.UDPMetadata())
	t.Cleanup(elm.UseComponent(ua))

	obs := newInviteAttemptObs(ua, elm)
	t.Cleanup(obs.close)

	// Before the transaction's initial send returns, the outbound
	// interceptor injects a provisional and two differently tagged 2xx
	// responses into the actual client transaction carried by the send
	// context — exactly the pre-Start window the observer has to cover.
	var (
		injOnce  sync.Once
		captTx   atomic.Value // sip.ClientTransaction
		injected [3]*sip.ResponseEnvelope
	)
	t.Cleanup(elm.UseComponent(sip.OutboundRequestInterceptorFunc(func(ctx context.Context, next sip.RequestSender, req *sip.RequestEnvelope, opts ...sip.SendRequestOptions) error {
		tx, ok := sip.ClientTransactionFromContext(ctx)
		if !ok || tx.Type() != sip.TransactionTypeClientInvite {
			return next.SendRequest(ctx, req, opts...)
		}
		captTx.Store(tx)
		injOnce.Do(func() {
			res, err := req.NewResponse(
				sip.ResponseStatusSessionProgress,
				sip.ResponseOptions{LocalTag: "fork-0"},
			)
			if err != nil {
				t.Errorf("req.NewResponse(183) error = %v, want nil", err)
				return
			}

			injected[0] = res
			for i, tag := range []string{"fork-a", "fork-b"} {
				res, err := req.NewResponse(sip.ResponseStatusOK, sip.ResponseOptions{LocalTag: tag})
				if err != nil {
					t.Errorf("req.NewResponse(200) error = %v, want nil", err)
					return
				}
				injected[i+1] = res
			}
			// Deliver like the transport read loop would: with a
			// ctx that survives the send ctx the observed branch
			// cancels.
			resCtx := context.WithoutCancel(ctx)
			for _, res := range injected {
				if err := tx.RecvResponse(resCtx, res); err != nil {
					t.Errorf("tx.RecvResponse() error = %v, want nil", err)
				}
			}
		})
		return next.SendRequest(ctx, req, opts...)
	})))

	target := inviteAttemptTarget(netip.MustParseAddrPort("127.0.0.1:1"))
	reqEnv := newInviteAttemptReq(t, ua, target)

	res, err := ua.runInviteAttempts(ctx, nil, elm, reqEnv, sip.TimingConfig{}, obs, nil)
	if err != nil {
		t.Fatalf("ua.runInviteAttempts() error = %v, want nil", err)
	}
	if res == nil || res.Status() != sip.ResponseStatusOK {
		t.Fatalf("ua.runInviteAttempts() response = %v, want 200 OK", res)
	}
	if to, _ := res.Headers().To(); to == nil {
		t.Fatal("final response has no To header")
	} else if tag, _ := to.Tag(); tag != "fork-b" {
		t.Fatalf("final response To tag = %q, want %q", tag, "fork-b")
	}

	invTx, _ := captTx.Load().(sip.ClientTransaction)
	if invTx == nil {
		t.Fatal("interceptor never saw an INVITE client transaction")
	}

	// All three responses arrive in order on the actual transaction,
	// correlated with the real request and transaction key.
	var evts []inviteAttemptEvent
	for len(resEvts(evts)) < 3 {
		e, ok := nextAttemptEvt(t, obs)
		if !ok {
			t.Fatalf("observer closed after %d response events, want >= 3", len(resEvts(evts)))
		}
		assertAttemptEvtTx(t, e, invTx)
		evts = append(evts, e)
	}
	ress := resEvts(evts)

	wantStatus := []sip.ResponseStatus{
		sip.ResponseStatusSessionProgress,
		sip.ResponseStatusOK,
		sip.ResponseStatusOK,
	}
	gotStatus := make([]sip.ResponseStatus, 0, len(ress))
	for _, ev := range ress {
		gotStatus = append(gotStatus, ev.res.Status())
	}
	if diff := cmp.Diff(wantStatus, gotStatus); diff != "" {
		t.Errorf("response event statuses mismatch (-want +got):\n%s", diff)
	}
	gotTags := make([]string, 0, len(ress))
	for _, e := range ress {
		gotTags = append(gotTags, resTag(e))
	}
	if diff := cmp.Diff([]string{"fork-0", "fork-a", "fork-b"}, gotTags); diff != "" {
		t.Errorf("response event To tags mismatch (-want +got):\n%s", diff)
	}

	// Events are detached copies: mutating an injected response afterwards
	// never alters what the observer queued.
	injected[1].WithMessage(func(res *sip.Response) { res.Reason = "MUTATED" })
	if ress[1].res == injected[1] {
		t.Error("response event shares the injected envelope, want a detached clone")
	}
	if got := ress[1].res.Reason(); got == "MUTATED" {
		t.Errorf("response event reason = %q, want the pre-mutation value", got)
	}

	// An accepted attempt keeps its observer through Timer M: a replayed
	// 2xx injected after the send resolved still produces an event.
	replay := injected[1].Clone().(*sip.ResponseEnvelope)
	if err := invTx.RecvResponse(ctx, replay); err != nil {
		t.Fatalf("tx.RecvResponse(200 replay) error = %v, want nil", err)
	}
	evt, ok := nextAttemptEvt(t, obs)
	if !ok {
		t.Fatal("observer closed before the accepted 2xx replay")
	}
	assertAttemptEvtTx(t, evt, invTx)
	if evt.kind != inviteAttemptEvtRes || evt.res == nil || evt.res.Status() != sip.ResponseStatusOK {
		t.Errorf("replay event = %+v, want a 200 response event", evt)
	}

	// Teardown releases the bindings idempotently: a later replay cannot
	// reach the observer, and a second close does not panic or redeliver.
	obs.close()
	obs.close()
	if err := invTx.RecvResponse(ctx, replay.Clone().(*sip.ResponseEnvelope)); err != nil {
		t.Fatalf("tx.RecvResponse(post-close replay) error = %v, want nil", err)
	}
	for {
		e, ok := obs.next(ctx)
		if !ok {
			break
		}
		if e.kind == inviteAttemptEvtRes {
			t.Errorf("teardown leaked a response event: %+v", e)
		}
	}

	// A transaction registered outside a stamped send context never binds
	// to the observer.
	tp, ok := elm.TransportByProto(sip.UDPMetadata().Proto)
	if !ok {
		t.Fatal("element has no UDP transport")
	}
	termTx := func(tx sip.ClientTransaction) {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()

		if err := tx.Terminate(cctx, context.Canceled); err != nil {
			t.Logf("tx.Terminate() error = %v", err)
		}
	}

	foreignReq := newInviteAttemptReq(t, ua, target)
	foreignReq.SetTransport(sip.UDPMetadata()).
		SetRemoteAddr(netip.MustParseAddrPort("127.0.0.1:1")).
		PrepareVia(sip.UDPMetadata().Proto, sip.Addr{})
	foreignTx, err := elm.NewClientTransaction(ctx, foreignReq, tp)
	if err != nil {
		t.Fatalf("elm.NewClientTransaction() error = %v, want nil", err)
	}
	t.Cleanup(func() { termTx(foreignTx) })
	obs.mu.Lock()
	_, bound := obs.attempts[foreignTx.Key()]
	obs.mu.Unlock()
	if bound {
		t.Error("unstamped transaction bound to the observer")
	}

	// A context stamped for a different observer claims that observer only.
	obs2 := newInviteAttemptObs(ua, elm)
	t.Cleanup(obs2.close)
	leg2 := obs2.beginLeg()
	ctx2 := context.WithValue(ctx, inviteAttemptCtxKey{}, leg2)
	stampedReq := newInviteAttemptReq(t, ua, target)
	stampedReq.SetTransport(sip.UDPMetadata()).
		SetRemoteAddr(netip.MustParseAddrPort("127.0.0.1:1")).
		PrepareVia(sip.UDPMetadata().Proto, sip.Addr{})
	otherTx, err := elm.NewClientTransaction(ctx2, stampedReq, tp)
	if err != nil {
		t.Fatalf("elm.NewClientTransaction() error = %v, want nil", err)
	}
	t.Cleanup(func() { termTx(otherTx) })
	obs.mu.Lock()
	_, bound = obs.attempts[otherTx.Key()]
	obs.mu.Unlock()
	if bound {
		t.Error("cross-stamped transaction bound to this observer")
	}
	obs2.mu.Lock()
	_, bound = obs2.attempts[otherTx.Key()]
	obs2.mu.Unlock()
	if !bound {
		t.Error("stamped transaction not bound to its own observer")
	}

	// A non-INVITE transaction under a stamped context is never claimed.
	msgReq, err := ua.buildReq(sip.RequestMethodMessage, target, nil, "")
	if err != nil {
		t.Fatalf("ua.buildReq(MESSAGE) error = %v, want nil", err)
	}
	msgReq.SetTransport(sip.UDPMetadata()).
		SetRemoteAddr(netip.MustParseAddrPort("127.0.0.1:1")).
		PrepareVia(sip.UDPMetadata().Proto, sip.Addr{})
	msgTx, err := elm.NewClientTransaction(ctx2, msgReq, tp)
	if err != nil {
		t.Fatalf("elm.NewClientTransaction(MESSAGE) error = %v, want nil", err)
	}
	t.Cleanup(func() { termTx(msgTx) })
	obs2.mu.Lock()
	_, bound = obs2.attempts[msgTx.Key()]
	obs2.mu.Unlock()
	if bound {
		t.Error("non-INVITE transaction bound to the observer")
	}
}

// countingAuthenticator stamps each retried request with a credential header
// and records how often the UA asked for credentials.
type countingAuthenticator struct {
	calls atomic.Int32
}

func (a *countingAuthenticator) AuthenticateRequest(_ context.Context, req *sip.RequestEnvelope, _ *sip.ResponseEnvelope) error {
	a.calls.Add(1)
	req.WithMessage(func(r *sip.Request) {
		r.Headers.Set(&header.Authorization{AuthCredentials: &header.BearerCredentials{Token: "test-token"}})
	})
	return nil
}

// wireReqID extracts the retry-relevant identity of a wire request.
type wireReqID struct {
	branch  string
	callID  string
	fromTag string
	cseq    uint
}

func wireReqIDOf(req *sip.Request) wireReqID {
	via, _ := req.Headers.FirstVia()
	branch, _ := via.Branch()
	callID, _ := req.Headers.CallID()
	from, _ := req.Headers.From()
	fromTag, _ := from.Tag()
	cseq, _ := req.Headers.CSeq()
	return wireReqID{branch: branch, callID: string(callID), fromTag: fromTag, cseq: cseq.SeqNum}
}

func TestInviteAttempts_Retries(t *testing.T) {
	t.Parallel()

	t.Run("auth retry keeps dialog identity", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		auth := &countingAuthenticator{}
		ua := newInviteAttemptUA(t, Options{Authenticator: auth, MaxAuthAttempts: 2})
		elm, _ := siptest.NewLoopbackUDPElement(t, sip.UDPMetadata())
		t.Cleanup(elm.UseComponent(ua))

		peer := newWirePeer(t)
		obs := newInviteAttemptObs(ua, elm)
		t.Cleanup(obs.close)
		stop := collectAttemptEvts(t, obs)

		reqEnv := newInviteAttemptReq(t, ua, inviteAttemptTarget(peer.addr()))
		outCh := runInviteAttemptsAsync(ctx, ua, elm, reqEnv, sip.TimingConfig{}, obs)

		leg1 := peer.nextInvite(t, 1)
		peer.send(t, leg1, wireRes(t, leg1.req, sip.ResponseStatusUnauthorized, sip.ResponseOptions{
			LocalTag: "challenged",
		}))

		leg2 := peer.nextInvite(t, 2)
		peer.send(t, leg2, wireRes(t, leg2.req, sip.ResponseStatusOK, sip.ResponseOptions{
			LocalTag: "accepted",
		}))

		out := awaitOutcome(t, outCh)
		if out.err != nil {
			t.Fatalf("ua.runInviteAttempts() error = %v, want nil", out.err)
		}
		if out.res == nil || out.res.Status() != sip.ResponseStatusOK {
			t.Fatalf("ua.runInviteAttempts() response = %v, want 200 OK", out.res)
		}
		if got := auth.calls.Load(); got != 1 {
			t.Errorf("authenticator calls = %d, want 1", got)
		}

		// The retry is a new logical send: incremented CSeq, a fresh Via
		// branch, and the same Call-ID and From tag.
		id1, id2 := wireReqIDOf(leg1.req), wireReqIDOf(leg2.req)
		if id2.cseq != id1.cseq+1 {
			t.Errorf("retry CSeq = %d, want %d", id2.cseq, id1.cseq+1)
		}
		if id2.branch == id1.branch {
			t.Errorf("retry Via branch = %q, want a fresh branch (leg1 %q)", id2.branch, id1.branch)
		}
		if id2.callID != id1.callID {
			t.Errorf("retry Call-ID = %q, want unchanged %q", id2.callID, id1.callID)
		}
		if id2.fromTag != id1.fromTag || id2.fromTag == "" {
			t.Errorf("retry From tag = %q, want unchanged %q", id2.fromTag, id1.fromTag)
		}
		if got := len(leg2.req.Headers.Get("Authorization")); got != 1 {
			t.Errorf("retry carries %d Authorization headers, want 1", got)
		}

		// Each logical send observed its own attempt group.
		evts := stop()
		var legs []*inviteAttemptLeg
		for _, ev := range resEvts(evts) {
			if !slices.Contains(legs, ev.att.leg) {
				legs = append(legs, ev.att.leg)
			}
		}
		if len(legs) != 2 {
			t.Fatalf("response events span %d legs, want 2", len(legs))
		}
		ress := resEvts(evts)
		statuses := make([]sip.ResponseStatus, 0, len(ress))
		for _, ev := range ress {
			statuses = append(statuses, ev.res.Status())
		}
		if diff := cmp.Diff(
			[]sip.ResponseStatus{sip.ResponseStatusUnauthorized, sip.ResponseStatusOK},
			statuses,
		); diff != "" {
			t.Errorf("per-leg response statuses mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("auth retry limit", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		auth := &countingAuthenticator{}
		ua := newInviteAttemptUA(t, Options{Authenticator: auth, MaxAuthAttempts: 1})
		elm, _ := siptest.NewLoopbackUDPElement(t, sip.UDPMetadata())
		t.Cleanup(elm.UseComponent(ua))

		peer := newWirePeer(t)
		obs := newInviteAttemptObs(ua, elm)
		t.Cleanup(obs.close)
		stop := collectAttemptEvts(t, obs)

		reqEnv := newInviteAttemptReq(t, ua, inviteAttemptTarget(peer.addr()))
		outCh := runInviteAttemptsAsync(ctx, ua, elm, reqEnv, sip.TimingConfig{}, obs)

		for _, seq := range []uint{1, 2} {
			wr := peer.nextInvite(t, seq)
			peer.send(t, wr, wireRes(t, wr.req, sip.ResponseStatusUnauthorized, sip.ResponseOptions{LocalTag: "challenged"}))
		}

		out := awaitOutcome(t, outCh)
		if !errors.Is(out.err, ErrAuthenticationLimited) {
			t.Fatalf("ua.runInviteAttempts() error = %v, want %v", out.err, ErrAuthenticationLimited)
		}
		if out.res == nil || out.res.Status() != sip.ResponseStatusUnauthorized {
			t.Fatalf("ua.runInviteAttempts() response = %v, want the last 401", out.res)
		}
		if got := auth.calls.Load(); got != 1 {
			t.Errorf("authenticator calls = %d, want 1", got)
		}
		evts := stop()
		if got := len(resEvts(evts)); got != 2 {
			t.Errorf("response events = %d, want 2 (one per leg)", got)
		}
	})

	t.Run("policy gated redirect ends on final decline", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		peerA := newWirePeer(t)
		peerB := newWirePeer(t)
		contact := &sip.URI{
			User: sip.MakeUserInfo("carol"),
			Addr: sip.MakeHostPortAddr("127.0.0.1", peerB.addr().Port()),
		}

		var gated atomic.Value // *sip.URI
		policy := &RedirectPolicy{
			MaxAttempts: 3,
			AllowTarget: func(_ context.Context, _ *sip.RequestEnvelope, uri *sip.URI) (bool, error) {
				gated.Store(uri)
				return true, nil
			},
		}
		ua := newInviteAttemptUA(t, Options{RedirectPolicy: policy})
		elm, _ := siptest.NewLoopbackUDPElement(t, sip.UDPMetadata())
		t.Cleanup(elm.UseComponent(ua))

		obs := newInviteAttemptObs(ua, elm)
		t.Cleanup(obs.close)
		stop := collectAttemptEvts(t, obs)

		reqEnv := newInviteAttemptReq(t, ua, inviteAttemptTarget(peerA.addr()))
		outCh := runInviteAttemptsAsync(ctx, ua, elm, reqEnv, sip.TimingConfig{}, obs)

		leg1 := peerA.nextInvite(t, 1)
		peerA.send(t, leg1, wireRes(t, leg1.req, sip.ResponseStatusMovedTemporarily, sip.ResponseOptions{
			LocalTag: "redirector",
			Headers:  sip.Headers{"Contact": {header.Contact{{URI: contact}}}},
		}))

		leg2 := peerB.nextInvite(t, 2)
		peerB.send(t, leg2, wireRes(t, leg2.req, sip.ResponseStatusBusyHere, sip.ResponseOptions{LocalTag: "declined"}))

		out := awaitOutcome(t, outCh)
		if out.err != nil {
			t.Fatalf("ua.runInviteAttempts() error = %v, want nil", out.err)
		}
		if out.res == nil || out.res.Status() != sip.ResponseStatusBusyHere {
			t.Fatalf("ua.runInviteAttempts() response = %v, want the final 486 decline", out.res)
		}

		// The trust gate saw the redirect contact, and the retargeted retry
		// landed on it with a fresh branch.
		gatedURI, _ := gated.Load().(*sip.URI)
		if gatedURI == nil || !gatedURI.Equal(contact) {
			t.Errorf("AllowTarget URI = %v, want the redirect contact %v", gatedURI, contact)
		}
		if u, ok := leg2.req.URI.(*sip.URI); !ok || !u.Equal(contact) {
			t.Errorf("retargeted Request-URI = %v, want %v", leg2.req.URI, contact)
		}
		id1, id2 := wireReqIDOf(leg1.req), wireReqIDOf(leg2.req)
		if id2.branch == id1.branch {
			t.Errorf("retry Via branch = %q, want a fresh branch (leg1 %q)", id2.branch, id1.branch)
		}
		if id2.callID != id1.callID {
			t.Errorf("retry Call-ID = %q, want unchanged %q", id2.callID, id1.callID)
		}

		// Bounded retry: the decline ends the chain — no third logical send
		// ever reaches the redirect target.
		evts := stop()
		var legs []*inviteAttemptLeg
		for _, ev := range resEvts(evts) {
			if !slices.Contains(legs, ev.att.leg) {
				legs = append(legs, ev.att.leg)
			}
		}
		if len(legs) != 2 {
			t.Errorf("response events span %d legs, want 2", len(legs))
		}
	})
}

func TestInviteAttempts_Failover(t *testing.T) {
	t.Parallel()

	// Small T1 keeps a dead candidate's INVITE transaction timeout (64*T1)
	// inside the wire budget, while staying large enough for a loopback
	// response round trip under the race detector.
	timing := sip.TimingConfig{T1: 25 * time.Millisecond}

	t.Run("transport error then success", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		ua := newInviteAttemptUA(t, Options{})
		peer := newWirePeer(t)
		lctr := &seqLocator{seqs: [][]sip.ResolvedAddr{{
			// The first candidate selects a transport the element does not
			// serve — a deterministic transport-class failure.
			{Transport: sip.TCPMetadata().Proto, Addr: netip.MustParseAddrPort("127.0.0.1:1")},
			{Transport: sip.UDPMetadata().Proto, Addr: peer.addr()},
		}}}
		elm := newLocatedUDPElem(t, lctr)
		t.Cleanup(elm.UseComponent(ua))

		obs := newInviteAttemptObs(ua, elm)
		t.Cleanup(obs.close)
		stop := collectAttemptEvts(t, obs)

		reqEnv := newInviteAttemptReq(t, ua, inviteAttemptTarget(netip.MustParseAddrPort("127.0.0.1:5060")))
		outCh := runInviteAttemptsAsync(ctx, ua, elm, reqEnv, timing, obs)

		wr := peer.nextInvite(t, 1)
		peer.send(t, wr, wireRes(t, wr.req, sip.ResponseStatusOK, sip.ResponseOptions{LocalTag: "ok"}))

		out := awaitOutcome(t, outCh)
		if out.err != nil {
			t.Fatalf("ua.runInviteAttempts() error = %v, want nil", out.err)
		}
		if out.res == nil || out.res.Status() != sip.ResponseStatusOK {
			t.Fatalf("ua.runInviteAttempts() response = %v, want 200 OK", out.res)
		}

		// The failed candidate never created a transaction: exactly one
		// attempt produced events.
		evts := stop()
		ress := resEvts(evts)
		if len(ress) != 1 {
			t.Fatalf("response events = %d, want 1", len(ress))
		}
	})

	t.Run("503 then success", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		ua := newInviteAttemptUA(t, Options{})
		peer503 := newWirePeer(t)
		peerOK := newWirePeer(t)
		lctr := &seqLocator{seqs: [][]sip.ResolvedAddr{{
			{Transport: sip.UDPMetadata().Proto, Addr: peer503.addr()},
			{Transport: sip.UDPMetadata().Proto, Addr: peerOK.addr()},
		}}}
		elm := newLocatedUDPElem(t, lctr)
		t.Cleanup(elm.UseComponent(ua))

		obs := newInviteAttemptObs(ua, elm)
		t.Cleanup(obs.close)
		stop := collectAttemptEvts(t, obs)

		reqEnv := newInviteAttemptReq(t, ua, inviteAttemptTarget(netip.MustParseAddrPort("127.0.0.1:5060")))
		outCh := runInviteAttemptsAsync(ctx, ua, elm, reqEnv, timing, obs)

		wr503 := peer503.nextInvite(t, 1)
		peer503.send(t, wr503, wireRes(t, wr503.req, sip.ResponseStatusServiceUnavailable,
			sip.ResponseOptions{LocalTag: "downstream"}))
		wrOK := peerOK.nextInvite(t, 1)
		peerOK.send(t, wrOK, wireRes(t, wrOK.req, sip.ResponseStatusOK,
			sip.ResponseOptions{LocalTag: "ok"}))

		out := awaitOutcome(t, outCh)
		if out.err != nil {
			t.Fatalf("ua.runInviteAttempts() error = %v, want nil", out.err)
		}
		if out.res == nil || out.res.Status() != sip.ResponseStatusOK {
			t.Fatalf("ua.runInviteAttempts() response = %v, want 200 OK", out.res)
		}

		// Candidate failover stayed inside one logical send: both attempts
		// were observed under a single leg, the transient 503 discarded.
		evts := stop()
		ress := resEvts(evts)
		if len(ress) != 2 {
			t.Fatalf("response events = %d, want 2 (503 and 200)", len(ress))
		}
		if ress[0].att.leg != ress[1].att.leg {
			t.Error("candidate attempts were observed under different legs, want one logical send")
		}
		statuses := make([]sip.ResponseStatus, 0, len(ress))
		for _, ev := range ress {
			statuses = append(statuses, ev.res.Status())
		}
		if diff := cmp.Diff(
			[]sip.ResponseStatus{sip.ResponseStatusServiceUnavailable, sip.ResponseStatusOK},
			statuses,
		); diff != "" {
			t.Errorf("response statuses mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("exhausted candidates retain last 503", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		ua := newInviteAttemptUA(t, Options{})
		peerA := newWirePeer(t)
		peerB := newWirePeer(t)
		lctr := &seqLocator{seqs: [][]sip.ResolvedAddr{{
			{Transport: sip.UDPMetadata().Proto, Addr: peerA.addr()},
			{Transport: sip.UDPMetadata().Proto, Addr: peerB.addr()},
		}}}
		elm := newLocatedUDPElem(t, lctr)
		t.Cleanup(elm.UseComponent(ua))

		obs := newInviteAttemptObs(ua, elm)
		t.Cleanup(obs.close)
		stop := collectAttemptEvts(t, obs)

		reqEnv := newInviteAttemptReq(t, ua, inviteAttemptTarget(netip.MustParseAddrPort("127.0.0.1:5060")))
		outCh := runInviteAttemptsAsync(ctx, ua, elm, reqEnv, timing, obs)

		wrA := peerA.nextInvite(t, 1)
		peerA.send(t, wrA, wireRes(t, wrA.req, sip.ResponseStatusServiceUnavailable,
			sip.ResponseOptions{LocalTag: "503-first"}))
		wrB := peerB.nextInvite(t, 1)
		peerB.send(t, wrB, wireRes(t, wrB.req, sip.ResponseStatusServiceUnavailable,
			sip.ResponseOptions{LocalTag: "503-last"}))

		out := awaitOutcome(t, outCh)
		if out.err == nil {
			t.Fatal("ua.runInviteAttempts() error = nil, want the element's exhausted-candidates error")
		}
		if out.res == nil || out.res.Status() != sip.ResponseStatusServiceUnavailable {
			t.Fatalf("ua.runInviteAttempts() response = %v, want the last observed 503", out.res)
		}
		if to, _ := out.res.Headers().To(); to == nil {
			t.Fatal("retained 503 has no To header")
		} else if tag, _ := to.Tag(); tag != "503-last" {
			t.Errorf("retained 503 To tag = %q, want %q", tag, "503-last")
		}
		stop()
	})

	t.Run("transport only failures fabricate no response", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		ua := newInviteAttemptUA(t, Options{})
		lctr := &seqLocator{seqs: [][]sip.ResolvedAddr{{
			{Transport: sip.TCPMetadata().Proto, Addr: netip.MustParseAddrPort("127.0.0.1:1")},
			// A bound but silent UDP candidate: the INVITE transaction times
			// out after Timer B (64*T1).
			{Transport: sip.UDPMetadata().Proto, Addr: netip.MustParseAddrPort("127.0.0.1:9")},
		}}}
		elm := newLocatedUDPElem(t, lctr)
		t.Cleanup(elm.UseComponent(ua))

		obs := newInviteAttemptObs(ua, elm)
		t.Cleanup(obs.close)
		stop := collectAttemptEvts(t, obs)

		reqEnv := newInviteAttemptReq(t, ua, inviteAttemptTarget(netip.MustParseAddrPort("127.0.0.1:5060")))
		out := awaitOutcome(t, runInviteAttemptsAsync(ctx, ua, elm, reqEnv, timing, obs))

		if out.err == nil {
			t.Fatal("ua.runInviteAttempts() error = nil, want a transport/timeout error")
		}
		if out.res != nil {
			t.Errorf("ua.runInviteAttempts() response = %v, want nil (no fabricated response)", out.res)
		}
		if !errors.Is(out.err, sip.ErrTransactionTimedOut) {
			t.Errorf("ua.runInviteAttempts() error = %v, want wrap of %v", out.err, sip.ErrTransactionTimedOut)
		}
		stop()
	})

	t.Run("stale 503 never leaks into the next leg", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		auth := &countingAuthenticator{}
		ua := newInviteAttemptUA(t, Options{Authenticator: auth, MaxAuthAttempts: 1})
		peer503 := newWirePeer(t)
		peer401 := newWirePeer(t)
		lctr := &seqLocator{seqs: [][]sip.ResolvedAddr{
			{
				// Leg 1 captures a 503, then succeeds on the next
				// candidate — the snapshot must be discarded with the leg.
				{Transport: sip.UDPMetadata().Proto, Addr: peer503.addr()},
				{Transport: sip.UDPMetadata().Proto, Addr: peer401.addr()},
			},
			{
				// Leg 2 sees only a dead candidate: a pure timeout with no
				// 503 at all.
				{Transport: sip.UDPMetadata().Proto, Addr: netip.MustParseAddrPort("127.0.0.1:9")},
			},
		}}
		elm := newLocatedUDPElem(t, lctr)
		t.Cleanup(elm.UseComponent(ua))

		obs := newInviteAttemptObs(ua, elm)
		t.Cleanup(obs.close)
		stop := collectAttemptEvts(t, obs)

		reqEnv := newInviteAttemptReq(t, ua, inviteAttemptTarget(netip.MustParseAddrPort("127.0.0.1:5060")))
		outCh := runInviteAttemptsAsync(ctx, ua, elm, reqEnv, timing, obs)

		wr503 := peer503.nextInvite(t, 1)
		peer503.send(t, wr503, wireRes(t, wr503.req, sip.ResponseStatusServiceUnavailable,
			sip.ResponseOptions{LocalTag: "downstream"}))
		wr401 := peer401.nextInvite(t, 1)
		peer401.send(t, wr401, wireRes(t, wr401.req, sip.ResponseStatusUnauthorized,
			sip.ResponseOptions{LocalTag: "challenged"}))

		out := awaitOutcome(t, outCh)
		if out.err == nil {
			t.Fatal("ua.runInviteAttempts() error = nil, want the retry leg's timeout error")
		}
		if out.res != nil {
			t.Errorf("ua.runInviteAttempts() response = %v, want nil (the previous leg's 503 must not be reused)", out.res)
		}
		if !errors.Is(out.err, sip.ErrTransactionTimedOut) {
			t.Errorf("ua.runInviteAttempts() error = %v, want wrap of %v", out.err, sip.ErrTransactionTimedOut)
		}
		if got := auth.calls.Load(); got != 1 {
			t.Errorf("authenticator calls = %d, want 1", got)
		}
		stop()
	})
}
