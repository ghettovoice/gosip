package useragent

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
)

// negCall is one recorded negotiator invocation: the branch's dialog ID
// and the body the call carried.
type negCall struct {
	id   dialog.ID
	body Body
}

// negSpy is a recording negotiator for the outgoing-INVITE observation
// tests: MakeOffer returns the configured offer, MakeAnswer records the
// call and answers through answerHook or answer, and OnAnswer records
// the call before applying the onAnswer hook — hooks script the
// rejection and mismatch paths the scenarios drive.
type negSpy struct {
	mu         sync.Mutex
	offer      Body
	offerErr   error
	answer     Body
	answerErr  error
	answerHook func(dialog.ID, Body) (Body, error)
	onAnswer   func(dialog.ID, Body) error
	makeAnswer []negCall
	onAnswers  []negCall
}

func (n *negSpy) MakeOffer(context.Context) (Body, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.offer, n.offerErr
}

func (n *negSpy) MakeAnswer(_ context.Context, id dialog.ID, offer Body) (Body, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.makeAnswer = append(n.makeAnswer, negCall{id: id, body: offer})
	if n.answerHook != nil {
		return n.answerHook(id, offer)
	}
	return n.answer, n.answerErr
}

func (n *negSpy) OnAnswer(_ context.Context, id dialog.ID, answer Body) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.onAnswers = append(n.onAnswers, negCall{id: id, body: answer})
	if n.onAnswer != nil {
		return n.onAnswer(id, answer)
	}
	return nil
}

// makeAnswerCount reports how often MakeAnswer ran.
func (n *negSpy) makeAnswerCount() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.makeAnswer)
}

// onAnswerCount reports how often OnAnswer ran.
func (n *negSpy) onAnswerCount() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.onAnswers)
}

// makeAnswerID returns the dialog ID MakeAnswer recorded at call i.
func (n *negSpy) makeAnswerID(i int) dialog.ID {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.makeAnswer[i].id
}

// makeAnswerBody returns the offer MakeAnswer recorded at call i.
func (n *negSpy) makeAnswerBody(i int) Body {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.makeAnswer[i].body
}

// onAnswerBody returns the recorded OnAnswer payload of call i.
func (n *negSpy) onAnswerBody(i int) Body {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.onAnswers[i].body
}

// pubSess returns the nth published session once response observation
// drained far enough for Sessions to report at least n entries.
func pubSess(tb testing.TB, op *InviteOperation, n int) *Session {
	tb.Helper()

	synctest.Wait()
	sessions := op.Sessions()
	if len(sessions) < n {
		tb.Fatalf("published sessions = %d, want at least %d", len(sessions), n)
	}
	return sessions[n-1]
}

