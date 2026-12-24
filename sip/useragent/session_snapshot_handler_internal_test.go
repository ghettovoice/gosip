package useragent

import (
	"context"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/google/go-cmp/cmp"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
)

func TestSession_SnapshotHandlers(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"current and future", testSessSnapDelivery},
		{"blocked owner and shutdown", testSessSnapQueue},
		{"restore attachment", testSessSnapAttachment},
		{"publication boundary", testSessSnapBoundary},
		{"failed ACK", testSessSnapPrivate},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, tt.run)
		})
	}
}

type sessionSnapshotLog chan *SessionSnapshot

func (c sessionSnapshotLog) HandleSessionSnapshot(_ context.Context, snap *SessionSnapshot) {
	c <- snap
}

func (c sessionSnapshotLog) check(t *testing.T, want ...*SessionSnapshot) {
	t.Helper()

	synctest.Wait()
	if len(c) != len(want) {
		t.Fatalf("queued session snapshots = %d, want %d", len(c), len(want))
	}
	for _, snap := range want {
		if diff := cmp.Diff(snap, <-c); diff != "" {
			t.Fatalf("session snapshot revision %d mismatch (-want +got):\n%s", snap.Dialog.Revision, diff)
		}
	}
}

func testSessSnapDelivery(t *testing.T) {
	t.Helper()

	fx := newInviteMemFixture(t, Options{Contact: inviteAttemptTarget(memLocAddr)})
	sess := reInviteSess(t, fx, reInviteServerTiming)
	ctx := t.Context()
	before, err := sess.Snapshot()
	if err != nil {
		t.Fatalf("Session.Snapshot() before binding error = %v, want nil", err)
	}
	stableRevision := before.Dialog.Revision
	seen := make(sessionSnapshotLog, 4)
	unbind := sess.BindSnapshotHandler(SessionSnapshotHandlerFunc(seen.HandleSessionSnapshot))
	first := <-seen
	if first.Dialog.Revision != stableRevision {
		t.Fatalf("first session snapshot revision = %d, want %d", first.Dialog.Revision, stableRevision)
	}
	first.Contact.Addr = sip.MakeHostAddr("evil.example.test")
	first.AOR.Addr = first.Contact.Addr
	first.Dialog.RemoteTarget.Addr = first.Contact.Addr
	owner := make(sessionSnapshotLog, 4)
	t.Cleanup(fx.ua.BindSessionSnapshotHandler(owner))
	call := callReInvite(ctx, sess, memOffer)
	inv := fx.next(t, sip.RequestMethodInvite, "tagB")
	waiting := make(sessionSnapshotLog, 4)
	t.Cleanup(sess.BindSnapshotHandler(waiting))
	waiting.check(t)
	owner.check(t)
	target := inviteAttemptTarget(netip.MustParseAddrPort("127.0.0.1:5099"))
	res := reInviteAnswer(t, inv, sip.ResponseStatusOK, memAnswer).WithMessage(func(res *sip.Response) {
		res.Headers.Set(header.Contact{{URI: target}})
	})
	feed(t, inv, res)
	fx.next(t, sip.RequestMethodAck, "tagB")
	if out := <-call; out.err != nil {
		t.Fatalf("Session.DoReInvite() error = %v, want nil", out.err)
	}
	second := <-seen
	if second.Dialog.Revision <= stableRevision || second.Dialog.RemoteTarget.String() != target.String() {
		t.Fatalf("session snapshot = %+v, want refreshed target %v after revision %d", second, target, stableRevision)
	}
	if second.Contact == nil || second.Contact.Addr.Host() == "evil.example.test" {
		t.Fatalf("second session snapshot Contact = %v, want independent copy", second.Contact)
	}
	waiting.check(t, second)
	owner.check(t, second)
	unbind()
	unbind()
	dialogcore.Finish(sess.Dialog(), dialogcore.TerminationReasonExplicit, nil, nil)
	seen.check(t)
	final := checkSessSnap(t, sess, fx.ua.aor, before.Contact)
	waiting.check(t, final)
	owner.check(t, final)
	t.Cleanup(sess.BindSnapshotHandler(seen))
	seen.check(t, final)
}

