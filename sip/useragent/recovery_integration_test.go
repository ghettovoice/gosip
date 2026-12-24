package useragent_test

import (
	"context"
	"encoding/json"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/useragent"
)

//nolint:paralleltest // Keep real UDP exchanges with default transaction timers isolated under -race.
func TestSession_Recovery_Integration(t *testing.T) {
	t.Run("UAC sends BYE after target refresh", testRecoveryLocBye)
	t.Run("UAS answers BYE after advertising replacement Contact", testRecoveryRmtBye)
}

func testRecoveryLocBye(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), reInviteWireTimeout)
	defer cancel()
	peer := newRawPeer(t)
	target := uriFor(peerAddr(peer))
	route, err := sip.ParseURI(target.String() + ";lr")
	if err != nil {
		t.Fatalf("sip.ParseURI(loose route) error = %v, want nil", err)
	}
	old := newWireUA(t, nil, useragent.Options{})
	var publications atomic.Int32
	published := make(chan *useragent.Session, 1)
	op, err := old.ua.DoInvite(ctx, target, useragent.InviteOptions{
		Offer: inviteOffer,
		OnSession: func(_ context.Context, s *useragent.Session) {
			if publications.Add(1) == 1 {
				published <- s
			}
		},
	})
	if err != nil {
		t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
	}
	invite, src := readReq(t, peer)
	routes := header.RecordRoute{{URI: route}}
	sendPeerRes(t, peer, src, wireReInviteOK(t, invite, inviteAnswer, target, routes))
	readWireReInviteAck(ctx, t, peer, invite.Message(), true)
	sess := firstReInviteSession(ctx, t, op)
	if got := testutil.WaitResult(t, published, "InviteOptions.OnSession()"); got != sess {
		t.Fatalf("InviteOptions.OnSession() session = %p, want %p", got, sess)
	}
	id := sess.Dialog().ID()

	// A different destination distinguishes the saved next hop from the new Request-URI.
	refreshed := uriFor(peerAddr(newRawPeer(t)))
	updated := make(chan error, 1)
	go func() {
		_, err := sess.DoReInvite(ctx, reInviteBody("refresh"))
		updated <- errors.Wrap(err)
	}()
	update, src := readReq(t, peer)
	sendPeerRes(t, peer, src, wireReInviteOK(t, update, inviteAnswer, refreshed, nil))
	readWireReInviteAck(ctx, t, peer, update.Message(), true)
	if err := testutil.WaitResult(t, updated, "Session.DoReInvite()"); err != nil {
		t.Fatalf("Session.DoReInvite() error = %v, want nil", err)
	}
	wantSeq := inviteSeq(t, update) + 1
	leg := replaceWireSess(t, old, sess, nil)
	terminated := make(chan error, 1)
	go func() { terminated <- errors.Wrap(leg.session.Terminate(ctx, nil)) }()
	bye, src := readReq(t, peer)
	if bye.Method() != sip.RequestMethodBye || !bye.URI().Equal(refreshed) {
		t.Fatalf("wire request = %s %s, want BYE %s", bye.Method(), bye.URI(), refreshed)
	}
	if hops := slices.Collect(bye.Headers().Routes()); len(hops) != 1 || !hops[0].URI.Equal(route) {
		t.Fatalf("BYE Route = %+v, want [%s]", hops, route)
	}
	gotID := dialog.ID{CallID: reqCallID(t, bye.Message()), LocalTag: reqFromTag(t, bye), RemoteTag: reqToTag(bye.Message())}
	if gotID != id {
		t.Fatalf("BYE dialog ID = %+v, want %+v", gotID, id)
	}
	if seq, method := reqCSeq(t, bye.Message()); seq != wantSeq || method != sip.RequestMethodBye {
		t.Fatalf("BYE CSeq = %d %s, want %d BYE", seq, method, wantSeq)
	}
	replyPeerRes(t, peer, bye, src, sip.ResponseStatusOK)
	if err := testutil.WaitResult(t, terminated, "Session.Terminate()"); err != nil {
		t.Fatalf("Session.Terminate() error = %v, want nil", err)
	}
	leg.checkEnd(t, dialog.TerminationReasonLocalBye)
	if got := leg.tap.getReqs(); len(got) != 1 || got[0].Method != sip.RequestMethodBye {
		t.Errorf("replacement requests = %+v, want only BYE", got)
	}
	if got := publications.Load(); got != 1 {
		t.Errorf("InviteOptions.OnSession() calls = %d, want only the original publication", got)
	}
}

