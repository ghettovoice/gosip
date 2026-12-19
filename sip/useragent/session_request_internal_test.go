package useragent

import (
	"bytes"
	"context"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/internal/siptest"
)

// sessReqRes is the outcome of one Session.Request call under test.
type sessReqRes struct {
	res *sip.ResponseEnvelope
	err error
}

// sessRouteURI renders addr as a loose-routing SIP URI hop for the
// fixture route set.
func sessRouteURI(addr netip.AddrPort, user string) *sip.URI {
	return &sip.URI{
		User:   sip.MakeUserInfo(user),
		Addr:   sip.MakeHostPortAddr(addr.Addr().String(), addr.Port()),
		Params: make(header.Values).Set("lr", ""),
	}
}

// newRoutedBoundSess builds a confirmed caller-side session like
// newBoundSession, but the establishing 2xx also carries one loose
// Record-Route hop resolving back to the peer, so managed sends leave a
// Route field while still reaching the peer's socket.
func newRoutedBoundSess(
	tb testing.TB,
	ua *UserAgent,
	elm *sip.Element,
	peerAddr netip.AddrPort,
	callID string,
	timing sip.TimingConfig,
) (*Session, *dialog.Dialog) {
	tb.Helper()

	inv := sessInvite(tb, callID)
	inv.Headers.Set(header.Contact{{URI: sessPeerURI(peerAddr, "alice")}})
	res := sessInviteRes(tb, inv, sip.ResponseStatusOK)
	res.Headers.Set(header.Contact{{URI: sessPeerURI(peerAddr, "bob")}})
	res.Headers.Set(header.RecordRoute{{URI: sessRouteURI(peerAddr, "edge")}})
	dlg, err := dialog.NewUAC(elm, inv, res)
	if err != nil {
		tb.Fatalf("dialog.NewUAC() error = %v, want nil", err)
	}

	branch := newSessBranch(dlg, elm)
	if err := ua.registerBranch(tb.Context(), branch, false); err != nil {
		tb.Fatalf("UserAgent.registerBranch() error = %v, want nil", err)
	}

	sess := newSess(branch, timing)
	if sess.Dialog() != dlg {
		tb.Fatalf("newSess() attached dialog = %v, want the branch dialog", sess.Dialog())
	}
	return sess, dlg
}

