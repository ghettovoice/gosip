package useragent

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"testing/synctest"

	"github.com/google/go-cmp/cmp"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
)

func TestSession_Snapshot(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"caller", testSnapCaller},
		{"inline ACK", testSnapCallee},
		{"fork refresh", testSnapFork},
		{"response refresh", testSnapRes},
		{"failed refresh", testSnapFailedRefresh},
		{"failed ACK", testSnapFailedAck},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, tt.run)
		})
	}
}

func checkSessSnap(t *testing.T, sess *Session, aor, cnt *sip.URI) *SessionSnapshot {
	t.Helper()

	got, err := sess.Snapshot()
	if err != nil {
		t.Fatalf("Session.Snapshot() error = %v, want nil", err)
	}
	snap, err := sess.Dialog().Snapshot()
	if err != nil {
		t.Fatalf("dialog.Dialog.Snapshot() error = %v, want nil", err)
	}
	want := &SessionSnapshot{Version: 1, AOR: aor, Contact: cnt, Dialog: *snap}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("Session.Snapshot() mismatch (-want +got):\n%s", diff)
	}
	data, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("json.Marshal() session snapshot error = %v, want nil", err)
	}
	var decoded SessionSnapshot
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("json.Unmarshal() session snapshot error = %v, want nil", err)
	}
	if diff := cmp.Diff(want, &decoded); diff != "" {
		t.Fatalf("SessionSnapshot JSON mismatch (-want +got):\n%s", diff)
	}
	return got
}

func testSnapCaller(t *testing.T) {
	t.Helper()

	fx := newInviteMemFixture(t, Options{Contact: inviteAttemptTarget(memLocAddr)})
	sess := reInviteSess(t, fx, reInviteServerTiming)
	snap := checkSessSnap(t, sess, fx.ua.aor, inviteAttemptTarget(memLocAddr))
	if n := reflect.TypeFor[SessionSnapshot]().NumField(); n != 4 {
		t.Fatalf("SessionSnapshot fields = %d, want only version, AOR, Contact and dialog", n)
	}
	snap.Contact.Addr = sip.MakeHostAddr("evil.example.test")
	snap.AOR.Addr = snap.Contact.Addr
	snap.Dialog.RemoteTarget.Addr = snap.Contact.Addr
	checkSessSnap(t, sess, fx.ua.aor, inviteAttemptTarget(memLocAddr))

	// Simulate a leg without a known local advertisement.
	dialogcore.StageFrozenContact(sess.Dialog(), nil)
	checkSessSnap(t, sess, fx.ua.aor, inviteAttemptTarget(memLocAddr))
	fx.deliver(t, inReInviteEnvelope(sessDiagReq(t, sess.Dialog().ID(), sip.RequestMethodInfo, 1)))
	synctest.Wait()
	checkSessSnap(t, sess, fx.ua.aor, nil)
}

func testSnapCallee(t *testing.T) {
	t.Helper()

	invites := make(chan *IncomingInvite, 1)
	fx := newInviteMemFixture(t, Options{
		Contact:  inviteAttemptTarget(memLocAddr),
		OnInvite: func(_ context.Context, in *IncomingInvite) { invites <- in },
	})
	dialogs := make(chan *dialog.Dialog, 1)
	t.Cleanup(fx.ua.BindDialogHandler(DialogHandlerFunc(func(_ context.Context, dlg *dialog.Dialog) {
		dialogs <- dlg
	})))
	captureReInviteRess(fx, func(ctx context.Context, res *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
		if res.Status() == sip.ResponseStatusOK {
			dlg := <-dialogs
			fx.deliver(t, inReInviteEnvelope(sessDiagReq(t, dlg.ID(), sip.RequestMethodAck, sessInviteSeq)))
			<-dlg.Acknowledged()
		}
		return ctx.Err()
	})
	fx.deliver(t, inReInviteEnvelope(sessInvite(t, "snapshot@example.test")))
	in := testutil.WaitResult(t, invites, "incoming INVITE")
	sess, err := in.Accept(t.Context())
	if err != nil {
		t.Fatalf("IncomingInvite.Accept() error = %v, want nil", err)
	}
	snap := checkSessSnap(t, sess, fx.ua.aor, inviteAttemptTarget(memLocAddr))
	if snap.Dialog.Revision != 1 {
		t.Fatalf("Session.Snapshot() after inline ACK revision = %d, want 1", snap.Dialog.Revision)
	}
}

