package useragent_test

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/testutil/siptest"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/useragent"
)

// drainTiming shrinks every timer the drain's INVITE work derives from T1 —
// most importantly Timer M, the response-observation window an accepted
// outgoing INVITE keeps open — while TimeD lets the canceled leg's
// completed transaction close quickly.
var drainTiming = sip.TimingConfig{
	T1:    30 * time.Millisecond,
	T4:    50 * time.Millisecond,
	TimeD: 150 * time.Millisecond,
}

// newStandaloneDiag registers a standalone confirmed UAC dialog under
// mng from a fabricated INVITE + 200 pair: the dialog is foreign to the
// user agent, so the tests prove the agent's drain leaves its route, its
// manager, and the shared element usable.
func newStandaloneDiag(tb testing.TB, elm *sip.Element, mng *dialog.Manager, elmAddr, peerAddr netip.AddrPort) *dialog.Dialog {
	tb.Helper()

	inv := newInviteReq(tb, uriFor(peerAddr), uriFor(elmAddr))
	res, err := inv.Message().NewResponse(sip.ResponseStatusOK, sip.ResponseOptions{
		LocalTag: "sd-tag",
		Headers:  make(sip.Headers).Set(header.Contact{{URI: uriFor(peerAddr)}}),
	})
	if err != nil {
		tb.Fatalf("useragent: INVITE NewResponse(200) error = %v, want nil", err)
	}
	dlg, err := dialog.NewUAC(elm, inv.Message(), res)
	if err != nil {
		tb.Fatalf("useragent: dialog.NewUAC() error = %v, want nil", err)
	}
	if err := mng.RegisterDialog(dlg); err != nil {
		tb.Fatalf("useragent: mng.RegisterDialog() error = %v, want nil", err)
	}
	return dlg
}

// newInDiagBye builds an in-dialog BYE the raw peer sends to the
// element: the dialog-ID headers match id while CSeq advances the remote
// sequence, so every probe lands on its own server transaction.
func newInDiagBye(tb testing.TB, ruri *sip.URI, id dialog.ID, seq uint) *sip.RequestEnvelope {
	tb.Helper()

	caller := &sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("voip.test")}
	callee := &sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("voip.test")}
	req, err := sip.NewRequest(sip.RequestMethodBye, ruri, caller, callee, sip.RequestOptions{
		CallID:    id.CallID,
		LocalTag:  id.RemoteTag,
		RemoteTag: id.LocalTag,
		SeqNum:    seq,
		RPort:     true,
	})
	if err != nil {
		tb.Fatalf("useragent: sip.NewRequest(BYE in-dialog) error = %v, want nil", err)
	}
	req.Headers.Set(header.Contact{{URI: caller}})
	return sip.NewRequestEnvelope(req)
}

// resCSeqIsBye reports whether res answers a BYE request.
func resCSeqIsBye(res *sip.Response) bool {
	cseq, ok := res.Headers.CSeq()
	return ok && cseq != nil && cseq.Method.Equal(sip.RequestMethodBye)
}

// readResMatching reads wire datagrams until a response satisfying match
// arrives; request datagrams — in-flight BYE or INVITE retransmissions —
// and non-matching responses are skipped.
func readResMatching(tb testing.TB, pc net.PacketConn, name string, match func(*sip.Response) bool) {
	tb.Helper()

	deadline := time.Now().Add(inviteWireTimeout)
	for time.Now().Before(deadline) {
		if err := pc.SetReadDeadline(deadline); err != nil {
			tb.Fatalf("useragent: set read deadline: %v", err)
		}
		buf := make([]byte, 64*1024)
		num, _, err := pc.ReadFrom(buf)
		if err != nil {
			break
		}
		msg, err := sip.ParseMessage(buf[:num])
		if err != nil {
			continue
		}
		if res, ok := msg.(*sip.Response); ok && match(res) {
			return
		}
	}
	tb.Fatalf("useragent: no %s within %s", name, inviteWireTimeout)
}

// capsOnlyProvider is a component stub advertising nothing: a non-nil
// unbind proves the borrowed element still accepts components after the
// user agent sealed.
type capsOnlyProvider struct{}

func (capsOnlyProvider) Capabilities() sip.ElementCapabilities {
	return sip.ElementCapabilities{}
}

// assertNoCancelOrBye fails when a CANCEL or BYE datagram appears during
// the window — the forced seal must never drive a new cancel or close
// exchange. INVITE retransmissions and a cached-ACK replay stay lawful.
func assertNoCancelOrBye(tb testing.TB, peer *scriptPeer, window time.Duration) {
	tb.Helper()

	timer := time.NewTimer(window)
	defer timer.Stop()

	for {
		select {
		case wr := <-peer.reqs:
			m := wr.env.Message().Method
			if m.Equal(sip.RequestMethodCancel) || m.Equal(sip.RequestMethodBye) {
				tb.Fatalf("useragent: %s datagram appeared after the forced seal", m)
			}
		case <-timer.C:
			return
		}
	}
}

