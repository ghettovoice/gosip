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

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/shared"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/internal/testutil/dnstest"
	"github.com/ghettovoice/gosip/internal/testutil/siptest"
	"github.com/ghettovoice/gosip/pkg/log"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/transport"
	"github.com/ghettovoice/gosip/sip/useragent"
)

// acceptResult carries the outcome of an Accept call run on a helper
// goroutine.
type acceptResult struct {
	sess *useragent.Session
	err  error
}

// spyNegotiator records the offer/answer callbacks the exchange drives
// through the negotiator SPI. makeAnswer may be parked on the entered /
// release barrier so a test can race wire input against the callback,
// and OnAnswer deliveries are published on answers.
type spyNegotiator struct {
	answer  useragent.Body
	makeErr error
	onErr   error

	answerCalls atomic.Int32
	answers     chan onAnswerCall

	entered chan struct{}
	release <-chan struct{}
}

type onAnswerCall struct {
	id     dialog.ID
	answer useragent.Body
}

func (n *spyNegotiator) MakeOffer(context.Context) (useragent.Body, error) {
	return useragent.Body{}, nil
}

func (n *spyNegotiator) MakeAnswer(_ context.Context, _ dialog.ID, _ useragent.Body) (useragent.Body, error) {
	n.answerCalls.Add(1)
	if n.entered != nil {
		close(n.entered)
		<-n.release
	}
	return n.answer, n.makeErr
}

func (n *spyNegotiator) OnAnswer(_ context.Context, id dialog.ID, answer useragent.Body) error {
	if n.answers != nil {
		n.answers <- onAnswerCall{id: id, answer: answer}
	}
	return n.onErr
}

// sendGate holds one matching outbound response inside its interceptor:
// the wire send already returned when the gate parks the result.
type sendGate struct {
	status sip.ResponseStatus
	held   chan struct{}
	hold   chan struct{}
	err    error
	fail   bool

	once atomic.Bool
}

// intercept binds the gate on every transport the element tracks. A
// failed gate returns err without touching the wire; a held gate runs
// the real send first, then parks the result return.
func (g *sendGate) intercept(tb testing.TB, elm *sip.Element) {
	tb.Helper()

	for tp := range elm.AllTransports() {
		tp.UseOutboundResponseInterceptor(sip.OutboundResponseInterceptorFunc(
			func(ctx context.Context, next sip.ResponseSender, res *sip.ResponseEnvelope, opts ...sip.SendResponseOptions) error {
				if res.Message().Status == g.status && g.once.CompareAndSwap(false, true) {
					if g.fail {
						close(g.held)
						<-g.hold
						return g.err
					}
					err := next.SendResponse(ctx, res, opts...)
					close(g.held)
					<-g.hold
					return err
				}
				return next.SendResponse(ctx, res, opts...)
			},
		))
	}
}

// newHoldGate builds a gate that parks the first matching response's
// send return after the wire send completed. The returned release must
// be invoked at most once; the cleanup guard closes it on test end.
func newHoldGate(status sip.ResponseStatus) *sendGate {
	return &sendGate{
		status: status,
		held:   make(chan struct{}),
		hold:   make(chan struct{}),
	}
}

// tcpWireElem is an element serving a tracked TCP transport on a
// loopback listener; addr is the address inbound peers dial.
type tcpWireElem struct {
	elm  *sip.Element
	addr netip.AddrPort
}

// newTCPWireElem creates an element serving a tracked connection-oriented
// TCP transport on a loopback listener.
func newTCPWireElem(tb testing.TB) *tcpWireElem {
	tb.Helper()

	elm := &sip.Element{
		BaseLogger: log.Develop(),
		DNSResolver: dnstest.StubResolver{
			LookupIPFunc: func(context.Context, string, string) ([]net.IP, error) {
				return []net.IP{net.ParseIP("127.0.0.1")}, nil
			},
		},
	}
	tb.Cleanup(func() {
		if err := elm.Close(); err != nil {
			tb.Errorf("useragent: elm.Close() error = %v, want nil", err)
		}
	})

	tp, err := transport.NewConnOrientedTransport(
		sip.TCPMetadata(),
		transport.TransportOptions{PublicAddr: sip.MakeHostAddr("127.0.0.1")},
	)
	if err != nil {
		tb.Fatalf("useragent: transport.NewConnOrientedTransport() error = %v, want nil", err)
	}
	if err := elm.TrackTransport(tp); err != nil {
		tb.Fatalf("useragent: elm.TrackTransport() error = %v, want nil", err)
	}
	lis, err := elm.Listen(tb.Context(), "TCP", "127.0.0.1:0")
	if err != nil {
		tb.Fatalf("useragent: elm.Listen(TCP) error = %v, want nil", err)
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- lis.Serve(context.WithoutCancel(tb.Context())) }()
	tb.Cleanup(func() {
		if err := lis.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			tb.Errorf("useragent: lis.Close() error = %v, want nil", err)
		}
		select {
		case err := <-serveDone:
			if err != nil &&
				!errors.Is(err, net.ErrClosed) &&
				!errors.Is(err, context.Canceled) &&
				!errors.Is(err, transport.ErrTransportClosed) &&
				!errors.Is(err, transport.ErrNetworkClosed) {
				tb.Errorf("useragent: lis.Serve() error = %v, want transport closed", err)
			}
		case <-time.After(10 * time.Second):
			tb.Error("useragent: lis.Serve() did not stop within the cleanup timeout")
		}
	})

	return &tcpWireElem{elm: elm, addr: lis.LocalAddr()}
}

// tcpPeer is a raw loopback TCP endpoint acting as the remote SIP peer:
// it writes rendered messages to the element connection and reads framed
// inbound messages.
type tcpPeer struct {
	conn net.Conn
	rdr  *siptest.StreamReader
	addr netip.AddrPort
}