// sameAck compares two captured ACKs for everything a prepared ACK
// fixes: method, identity, CSeq, and body — the per-send Via differs by
// design.
func sameAck(a, b *sip.Request) bool {
	if !a.Method.Equal(b.Method) {
		return false
	}

	if memToTag(a) != memToTag(b) {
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

// resEnvTag reads the To tag of a response envelope.
func resEnvTag(res *sip.ResponseEnvelope) string {
	to, _ := res.Headers().To()
	if to == nil {
		return ""
	}
	tag, _ := to.Tag()
	return tag
}

// resRequire clones nothing — it appends a Require option tag header to
// the response envelope in place, mirroring resWithRequire on the wire.
func resRequire(res *sip.ResponseEnvelope, tag string) {
	res.WithMessage(func(r *sip.Response) {
		r.Headers.Append(header.Require{header.OptionTag(tag)})
	})
}

// untagRes drops the To tag so the response reads as an untagged
// provisional — NewResponse auto-tags everything but 100 Trying, so the
// tag is removed after the build.
func untagRes(res *sip.ResponseEnvelope) *sip.ResponseEnvelope {
	res.WithMessage(func(r *sip.Response) {
		if to, ok := r.Headers.To(); ok && to != nil && to.Params != nil {
			delete(to.Params, "tag")
		}
	})
	return res
}

func TestUserAgent_InviteKeepAll(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		timing := sip.TimingConfig{T1: 50 * time.Millisecond, T4: 100 * time.Millisecond}
		fx := newInviteMemFixture(t, Options{})
		ua := fx.ua

		// The setup hook counts dialog-added invocations and captures
		// the constructed dialogs; a confirmation observer bound inside
		// it counts each dialog's confirmation exactly once.
		var confirmedCount atomic.Int32
		setups := make(chan *dialog.Dialog, 8)
		t.Cleanup(ua.BindDialogHandler(DialogHandlerFunc(func(_ context.Context, d *dialog.Dialog) {
			setups <- d
			d.BindEventHandler(dialog.EventHandlerFunc(func(ev dialog.Event) {
				if _, ok := ev.(dialog.ConfirmedEvent); ok {
					confirmedCount.Add(1)
				}
			}))
		})))

		progress := make(chan sip.ResponseStatus, 16)
		sessions := make(chan *Session, 4)

		op, err := ua.DoInvite(sip.ContextWithElement(ctx, fx.elm), inviteAttemptTarget(memPeerAddr), InviteOptions{
			Timing: timing,
			OnProgress: func(_ context.Context, res *sip.ResponseEnvelope) {
				progress <- res.Status()
			},
			OnSession: func(_ context.Context, s *Session) {
				sessions <- s
			},
		})
		if err != nil {
			t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
		}
		inv := fx.next(t, sip.RequestMethodInvite, "")

		// A bare 100 Trying never surfaces as progress; the untagged 181
		// does.
		feed(t, inv, taggedRes(t, inv, sip.ResponseStatusTrying, "", Body{}))
		feed(t, inv, untagRes(taggedRes(t, inv, sip.ResponseStatus(181), "", Body{})))
		if sts := testutil.WaitResult(t, progress, "181 progress"); sts != sip.ResponseStatus(181) {
			t.Fatalf("progress[0] = %v, want 181", sts)
		}

		// Early B (180) and early D (183): each tagged provisional
		// establishes one early branch and runs setup exactly once.
		feed(t, inv, taggedRes(t, inv, sip.ResponseStatusRinging, "tagB", Body{}))
		dlgB := testutil.WaitResult(t, setups, "early B setup")
		feed(t, inv, taggedRes(t, inv, sip.ResponseStatusSessionProgress, "tagD", Body{}))
		dlgD := testutil.WaitResult(t, setups, "early D setup")

		// The two tagged provisionals surface as progress in wire order.
		if sts := testutil.WaitResult(t, progress, "180 progress"); sts != sip.ResponseStatusRinging {
			t.Fatalf("progress[1] = %v, want 180", sts)
		}
		if sts := testutil.WaitResult(t, progress, "183 progress"); sts != sip.ResponseStatusSessionProgress {
			t.Fatalf("progress[2] = %v, want 183", sts)
		}
		synctest.Wait()
		select {
		case sts := <-progress:
			t.Fatalf("unexpected extra progress %v, want none", sts)
		default:
		}

		// No provisional ever publishes a session.
		if got := len(op.Sessions()); got != 0 {
			t.Fatalf("InviteOperation.Sessions() len = %d, want 0 while only early dialogs exist", got)
		}

		// B succeeds first; its 200 is sent only after the observer saw
		// the tagged early branch and progress while the send was still
		// pending.
		feed(t, inv, taggedRes(t, inv, sip.ResponseStatusOK, "tagB", Body{}))
		ackB := nextStrict(t, fx, sip.RequestMethodAck, "tagB", inv)
		sessB := testutil.WaitResult(t, sessions, "B session")

		if got := len(op.Sessions()); got != 1 {
			t.Fatalf("InviteOperation.Sessions() len = %d, want 1 after B", got)
		}
		// Promotion reuses the early branch's dialog instance.
		if sessB.Dialog() != dlgB {
			t.Error("B session dialog is not the early B dialog, want identical pointer")
		}

		// C succeeds without any early response: a fresh confirmed
		// branch.
		feed(t, inv, taggedRes(t, inv, sip.ResponseStatusOK, "tagC", Body{}))
		ackC := nextStrict(t, fx, sip.RequestMethodAck, "tagC", inv)
		sessC := testutil.WaitResult(t, sessions, "C session")

		if got := len(op.Sessions()); got != 2 {
			t.Fatalf("InviteOperation.Sessions() len = %d, want 2 after C", got)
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

		// First is the stable first published handle; repeated calls
		// agree.
		first, err := op.First(ctx)
		if err != nil {
			t.Fatalf("InviteOperation.First() error = %v, want nil", err)
		}
		if first != sessB {
			t.Error("InviteOperation.First() is not the first published session")
		}
		if again, _ := op.First(ctx); again != sessB {
			t.Error("InviteOperation.First() changed between calls")
		}

		// Wait resolves at the observation boundary with both sessions
		// alive.
		res, err := op.Wait(ctx)
		if err != nil {
			t.Fatalf("InviteOperation.Wait() error = %v, want nil", err)
		}
		if res == nil || res.Status() != sip.ResponseStatusOK || resEnvTag(res) != "tagB" {
			t.Errorf("InviteOperation.Wait() response = %v, want first published 200 (tagB)", res)
		}
		// After settle both firstCh and done are closed: First still
		// resolves the stable published handle, never the terminal
		// outcome.
		if again, err := op.First(ctx); err != nil || again != sessB {
			t.Errorf("InviteOperation.First() after Wait = %v, %v, want first session, nil error", again, err)
		}
		select {
		case <-sessB.Done():
			t.Error("B session closed at Wait resolution, want alive")
		case <-sessC.Done():
			t.Error("C session closed at Wait resolution, want alive")
		default:
		}
		testutil.WaitClosed(t, op.Done(), "op Done")

		// Every branch confirmed exactly once; setup ran only for B and
		// D — C is a first-2xx branch and still passed through the same
		// hook.
		if got := confirmedCount.Load(); got != 2 {
			t.Errorf("confirmed notifications = %d, want 2", got)
		}
		dlgC := testutil.WaitResult(t, setups, "C setup")
		if dlgC != sessC.Dialog() {
			t.Error("C setup dialog is not the published C dialog")
		}
		synctest.Wait()
		select {
		case extra := <-setups:
			t.Errorf("unexpected extra setup for dialog %v", extra.ID())
		default:
		}

		// D retires by the end of response observation.
		testutil.WaitClosed(t, dlgD.Done(), "early D dialog terminal result")

		// Keep-all: no automatic CANCEL or BYE was emitted for any fork.
		drainExcept(t, fx, inv)
	})
}

func TestUserAgent_InviteAckReplay(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		timing := sip.TimingConfig{T1: 150 * time.Millisecond, T4: 100 * time.Millisecond}
		fx := newInviteMemFixture(t, Options{})
		ua := fx.ua

		op, err := ua.DoInvite(sip.ContextWithElement(ctx, fx.elm), inviteAttemptTarget(memPeerAddr), InviteOptions{
			Timing: timing,
		})
		if err != nil {
			t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
		}
		inv := fx.next(t, sip.RequestMethodInvite, "")

		resB := taggedRes(t, inv, sip.ResponseStatusOK, "tagB", Body{})
		feed(t, inv, resB)
		ackB1 := nextStrict(t, fx, sip.RequestMethodAck, "tagB", inv)
		sessB := pubSess(t, op, 1)
		events := make(chan *SessionSnapshot, 8)
		unbind := sessB.BindSnapshotHandler(SessionSnapshotHandlerFunc(func(_ context.Context, s *SessionSnapshot) {
			events <- s
		}))
		defer unbind()
		stable := testutil.WaitResult(t, events, "B stable snapshot")
		if stable.Dialog.State != dialog.StateConfirmed {
			t.Fatalf("B initial snapshot state = %v, want confirmed", stable.Dialog.State)
		}
		copyB, err := dialogcore.ManagedAckCopy(sessB.Dialog())
		if err != nil {
			t.Fatalf("dialogcore.ManagedAckCopy() error = %v, want nil", err)
		}
		copyB.WithMessage(func(r *sip.Request) { r.Method = sip.RequestMethodBye })

		feed(t, inv, taggedRes(t, inv, sip.ResponseStatusOK, "tagC", Body{}))
		nextStrict(t, fx, sip.RequestMethodAck, "tagC", inv)
		pubSess(t, op, 2)

		// Close B while Timer M still keeps response observation open,
		// then replay B's 200: the prepared ACK is re-sent without a new
		// session or another BYE. Terminate blocks until the BYE's
		// final, so the test answers the captured send while the call
		// waits.
		termDone := make(chan error, 1)
		go func() { termDone <- sessB.Terminate(ctx, nil) }()
		byeB := nextStrict(t, fx, sip.RequestMethodBye, "tagB", inv)
		feed(t, byeB, resOK(t, byeB))
		if err := testutil.WaitResult(t, termDone, "Terminate result"); err != nil {
			t.Fatalf("Session.Terminate() on sessB error = %v, want nil", err)
		}
		testutil.WaitClosed(t, sessB.Done(), "B session Done")
		before, err := sessB.Snapshot()
		if err != nil {
			t.Fatalf("Session.Snapshot() before replay error = %v, want nil", err)
		}
		sessionSnapshotLog(events).check(t, before)

		feed(t, inv, resB.Clone().(*sip.ResponseEnvelope))
		ackB2 := nextStrict(t, fx, sip.RequestMethodAck, "tagB", inv, byeB)
		after, err := sessB.Snapshot()
		if err != nil {
			t.Fatalf("Session.Snapshot() after replay error = %v, want nil", err)
		}
		synctest.Wait()
		if after.Dialog.State != dialog.StateTerminated || after.Dialog.Revision != before.Dialog.Revision ||
			!after.Dialog.Time.Equal(before.Dialog.Time) || len(events) != 0 {
			t.Error("duplicate 2xx changed the terminal session commit or republished it")
		}
		if got := len(op.Sessions()); got != 2 {
			t.Fatalf("InviteOperation.Sessions() len = %d after 200 replay, want 2", got)
		}
		if !sameAck(ackB1.env.Message(), ackB2.env.Message()) {
			t.Error("replayed ACK differs from the prepared ACK")
		}

		// The surviving fork still sends ordinary in-dialog traffic.
		sessC := op.Sessions()[1]
		infoRes := make(chan error, 1)
		go func() {
			res, err := sessC.DoRequest(ctx, sip.RequestMethodInfo)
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
		infoReq := nextStrict(t, fx, sip.RequestMethodInfo, "tagC", inv, byeB)
		feed(t, infoReq, resOK(t, infoReq))
		if err := testutil.WaitResult(t, infoRes, "INFO result"); err != nil {
			t.Fatalf("Session.DoRequest(INFO) on sessC error = %v, want nil", err)
		}

		// No second BYE for B ever reaches the wire before observation
		// ends.
		res, err := op.Wait(ctx)
		if err != nil {
			t.Fatalf("InviteOperation.Wait() error = %v, want nil", err)
		}
		if res == nil || res.Status() != sip.ResponseStatusOK {
			t.Fatalf("InviteOperation.Wait() response = %v, want 200", res)
		}
		drainExcept(t, fx, inv, byeB, infoReq)
	})
}