func testSessSnapQueue(t *testing.T) {
	t.Helper()

	fx := newInviteMemFixture(t, Options{})
	block := make(chan struct{})
	release := sync.OnceFunc(func() { close(block) })
	defer release()
	slow := make(sessionSnapshotLog, 5)
	t.Cleanup(fx.ua.BindSessionSnapshotHandler(SessionSnapshotHandlerFunc(func(_ context.Context, snap *SessionSnapshot) {
		<-block
		slow <- snap
	})))
	fast := make(sessionSnapshotLog, 5)
	t.Cleanup(fx.ua.BindSessionSnapshotHandler(fast))
	sess := reInviteSess(t, fx, reInviteServerTiming)
	first := checkSessSnap(t, sess, fx.ua.aor, fx.ua.aor)
	fast.check(t, first)
	firstCopy := make(sessionSnapshotLog, 5)
	unbind := sess.BindSnapshotHandler(SessionSnapshotHandlerFunc(func(_ context.Context, snap *SessionSnapshot) {
		firstCopy <- snap
		<-block
	}))
	firstCopy.check(t, first)
	contact := inviteAttemptTarget(memLocAddr)
	dialogcore.StageFrozenContact(sess.Dialog(), contact)
	fx.deliver(t, inReInviteEnvelope(sessDiagReq(t, sess.Dialog().ID(), sip.RequestMethodInfo, 1)))
	synctest.Wait()
	second := checkSessSnap(t, sess, fx.ua.aor, contact)
	fast.check(t, second)
	dialogcore.StageFrozenContact(sess.Dialog(), nil)
	go unbind()
	unbind()
	if err := fx.ua.Close(); err != nil {
		t.Fatalf("UserAgent.Close() error = %v, want nil", err)
	}
	final := checkSessSnap(t, sess, fx.ua.aor, nil)
	if final.Dialog.Restorable() || final.Dialog.TerminationReason != dialog.TerminationReasonManagerClosed {
		t.Fatalf("final dialog snapshot = %+v, want non-restorable manager close", final.Dialog)
	}
	fast.check(t, final)
	release()
	slow.check(t, first, second, final)
	firstCopy.check(t)
}

func testSessSnapAttachment(t *testing.T) {
	t.Helper()

	fx := newInviteMemFixture(t, Options{})
	fx.ua.BindSessionSnapshotHandler(SessionSnapshotHandlerFunc(nil))()
	owner := make(sessionSnapshotLog, 4)
	t.Cleanup(fx.ua.BindSessionSnapshotHandler(owner))
	dlg, _ := newSessDiag(t, fx.elm, "restore@example.test", sip.ResponseStatusOK)
	dialogcore.MarkUACAckSent(dlg)
	snap, err := dlg.Snapshot()
	if err != nil {
		t.Fatalf("dialog.Dialog.Snapshot() error = %v, want nil", err)
	}
	restored, err := dialog.RestoreDialog(fx.elm, snap)
	if err != nil {
		t.Fatalf("dialog.RestoreDialog() error = %v, want nil", err)
	}
	b := newSessBranch(restored)
	b.origAOR = sessAOR(t)
	b.setOwner(fx.ua)
	sess := newSess(b, reInviteServerTiming)
	sess.BindSnapshotHandler(nil)()
	if !sess.publish() {
		t.Fatal("Session.publish() = false, want true")
	}
	owner.check(t)
	dialogcore.Finish(restored, dialogcore.TerminationReasonExplicit, nil, nil)
	owner.check(t, checkSessSnap(t, sess, b.origAOR, nil))
}

func testSessSnapPrivate(t *testing.T) {
	t.Helper()

	fx := newInviteMemFixture(t, Options{})
	owner := make(sessionSnapshotLog, 4)
	t.Cleanup(fx.ua.BindSessionSnapshotHandler(owner))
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
	branches := op.branchesSnap()
	if len(branches) != 1 || branches[0].sess == nil {
		t.Fatal("failed ACK did not retain a private session")
	}
	t.Cleanup(branches[0].sess.BindSnapshotHandler(owner))
	if err := fx.ua.Close(); err != nil {
		t.Fatalf("UserAgent.Close() error = %v, want nil", err)
	}
	owner.check(t)
}

func testSessSnapBoundary(t *testing.T) {
	t.Helper()

	fx := newInviteMemFixture(t, Options{})
	dlg, _ := newSessDiag(t, fx.elm, "boundary@example.test", sip.ResponseStatusOK)
	b := newSessBranch(dlg)
	b.setOwner(fx.ua)
	sess := newSess(b, reInviteServerTiming)
	early := make(sessionSnapshotLog, 4)
	late := make(sessionSnapshotLog, 4)
	dropped := make(sessionSnapshotLog, 4)
	var unbind func()
	unbind = fx.ua.BindSessionSnapshotHandler(SessionSnapshotHandlerFunc(func(_ context.Context, snap *SessionSnapshot) {
		unbind()
		early <- snap
	}))
	drop := fx.ua.BindSessionSnapshotHandler(dropped)
	dialogcore.MarkUACAckSent(dlg)
	first := checkSessSnap(t, sess, fx.ua.aor, nil)
	early.check(t)
	drop()
	t.Cleanup(fx.ua.BindSessionSnapshotHandler(late))
	if !sess.publish() {
		t.Fatal("Session.publish() = false, want true")
	}
	early.check(t, first)
	late.check(t)
	dialogcore.Finish(dlg, dialogcore.TerminationReasonExplicit, nil, nil)
	late.check(t, checkSessSnap(t, sess, fx.ua.aor, nil))
	early.check(t)
	dropped.check(t)
}