func newTCPPeer(tb testing.TB, addr netip.AddrPort) *tcpPeer {
	tb.Helper()

	conn, err := net.Dial("tcp", addr.String())
	if err != nil {
		tb.Fatalf("useragent: net.Dial(tcp) error = %v, want nil", err)
	}
	tb.Cleanup(func() { conn.Close() })
	p := &tcpPeer{conn: conn, rdr: siptest.NewStreamReader(tb, conn)}
	p.addr = conn.LocalAddr().(*net.TCPAddr).AddrPort()
	return p
}

// send renders req and writes it to the element connection.
func (p *tcpPeer) send(tb testing.TB, req *sip.RequestEnvelope) {
	tb.Helper()

	if _, err := p.conn.Write([]byte(shared.Render(req.Message()))); err != nil {
		tb.Fatalf("useragent: tcp peer send %v error = %v, want nil", req.Message().Method, err)
	}
}

// readRes reads framed messages until a response arrives whose status is
// not in skip.
func (p *tcpPeer) readRes(tb testing.TB, skip ...sip.ResponseStatus) *sip.Response {
	tb.Helper()

	for {
		msg := p.rdr.Read(tb)
		res, ok := msg.(*sip.Response)
		if !ok {
			continue
		}
		if len(skip) > 0 && res.Status == skip[0] {
			continue
		}
		return res
	}
}

// readNonTrying reads framed messages until a non-Trying response arrives.
func (p *tcpPeer) readNonTrying(tb testing.TB) *sip.Response {
	tb.Helper()
	return p.readRes(tb, sip.ResponseStatusTrying)
}

// readReq reads framed messages until one is a request.
func (p *tcpPeer) readReq(tb testing.TB) *sip.Request {
	tb.Helper()

	for {
		msg := p.rdr.Read(tb)
		req, ok := msg.(*sip.Request)
		if !ok {
			continue
		}
		return req
	}
}

// respond renders res and answers it on the element connection. The
// Content-Length is stamped so the stream parser can frame the message.
func (p *tcpPeer) respond(tb testing.TB, res *sip.Response) {
	tb.Helper()

	res.Headers.Set(header.ContentLength(len(res.Body)))
	if _, err := p.conn.Write([]byte(shared.Render(res))); err != nil {
		tb.Fatalf("useragent: tcp peer respond error = %v, want nil", err)
	}
}

// newDiagReq builds an in-dialog request of method that the raw peer
// sends to the element: the dialog-ID headers match id while CSeq uses
// seq. Optional decorators mutate the bare request before it is
// enveloped.
func newDiagReq(tb testing.TB, ruri *sip.URI, id dialog.ID, method sip.RequestMethod, seq uint, opts ...func(*sip.Request)) *sip.RequestEnvelope {
	tb.Helper()

	caller := &sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("voip.test")}
	callee := &sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("voip.test")}
	req, err := sip.NewRequest(
		method,
		ruri,
		caller,
		callee,
		sip.RequestOptions{
			CallID:    id.CallID,
			LocalTag:  id.RemoteTag,
			RemoteTag: id.LocalTag,
			SeqNum:    seq,
			RPort:     true,
		},
	)
	if err != nil {
		tb.Fatalf("useragent: sip.NewRequest(%v in-dialog) error = %v, want nil", method, err)
	}
	for _, fn := range opts {
		fn(req)
	}
	return sip.NewRequestEnvelope(req)
}

// withViaProto prepares a request for a conn-oriented wire peer: the
// top Via hop's transport is rewritten to the conn protocol because the
// transport validates response routing against it, and Content-Length
// is stamped so the stream parser can frame the message.
func withViaProto(proto sip.TransportProto) func(*sip.Request) {
	return func(req *sip.Request) {
		if via, ok := req.Headers.FirstVia(); ok && via != nil {
			via.Transport = proto
		}
		req.Headers.Set(header.ContentLength(len(req.Body)))
	}
}

// inviteSeq returns the initial INVITE's CSeq number.
func inviteSeq(tb testing.TB, invite *sip.RequestEnvelope) uint {
	tb.Helper()

	cseq, ok := invite.Message().Headers.CSeq()
	if !ok || cseq == nil {
		tb.Fatal("useragent: INVITE has no CSeq header")
	}
	return cseq.SeqNum
}

// resCallID extracts the response's Call-ID or fails.
func resCallID(tb testing.TB, res *sip.ResponseEnvelope) string {
	tb.Helper()

	cid, ok := res.Headers().CallID()
	if !ok {
		tb.Fatalf("useragent: response %d has no Call-ID header", res.Message().Status)
	}
	return string(cid)
}

// reqFromTag extracts the request's From tag or fails.
func reqFromTag(tb testing.TB, req *sip.RequestEnvelope) string {
	tb.Helper()

	from, ok := req.Message().Headers.From()
	if !ok || from == nil {
		tb.Fatal("useragent: request has no From header")
	}
	tag, ok := from.Tag()
	if !ok || tag == "" {
		tb.Fatal("useragent: request From has no tag")
	}
	return tag
}

// resDialogID derives the dialog identity of the accepted dialog from
// the INVITE and its accepting 2xx.
func resDialogID(tb testing.TB, invite *sip.RequestEnvelope, res *sip.ResponseEnvelope) dialog.ID {
	tb.Helper()
	return dialog.ID{
		CallID:    resCallID(tb, res),
		LocalTag:  resToTag(tb, res),
		RemoteTag: reqFromTag(tb, invite),
	}
}

// sendTCPResponse renders res on the peer's datagram socket to src.
func respondUDP(tb testing.TB, pc *net.UDPConn, req *sip.Request, src netip.AddrPort, sts sip.ResponseStatus) {
	tb.Helper()

	res, err := req.NewResponse(sts)
	if err != nil {
		tb.Fatalf("useragent: NewResponse(%v) error = %v, want nil", sts, err)
	}
	if _, err := pc.WriteTo([]byte(shared.Render(res)), net.UDPAddrFromAddrPort(src)); err != nil {
		tb.Fatalf("useragent: respond %v error = %v, want nil", sts, err)
	}
}