func testSnapFork(t *testing.T) {
	t.Helper()

	fx := newInviteMemFixture(t, Options{})
	op, err := fx.ua.DoInvite(t.Context(), inviteAttemptTarget(memPeerAddr), InviteOptions{Offer: memOffer})
	if err != nil {
		t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
	}
	inv := fx.next(t, sip.RequestMethodInvite, "")
	for _, tag := range []string{"tagA", "tagB"} {
		feed(t, inv, taggedRes(t, inv, sip.ResponseStatusOK, tag, memAnswer))
		fx.next(t, sip.RequestMethodAck, tag)
	}
	b := pubSess(t, op, 2)
	a := pubSess(t, op, 1)
	fx.ua.derivedContact.Store(inviteAttemptTarget(memLocAddr))
	call := callReInvite(t.Context(), b, memOffer)
	refresh := fx.next(t, sip.RequestMethodInvite, "tagB")
	feed(t, refresh, reInviteAnswer(t, refresh, sip.ResponseStatusOK, memAnswer))
	fx.next(t, sip.RequestMethodAck, "tagB")
	if out := <-call; out.err != nil {
		t.Fatalf("Session.DoReInvite() error = %v, want nil", out.err)
	}
	synctest.Wait()
	checkSessSnap(t, b, fx.ua.aor, inviteAttemptTarget(memLocAddr))
	checkSessSnap(t, a, fx.ua.aor, fx.ua.aor)
}

func testSnapRes(t *testing.T) {
	t.Helper()

	fx, sess, calls := reInviteAckFixture(t)
	fx.ua.derivedContact.Store(inviteAttemptTarget(memLocAddr))
	captureReInviteRess(fx, func(ctx context.Context, _ *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
		return ctx.Err()
	})
	fx.deliver(t, inReInviteEnvelope(inReInvite(t, sess, 1)))
	acceptReInvite(t, calls)
	fx.deliver(t, inReInviteEnvelope(sessDiagReq(t, sess.Dialog().ID(), sip.RequestMethodAck, 1)))
	synctest.Wait()
	checkSessSnap(t, sess, fx.ua.aor, inviteAttemptTarget(memLocAddr))
}

func testSnapFailedRefresh(t *testing.T) {
	t.Helper()

	fx := newInviteMemFixture(t, Options{})
	sess := reInviteSess(t, fx, reInviteServerTiming)
	fx.ua.derivedContact.Store(inviteAttemptTarget(memLocAddr))
	fx.tp.send = func(context.Context, *sip.RequestEnvelope) error {
		return sip.NewMessageTooLargeError(4096)
	}
	if _, err := sess.DoReInvite(t.Context(), memOffer); !errors.Is(err, sip.ErrMessageTooLarge) {
		t.Fatalf("Session.DoReInvite() error = %v, want sip.ErrMessageTooLarge", err)
	}
	synctest.Wait()
	checkSessSnap(t, sess, fx.ua.aor, fx.ua.aor)
}

func testSnapFailedAck(t *testing.T) {
	t.Helper()

	fx := newInviteMemFixture(t, Options{})
	fx.tp.send = func(ctx context.Context, req *sip.RequestEnvelope) error {
		if req.Method().Equal(sip.RequestMethodAck) {
			return errors.ErrorWrap("failed ACK")
		}
		return fx.captureSend(ctx, req)
	}
	op, err := fx.ua.DoInvite(t.Context(), inviteAttemptTarget(memPeerAddr), InviteOptions{Offer: memOffer})
	if err != nil {
		t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
	}
	inv := fx.next(t, sip.RequestMethodInvite, "")
	feed(t, inv, taggedRes(t, inv, sip.ResponseStatusOK, "tagA", memAnswer))
	synctest.Wait()
	if n := len(op.Sessions()); n != 0 {
		t.Fatalf("InviteOperation.Sessions() after failed ACK count = %d, want 0", n)
	}
	branches := op.branchesSnap()
	if len(branches) != 1 || branches[0].sess == nil {
		t.Fatal("failed ACK did not retain one private session")
	}
	if snap, err := branches[0].sess.Snapshot(); snap != nil || !errors.Is(err, dialog.ErrSnapshotUnstable) {
		t.Fatalf("Session.Snapshot() after failed ACK = (%+v, %v), want nil, dialog.ErrSnapshotUnstable", snap, err)
	}
}