func TestUserAgent_InviteOfferIn2xx(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		timing := sip.TimingConfig{T1: 150 * time.Millisecond, T4: 100 * time.Millisecond}
		neg := &negSpy{answerHook: func(dialog.ID, Body) (Body, error) {
			return memAnswer, nil
		}}
		fx := newInviteMemFixture(t, Options{Negotiator: neg})
		ua := fx.ua

		op, err := ua.DoInvite(sip.ContextWithElement(ctx, fx.elm), inviteAttemptTarget(memPeerAddr), InviteOptions{
			Timing:    timing,
			Offerless: true,
		})
		if err != nil {
			t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
		}
		inv := fx.next(t, sip.RequestMethodInvite, "")
		if body := inv.env.Message().Body; len(body) > 0 {
			t.Fatalf("offerless INVITE body = %q, want empty", body)
		}

		resB := taggedRes(t, inv, sip.ResponseStatusOK, "tagB", memOffer)
		feed(t, inv, resB)

		// The ACK carries the negotiated answer for the branch's offer.
		ack := nextStrict(t, fx, sip.RequestMethodAck, "tagB", inv)
		sess := pubSess(t, op, 1)
		if !bytes.Equal(ack.env.Message().Body, memAnswer.Data) {
			t.Fatalf("ACK body = %q, want negotiated answer %q", ack.env.Message().Body, memAnswer.Data)
		}
		if ct, ok := ack.env.Headers().ContentType(); !ok || ct.RenderValue() != memAnswer.ContentType {
			t.Errorf("ACK Content-Type = %v, want %q", ct, memAnswer.ContentType)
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
		if offer := neg.makeAnswerBody(0); !bytes.Equal(offer.Data, memOffer.Data) {
			t.Errorf("MakeAnswer offer = %q, want %q", offer.Data, memOffer.Data)
		}

		// A 200 replay resends the identical prepared ACK without
		// renegotiating: MakeAnswer still ran exactly once.
		feed(t, inv, resB.Clone().(*sip.ResponseEnvelope))
		ack2 := nextStrict(t, fx, sip.RequestMethodAck, "tagB", inv)
		if !sameAck(ack.env.Message(), ack2.env.Message()) {
			t.Error("replayed ACK differs from the prepared ACK")
		}
		if got := neg.makeAnswerCount(); got != 1 {
			t.Fatalf("MakeAnswer calls after replay = %d, want 1", got)
		}

		if res, err := op.Wait(ctx); err != nil || res == nil || res.Status() != sip.ResponseStatusOK {
			t.Fatalf("InviteOperation.Wait() = %v, %v, want 200 nil", res, err)
		}
	})
}