func TestUserAgent_InviteForcedClose(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	elm, elmAddr := siptest.NewLoopbackUDPElement(t, sip.UDPMetadata())
	closeFromCb := make(chan error, 1)
	gotIn := make(chan *useragent.IncomingInvite, 1)
	var ua *useragent.UserAgent
	ua = newInviteUA(t, useragent.Options{
		OnInvite: func(_ context.Context, in *useragent.IncomingInvite) {
			gotIn <- in
			// Sealing from inside a callback the drain counts must
			// return without waiting on the callback's own exit.
			closeFromCb <- ua.Close()
		},
	})
	t.Cleanup(elm.UseComponent(ua))

	sepMng := &dialog.Manager{}
	t.Cleanup(elm.UseComponent(sepMng))
	wirePeer := newRawPeer(t)
	sd := newStandaloneDiag(t, elm, sepMng, elmAddr, peerAddr(wirePeer))

	setups := make(chan *dialog.Dialog, 8)
	t.Cleanup(ua.BindDialogHandler(func(_ context.Context, d *dialog.Dialog) { setups <- d }))

	// An established session and a pending outbound INVITE, published
	// and admitted before the seal.
	peer1 := newScriptPeer(t)
	op1, err := ua.Invite(sip.ContextWithElement(ctx, elm), uriFor(peer1.addr()),
		useragent.InviteOptions{Timing: drainTiming})
	if err != nil {
		t.Fatalf("ua.Invite() error = %v, want nil", err)
	}
	inv1 := peer1.next(t, "session INVITE", func(req *sip.Request) bool {
		return req.Method.Equal(sip.RequestMethodInvite)
	})
	peer1.send(t, inv1, peer1.forkRes(t, inv1.env.Message(), sip.ResponseStatusOK, "tagA", nil, ""))
	peer1.next(t, "ACK for A", isMethodTag(sip.RequestMethodAck, "tagA"))
	sessA := waitSess(t, op1, 1)

	peer2 := newScriptPeer(t)
	op2, err := ua.Invite(sip.ContextWithElement(ctx, elm), uriFor(peer2.addr()), useragent.InviteOptions{
		Timing: drainTiming,
	})
	if err != nil {
		t.Fatalf("ua.Invite() error = %v, want nil", err)
	}
	inv2 := peer2.next(t, "pending INVITE", func(req *sip.Request) bool {
		return req.Method.Equal(sip.RequestMethodInvite)
	})
	peer2.send(t, inv2, peer2.forkRes(t, inv2.env.Message(), sip.ResponseStatusRinging, "tagB", nil, ""))
	dlgB := readChan(t, setups, "early B dialog setup")

	// The claimed inbound runs the callback-triggered forced seal: the
	// responder it retains is released by its own Close.
	sendReq(t, wirePeer, elmAddr, newInviteReq(t, uriFor(elmAddr), uriFor(peerAddr(wirePeer))))
	in := waitIncoming(t, gotIn)
	if err := readChan(t, closeFromCb, "callback ua.Close()"); err != nil {
		t.Fatalf("ua.Close() from OnInvite error = %v, want nil", err)
	}

	// The forced seal answers nothing: no best-effort final ever leaves —
	// only the transaction's automatic Trying may already be on the wire.
	drainWire(t, wirePeer, sip.ResponseStatusTrying)

	// Owned dialogs terminate locally: the published session, its
	// dialog, and the pending fork's early branch. The foreign
	// manager's dialog is untouched.
	waitChanIn(t, sessA.Done(), "session done", inviteWireTimeout)
	waitChanIn(t, sessA.Dialog().Done(), "session dialog done", inviteWireTimeout)
	waitChanIn(t, dlgB.Done(), "early branch done", inviteWireTimeout)
	select {
	case <-sd.Done():
		t.Fatal("standalone dialog finished by the user agent's Close, want untouched")
	default:
	}

	// A late provisional — and a late 2xx — after the wire-cleanup window
	// ended produces neither a CANCEL nor a new BYE.
	peer2.send(t, inv2, peer2.forkRes(t, inv2.env.Message(), sip.ResponseStatusSessionProgress, "tagE", nil, ""))
	peer2.send(t, inv2, peer2.forkRes(t, inv2.env.Message(), sip.ResponseStatusOK, "tagC", nil, ""))
	assertNoCancelOrBye(t, peer2, 500*time.Millisecond)

	// Responder and operation work fail post-seal.
	if err := in.Ringing(ctx); !errors.Is(err, useragent.ErrClosed) {
		t.Fatalf("in.Ringing() after seal error = %v, want useragent.ErrClosed", err)
	}
	if err := in.Decline(ctx, sip.ResponseStatusBusyHere); !errors.Is(err, useragent.ErrClosed) {
		t.Fatalf("in.Decline() after seal error = %v, want useragent.ErrClosed", err)
	}
	if _, err := ua.Invite(sip.ContextWithElement(ctx, elm), uriFor(peer2.addr())); !errors.Is(err, useragent.ErrClosed) {
		t.Fatalf("ua.Invite() after seal error = %v, want useragent.ErrClosed", err)
	}

	if _, err := op2.Wait(ctx); !errors.Is(err, useragent.ErrCanceled) {
		t.Fatalf("op2.Wait() error = %v, want useragent.ErrCanceled", err)
	}
	if got := len(op2.Sessions()); got != 0 {
		t.Fatalf("op2.Sessions() len = %d, want 0 — a forced seal publishes nothing", got)
	}

	// The separate route still answers and the borrowed element stays
	// usable.
	sendReq(t, wirePeer, elmAddr, newInDiagBye(t, uriFor(elmAddr), sd.ID(), 55))
	readResMatching(t, wirePeer, "standalone BYE answer", func(res *sip.Response) bool {
		return res.Status.Equal(sip.ResponseStatusOK) && resCSeqIsBye(res)
	})
	if unbind := elm.UseComponent(capsOnlyProvider{}); unbind == nil {
		t.Fatal("elm.UseComponent() after ua.Close() = nil unbind, want non-nil")
	} else {
		unbind()
	}
}