func TestIncomingInvite_AcceptBeforeAck_Integration(t *testing.T) {
	t.Parallel()

	t.Run("UDP", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct {
			name  string
			early bool
		}{
			{name: "EarlyDialog", early: true},
			{name: "First2xx", early: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				var setups atomic.Int32
				invCh := make(chan *useragent.IncomingInvite, 1)
				fx := newWireFixture(t, useragent.Options{
					OnInvite: func(_ context.Context, in *useragent.IncomingInvite) {
						invCh <- in
					},
				})
				fx.ua.BindDialogHandler(func(context.Context, *dialog.Dialog) {
					setups.Add(1)
				})

				invite := newInviteReq(t, uriFor(fx.addr), uriFor(peerAddr(fx.peer)), withOffer(t, inviteOffer))
				seq := inviteSeq(t, invite)
				sendReq(t, fx.peer, fx.addr, invite)
				in := waitIncoming(t, invCh)

				if tc.early {
					if err := in.Ringing(t.Context()); err != nil {
						t.Fatalf("useragent: Ringing() error = %v, want nil", err)
					}
					res := readNonTrying(t, fx.peer)
					if res.Message().Status != sip.ResponseStatusRinging {
						t.Fatalf("useragent: provisional status = %v, want %v",
							res.Message().Status, sip.ResponseStatusRinging)
					}
				}

				acceptCh := make(chan acceptResult, 1)
				go func() {
					sess, err := in.Accept(t.Context())
					acceptCh <- acceptResult{sess: sess, err: err}
				}()

				// The accepting 200 goes out without waiting for ACK.
				res := readNonTrying(t, fx.peer)
				if res.Message().Status != sip.ResponseStatusOK {
					t.Fatalf("useragent: final status = %v, want %v",
						res.Message().Status, sip.ResponseStatusOK)
				}
				got := testutil.WaitResult(t, acceptCh, "Accept result")
				if got.err != nil {
					t.Fatalf("useragent: Accept() error = %v, want nil", got.err)
				}
				if got.sess == nil || got.sess.Dialog() == nil {
					t.Fatal("useragent: Accept() session = nil, want a routable session")
				}
				sess := got.sess
				d := sess.Dialog()
				if v := d.View(); v.State != dialog.StateConfirmed {
					t.Fatalf("useragent: dialog state = %v, want %v", v.State, dialog.StateConfirmed)
				}
				id := d.ID()

				// An early promotion reuses the registered branch: the
				// setup handler ran exactly once, at the early
				// registration.
				if got := setups.Load(); got != 1 {
					t.Fatalf("useragent: dialog setups = %d, want 1", got)
				}

				// The matching ACK opens the BYE gate; retransmission
				// timing is tested in TestIncomingInvite_AcceptRetxSchedule.
				sendReq(t, fx.peer, fx.addr, newDiagReq(t, uriFor(fx.addr), id, sip.RequestMethodAck, seq))
				waitChan(t, d.Acknowledged(), "d.Acknowledged()")

				// A matching CANCEL after the accepted final is answered
				// 200 on its own transaction; the session stays open.
				cancel, err := sip.NewCancelRequestEnvelope(invite)
				if err != nil {
					t.Fatalf("useragent: sip.NewCancelRequestEnvelope() error = %v, want nil", err)
				}
				sendReq(t, fx.peer, fx.addr, cancel)
				// A 200 retransmission already in flight shares the
				// socket; read past INVITE-CSeq responses until the
				// CANCEL's own response arrives.
				for {
					res = readNonTrying(t, fx.peer)
					if resCSeqMethod(t, res) == sip.RequestMethodInvite {
						continue
					}
					break
				}
				if mtd := resCSeqMethod(t, res); mtd != sip.RequestMethodCancel {
					t.Fatalf("useragent: post-accept response CSeq method = %v, want %v",
						mtd, sip.RequestMethodCancel)
				}
				if res.Message().Status != sip.ResponseStatusOK {
					t.Fatalf("useragent: CANCEL status = %v, want %v",
						res.Message().Status, sip.ResponseStatusOK)
				}
				select {
				case <-sess.Done():
					t.Fatal("useragent: session Done() closed after post-accept CANCEL, want open")
				default:
				}

				// The ACK opened the BYE gate: the close exchange sends
				// exactly one BYE.
				byeCh := make(chan peerReq2, 1)
				go func() {
					req, src := readReq(t, fx.peer)
					byeCh <- peerReq2{req: req, src: src}
				}()
				termErr := make(chan error, 1)
				go func() { termErr <- sess.Terminate(t.Context(), nil) }()
				gotBye := testutil.WaitResult(t, byeCh, "session BYE")
				if mtd := gotBye.req.Message().Method; mtd != sip.RequestMethodBye {
					t.Fatalf("useragent: session close request = %v, want %v", mtd, sip.RequestMethodBye)
				}
				respondUDP(t, fx.peer, gotBye.req.Message(), gotBye.src, sip.ResponseStatusOK)
				if err := <-termErr; err != nil {
					t.Fatalf("useragent: sess.Terminate() error = %v, want nil", err)
				}
				waitChan(t, sess.Done(), "sess.Done()")
			})
		}
	})

	t.Run("TCP", func(t *testing.T) {
		t.Parallel()

		for _, early := range []bool{true, false} {
			name := "First2xx"
			if early {
				name = "EarlyDialog"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()

				var setups atomic.Int32
				invCh := make(chan *useragent.IncomingInvite, 1)
				w := newTCPWireElem(t)
				ua, err := useragent.New(useragent.Options{
					AOR:      testAOR(t),
					OnInvite: func(_ context.Context, in *useragent.IncomingInvite) { invCh <- in },
				})
				if err != nil {
					t.Fatalf("useragent.New() error = %v, want nil", err)
				}
				if unbind := w.elm.UseComponent(ua); unbind == nil {
					t.Fatal("elm.UseComponent() unbind = nil, want non-nil")
				}
				ua.BindDialogHandler(func(context.Context, *dialog.Dialog) {
					setups.Add(1)
				})
				peer := newTCPPeer(t, w.addr)

				invite := newInviteReq(t, uriFor(w.addr), uriFor(peer.addr),
					withOffer(t, inviteOffer), withViaProto(sip.TCPMetadata().Proto))
				seq := inviteSeq(t, invite)
				peer.send(t, invite)
				in := waitIncoming(t, invCh)

				if early {
					if err := in.Ringing(t.Context()); err != nil {
						t.Fatalf("useragent: Ringing() error = %v, want nil", err)
					}
					res := peer.readNonTrying(t)
					if res.Status != sip.ResponseStatusRinging {
						t.Fatalf("useragent: provisional status = %v, want %v",
							res.Status, sip.ResponseStatusRinging)
					}
				}

				acceptCh := make(chan acceptResult, 1)
				go func() {
					sess, err := in.Accept(t.Context())
					acceptCh <- acceptResult{sess: sess, err: err}
				}()

				// The accepting 200 goes out without waiting for ACK, and
				// is replayed on the reliable transport too.
				res := peer.readNonTrying(t)
				if res.Status != sip.ResponseStatusOK {
					t.Fatalf("useragent: final status = %v, want %v", res.Status, sip.ResponseStatusOK)
				}
				got := testutil.WaitResult(t, acceptCh, "Accept result")
				if got.err != nil {
					t.Fatalf("useragent: Accept() error = %v, want nil", got.err)
				}
				if got.sess == nil || got.sess.Dialog() == nil {
					t.Fatal("useragent: Accept() session = nil, want a routable session")
				}
				sess := got.sess
				d := sess.Dialog()
				id := d.ID()
				if got := setups.Load(); got != 1 {
					t.Fatalf("useragent: dialog setups = %d, want 1", got)
				}

				// The matching ACK opens the BYE gate; retransmission
				// timing is tested in TestIncomingInvite_AcceptRetxSchedule.
				peer.send(t, newDiagReq(t, uriFor(w.addr), id, sip.RequestMethodAck, seq,
					withViaProto(sip.TCPMetadata().Proto)))
				waitChan(t, d.Acknowledged(), "d.Acknowledged()")

				// A matching CANCEL after the accepted final is answered
				// 200; the session stays open.
				cancel, err := sip.NewCancelRequestEnvelope(invite)
				if err != nil {
					t.Fatalf("useragent: sip.NewCancelRequestEnvelope() error = %v, want nil", err)
				}
				cancel.WithMessage(func(r *sip.Request) {
					withViaProto(sip.TCPMetadata().Proto)(r)
				})
				peer.send(t, cancel)
				for {
					res = peer.readRes(t)
					cseq, ok := res.Headers.CSeq()
					if !ok || cseq == nil || cseq.Method != sip.RequestMethodCancel {
						continue
					}
					break
				}
				if res.Status != sip.ResponseStatusOK {
					t.Fatalf("useragent: CANCEL status = %v, want %v",
						res.Status, sip.ResponseStatusOK)
				}
				select {
				case <-sess.Done():
					t.Fatal("useragent: session Done() closed after post-accept CANCEL, want open")
				default:
				}

				// The BYE goes out on the same connection.
				byeCh := make(chan *sip.Request, 1)
				go func() { byeCh <- peer.readReq(t) }()
				termErr := make(chan error, 1)
				go func() { termErr <- sess.Terminate(t.Context(), nil) }()
				bye := testutil.WaitResult(t, byeCh, "session BYE")
				if bye.Method != sip.RequestMethodBye {
					t.Fatalf("useragent: session close request = %v, want %v", bye.Method, sip.RequestMethodBye)
				}
				byeRes, err := bye.NewResponse(sip.ResponseStatusOK)
				if err != nil {
					t.Fatalf("useragent: BYE NewResponse() error = %v, want nil", err)
				}
				peer.respond(t, byeRes)
				if err := <-termErr; err != nil {
					t.Fatalf("useragent: sess.Terminate() error = %v, want nil", err)
				}
				waitChan(t, sess.Done(), "sess.Done()")
			})
		}
	})
}