func TestUserAgent_InviteForkFailure(t *testing.T) {
	t.Parallel()

	rejectTagB := func(n *negSpy) {
		n.onAnswer = func(id dialog.ID, _ Body) error {
			if id.RemoteTag == "tagB" {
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
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				timing := sip.TimingConfig{T1: 150 * time.Millisecond, T4: 100 * time.Millisecond}
				neg := &negSpy{}
				rejectTagB(neg)
				fx := newInviteMemFixture(t, Options{Negotiator: neg})
				ua := fx.ua
				var setupCount atomic.Int32
				t.Cleanup(ua.BindDialogHandler(DialogHandlerFunc(func(context.Context, *dialog.Dialog) {
					setupCount.Add(1)
				})))

				op, err := ua.DoInvite(sip.ContextWithElement(ctx, fx.elm), inviteAttemptTarget(memPeerAddr),
					InviteOptions{Timing: timing, Offer: memOffer})
				if err != nil {
					t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
				}
				inv := fx.next(t, sip.RequestMethodInvite, "")

				if tc.viaProv {
					feed(t, inv, taggedRes(t, inv, sip.ResponseStatusSessionProgress, "tagB", Body{}))
					synctest.Wait()
					if got := setupCount.Load(); got != 1 {
						t.Fatalf("setup calls = %d, want one early setup", got)
					}
				}
				resB := taggedRes(t, inv, sip.ResponseStatusOK, "tagB", memAnswer)
				feed(t, inv, resB)

				// The rejected 2xx is ACKed then BYE'd exactly once; no
				// session is published and the cleanup-only route reruns
				// no setup.
				nextStrict(t, fx, sip.RequestMethodAck, "tagB", inv)
				byeB := nextStrict(t, fx, sip.RequestMethodBye, "tagB", inv)
				if got := len(op.Sessions()); got != 0 {
					t.Fatalf("InviteOperation.Sessions() len = %d, want 0 for rejected fork", got)
				}
				wantSetups := int32(0)
				if tc.viaProv {
					wantSetups = 1
				}
				if got := setupCount.Load(); got != wantSetups {
					t.Errorf("setup calls = %d, want %d", got, wantSetups)
				}
				feed(t, byeB, resOK(t, byeB))

				// A repeated 2xx replays only the ACK — never a second
				// BYE.
				feed(t, inv, resB.Clone().(*sip.ResponseEnvelope))
				nextStrict(t, fx, sip.RequestMethodAck, "tagB", inv, byeB)

				// The usable sibling publishes without waiting for B's
				// cleanup.
				feed(t, inv, taggedRes(t, inv, sip.ResponseStatusOK, "tagC", memAnswer))
				nextStrict(t, fx, sip.RequestMethodAck, "tagC", inv, byeB)
				sessC := pubSess(t, op, 1)
				if got := len(op.Sessions()); got != 1 {
					t.Fatalf("InviteOperation.Sessions() len = %d, want 1 usable session", got)
				}
				// The BYE exchange is scripted, so Terminate must not
				// hold the test body until the peer answers.
				termRes := make(chan error, 1)
				go func() { termRes <- sessC.Terminate(ctx, nil) }()
				byeC := nextStrict(t, fx, sip.RequestMethodBye, "tagC", inv, byeB)
				feed(t, byeC, resOK(t, byeC))
				if err := testutil.WaitResult(t, termRes, "sessC.Terminate result"); err != nil {
					t.Fatalf("Session.Terminate() error = %v, want nil", err)
				}

				if _, err := op.Wait(ctx); err != nil {
					t.Fatalf("InviteOperation.Wait() error = %v, want nil after a usable fork", err)
				}
				drainExcept(t, fx, inv, byeB, byeC)
			})
		})
	}

	t.Run("transient ack failure retries on replay", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			timing := sip.TimingConfig{T1: 150 * time.Millisecond, T4: 100 * time.Millisecond}
			fx := newInviteMemFixture(t, Options{})
			ua := fx.ua

			// Fail exactly the first ACK send; the 2xx replay retries
			// the prepared ACK and publishes once, without
			// renegotiating.
			var failed atomic.Bool
			fx.tp.send = func(ctx context.Context, req *sip.RequestEnvelope) error {
				if req.Method().Equal(sip.RequestMethodAck) && failed.CompareAndSwap(false, true) {
					return errors.Error("injected transient send failure")
				}
				return fx.captureSend(ctx, req)
			}

			op, err := ua.DoInvite(sip.ContextWithElement(ctx, fx.elm), inviteAttemptTarget(memPeerAddr),
				InviteOptions{Timing: timing})
			if err != nil {
				t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
			}
			inv := fx.next(t, sip.RequestMethodInvite, "")

			resB := taggedRes(t, inv, sip.ResponseStatusOK, "tagB", Body{})
			feed(t, inv, resB)
			synctest.Wait()
			if !failed.Load() {
				t.Fatal("first ACK send did not run")
			}
			if got := len(op.Sessions()); got != 0 {
				t.Fatalf("InviteOperation.Sessions() len = %d after failed ACK, want 0", got)
			}
			id, err := dialog.IDFromResponse(resB.Message())
			if err != nil {
				t.Fatalf("dialog.IDFromResponse(2xx) error = %v, want nil", err)
			}
			if got, ok := ua.LookupSession(id); got != nil || ok {
				t.Errorf("LookupSession(after failed ACK) = %p, %t, want nil, false", got, ok)
			}

			feed(t, inv, resB.Clone().(*sip.ResponseEnvelope))
			nextStrict(t, fx, sip.RequestMethodAck, "tagB", inv)
			pubSess(t, op, 1)
			want := op.Sessions()[0]
			if got, ok := ua.LookupSession(id); got != want || !ok {
				t.Errorf("LookupSession(after ACK replay) = %p, %t, want %p, true", got, ok, want)
			}

			if _, err := op.Wait(ctx); err != nil {
				t.Fatalf("InviteOperation.Wait() error = %v, want nil", err)
			}
			dialogcore.Finish(want.Dialog(), dialogcore.TerminationReasonExplicit, nil, nil)
			if got, ok := ua.LookupSession(id); got != nil || ok {
				t.Errorf("LookupSession(terminated) = %p, %t, want nil, false", got, ok)
			}
		})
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
				synctest.Test(t, func(t *testing.T) {
					ctx := t.Context()
					timing := sip.TimingConfig{T1: 50 * time.Millisecond, T4: 100 * time.Millisecond}
					fx := newInviteMemFixture(t, Options{})
					ua := fx.ua

					op, err := ua.DoInvite(sip.ContextWithElement(ctx, fx.elm), inviteAttemptTarget(memPeerAddr),
						InviteOptions{Timing: timing})
					if err != nil {
						t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
					}
					inv := fx.next(t, sip.RequestMethodInvite, "")
					feed(t, inv, taggedRes(t, inv, tc.status, "tagB", Body{}))

					sess, err := op.First(ctx)
					if sess != nil || err == nil {
						t.Fatalf("InviteOperation.First() = %v, %v, want nil and a failure", sess, err)
					}
					if tc.status == sip.ResponseStatusBusyHere && !errors.Is(err, ErrInviteDeclined) {
						t.Errorf("InviteOperation.First() error = %v, want ErrInviteDeclined", err)
					}

					// Repeated Wait calls each return a detached
					// snapshot of the same terminal response.
					res1, err1 := op.Wait(ctx)
					res2, err2 := op.Wait(ctx)
					if res1 == nil || res2 == nil || res1 == res2 {
						t.Fatalf("InviteOperation.Wait() responses = %p, %p, want detached snapshots", res1, res2)
					}
					if res1.Status() != tc.status || res2.Status() != tc.status {
						t.Errorf("InviteOperation.Wait() statuses = %v, %v, want %v", res1.Status(), res2.Status(), tc.status)
					}
					if err1 == nil || err2 == nil {
						t.Errorf("InviteOperation.Wait() errors = %v, %v, want failures", err1, err2)
					}
					if tc.status == sip.ResponseStatusBusyHere && !errors.Is(err1, ErrInviteDeclined) {
						t.Errorf("InviteOperation.Wait() error = %v, want ErrInviteDeclined", err1)
					}
					if got := len(op.Sessions()); got != 0 {
						t.Errorf("InviteOperation.Sessions() len = %d, want 0", got)
					}
					testutil.WaitClosed(t, op.exited, "INVITE operation exit")
				})
			})
		}
	})

	// An exchange whose every 2xx fork is unusable still ACKs each
	// response and terminates the cleanup dialog, then settles as
	// ErrInviteNoUsableSession with the terminal response inspectable.
	t.Run("all unusable forks settle inspectably", func(t *testing.T) {
		t.Parallel()

		run := func(t *testing.T, uaOpts Options, invOpts InviteOptions, resBody Body) {
			t.Helper()
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				fx := newInviteMemFixture(t, uaOpts)
				ua := fx.ua

				op, err := ua.DoInvite(sip.ContextWithElement(ctx, fx.elm), inviteAttemptTarget(memPeerAddr), invOpts)
				if err != nil {
					t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
				}
				inv := fx.next(t, sip.RequestMethodInvite, "")
				feed(t, inv, taggedRes(t, inv, sip.ResponseStatusOK, "tagB", resBody))

				// The unusable fork is still ACKed — without an answer
				// body — then torn down with a single BYE.
				ackB := nextStrict(t, fx, sip.RequestMethodAck, "tagB", inv)
				if body := ackB.env.Message().Body; len(body) > 0 {
					t.Errorf("cleanup ACK body = %q, want empty", body)
				}
				byeB := nextStrict(t, fx, sip.RequestMethodBye, "tagB", inv)
				feed(t, byeB, resOK(t, byeB))

				sess, err := op.First(ctx)
				if sess != nil {
					t.Fatalf("InviteOperation.First() session = %v, want nil", sess)
				}
				if !errors.Is(err, ErrInviteNoUsableSession) {
					t.Errorf("InviteOperation.First() error = %v, want ErrInviteNoUsableSession", err)
				}

				res1, err1 := op.Wait(ctx)
				res2, err2 := op.Wait(ctx)
				if res1 == nil || res2 == nil || res1 == res2 {
					t.Fatalf("InviteOperation.Wait() responses = %p, %p, want detached snapshots", res1, res2)
				}
				if res1.Status() != sip.ResponseStatusOK {
					t.Errorf("InviteOperation.Wait() status = %v, want 200 OK", res1.Status())
				}
				if !errors.Is(err1, ErrInviteNoUsableSession) ||
					!errors.Is(err2, ErrInviteNoUsableSession) {
					t.Errorf("InviteOperation.Wait() errors = %v, %v, want ErrInviteNoUsableSession", err1, err2)
				}
				if got := len(op.Sessions()); got != 0 {
					t.Errorf("InviteOperation.Sessions() len = %d, want 0", got)
				}
				testutil.WaitClosed(t, op.exited, "INVITE operation exit")
			})
		}

		// Offered INVITE whose single 2xx answer is rejected by the
		// negotiator.
		t.Run("rejected answer", func(t *testing.T) {
			t.Parallel()

			neg := &negSpy{}
			rejectTagB(neg)
			run(t,
				Options{Negotiator: neg},
				InviteOptions{Timing: sip.TimingConfig{T1: 50 * time.Millisecond, T4: 100 * time.Millisecond}, Offer: memOffer},
				memAnswer,
			)
		})

		// Bodyless INVITE without a negotiator cannot answer the remote
		// offer carried in the 2xx, so the fork is unusable.
		t.Run("unanswered remote offer", func(t *testing.T) {
			t.Parallel()
			run(t,
				Options{},
				InviteOptions{Timing: sip.TimingConfig{T1: 50 * time.Millisecond, T4: 100 * time.Millisecond}},
				memOffer,
			)
		})
	})
}