func TestSession_CustomRequest(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newInviteMemFixture(t, Options{})
		ua, elmA := fx.ua, fx.elm

		const callID = "call-custom@example.test"
		sess, dlg := newRoutedBoundSess(t, ua, elmA, memPeerAddr, callID, sessTiming)
		id := dlg.ID()

		// Reserved methods — in any case — are rejected eagerly, before a
		// sequence number can be consumed.
		for _, mtd := range []sip.RequestMethod{
			sip.RequestMethodAck,
			sip.RequestMethodCancel,
			sip.RequestMethodBye,
			sip.RequestMethodInvite,
			sip.RequestMethodUpdate,
			"bye",
			"ack",
		} {
			if _, err := sess.Request(t.Context(), mtd); !errors.Is(err, dialog.ErrUnsupportedMethod) {
				t.Fatalf("Session.Request(%q) error = %v, want %v", mtd, err, dialog.ErrUnsupportedMethod)
			}
		}
		if got := dlg.Snapshot().LocalCSeq; got != sessInviteSeq {
			t.Fatalf("dialog.Dialog.Snapshot().LocalCSeq after reserved sends = %d, want %d", got, sessInviteSeq)
		}

		// Hold the first managed transport send inside the send hook:
		// the memory transport parks the INFO's first wire send until
		// released — the hook replaces outbound interceptor work the
		// fake transport does not run.
		releaseSend := make(chan struct{})
		sendEntered := make(chan struct{})
		var sendHold sync.Once
		capture := fx.tp.send
		fx.tp.send = func(ctx context.Context, req *sip.RequestEnvelope) error {
			if req.Method().Equal(sip.RequestMethodInfo) {
				sendHold.Do(func() { close(sendEntered) })
				select {
				case <-releaseSend:
				case <-ctx.Done():
					return errors.Wrap(ctx.Err())
				}
			}
			return capture(ctx, req)
		}

		infoDone := make(chan sessReqRes, 1)
		go func() {
			res, err := sess.Request(t.Context(), sip.RequestMethodInfo, dialog.RequestOptions{
				Body:        []byte("session-info"),
				ContentType: &header.ContentType{Type: "application", Subtype: "x-session"},
			})
			infoDone <- sessReqRes{res: res, err: err}
		}()
		waitOpChan(t, sendEntered, "held INFO send")

		// The manager-driven BYE races the held send on the shared
		// first-send gate: it must not wait for the custom request's
		// final response, and capture order proves increasing CSeq
		// numbers in first-send order.
		shutDone := make(chan error, 1)
		go func() { shutDone <- ua.dlgMng.Shutdown(t.Context()) }()
		close(releaseSend)

		infoSend := fx.next(t, sip.RequestMethodInfo, id.RemoteTag)
		info := infoSend.env.Message()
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
		wantTarget := sessPeerURI(memPeerAddr, "bob")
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
		if cseq == nil || cseq.SeqNum != sessInviteSeq+1 || cseq.Method != sip.RequestMethodInfo {
			t.Fatalf("INFO CSeq = %v, want %d INFO", cseq, sessInviteSeq+1)
		}
		if body := info.Body; !bytes.Equal(body, []byte("session-info")) {
			t.Fatalf("INFO body = %q, want %q", body, "session-info")
		}

		// The shared BYE follows the released send with the next local
		// CSeq.
		byeSend := fx.next(t, sip.RequestMethodBye, id.RemoteTag)
		byeReq := byeSend.env.Message()
		byeCSeq, _ := byeReq.Headers.CSeq()
		if byeCSeq == nil || byeCSeq.SeqNum != sessInviteSeq+2 || byeCSeq.Method != sip.RequestMethodBye {
			t.Fatalf("BYE CSeq = %v, want %d BYE (increasing in first-send order)", byeCSeq, sessInviteSeq+2)
		}

		// While the close exchange is in flight, a further managed send
		// fails without consuming a sequence number.
		if _, err := sess.Request(t.Context(), sip.RequestMethodInfo); !errors.Is(err, dialog.ErrInvalidState) {
			t.Fatalf("Session.Request() during close error = %v, want %v", err, dialog.ErrInvalidState)
		}
		if got := dlg.Snapshot().LocalCSeq; got != sessInviteSeq+2 {
			t.Fatalf("dialog.Dialog.Snapshot().LocalCSeq after closing rejection = %d, want %d (no allocation)", got, sessInviteSeq+2)
		}

		// The already admitted custom request still settles on its own
		// response.
		feed(t, infoSend, resOK(t, infoSend))
		out := testutil.WaitResult(t, infoDone, "custom INFO result")
		if out.err != nil {
			t.Fatalf("Session.Request(INFO) error = %v, want nil", out.err)
		}
		if out.res == nil || out.res.Status() != sip.ResponseStatusOK {
			t.Fatalf("Session.Request(INFO) status = %v, want %v", out.res, sip.ResponseStatusOK)
		}

		// Answering the BYE commits the close; a terminated session
		// rejects new managed sends entirely.
		feed(t, byeSend, resOK(t, byeSend))
		if err := testutil.WaitResult(t, shutDone, "manager Shutdown"); err != nil {
			t.Fatalf("manager Shutdown() error = %v, want nil", err)
		}
		testutil.WaitClosed(t, sess.Done(), "sess.Done()")
		if _, err := sess.Request(t.Context(), sip.RequestMethodInfo); !errors.Is(err, dialog.ErrTerminated) {
			t.Fatalf("Session.Request() after termination error = %v, want %v", err, dialog.ErrTerminated)
		}
		if got := dlg.Snapshot().LocalCSeq; got != sessInviteSeq+2 {
			t.Fatalf("dialog.Dialog.Snapshot().LocalCSeq after terminated rejection = %d, want %d (no allocation)", got, sessInviteSeq+2)
		}

		// No request may leave after the settled exchanges.
		synctest.Wait()
		fx.quiet(t, "after managed close")
	})
}