// peerReq2 is one request datagram read by the UDP peer, kept with its
// source address so the test can answer it by hand.
type peerReq2 struct {
	req *sip.RequestEnvelope
	src netip.AddrPort
}

// guardClose arms ch so both the test body and its cleanup may trigger
// the single close; it returns the trigger.
func guardClose(ch chan struct{}) func() {
	var once sync.Once
	return func() { once.Do(func() { close(ch) }) }
}

func TestIncomingInvite_ProvisionalAfterAcceptReservation_Integration(t *testing.T) {
	t.Parallel()

	invCh := make(chan *useragent.IncomingInvite, 1)
	w := newWireElem(t)
	peer := newRawPeer(t)
	ua, err := useragent.New(useragent.Options{
		AOR:      testAOR(t),
		OnInvite: func(_ context.Context, in *useragent.IncomingInvite) { invCh <- in },
	})
	if err != nil {
		t.Fatalf("useragent.New() error = %v, want nil", err)
	}
	tap := newWireTap(t, w.elm)

	invite := newInviteReq(t, uriFor(w.addr), uriFor(peerAddr(peer)))

	// The claimed ACK never reaches interceptors mounted behind the
	// user agent, so the ingress observer binds first.
	cid, _ := invite.Message().Headers.CallID()
	ackSeen := observeWireRequest(t, w.elm, sip.RequestMethodAck, string(cid))
	if unbind := w.elm.UseComponent(ua); unbind == nil {
		t.Fatal("elm.UseComponent() unbind = nil, want non-nil")
	}
	fx := &wireFixture{wireElement: w, ua: ua, peer: peer}
	var setups atomic.Int32
	fx.ua.BindDialogHandler(func(context.Context, *dialog.Dialog) { setups.Add(1) })
	gate := newHoldGate(sip.ResponseStatusOK)
	gate.intercept(t, fx.elm)
	openSend := guardClose(gate.hold)
	t.Cleanup(openSend)

	sendReq(t, fx.peer, fx.addr, invite)
	in := waitIncoming(t, invCh)
	acceptCh := make(chan acceptResult, 1)
	go func() {
		sess, err := in.Accept(t.Context())
		acceptCh <- acceptResult{sess: sess, err: errors.Wrap(err)}
	}()
	res := readNonTrying(t, fx.peer)
	if res.Message().Status != sip.ResponseStatusOK {
		t.Fatalf("useragent: final status = %v, want 200", res.Message().Status)
	}
	waitChan(t, gate.held, "held accepting send")
	// The staged 200 is already captured; from here only its
	// retransmissions remain lawful.
	mark := len(tap.getOutRess())

	provisionalCh := make(chan [2]error, 1)
	go func() {
		provisionalCh <- [2]error{
			errors.Wrap(in.Ringing(t.Context())),
			errors.Wrap(in.Progress(t.Context())),
		}
	}()
	got := testutil.WaitResult(t, provisionalCh, "provisional results")
	if !errors.Is(got[0], useragent.ErrResponseFinal) || !errors.Is(got[1], useragent.ErrResponseFinal) {
		t.Fatalf("useragent: Ringing()/Progress() errors = %v, want ErrResponseFinal for both", got)
	}

	openSend()
	acc := testutil.WaitResult(t, acceptCh, "Accept result")
	if acc.err != nil || acc.sess == nil {
		t.Fatalf("useragent: Accept() session = %p, error = %v; want non-nil, nil", acc.sess, acc.err)
	}
	if got := setups.Load(); got != 1 {
		t.Fatalf("useragent: dialog setups = %d, want 1", got)
	}
	sendReq(t, fx.peer, fx.addr,
		newDiagReq(t, uriFor(fx.addr), resDialogID(t, invite, res), sip.RequestMethodAck, inviteSeq(t, invite)))
	if err := testutil.WaitResult(t, ackSeen, "ACK ingress"); err != nil {
		t.Fatalf("useragent: ACK ingress error = %v, want nil", err)
	}
	tapDrain(t, tap, mark, sip.ResponseStatusTrying, sip.ResponseStatusOK)
}