func testRecoveryRmtBye(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), reInviteWireTimeout)
	defer cancel()
	peer := newRawPeer(t)
	remote := uriFor(peerAddr(peer))
	incoming := make(chan *useragent.IncomingInvite, 1)
	old := newWireUAWithLocContact(t, nil, useragent.Options{
		OnInvite: func(_ context.Context, in *useragent.IncomingInvite) { incoming <- in },
	})
	local := uriFor(old.addr)
	invite := newInviteReq(t, local, remote, withOffer(t, inviteOffer))
	sendReq(t, peer, old.addr, invite)
	sess := mustAcceptInvite(ctx, t, waitIncoming(t, incoming))
	id := resDialogID(t, invite, readNonTrying(t, peer))
	seq := inviteSeq(t, invite)
	sendReq(t, peer, old.addr, newDiagReq(t, local, id, sip.RequestMethodAck, seq))
	waitChan(t, sess.Dialog().Acknowledged(), "initial ACK")

	onReInvite, handled := recordWireReInvite(inviteAnswer)
	leg := replaceWireSess(t, old, sess, onReInvite)
	addr := leg.endpoint.addr
	contact := uriFor(addr)
	seq++
	update := newDiagReq(t, contact, id, sip.RequestMethodInvite, seq,
		withHeader(header.Contact{{URI: remote}}), withOffer(t, inviteOffer))
	sendReq(t, peer, addr, update)
	answer := readNonTrying(t, peer)
	assertWireReInviteAnswer(t, answer, inviteAnswer)
	assertWireReInviteHandled(t, handled, leg.session, inviteOffer)
	if got := slices.Collect(answer.Headers().Contacts()); len(got) != 1 || !got[0].URI.Equal(contact) {
		t.Fatalf("re-INVITE 200 Contact = %+v, want [%s]", got, contact)
	}
	sendReq(t, peer, addr, newDiagReq(t, contact, id, sip.RequestMethodAck, seq))
	// ACK dispatch wakes a separate watcher. Its release commits the stable revision.
	snap := testutil.WaitResult(t, leg.commits, "replacement re-INVITE commit")
	if snap.Contact == nil || !snap.Contact.Equal(contact) || !snap.AOR.Equal(testAOR(t)) {
		t.Fatalf("re-INVITE commit AOR/Contact = %v/%v, want %v/%v", snap.AOR, snap.Contact, testAOR(t), contact)
	}
	if snap.Dialog.RemoteCSeq != seq || snap.Dialog.Revision <= leg.revision {
		t.Fatalf("re-INVITE commit = %+v, want remote CSeq %d and revision > %d", snap.Dialog, seq, leg.revision)
	}
	leg.revision = snap.Dialog.Revision
	sendReq(t, peer, addr, newDiagReq(t, contact, id, sip.RequestMethodBye, seq+1))
	res := readRes(t, peer)
	cseq, ok := res.Headers().CSeq()
	if got := resCallID(t, res); got != id.CallID {
		t.Fatalf("BYE response Call-ID = %q, want %q", got, id.CallID)
	}
	if res.Status() != sip.ResponseStatusOK || !ok || cseq.Method != sip.RequestMethodBye || cseq.SeqNum != seq+1 {
		t.Fatalf("BYE response = %v CSeq %v, want 200 OK for %d BYE", res.Status(), cseq, seq+1)
	}
	leg.checkEnd(t, dialog.TerminationReasonRemoteBye)
	if got := len(leg.tap.getReqs()); got != 0 {
		t.Errorf("replacement sent %d requests, want none", got)
	}
}

type recoveredWireLeg struct {
	endpoint *wireEndpoint
	session  *useragent.Session
	revision uint64
	setup    atomic.Int32
	events   chan dialog.Event
	commits  chan *useragent.SessionSnapshot
	tap      *wireTap
}

func wireSessSnap(tb testing.TB, sess *useragent.Session) *useragent.SessionSnapshot {
	tb.Helper()
	snap, err := sess.Snapshot()
	if err != nil {
		tb.Fatalf("Session.Snapshot() error = %v, want nil", err)
	}
	return snap
}

