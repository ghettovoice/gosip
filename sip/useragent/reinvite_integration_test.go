package useragent_test

import (
	"bytes"
	"context"
	"net"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/useragent"
)

// reInviteWireTimeout bounds the complete exchange, including initial dialog
// establishment, without changing the SIP transaction timers.
const reInviteWireTimeout = 15 * time.Second

//nolint:paralleltest // real UDP exchanges with default transaction timers flake under -race load
func TestUserAgent_ReInviteHoldResume_Integration(t *testing.T) {
	// Unlike the initial INVITE, in-dialog requests do not ask for rport.
	// Advertise the real listener ports so the UAs can answer each other.
	elmA, addrA := newPortedUDPElem(t, sip.UDPMetadata())
	elmB, addrB := newPortedUDPElem(t, sip.UDPMetadata())
	tapA, tapB := newWireTap(t, elmA), newWireTap(t, elmB)
	ackAtA, ackAtB := observeWireReInviteAcks(t, elmA), observeWireReInviteAcks(t, elmB)

	holdOffer, holdAnswer := reInviteBody("hold offer"), reInviteBody("hold answer")
	resumeOffer, resumeAnswer := reInviteBody("resume offer"), reInviteBody("resume answer")
	onReInviteA, resume := recordWireReInvite(resumeAnswer)
	onReInviteB, hold := recordWireReInvite(holdAnswer)

	var initialInvites, publications atomic.Int32
	accepted := make(chan acceptResult, 1)
	uaA := newInviteUA(t, useragent.Options{
		Contact:    uriFor(addrA),
		OnInvite:   func(context.Context, *useragent.IncomingInvite) { initialInvites.Add(1) },
		OnReInvite: onReInviteA,
	})
	uaB := newInviteUA(t, useragent.Options{
		Contact: uriFor(addrB),
		OnInvite: func(ctx context.Context, in *useragent.IncomingInvite) {
			initialInvites.Add(1)
			sess, err := in.Accept(ctx, useragent.AcceptOptions{Body: inviteAnswer})
			select {
			case accepted <- acceptResult{sess: sess, err: err}:
			default:
			}
		},
		OnReInvite: onReInviteB,
	})
	mountComp(t, elmA, uaA)
	mountComp(t, elmB, uaB)

	ctx, cancel := context.WithTimeout(t.Context(), reInviteWireTimeout)
	t.Cleanup(cancel)

	published := make(chan *useragent.Session, 1)
	op, err := uaA.Invite(sip.ContextWithElement(ctx, elmA), uriFor(addrB), useragent.InviteOptions{
		Offer: inviteOffer,
		OnSession: func(_ context.Context, sess *useragent.Session) {
			publications.Add(1)
			select {
			case published <- sess:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("useragent: Invite() error = %v, want nil", err)
	}
	sessA := firstReInviteSession(ctx, t, op)
	if got := testutil.WaitResult(t, published, "initial OnSession"); got != sessA {
		t.Fatalf("useragent: OnSession = %p, want initial caller session %p", got, sessA)
	}
	result := testutil.WaitResult(t, accepted, "initial Accept")
	if result.err != nil {
		t.Fatalf("useragent: Accept() error = %v, want nil", result.err)
	}
	sessB := result.sess
	dlgA, dlgB := sessA.Dialog(), sessB.Dialog()
	initialA, initialB := dlgA.View(), dlgB.View()
	idA, idB := initialA.ID, initialB.ID
	if idA.CallID == "" || idA.CallID != idB.CallID || idA.LocalTag != idB.RemoteTag || idA.RemoteTag != idB.LocalTag {
		t.Fatalf("useragent: initial dialog IDs are not inverse: caller %+v, callee %+v", idA, idB)
	}
	waitChan(t, dlgB.Acknowledged(), "initial ACK at callee")

	for _, update := range []struct {
		name             string
		sender, receiver *useragent.Session
		tap              *wireTap
		offer, answer    useragent.Body
		handled          <-chan wireReInviteResult
		ack              <-chan wireReInviteAck
		initialSeq       uint
	}{
		{"hold", sessA, sessB, tapA, holdOffer, holdAnswer, hold, ackAtB, initialA.LocalCSeq},
		{"resume", sessB, sessA, tapB, resumeOffer, resumeAnswer, resume, ackAtA, initialB.LocalCSeq},
	} {
		wantSeq := update.initialSeq + 1
		res, err := update.sender.ReInvite(ctx, update.offer)
		if err != nil {
			t.Fatalf("useragent: %s ReInvite() error = %v, want nil", update.name, err)
		}
		assertWireReInviteAnswer(t, res, update.answer)
		assertWireReInviteHandled(t, update.handled, update.receiver, update.offer)

		reqs := update.tap.getReqs()
		inviteIndex := slices.IndexFunc(reqs, func(req *sip.Request) bool {
			return req.Method == sip.RequestMethodInvite && bytes.Equal(req.Body, update.offer.Data)
		})
		if inviteIndex < 0 {
			t.Fatalf("useragent: no outbound %s re-INVITE", update.name)
		}
		invite := reqs[inviteIndex]
		if seq, method := reqCSeq(t, invite); seq != wantSeq || method != sip.RequestMethodInvite {
			t.Fatalf("useragent: %s CSeq = %d %s, want %d INVITE", update.name, seq, method, wantSeq)
		}
		if got := reqCallID(t, invite); got != idA.CallID {
			t.Errorf("useragent: %s Call-ID = %q, want original %q", update.name, got, idA.CallID)
		}
		// ReInvite returns after sending the ACK, not after the receiver
		// processes it. The receiving UA cannot originate an update until then.
		waitWireReInviteAck(ctx, t, update.ack, idA.CallID, wantSeq)
	}

	if got := sessA.Dialog(); got != dlgA || dlgA.ID() != idA {
		t.Errorf("useragent: caller dialog = %p, want original %p with ID %+v", got, dlgA, idA)
	}
	if got := sessB.Dialog(); got != dlgB || dlgB.ID() != idB {
		t.Errorf("useragent: callee dialog = %p, want original %p with ID %+v", got, dlgB, idB)
	}
	if got := op.Sessions(); len(got) != 1 || got[0] != sessA {
		t.Errorf("useragent: op.Sessions() = %v, want only the initial session %p", got, sessA)
	}
	if got := publications.Load(); got != 1 {
		t.Errorf("useragent: OnSession calls = %d, want 1", got)
	}
	if got := initialInvites.Load(); got != 1 {
		t.Errorf("useragent: OnInvite calls = %d, want 1", got)
	}

	if err := sessA.Terminate(ctx, nil); err != nil {
		t.Fatalf("useragent: Terminate() error = %v, want nil", err)
	}
	waitChan(t, sessA.Done(), "caller Done after BYE")
	waitChan(t, sessB.Done(), "callee Done after BYE")
	if findTapReq(tapA.getReqs(), sip.RequestMethodBye) == nil {
		t.Error("useragent: Terminate() sent no BYE")
	}
}

//nolint:paralleltest // real UDP exchanges with default transaction timers flake under -race load
func TestUserAgent_ReInviteContactRefresh_Integration(t *testing.T) {
	w := newWireElem(t)
	oldPeer, newPeer := newRawPeer(t), newRawPeer(t)
	oldURI, newURI := uriFor(msgPeerAddr(t, oldPeer)), uriFor(msgPeerAddr(t, newPeer))
	localURI := uriFor(w.addr)
	outOffer, outAnswer := reInviteBody("outbound offer"), reInviteBody("outbound answer")
	inOffer, inAnswer := reInviteBody("inbound offer"), reInviteBody("inbound answer")
	onReInvite, handled := recordWireReInvite(inAnswer)
	ackAtUA := observeWireReInviteAcks(t, w.elm)
	ua := newInviteUA(t, useragent.Options{Contact: localURI, OnReInvite: onReInvite})
	mountComp(t, w.elm, ua)

	ctx, cancel := context.WithTimeout(t.Context(), reInviteWireTimeout)
	t.Cleanup(cancel)

	op, err := ua.Invite(sip.ContextWithElement(ctx, w.elm), oldURI, useragent.InviteOptions{Offer: inviteOffer})
	if err != nil {
		t.Fatalf("useragent: Invite() error = %v, want nil", err)
	}
	initialInvite, src := readReq(t, oldPeer)
	if initialInvite.Method() != sip.RequestMethodInvite {
		t.Fatalf("useragent: old peer received %s, want initial INVITE", initialInvite.Method())
	}
	sendPeerRes(t, oldPeer, src, wireReInviteOK(t, initialInvite, inviteAnswer, oldURI, nil))
	callID := reqCallID(t, initialInvite.Message())
	readWireReInviteAck(ctx, t, oldPeer, initialInvite.Message(), true)
	sess := firstReInviteSession(ctx, t, op)
	dlg := sess.Dialog()
	initial := dlg.View()

	updated := make(chan wireResponseResult, 1)
	go func() {
		res, err := sess.ReInvite(ctx, outOffer)
		updated <- wireResponseResult{res: res, err: err}
	}()
	update, src := readReq(t, oldPeer)
	if update.Method() != sip.RequestMethodInvite || !update.URI().Equal(oldURI) {
		t.Fatalf("useragent: old peer received %s %s, want re-INVITE to %s", update.Method(), update.Message().URI, oldURI)
	}
	if got := reqCallID(t, update.Message()); got != callID {
		t.Fatalf("useragent: outbound re-INVITE Call-ID = %q, want original %q", got, callID)
	}
	// A re-INVITE can replace the target, not establish a new route set.
	conflictingRoute := header.RecordRoute{{URI: oldURI}}
	sendPeerRes(t, oldPeer, src, wireReInviteOK(t, update, outAnswer, newURI, conflictingRoute))

	// The new peer never received this INVITE, so it must see the ACK first.
	ack := readWireReInviteAck(ctx, t, newPeer, update.Message(), false)
	if got := ack.URI; got == nil || !got.Equal(newURI) {
		t.Errorf("useragent: ACK Request-URI = %s, want %s", got, newURI)
	}
	out := testutil.WaitResult(t, updated, "outbound ReInvite result")
	if out.err != nil {
		t.Fatalf("useragent: ReInvite() error = %v, want nil", out.err)
	}
	assertWireReInviteAnswer(t, out.res, outAnswer)
	if diff := cmp.Diff(initial.RouteSet, dlg.View().RouteSet); diff != "" {
		t.Errorf("useragent: route set changed after re-INVITE (-want +got):\n%s", diff)
	}
	exchangeWireReInviteInfo(ctx, t, sess, newPeer, newURI)

	// The peer is now the UAC. Use the established party URIs with the
	// remote tag in From and the local tag in To, and a fresh Via per request.
	peerSeq := initial.RemoteCSeq + 1
	peerReq := func(method sip.RequestMethod) *sip.RequestEnvelope {
		req, err := sip.NewRequest(method, localURI, initial.Remote.URI, initial.Local.URI, sip.RequestOptions{
			CallID:    initial.ID.CallID,
			LocalTag:  initial.ID.RemoteTag,
			RemoteTag: initial.ID.LocalTag,
			SeqNum:    peerSeq,
			RPort:     true,
		})
		if err != nil {
			t.Fatalf("useragent: build peer %s: %v", method, err)
		}
		sip.EnsureRequestVia(req, sip.UDPMetadata().Proto, newURI.Addr)
		return sip.NewRequestEnvelope(req)
	}
	invite := peerReq(sip.RequestMethodInvite)
	invite.WithMessage(withHeader(header.Contact{{URI: oldURI}})).WithMessage(withOffer(t, inOffer))
	sendReq(t, newPeer, w.addr, invite)
	answer := readNonTrying(t, newPeer)
	assertWireReInviteAnswer(t, answer, inAnswer)
	if seq, ok := answer.Headers().CSeq(); !ok || seq.SeqNum != peerSeq || seq.Method != sip.RequestMethodInvite {
		t.Fatalf("useragent: inbound re-INVITE response CSeq = %v, want %d INVITE", seq, peerSeq)
	}
	assertWireReInviteHandled(t, handled, sess, inOffer)
	sendReq(t, newPeer, w.addr, peerReq(sip.RequestMethodAck))
	waitWireReInviteAck(ctx, t, ackAtUA, callID, peerSeq)
	exchangeWireReInviteInfo(ctx, t, sess, oldPeer, oldURI)
}

type wireReInviteResult struct {
	session *useragent.Session
	offer   useragent.Body
	err     error
}

type wireResponseResult struct {
	res *sip.ResponseEnvelope
	err error
}

func reInviteBody(data string) useragent.Body {
	return useragent.Body{Data: []byte(data), ContentType: "application/octet-stream"}
}

func recordWireReInvite(answer useragent.Body) (func(context.Context, *useragent.IncomingReInvite), <-chan wireReInviteResult) {
	handled := make(chan wireReInviteResult, 1)
	return func(ctx context.Context, in *useragent.IncomingReInvite) {
		result := wireReInviteResult{session: in.Session(), offer: in.Offer()}
		result.err = in.Accept(ctx, answer)
		select {
		case handled <- result:
		default:
		}
	}, handled
}

func firstReInviteSession(ctx context.Context, tb testing.TB, op *useragent.InviteOperation) *useragent.Session {
	tb.Helper()
	sess, err := op.First(ctx)
	if err != nil {
		tb.Fatalf("useragent: op.First() error = %v, want nil", err)
	}
	return sess
}

func assertWireReInviteHandled(tb testing.TB, results <-chan wireReInviteResult, sess *useragent.Session, offer useragent.Body) {
	tb.Helper()
	got := testutil.WaitResult(tb, results, "OnReInvite handler")
	if got.err != nil {
		tb.Fatalf("useragent: IncomingReInvite.Accept() error = %v, want nil", got.err)
	}
	if got.session != sess {
		tb.Errorf("useragent: IncomingReInvite.Session() = %p, want original session %p", got.session, sess)
	}
	if diff := cmp.Diff(offer, got.offer); diff != "" {
		tb.Errorf("useragent: IncomingReInvite.Offer() mismatch (-want +got):\n%s", diff)
	}
}

func assertWireReInviteAnswer(tb testing.TB, res *sip.ResponseEnvelope, answer useragent.Body) {
	tb.Helper()
	if res == nil {
		tb.Fatal("useragent: re-INVITE response = nil, want 200 OK")
	}
	if got := res.Status(); got != sip.ResponseStatusOK {
		tb.Fatalf("useragent: re-INVITE response status = %v, want 200 OK", got)
	}
	ct, _ := res.Headers().ContentType()
	if !bytes.Equal(res.Message().Body, answer.Data) || ct == nil || ct.RenderValue() != answer.ContentType {
		tb.Errorf("useragent: re-INVITE answer = %q (%v), want %q (%s)",
			res.Message().Body, ct, answer.Data, answer.ContentType)
	}
}

// readWireReInviteAck allows only retransmissions of the captured INVITE to
// precede its ACK, and only at the peer that received that INVITE.
func readWireReInviteAck(
	ctx context.Context, tb testing.TB, peer *net.UDPConn, invite *sip.Request, allowRetransmissions bool,
) *sip.Request {
	tb.Helper()

	if invite == nil || invite.Method != sip.RequestMethodInvite {
		tb.Fatalf("useragent: captured request = %v, want INVITE", invite)
	}
	callID := reqCallID(tb, invite)
	wantSeq, method := reqCSeq(tb, invite)
	if method != sip.RequestMethodInvite {
		tb.Fatalf("useragent: INVITE CSeq method = %s, want INVITE", method)
	}
	var branch string
	if allowRetransmissions {
		branch = wireViaBranch(invite)
		if branch == "" {
			tb.Fatal("useragent: captured INVITE has no Via branch")
		}
	}

	deadline := time.Now().Add(wireReadTimeout)
	if testDeadline, ok := ctx.Deadline(); ok && testDeadline.Before(deadline) {
		deadline = testDeadline
	}
	if err := peer.SetReadDeadline(deadline); err != nil {
		tb.Fatalf("useragent: set ACK read deadline: %v", err)
	}
	buf := make([]byte, 64*1024)
	for {
		n, _, err := peer.ReadFromUDP(buf)
		if err != nil {
			tb.Fatalf("useragent: read ACK %q/%d: %v", callID, wantSeq, err)
		}
		msg, err := sip.ParseMessage(buf[:n])
		if err != nil {
			tb.Fatalf("useragent: parse datagram while waiting for ACK: %v", err)
		}
		req, ok := msg.(*sip.Request)
		if !ok || req == nil {
			tb.Fatalf("useragent: received %T, want ACK request", msg)
		}
		if branch != "" && req.Method == sip.RequestMethodInvite {
			seq, method := reqCSeq(tb, req)
			if seq == wantSeq && method == sip.RequestMethodInvite &&
				reqCallID(tb, req) == callID && wireViaBranch(req) == branch {
				continue
			}
		}
		assertWireReInviteAck(tb, req, callID, wantSeq)
		return req
	}
}

func wireViaBranch(req *sip.Request) string {
	via, ok := req.Headers.FirstVia()
	if !ok || via == nil {
		return ""
	}
	branch, _ := via.Branch()
	return branch
}

func assertWireReInviteAck(tb testing.TB, req *sip.Request, callID string, wantSeq uint) {
	tb.Helper()
	if req == nil || req.Method != sip.RequestMethodAck {
		tb.Fatalf("useragent: received %v, want ACK", req)
	}
	if seq, method := reqCSeq(tb, req); seq != wantSeq || method != sip.RequestMethodAck {
		tb.Fatalf("useragent: ACK CSeq = %d %s, want %d ACK", seq, method, wantSeq)
	}
	if got := reqCallID(tb, req); got != callID {
		tb.Fatalf("useragent: ACK Call-ID = %q, want %q", got, callID)
	}
	if len(req.Body) != 0 {
		tb.Errorf("useragent: ACK body = %q, want empty", req.Body)
	}
}

type wireReInviteAck struct {
	callID  string
	seq     uint
	bodyLen int
	err     error
}

// Like observeWireRequest, bind ahead of the claiming UA. The Call-ID is
// not known at bind time, and the CSeq distinguishes initial ACKs from updates.
func observeWireReInviteAcks(tb testing.TB, elm *sip.Element) <-chan wireReInviteAck {
	tb.Helper()
	acks := make(chan wireReInviteAck, 8)
	for tp := range elm.AllTransports() {
		tb.Cleanup(tp.UseInboundRequestInterceptor(sip.InboundRequestInterceptorFunc(func(
			ctx context.Context, next sip.RequestReceiver, req *sip.RequestEnvelope,
		) error {
			if req.Method() != sip.RequestMethodAck {
				return errors.Wrap(next.RecvRequest(ctx, req))
			}
			callID, _ := req.Headers().CallID()
			seq, _ := req.Headers().CSeq()
			ack := wireReInviteAck{callID: string(callID), seq: seq.SeqNum, bodyLen: len(req.Message().Body)}
			ack.err = errors.Wrap(next.RecvRequest(ctx, req))
			select {
			case acks <- ack:
			default:
			}
			return ack.err
		})))
	}
	return acks
}

func waitWireReInviteAck(ctx context.Context, tb testing.TB, acks <-chan wireReInviteAck, callID string, seq uint) {
	tb.Helper()
	for {
		select {
		case <-ctx.Done():
			tb.Fatalf("useragent: waiting for dispatch of ACK %s/%d: %v", callID, seq, ctx.Err())
		case ack := <-acks:
			if ack.callID == callID && ack.seq == seq {
				if ack.err != nil {
					tb.Fatalf("useragent: ACK %s/%d dispatch error = %v, want nil", callID, seq, ack.err)
				}
				if ack.bodyLen != 0 {
					tb.Errorf("useragent: ACK %s/%d body length = %d, want 0", callID, seq, ack.bodyLen)
				}
				return
			}
		}
	}
}

func wireReInviteOK(tb testing.TB, req *sip.RequestEnvelope, answer useragent.Body, contact *sip.URI, routes header.RecordRoute) *sip.ResponseEnvelope {
	tb.Helper()
	ct, err := sip.ParseHeader("Content-Type: " + answer.ContentType)
	if err != nil {
		tb.Fatalf("useragent: parse answer Content-Type: %v", err)
	}
	headers := make(sip.Headers).Set(header.Contact{{URI: contact}}).Set(ct).Set(header.ContentLength(len(answer.Data)))
	if len(routes) != 0 {
		headers.Set(routes)
	}
	res, err := req.NewResponse(sip.ResponseStatusOK, sip.ResponseOptions{Headers: headers, Body: answer.Data})
	if err != nil {
		tb.Fatalf("useragent: build peer 200 OK: %v", err)
	}
	return res
}

func exchangeWireReInviteInfo(ctx context.Context, tb testing.TB, sess *useragent.Session, peer *net.UDPConn, target *sip.URI) {
	tb.Helper()
	done := make(chan wireResponseResult, 1)
	go func() {
		res, err := sess.Request(ctx, sip.RequestMethodInfo)
		done <- wireResponseResult{res: res, err: err}
	}()
	req, src := readReq(tb, peer)
	if req.Method() != sip.RequestMethodInfo || !req.URI().Equal(target) {
		tb.Fatalf("useragent: peer received %s %s, want INFO to %s", req.Method(), req.Message().URI, target)
	}
	replyPeerRes(tb, peer, req, src, sip.ResponseStatusOK)
	got := testutil.WaitResult(tb, done, "managed INFO result")
	if got.err != nil {
		tb.Fatalf("useragent: Session.Request(INFO) error = %v, want nil", got.err)
	}
	if got.res == nil || got.res.Status() != sip.ResponseStatusOK {
		tb.Fatalf("useragent: Session.Request(INFO) response = %v, want 200 OK", got.res)
	}
}