func TestIncomingInvite_CancelWinsAgainstAccept_Integration(t *testing.T) {
	t.Parallel()

	var setups atomic.Int32
	var cancels atomic.Int32
	invCh := make(chan *useragent.IncomingInvite, 1)
	fx := newWireFixture(t, useragent.Options{
		OnInvite: func(_ context.Context, in *useragent.IncomingInvite) {
			invCh <- in
		},
	})
	tap := newWireTap(t, fx.elm)
	fx.ua.BindDialogHandler(func(context.Context, *dialog.Dialog) {
		setups.Add(1)
	})

	invite := newInviteReq(t, uriFor(fx.addr), uriFor(peerAddr(fx.peer)), withOffer(t, inviteOffer))
	sendReq(t, fx.peer, fx.addr, invite)
	in := waitIncoming(t, invCh)
	in.OnCancel(func() { cancels.Add(1) })

	// MakeAnswer is parked on a barrier before it can reserve the final.
	entered := make(chan struct{})
	release := make(chan struct{})
	openAnswer := guardClose(release)
	t.Cleanup(openAnswer)
	neg := &spyNegotiator{answer: inviteAnswer, entered: entered, release: release}

	acceptCh := make(chan acceptResult, 1)
	go func() {
		sess, err := in.Accept(t.Context(), useragent.AcceptOptions{Negotiator: neg})
		acceptCh <- acceptResult{sess: sess, err: err}
	}()
	waitChan(t, entered, "MakeAnswer entered")

	// The matching CANCEL wins the exchange: its own 200 and the 487
	// decision go out; no INVITE 2xx may follow.
	cancel, err := sip.NewCancelRequestEnvelope(invite)
	if err != nil {
		t.Fatalf("useragent: sip.NewCancelRequestEnvelope() error = %v, want nil", err)
	}
	sendReq(t, fx.peer, fx.addr, cancel)

	var cancelOK, term487 *sip.ResponseEnvelope
	for cancelOK == nil || term487 == nil {
		res := readNonTrying(t, fx.peer)
		if resCSeqMethod(t, res) == sip.RequestMethodCancel {
			cancelOK = res
		} else {
			term487 = res
		}
	}
	if cancelOK.Message().Status != sip.ResponseStatusOK {
		t.Fatalf("useragent: CANCEL status = %v, want %v",
			cancelOK.Message().Status, sip.ResponseStatusOK)
	}
	if term487.Message().Status != sip.ResponseStatusRequestTerminated {
		t.Fatalf("useragent: INVITE final status = %v, want %v",
			term487.Message().Status, sip.ResponseStatusRequestTerminated)
	}

	openAnswer()
	got := testutil.WaitResult(t, acceptCh, "Accept result")
	if got.err == nil {
		t.Fatal("useragent: Accept() error = nil after lost CANCEL race, want an error")
	}
	if got.sess != nil {
		t.Fatal("useragent: Accept() session = non-nil after lost CANCEL race, want nil")
	}
	if got := cancels.Load(); got != 1 {
		t.Fatalf("useragent: OnCancel notifications = %d, want 1", got)
	}
	if got := setups.Load(); got != 0 {
		t.Fatalf("useragent: dialog setups = %d, want 0", got)
	}

	// From the start: Trying, the INVITE's 487 decision, and 200s that
	// answer the CANCEL — never the INVITE.
	tapDrain(t, tap, 0,
		sip.ResponseStatusTrying,
		sip.ResponseStatusRequestTerminated,
		sip.ResponseStatusOK)
	for _, r := range tap.getOutRess() {
		if !r.Status.Equal(sip.ResponseStatusOK) {
			continue
		}
		if m := resCSeqMethod(t, sip.NewResponseEnvelope(r)); !m.Equal(sip.RequestMethodCancel) {
			t.Fatalf("useragent: outbound 200 CSeq method = %v, want %v", m, sip.RequestMethodCancel)
		}
	}

	// No route exists for the dialog identity the 487 To tag would have
	// formed: an in-dialog probe misses the dialog manager and reaches
	// the stateless fallback.
	probeID := resDialogID(t, invite, term487)
	sendReq(t, fx.peer, fx.addr, newDiagReq(t, uriFor(fx.addr), probeID, "INFO", inviteSeq(t, invite)+1))
	// The INVITE transaction may still replay its committed 487 under
	// Timer G; only the INFO probe answer proves route retirement.
	res := readResExcluding(t, fx.peer, sip.ResponseStatusTrying, sip.ResponseStatusRequestTerminated)
	if res.Message().Status != sip.ResponseStatusServiceUnavailable {
		t.Fatalf("useragent: in-dialog probe status = %v, want %v (no route)",
			res.Message().Status, sip.ResponseStatusServiceUnavailable)
	}
}