func TestUserAgent_InviteEarlyMedia(t *testing.T) {
	t.Parallel()

	t.Run("preview gates and final matching", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			timing := sip.TimingConfig{T1: 150 * time.Millisecond, T4: 100 * time.Millisecond}
			neg := &negSpy{}
			fx := newInviteMemFixture(t, Options{Negotiator: neg})
			ua := fx.ua

			type earlyMedia struct {
				dlg  *dialog.Dialog
				body Body
				sess int
			}
			medias := make(chan earlyMedia, 8)

			var op *InviteOperation
			op, err := ua.DoInvite(sip.ContextWithElement(ctx, fx.elm), inviteAttemptTarget(memPeerAddr), InviteOptions{
				Timing: timing,
				Offer:  memOffer,
				OnEarlyMedia: func(_ context.Context, d *dialog.Dialog, b Body) {
					medias <- earlyMedia{dlg: d, body: b, sess: len(op.Sessions())}
				},
			})
			if err != nil {
				t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
			}
			inv := fx.next(t, sip.RequestMethodInvite, "")

			// A valid tagged 183 with an answer delivers the first
			// preview on the exact early dialog while no session exists
			// yet.
			ansB := Body{Data: []byte("v=0 answer-B"), ContentType: "application/sdp"}
			res183B := taggedRes(t, inv, sip.ResponseStatusSessionProgress, "tagB", ansB)
			feed(t, inv, res183B)
			em := testutil.WaitResult(t, medias, "B early media")
			if diff := cmp.Diff(ansB, em.body); diff != "" {
				t.Errorf("early media body mismatch (-want +got):\n%s", diff)
			}
			if em.sess != 0 {
				t.Errorf("InviteOperation.Sessions() inside OnEarlyMedia = %d, want 0", em.sess)
			}
			dlgB := em.dlg

			// Repeats and ineligible previews never invoke the
			// callback.
			feed(t, inv, res183B.Clone().(*sip.ResponseEnvelope))
			resE := taggedRes(t, inv, sip.ResponseStatusSessionProgress, "tagE", ansB)
			resRequire(resE, "100rel")
			feed(t, inv, resE)
			feed(t, inv, untagRes(taggedRes(t, inv, sip.ResponseStatusSessionProgress, "", ansB)))
			feed(t, inv, taggedRes(t, inv, sip.ResponseStatusSessionProgress, "tagF", Body{}))
			synctest.Wait()
			select {
			case m := <-medias:
				t.Fatalf("unexpected early media %+v, want none", m)
			default:
			}

			// A distinct tagged fork gets its own preview.
			ansD := Body{Data: []byte("v=0 answer-D"), ContentType: "application/sdp"}
			feed(t, inv, taggedRes(t, inv, sip.ResponseStatusSessionProgress, "tagD", ansD))
			emD := testutil.WaitResult(t, medias, "D early media")
			if !bytes.Equal(emD.body.Data, ansD.Data) {
				t.Errorf("D early media body = %q, want %q", emD.body.Data, ansD.Data)
			}
			if emD.dlg == dlgB {
				t.Error("D early media carries B's dialog, want isolated fork")
			}

			// A 2xx matching B's preview publishes on the same dialog
			// with one OnAnswer; D's conflicting final is ACKed then
			// BYE'd.
			feed(t, inv, taggedRes(t, inv, sip.ResponseStatusOK, "tagB", ansB))
			nextStrict(t, fx, sip.RequestMethodAck, "tagB", inv)
			sessB := pubSess(t, op, 1)
			if sessB.Dialog() != dlgB {
				t.Error("B session dialog is not the preview's dialog")
			}
			if got := neg.onAnswerCount(); got != 1 {
				t.Fatalf("OnAnswer calls = %d, want 1", got)
			}
			if got := neg.onAnswerBody(0); !bytes.Equal(got.Data, ansB.Data) {
				t.Errorf("OnAnswer body = %q, want %q", got.Data, ansB.Data)
			}

			feed(t, inv, taggedRes(t, inv, sip.ResponseStatusOK, "tagD",
				Body{Data: []byte("v=0 different-answer"), ContentType: "application/sdp"}))
			nextStrict(t, fx, sip.RequestMethodAck, "tagD", inv)
			byeD := nextStrict(t, fx, sip.RequestMethodBye, "tagD", inv)
			feed(t, byeD, resOK(t, byeD))
			if got := len(op.Sessions()); got != 1 {
				t.Fatalf("InviteOperation.Sessions() len = %d, want 1 (B only)", got)
			}
			if got := neg.onAnswerCount(); got != 1 {
				t.Errorf("OnAnswer calls = %d after D's mismatched final, want 1", got)
			}

			// A 183 arriving after confirmation creates no new preview —
			// the accepted transaction absorbs it like a wire
			// retransmission.
			feedAbsorbed(t, inv, res183B.Clone().(*sip.ResponseEnvelope))
			synctest.Wait()
			select {
			case m := <-medias:
				t.Fatalf("early media after confirmation %+v, want none", m)
			default:
			}

			if _, err := op.Wait(ctx); err != nil {
				t.Fatalf("InviteOperation.Wait() error = %v, want nil", err)
			}
		})
	})

	t.Run("blocked preview does not stall protocol", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			timing := sip.TimingConfig{T1: 150 * time.Millisecond, T4: 100 * time.Millisecond}
			fx := newInviteMemFixture(t, Options{})
			ua := fx.ua

			releaseMedia := make(chan struct{})
			release := sync.OnceFunc(func() { close(releaseMedia) })
			defer release()
			mediaSeen := make(chan struct{})
			sessions := make(chan *Session, 4)

			var op *InviteOperation
			op, err := ua.DoInvite(sip.ContextWithElement(ctx, fx.elm), inviteAttemptTarget(memPeerAddr), InviteOptions{
				Timing: timing,
				Offer:  memOffer,
				OnEarlyMedia: func(context.Context, *dialog.Dialog, Body) {
					close(mediaSeen)
					<-releaseMedia
				},
				OnSession: func(_ context.Context, s *Session) { sessions <- s },
			})
			if err != nil {
				t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
			}
			inv := fx.next(t, sip.RequestMethodInvite, "")

			feed(t, inv, taggedRes(t, inv, sip.ResponseStatusSessionProgress, "tagB", memAnswer))
			testutil.WaitClosed(t, mediaSeen, "early media")
			// With the preview callback blocked, ACK, publication, and
			// Wait still complete; OnSession is delivered only after the
			// release.
			feed(t, inv, taggedRes(t, inv, sip.ResponseStatusOK, "tagB", memAnswer))
			nextStrict(t, fx, sip.RequestMethodAck, "tagB", inv)
			synctest.Wait()
			if got := len(op.Sessions()); got != 1 {
				t.Fatalf("published sessions = %d, want 1", got)
			}
			if _, err := op.Wait(ctx); err != nil {
				t.Fatalf("InviteOperation.Wait() error = %v, want nil", err)
			}
			synctest.Wait()
			select {
			case <-sessions:
				t.Fatal("OnSession delivered while OnEarlyMedia was blocked")
			default:
			}
			release()
			testutil.WaitResult(t, sessions, "OnSession after release")
		})
	})
}
