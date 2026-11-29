package useragent_test

import (
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/header"
)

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