func TestIncomingInvite_AcceptReusesPreview_Integration(t *testing.T) {
	t.Parallel()

	t.Run("CommittedPreview", func(t *testing.T) {
		t.Parallel()

		invCh := make(chan *useragent.IncomingInvite, 1)
		fx := newWireFixture(t, useragent.Options{
			OnInvite: func(_ context.Context, in *useragent.IncomingInvite) {
				invCh <- in
			},
		})
		neg := &spyNegotiator{answer: inviteAnswerAlt}

		invite := newInviteReq(t, uriFor(fx.addr), uriFor(peerAddr(fx.peer)), withOffer(t, inviteOffer))
		sendReq(t, fx.peer, fx.addr, invite)
		in := waitIncoming(t, invCh)

		if err := in.Progress(t.Context(), useragent.ProgressOptions{Body: inviteAnswer}); err != nil {
			t.Fatalf("useragent: Progress() error = %v, want nil", err)
		}
		res := readNonTrying(t, fx.peer)
		if res.Message().Status != sip.ResponseStatusSessionProgress {
			t.Fatalf("useragent: provisional status = %v, want %v",
				res.Message().Status, sip.ResponseStatusSessionProgress)
		}
		toTag := resToTag(t, res)

		// A conflicting explicit body fails before the final is reserved.
		if _, err := in.Accept(t.Context(), useragent.AcceptOptions{
			Body:       inviteAnswerAlt,
			Negotiator: neg,
		}); err == nil {
			t.Fatal("useragent: Accept() conflicting body error = nil, want an error")
		}

		// An accepting body omission reuses the committed preview and
		// never calls MakeAnswer.
		sess, err := in.Accept(t.Context(), useragent.AcceptOptions{Negotiator: neg})
		if err != nil {
			t.Fatalf("useragent: Accept() error = %v, want nil", err)
		}
		if sess == nil {
			t.Fatal("useragent: Accept() session = nil, want a session")
		}
		res = readNonTrying(t, fx.peer)
		if res.Message().Status != sip.ResponseStatusOK {
			t.Fatalf("useragent: final status = %v, want %v",
				res.Message().Status, sip.ResponseStatusOK)
		}
		if tag := resToTag(t, res); tag != toTag {
			t.Fatalf("useragent: final To tag = %q, want the preview tag %q", tag, toTag)
		}
		if body := res.Message().Body; !bytes.Equal(body, inviteAnswer.Data) {
			t.Fatalf("useragent: final body = %q, want the committed preview %q",
				body, inviteAnswer.Data)
		}
		if got := neg.answerCalls.Load(); got != 0 {
			t.Fatalf("useragent: MakeAnswer calls = %d, want 0", got)
		}
	})

	t.Run("PreviewRacingSlot", func(t *testing.T) {
		t.Parallel()

		invCh := make(chan *useragent.IncomingInvite, 1)
		fx := newWireFixture(t, useragent.Options{
			OnInvite: func(_ context.Context, in *useragent.IncomingInvite) {
				invCh <- in
			},
		})
		tap := newWireTap(t, fx.elm)

		// Hold the 183 send result inside the outbound interceptor so the
		// provisional still occupies the send slot when Accept races in.
		gate := newHoldGate(sip.ResponseStatusSessionProgress)
		gate.intercept(t, fx.elm)
		release := make(chan struct{})
		openSend := guardClose(release)
		t.Cleanup(openSend)
		go func() {
			<-release
			close(gate.hold)
		}()

		invite := newInviteReq(t, uriFor(fx.addr), uriFor(peerAddr(fx.peer)), withOffer(t, inviteOffer))
		sendReq(t, fx.peer, fx.addr, invite)
		in := waitIncoming(t, invCh)

		// The negotiator would compute a different answer; the committed
		// preview must win.
		neg := &spyNegotiator{answer: inviteAnswerAlt}

		progCh := make(chan error, 1)
		go func() {
			progCh <- in.Progress(t.Context(), useragent.ProgressOptions{Body: inviteAnswer})
		}()

		// The 183 is on the wire while its send result is still held.
		res := readNonTrying(t, fx.peer)
		if res.Message().Status != sip.ResponseStatusSessionProgress {
			t.Fatalf("useragent: provisional status = %v, want %v",
				res.Message().Status, sip.ResponseStatusSessionProgress)
		}
		waitChan(t, gate.held, "held 183 send")
		// The 183 is visibly on the wire and its send result still held;
		// only the final phase may still send.
		mark := len(tap.getOutRess())

		acceptCh := make(chan acceptResult, 1)
		go func() {
			sess, err := in.Accept(t.Context(), useragent.AcceptOptions{Negotiator: neg})
			acceptCh <- acceptResult{sess: sess, err: err}
		}()

		openSend()
		if err := <-progCh; err != nil {
			t.Fatalf("useragent: Progress() error = %v, want nil", err)
		}
		got := testutil.WaitResult(t, acceptCh, "Accept result")
		if got.err != nil {
			t.Fatalf("useragent: Accept() error = %v, want nil", got.err)
		}
		res = readNonTrying(t, fx.peer)
		if res.Message().Status != sip.ResponseStatusOK {
			t.Fatalf("useragent: final status = %v, want %v",
				res.Message().Status, sip.ResponseStatusOK)
		}
		if body := res.Message().Body; !bytes.Equal(body, inviteAnswer.Data) {
			t.Fatalf("useragent: final body = %q, want the committed preview %q",
				body, inviteAnswer.Data)
		}
		// No provisional may reach the peer after the final: only 200
		// retransmissions remain lawful.
		tapDrain(t, tap, mark, sip.ResponseStatusTrying, sip.ResponseStatusOK)
	})
}