func TestSession_MethodFallback_Integration(t *testing.T) {
	t.Parallel()

	ua := newSessUA(t)
	elmA, addrA := siptest.NewLoopbackUDPElement(t, sip.UDPMetadata())
	if unbind := elmA.UseComponent(endpointAdapter{ua: ua}); unbind == nil {
		t.Fatal("sip.Element.UseComponent() unbind = nil, want non-nil")
	}
	// The sink mounted behind the agent records anything the managed
	// route lets through: a claimed in-dialog request is answered by the
	// dialog itself, never proxied downstream or handed to an
	// application responder.
	sink := &sessSink{}
	sink.mount(elmA)
	peer := newSessPeer(t)

	const callID = "call-fallback@example.test"
	sess, dlg := newBoundSess(t, ua, elmA, peer, callID, sessTiming)
	id := dlg.ID()

	// Lifecycle observers installed: subscriptions observe events, they
	// never become the inbound request responder.
	confCh := make(chan dialog.Snapshot, 1)
	termCh := make(chan dialog.Termination, 1)
	dlg.BindEventHandler(dialog.EventHandlerFunc(func(ev dialog.Event) {
		switch ev := ev.(type) {
		case dialog.ConfirmedEvent:
			confCh <- ev.Snapshot
		case dialog.TerminatedEvent:
			termCh <- ev.Termination
		}
	}))

	// A known but unsupported in-dialog method is answered 405 with the
	// dialog's Allow advertisement.
	peer.send(t, sessDiagReq(t, id, sip.RequestMethodInfo, sessInviteSeq+1), addrA)
	res := peer.readRes(t, callID)
	if res.Status != sip.ResponseStatusMethodNotAllowed {
		t.Fatalf("INFO response status = %v, want %v", res.Status, sip.ResponseStatusMethodNotAllowed)
	}
	var allow header.Allow
	for _, h := range res.Headers.Get("Allow") {
		if a, ok := h.(header.Allow); ok {
			allow = append(allow, a...)
		}
	}
	if !slices.Contains(allow, sip.RequestMethodBye) {
		t.Fatalf("405 Allow header = %v, want BYE advertised", allow)
	}

	// An unrecognized method is answered 501.
	peer.send(t, sessDiagReq(t, id, "X-WIDGET", sessInviteSeq+2), addrA)
	if res = peer.readRes(t, callID); res.Status != sip.ResponseStatusNotImplemented {
		t.Fatalf("X-WIDGET response status = %v, want %v", res.Status, sip.ResponseStatusNotImplemented)
	}

	if mtds := sink.methods(); len(mtds) != 0 {
		t.Fatalf("owned in-dialog requests reached the downstream chain: %v, want none", mtds)
	}

	// Neither fallback touched the dialog's send state: the route stays
	// live and no local sequence number was consumed.
	if v := dlg.Snapshot(); v.State != dialog.StateConfirmed {
		t.Fatalf("dialog state after fallbacks = %v, want %v", v.State, dialog.StateConfirmed)
	}
	if got := dlg.Snapshot().LocalCSeq; got != sessInviteSeq {
		t.Fatalf("dialog.Dialog.Snapshot().LocalCSeq after fallbacks = %d, want %d", got, sessInviteSeq)
	}
	if v := testutil.WaitResult(t, confCh, "confirmation replay"); v.State != dialog.StateConfirmed {
		t.Fatalf("confirmation snapshot state = %v, want %v", v.State, dialog.StateConfirmed)
	}

	// A remote BYE still ends the session through the shared path.
	peer.send(t, sessDiagReq(t, id, sip.RequestMethodBye, sessInviteSeq+3), addrA)
	if res = peer.readRes(t, callID); res.Status != sip.ResponseStatusOK {
		t.Fatalf("BYE response status = %v, want %v", res.Status, sip.ResponseStatusOK)
	}
	testutil.WaitClosed(t, sess.Done(), "sess.Done()")
	if term := testutil.WaitResult(t, termCh, "termination event"); term.Reason != dialog.TerminationReasonRemoteBye {
		t.Fatalf("termination reason = %v, want %v", term.Reason, dialog.TerminationReasonRemoteBye)
	}
}