func replaceWireSess(
	tb testing.TB,
	old *wireEndpoint,
	sess *useragent.Session,
	onReInvite func(context.Context, *useragent.IncomingReInvite),
) *recoveredWireLeg {
	tb.Helper()

	snap := wireSessSnap(tb, sess)
	data, err := json.Marshal(snap)
	if err != nil {
		tb.Fatalf("json.Marshal(SessionSnapshot) error = %v, want nil", err)
	}
	var saved useragent.SessionSnapshot
	if err := json.Unmarshal(data, &saved); err != nil {
		tb.Fatalf("json.Unmarshal(SessionSnapshot) error = %v, want nil", err)
	}
	leg := &recoveredWireLeg{revision: snap.Dialog.Revision, events: make(chan dialog.Event, 3)}
	aor := testAOR(tb)
	aor.User = sip.MakeUserInfo("replacement")
	leg.endpoint = newWireUAWithLocContact(tb, aor, useragent.Options{
		Authenticator: newDigestClient(tb, "replacement"),
		OnInvite:      func(context.Context, *useragent.IncomingInvite) { leg.setup.Add(1) },
		OnReInvite:    onReInvite,
	})
	ua := leg.endpoint.ua
	leg.commits = make(chan *useragent.SessionSnapshot, 3)
	tb.Cleanup(ua.BindSessionSnapshotHandler(useragent.SessionSnapshotHandlerFunc(func(_ context.Context, s *useragent.SessionSnapshot) {
		leg.commits <- s
	})))
	tb.Cleanup(ua.BindDialogHandler(useragent.DialogHandlerFunc(func(context.Context, *dialog.Dialog) { leg.setup.Add(1) })))
	leg.tap = newWireTap(tb, leg.endpoint.elm)
	oldTap := newWireTap(tb, old.elm)
	if err := old.ua.Close(); err != nil {
		tb.Fatalf("UserAgent.Close() on original endpoint error = %v, want nil", err)
	}
	if got := len(oldTap.getReqs()); got != 0 {
		tb.Fatalf("UserAgent.Close() sent %d requests, want none", got)
	}
	leg.session, err = ua.RestoreSession(tb.Context(), &saved)
	if err != nil {
		tb.Fatalf("UserAgent.RestoreSession() error = %v, want nil", err)
	}
	tb.Cleanup(leg.session.Dialog().BindEventHandler(dialog.EventHandlerFunc(func(event dialog.Event) { leg.events <- event })))
	if got, ok := ua.LookupSession(sess.Dialog().ID()); !ok || got != leg.session || got == sess {
		tb.Fatalf("UserAgent.LookupSession() = %p, %t, want new session %p, true", got, ok, leg.session)
	}
	if diff := cmp.Diff(snap, wireSessSnap(tb, leg.session)); diff != "" {
		tb.Fatalf("Session.Snapshot() after restore mismatch (-want +got):\n%s", diff)
	}
	if len(leg.tap.getReqs()) != 0 || len(leg.tap.getOutRess()) != 0 || leg.setup.Load() != 0 {
		tb.Fatal("UserAgent.RestoreSession() sent traffic or replayed setup")
	}
	return leg
}

func (leg *recoveredWireLeg) checkEnd(tb testing.TB, reason dialog.TerminationReason) {
	tb.Helper()

	waitChan(tb, leg.session.Done(), "restored Session.Done()")
	// The serialized event stream must begin with termination, not historical confirmation or ACK.
	first := testutil.WaitResult(tb, leg.events, "first restored dialog event")
	if _, ok := first.(dialog.TerminatedEvent); !ok {
		tb.Fatalf("first restored dialog event = %T, want dialog.TerminatedEvent", first)
	}
	final := wireSessSnap(tb, leg.session).Dialog
	if got := testutil.WaitResult(tb, leg.commits, "terminal session commit"); got.Dialog.Revision != final.Revision {
		tb.Errorf("owner snapshot revision = %d, want terminal revision %d", got.Dialog.Revision, final.Revision)
	}
	if final.TerminationReason != reason || final.Revision <= leg.revision {
		tb.Errorf("terminal snapshot = %+v, want %v and revision > %d", final, reason, leg.revision)
	}
	if got := leg.setup.Load(); got != 0 {
		tb.Errorf("replacement setup callbacks = %d, want 0", got)
	}
	if got, ok := leg.endpoint.ua.LookupSession(final.ID); ok || got != nil {
		tb.Errorf("UserAgent.LookupSession() after BYE = %p, %t, want nil, false", got, ok)
	}
}