func TestIncomingInvite_AcceptSendFailure_Integration(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		early bool
	}{
		{name: "First2xx"},
		{name: "EarlyDialog", early: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			invCh := make(chan *useragent.IncomingInvite, 1)
			fx := newWireFixture(t, useragent.Options{
				OnInvite: func(_ context.Context, in *useragent.IncomingInvite) {
					invCh <- in
				},
			})

			// The staged dialog surfaces through the setup handler so the test
			// can race a Terminate against the held send.
			dlgCh := make(chan *dialog.Dialog, 1)
			var setups, confirmed atomic.Int32
			fx.ua.BindDialogHandler(func(_ context.Context, d *dialog.Dialog) {
				d.BindConfirmedHandler(func(dialog.View) { confirmed.Add(1) })
				setups.Add(1)
				dlgCh <- d
			})

			// Fail the first accepting 200 from inside the send call after a
			// hold that lets a staged Terminate start.
			sendErr := errors.New("stub send failure")
			gate := &sendGate{
				status: sip.ResponseStatusOK,
				held:   make(chan struct{}),
				hold:   make(chan struct{}),
				err:    sendErr,
				fail:   true,
			}
			gate.intercept(t, fx.elm)
			tap := newWireTap(t, fx.elm)
			release := make(chan struct{})
			openSend := guardClose(release)
			t.Cleanup(openSend)
			go func() {
				<-release
				close(gate.hold)
			}()

			invite := newInviteReq(t, uriFor(fx.addr), uriFor(peerAddr(fx.peer)), withOffer(t, inviteOffer))
			sendReq(t, fx.peer, fx.addr, invite)
			in := waitIncoming(t, invCh)

			var d *dialog.Dialog
			if tc.early {
				if err := in.Ringing(t.Context()); err != nil {
					t.Fatalf("useragent: Ringing() error = %v, want nil", err)
				}
				if res := readNonTrying(t, fx.peer); res.Message().Status != sip.ResponseStatusRinging {
					t.Fatalf("useragent: provisional status = %v, want 180", res.Message().Status)
				}
				d = waitDiag(t, dlgCh)
			}

			acceptCh := make(chan acceptResult, 1)
			go func() {
				sess, err := in.Accept(t.Context())
				acceptCh <- acceptResult{sess: sess, err: err}
			}()
			if !tc.early {
				d = waitDiag(t, dlgCh)
			}
			waitChan(t, gate.held, "held accepting send")

			terminated := make(chan struct{})
			d.BindTerminatedHandler(func(dialog.Termination) { close(terminated) })

			// A Terminate admitted while the send is still staged must wait for
			// the commit: no BYE may leave before or after the failure.
			mark := len(tap.getOutRess())
			termCh := make(chan error, 1)
			go func() { termCh <- d.Terminate(t.Context(), nil) }()

			openSend()
			got := testutil.WaitResult(t, acceptCh, "Accept result")
			if !errors.Is(got.err, sendErr) {
				t.Fatalf("useragent: Accept() error = %v, want %v", got.err, sendErr)
			}
			if got.sess != nil {
				t.Fatal("useragent: Accept() session = non-nil on send failure, want nil")
			}
			if err := testutil.WaitResult(t, termCh, "staged Terminate result"); !errors.Is(err, sendErr) {
				t.Fatalf("useragent: staged Terminate() error = %v, want %v", err, sendErr)
			}
			if got := setups.Load(); got != 1 {
				t.Fatalf("useragent: dialog setups = %d, want 1", got)
			}
			// Terminal delivery follows any staged confirmation on the same queue.
			waitChan(t, terminated, "dialog termination delivery")
			if got := confirmed.Load(); got != 0 {
				t.Fatalf("useragent: confirmed deliveries = %d, want 0 after failed send", got)
			}
			// The automatic 100 Trying may still land; the settled
			// Terminate proves no BYE was emitted before or after the
			// failure.
			tapDrain(t, tap, mark, sip.ResponseStatusTrying)

			// The route was retired: an in-dialog probe misses the dialog
			// manager and reaches the stateless fallback.
			sendReq(t, fx.peer, fx.addr, newDiagReq(t, uriFor(fx.addr), d.ID(), "INFO", inviteSeq(t, invite)+1))
			res := readNonTrying(t, fx.peer)
			if res.Message().Status != sip.ResponseStatusServiceUnavailable {
				t.Fatalf("useragent: in-dialog probe status = %v, want %v (no route)",
					res.Message().Status, sip.ResponseStatusServiceUnavailable)
			}
		})
	}
}

func TestIncomingInvite_OfferIn2xx_Integration(t *testing.T) {
	t.Parallel()

	t.Run("LateOfferAnswer", func(t *testing.T) {
		t.Parallel()

		invCh := make(chan *useragent.IncomingInvite, 1)
		w := newWireElem(t)
		peer := newRawPeer(t)
		ua, err := useragent.New(useragent.Options{
			AOR: testAOR(t),
			OnInvite: func(_ context.Context, in *useragent.IncomingInvite) {
				invCh <- in
			},
		})
		if err != nil {
			t.Fatalf("useragent.New() error = %v, want nil", err)
		}
		neg := &spyNegotiator{answers: make(chan onAnswerCall, 4)}

		// An offerless INVITE: the accepting body is the local offer
		// whose answer the matching ACK carries.
		invite := newInviteReq(t, uriFor(w.addr), uriFor(peerAddr(peer)))
		seq := inviteSeq(t, invite)

		// The claimed ACK never reaches interceptors mounted behind the
		// user agent, so the ingress observer binds first.
		cid, _ := invite.Message().Headers.CallID()
		ackSeen := observeWireRequest(t, w.elm, sip.RequestMethodAck, string(cid))
		if unbind := w.elm.UseComponent(ua); unbind == nil {
			t.Fatal("elm.UseComponent() unbind = nil, want non-nil")
		}
		fx := &wireFixture{wireElement: w, peer: peer}
		sendReq(t, fx.peer, fx.addr, invite)
		in := waitIncoming(t, invCh)

		acceptCh := make(chan acceptResult, 1)
		go func() {
			sess, err := in.Accept(t.Context(), useragent.AcceptOptions{
				Body:       inviteOffer,
				Negotiator: neg,
			})
			acceptCh <- acceptResult{sess: sess, err: err}
		}()
		res := readNonTrying(t, fx.peer)
		if res.Message().Status != sip.ResponseStatusOK {
			t.Fatalf("useragent: final status = %v, want %v",
				res.Message().Status, sip.ResponseStatusOK)
		}
		got := testutil.WaitResult(t, acceptCh, "Accept result")
		if got.err != nil {
			t.Fatalf("useragent: Accept() error = %v, want nil", got.err)
		}
		d := got.sess.Dialog()
		id := d.ID()

		// The matching ACK carries the answer; it is consumed once even
		// when the ACK repeats.
		ack := newDiagReq(t, uriFor(fx.addr), id, sip.RequestMethodAck, seq,
			withOffer(t, inviteAnswer))
		sendReq(t, fx.peer, fx.addr, ack)
		if err := testutil.WaitResult(t, ackSeen, "first ACK ingress"); err != nil {
			t.Fatalf("useragent: first ACK ingress error = %v, want nil", err)
		}
		waitChan(t, d.Acknowledged(), "d.Acknowledged()")

		ans := testutil.WaitResult(t, neg.answers, "OnAnswer delivery")
		if ans.id != id {
			t.Fatalf("useragent: OnAnswer dialog ID = %+v, want %+v", ans.id, id)
		}
		if !bytes.Equal(ans.answer.Data, inviteAnswer.Data) {
			t.Fatalf("useragent: OnAnswer body = %q, want %q", ans.answer.Data, inviteAnswer.Data)
		}

		// A repeated ACK must not re-deliver the answer.
		sendReq(t, fx.peer, fx.addr, ack)
		if err := testutil.WaitResult(t, ackSeen, "repeated ACK ingress"); err != nil {
			t.Fatalf("useragent: repeated ACK ingress error = %v, want nil", err)
		}
		select {
		case <-neg.answers:
			t.Fatal("useragent: OnAnswer called twice on repeated ACK, want once")
		default:
		}
	})

	t.Run("InvalidAnswer", func(t *testing.T) {
		t.Parallel()

		invCh := make(chan *useragent.IncomingInvite, 1)
		fx := newWireFixture(t, useragent.Options{
			OnInvite: func(_ context.Context, in *useragent.IncomingInvite) {
				invCh <- in
			},
		})
		neg := &spyNegotiator{onErr: errors.New("rejected answer")}

		invite := newInviteReq(t, uriFor(fx.addr), uriFor(peerAddr(fx.peer)))
		seq := inviteSeq(t, invite)
		sendReq(t, fx.peer, fx.addr, invite)
		in := waitIncoming(t, invCh)

		acceptCh := make(chan acceptResult, 1)
		go func() {
			sess, err := in.Accept(t.Context(), useragent.AcceptOptions{
				Body:       inviteOffer,
				Negotiator: neg,
			})
			acceptCh <- acceptResult{sess: sess, err: err}
		}()
		res := readNonTrying(t, fx.peer)
		if res.Message().Status != sip.ResponseStatusOK {
			t.Fatalf("useragent: final status = %v, want %v",
				res.Message().Status, sip.ResponseStatusOK)
		}
		got := testutil.WaitResult(t, acceptCh, "Accept result")
		if got.err != nil {
			t.Fatalf("useragent: Accept() error = %v, want nil", got.err)
		}
		d := got.sess.Dialog()
		id := d.ID()

		// A rejected late-offer answer starts the bounded local cleanup:
		// the already-open gate lets one BYE out.
		sendReq(t, fx.peer, fx.addr, newDiagReq(t, uriFor(fx.addr), id, sip.RequestMethodAck, seq))
		byeCh := make(chan peerReq2, 1)
		go func() {
			req, src := readReq(t, fx.peer)
			byeCh <- peerReq2{req: req, src: src}
		}()
		gotBye := testutil.WaitResult(t, byeCh, "cleanup BYE")
		if mtd := gotBye.req.Message().Method; mtd != sip.RequestMethodBye {
			t.Fatalf("useragent: cleanup request = %v, want %v", mtd, sip.RequestMethodBye)
		}
		respondUDP(t, fx.peer, gotBye.req.Message(), gotBye.src, sip.ResponseStatusOK)
		waitChan(t, got.sess.Done(), "sess.Done()")
	})
}
