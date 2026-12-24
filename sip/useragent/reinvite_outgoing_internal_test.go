package useragent

import (
	"bytes"
	"context"
	"log/slog"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
	"github.com/ghettovoice/gosip/sip/transport"
)

func checkExchangeSnap(t *testing.T, sess *Session, busy bool) {
	t.Helper()
	got, err := sess.Dialog().Snapshot()
	if busy {
		if got != nil || !errors.Is(err, dialogcore.ErrSnapshotUnstable) {
			t.Fatalf("dialog.Dialog.Snapshot() during exchange = (%+v, %v), want (nil, dialogcore.ErrSnapshotUnstable)", got, err)
		}
	} else if err != nil || !got.Restorable() {
		t.Fatalf("dialog.Dialog.Snapshot() = (%+v, %v), want restorable snapshot", got, err)
	}
}

func TestSnapshot_OverlappingExchanges(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"ordinary cancellation", testSnapOrdinary},
		{"local BYE", testSnapBye},
		{"outbound ACK", testSnapOutbound},
		{"outbound cancellation", testSnapOutCancel},
		{"inbound acceptance and rejection", testSnapInbound},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, tt.run)
		})
	}
}

func testSnapOrdinary(t *testing.T) {
	t.Helper()

	fx := newInviteMemFixture(t, Options{})
	sess := reInviteSess(t, fx, reInviteServerTiming)
	checkExchangeSnap(t, sess, false)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := sess.DoRequest(ctx, sip.RequestMethodInfo)
		done <- err
	}()
	first := fx.next(t, sip.RequestMethodInfo, "tagB")
	synctest.Wait()
	checkExchangeSnap(t, sess, true)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Session.DoRequest() error = %v, want context.Canceled", err)
	}
	checkExchangeSnap(t, sess, true)
	go func() {
		_, err := sess.Dialog().DoRequest(t.Context(), sip.RequestMethodInfo)
		done <- err
	}()
	second := fx.next(t, sip.RequestMethodInfo, "tagB")
	feed(t, second, resOK(t, second))
	if err := <-done; err != nil {
		t.Fatalf("dialog.Dialog.DoRequest() error = %v, want nil", err)
	}
	checkExchangeSnap(t, sess, true)
	feed(t, first, resOK(t, first))
	synctest.Wait()
	checkExchangeSnap(t, sess, false)
}

func testSnapBye(t *testing.T) {
	t.Helper()

	fx := newInviteMemFixture(t, Options{})
	sess := reInviteSess(t, fx, reInviteServerTiming)
	dlg := sess.Dialog()
	closing := dialogcore.CloseStarted(dlg)
	checkExchangeSnap(t, sess, false)
	done := make(chan error, 1)
	go func() { done <- dlg.Terminate(t.Context(), nil) }()
	<-closing
	checkExchangeSnap(t, sess, true)
	bye := fx.next(t, sip.RequestMethodBye, "tagB")
	feed(t, bye, resOK(t, bye))
	if err := <-done; err != nil {
		t.Fatalf("dialog.Dialog.Terminate() error = %v, want nil", err)
	}
	if got, err := dlg.Snapshot(); err != nil || got.State != dialogcore.StateTerminated {
		t.Fatalf("dialog.Dialog.Snapshot() after BYE = (%+v, %v), want terminal commit", got, err)
	}
}

func testSnapOutbound(t *testing.T) {
	t.Helper()

	fx := newInviteMemFixture(t, Options{})
	sess := reInviteSess(t, fx, reInviteServerTiming)
	send := fx.tp.send
	hold := make(chan struct{})
	fx.tp.send = func(ctx context.Context, req *sip.RequestEnvelope) error {
		if req.Method() == sip.RequestMethodAck {
			<-hold
		}
		return send(ctx, req)
	}
	done := callReInvite(t.Context(), sess, memOffer)
	inv := fx.next(t, sip.RequestMethodInvite, "tagB")
	checkExchangeSnap(t, sess, true)
	feed(t, inv, reInviteAnswer(t, inv, sip.ResponseStatusOK, memAnswer))
	synctest.Wait()
	checkExchangeSnap(t, sess, true)
	close(hold)
	fx.next(t, sip.RequestMethodAck, "tagB")
	if out := <-done; out.err != nil {
		t.Fatalf("Session.DoReInvite() error = %v, want nil", out.err)
	}
	checkExchangeSnap(t, sess, false)
}

func testSnapOutCancel(t *testing.T) {
	t.Helper()

	fx := newInviteMemFixture(t, Options{})
	sess := reInviteSess(t, fx, reInviteServerTiming)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := callReInvite(ctx, sess, memOffer)
	inv := fx.next(t, sip.RequestMethodInvite, "tagB")
	synctest.Wait()
	cancel()
	if out := <-done; !errors.Is(out.err, ErrCanceled) {
		t.Fatalf("Session.DoReInvite() error = %v, want ErrCanceled", out.err)
	}
	checkExchangeSnap(t, sess, true)
	feed(t, inv, reInviteAnswer(t, inv, sip.ResponseStatusRequestTerminated, Body{}))
	fx.next(t, sip.RequestMethodAck, "tagB")
	synctest.Wait()
	checkExchangeSnap(t, sess, false)
}

// reInviteSess establishes a confirmed caller-side session through the
// memory fixture's real INVITE operation: the initial INVITE is answered
// with a tagged 200 and its ACK settles on the wire, so the dialog is
// ready for a managed re-INVITE.
func reInviteSess(tb testing.TB, fx *inviteMemFixture, timing sip.TimingConfig) *Session {
	tb.Helper()

	op, err := fx.ua.DoInvite(
		sip.ContextWithElement(tb.Context(), fx.elm),
		inviteAttemptTarget(memPeerAddr),
		InviteOptions{Timing: timing, Offer: memOffer},
	)
	if err != nil {
		tb.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
	}
	inv := fx.next(tb, sip.RequestMethodInvite, "")
	feed(tb, inv, taggedRes(tb, inv, sip.ResponseStatusOK, "tagB", memAnswer))
	fx.next(tb, sip.RequestMethodAck, "tagB")
	return pubSess(tb, op, 1)
}

// reInviteCall runs one Session.DoReInvite on its own goroutine.
type reInviteCall struct {
	res *sip.ResponseEnvelope
	err error
}

func callReInvite(ctx context.Context, sess *Session, offer Body) chan reInviteCall {
	ch := make(chan reInviteCall, 1)
	go func() {
		res, err := sess.DoReInvite(ctx, offer)
		ch <- reInviteCall{res: res, err: err}
	}()
	return ch
}

// rawNext reads the capture channel in exact wire order without
// filtering, failing after one bounded virtual wait.
func rawNext(tb testing.TB, fx *inviteMemFixture) inviteWireReq {
	tb.Helper()

	select {
	case got := <-fx.out:
		return got
	case <-time.After(wireAttemptTimeout):
		tb.Fatal("no wire request captured")
		return inviteWireReq{}
	}
}

// reInviteAnswer builds a tagged final answer to the re-INVITE with a
// Contact pointing at contactAddr (the numeric peer when empty) and the
// given answer body.
func reInviteAnswer(
	tb testing.TB,
	wreq inviteWireReq,
	sts sip.ResponseStatus,
	body Body,
) *sip.ResponseEnvelope {
	tb.Helper()
	return taggedRes(tb, wreq, sts, "", body)
}

// TestSession_ReInviteAnswer covers the accepting exchange: a 200
// delivered inline — before the first send even returns — still reaches
// the observer, the result waits for the mandatory end-to-end ACK, the
// ACK copies the INVITE's exact CSeq statelessly, a repeated 2xx replays
// the resolved ACK byte for byte, and only the first Contact commits
// the remote target. Responses with wrong tags or CSeq are ignored even
// on the correct branch.
func TestSession_ReInviteAnswer(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		timing := sip.TimingConfig{T1: 50 * time.Millisecond, T4: 100 * time.Millisecond}
		fx := newInviteMemFixture(t, Options{})
		sess := reInviteSess(t, fx, timing)
		dlg := sess.Dialog()
		beforeSeq := dlg.LocalCSeq()

		// Answer the re-INVITE inline inside its first wire send: the
		// response observer is bound at registration, so the 200 is
		// captured even before the send call returns. The 200 carries a
		// changed numeric Contact — not the session's current target — so
		// the ACK must leave toward the refreshed endpoint.
		newContactAddr := netip.MustParseAddrPort("127.0.0.1:5099")
		holdAck := make(chan struct{})
		var ackHold sync.Once
		releaseAck := func() { ackHold.Do(func() { close(holdAck) }) }
		t.Cleanup(releaseAck)

		ackSent := make(chan inviteWireReq, 4)
		capture := fx.tp.send
		var fed sync.Once
		fx.tp.send = func(ctx context.Context, req *sip.RequestEnvelope) error {
			if req.Method().Equal(sip.RequestMethodInvite) && memToTag(req.Message()) == "tagB" {
				err := capture(ctx, req)
				if err == nil {
					fed.Do(func() {
						tx, _ := sip.ClientTransactionFromContext(ctx)
						res := reInviteAnswer(t, inviteWireReq{env: req, tx: tx}, sip.ResponseStatusOK, memAnswer).
							WithMessage(func(res *sip.Response) {
								res.Headers.Set(header.Contact{{URI: inviteAttemptTarget(newContactAddr)}})
							})
						if rerr := tx.RecvResponse(ctx, res); rerr != nil {
							t.Errorf("inline sip.ClientTransaction.RecvResponse() error = %v, want nil", rerr)
						}
					})
				}
				return err
			}
			if req.Method().Equal(sip.RequestMethodAck) && memToTag(req.Message()) == "tagB" {
				<-holdAck
				if err := capture(ctx, req); err != nil {
					return err
				}
				tx, _ := sip.ClientTransactionFromContext(ctx)
				ackSent <- inviteWireReq{env: req.Clone().(*sip.RequestEnvelope), tx: tx}
				return nil
			}
			return capture(ctx, req)
		}

		call := callReInvite(t.Context(), sess, memOffer)
		inv := fx.next(t, sip.RequestMethodInvite, "tagB")

		// The caller must not complete while the ACK is held.
		synctest.Wait()
		select {
		case got := <-call:
			t.Fatalf("Session.DoReInvite() completed early = %+v, want held until ACK", got)
		default:
		}

		releaseAck()
		synctest.Wait()

		got := testutil.WaitResult(t, call, "sess.ReInvite")
		if got.err != nil {
			t.Fatalf("Session.DoReInvite() error = %v, want nil", got.err)
		}
		if got.res == nil || !got.res.Status().Equal(sip.ResponseStatusOK) {
			t.Fatalf("Session.DoReInvite() response = %v, want the 200", got.res)
		}

		// The ACK is stateless, carries the re-INVITE's exact CSeq
		// number with the ACK method, and reaches the peer endpoint.
		var firstAck inviteWireReq
		select {
		case firstAck = <-ackSent:
		default:
			t.Fatal("no end-to-end ACK captured after the 200")
		}
		if firstAck.tx != nil {
			t.Fatalf("end-to-end ACK carried tx %v, want stateless", firstAck.tx)
		}
		ackCSeq, _ := firstAck.env.Message().Headers.CSeq()
		invCSeq, _ := inv.env.Message().Headers.CSeq()
		if ackCSeq == nil || invCSeq == nil ||
			ackCSeq.Method != sip.RequestMethodAck || ackCSeq.SeqNum != invCSeq.SeqNum {
			t.Fatalf("end-to-end ACK = (tx %v, CSeq %+v), want stateless %d ACK", firstAck.tx, ackCSeq, invCSeq.SeqNum)
		}
		if got := firstAck.env.RemoteAddr(); got != newContactAddr {
			t.Fatalf("ACK remote addr = %v, want refreshed contact %v", got, newContactAddr)
		}
		if target := dlg.RemoteTarget(); target == nil ||
			target.String() != inviteAttemptTarget(newContactAddr).String() {
			t.Fatalf("dialog.Dialog.RemoteTarget() = %v, want refreshed contact %v", target, inviteAttemptTarget(newContactAddr))
		}

		// Exactly one local CSeq was consumed.
		if got := dlg.LocalCSeq(); got != beforeSeq+1 {
			t.Fatalf("dialog.Dialog.LocalCSeq() = %d, want %d", got, beforeSeq+1)
		}

		// Out-of-dialog garbage on the correct branch — wrong tags or
		// CSeq — is ignored: no ACK replay, no new result.
		badTag := reInviteAnswer(t, inv, sip.ResponseStatusOK, memAnswer).WithMessage(func(res *sip.Response) {
			to, _ := res.Headers.To()
			to.Params = make(header.Values).Set("tag", "evil")
		})
		feed(t, inv, badTag)
		badSeq := reInviteAnswer(t, inv, sip.ResponseStatusOK, memAnswer).WithMessage(func(res *sip.Response) {
			csq, _ := res.Headers.CSeq()
			csq.SeqNum += 90
		})
		feed(t, inv, badSeq)
		synctest.Wait()
		select {
		case extra := <-ackSent:
			ec, _ := extra.env.Message().Headers.CSeq()
			t.Fatalf("wrong tag/CSeq replayed ACK CSeq %+v, want ignored", ec)
		default:
		}

		// A repeated valid 2xx — even with a differing Contact — replays
		// the resolved ACK byte for byte on the same branch and endpoint;
		// the stored target is not updated again.
		dup := reInviteAnswer(t, inv, sip.ResponseStatusOK, memAnswer).WithMessage(func(res *sip.Response) {
			res.Headers.Set(header.Contact{{URI: inviteAttemptTarget(memLocAddr)}})
		})
		feed(t, inv, dup)
		synctest.Wait()
		var replay inviteWireReq
		select {
		case replay = <-ackSent:
		default:
			t.Fatal("duplicate 2xx produced no ACK replay")
		}
		if !bytes.Equal(replay.env.Message().Body, firstAck.env.Message().Body) {
			t.Fatalf("replayed ACK body = %q, want %q", replay.env.Message().Body, firstAck.env.Message().Body)
		}
		ra, _ := replay.env.Message().Headers.FirstVia()
		fa, _ := firstAck.env.Message().Headers.FirstVia()
		rb, _ := ra.Branch()
		fb, _ := fa.Branch()
		if rb != fb {
			t.Fatalf("replayed ACK branch = %q, want first send's %q", rb, fb)
		}
		if got := replay.env.RemoteAddr(); got != firstAck.env.RemoteAddr() {
			t.Fatalf("replayed ACK remote = %v, want %v", got, firstAck.env.RemoteAddr())
		}
		if cs := replay.env.Message().Headers.Get("Contact"); len(cs) > 0 {
			t.Fatalf("replayed ACK carries Contact %+v, want none", cs)
		}
		if got, want := replay.env.Message().String(), firstAck.env.Message().String(); got != want {
			t.Fatalf("replayed ACK render = %q, want exact first send %q", got, want)
		}
		if target := dlg.RemoteTarget(); target == nil ||
			target.String() != inviteAttemptTarget(newContactAddr).String() {
			t.Fatalf("dialog.Dialog.RemoteTarget() after duplicate = %v, want still %v", target, inviteAttemptTarget(newContactAddr))
		}
	})
}

// TestSession_ReInviteFirstSendError covers a managed re-INVITE whose
// first UDP send fails with a size error while a reliable sibling
// transport exists: the exchange returns the exact registered first
// transaction's error, no fallback ever creates a second transaction or
// sends on TCP, and exactly one local CSeq is consumed.
func TestSession_ReInviteFirstSendError(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		timing := sip.TimingConfig{T1: 50 * time.Millisecond, T4: 100 * time.Millisecond}

		// A reliable memory sibling makes the oversized fallback
		// physically possible; counting its sends proves the managed
		// re-INVITE never uses it.
		tcpBase, err := transport.NewConnOrientedTransport(sip.TCPMetadata())
		if err != nil {
			t.Fatalf("transport.NewConnOrientedTransport() error = %v, want nil", err)
		}
		tcpTp := &inviteMemTransp{Transport: tcpBase}
		var tcpSends atomic.Int32
		tcpTp.send = func(context.Context, *sip.RequestEnvelope) error {
			tcpSends.Add(1)
			return nil
		}

		fx := newInviteMemFixture(t, Options{Transports: []sip.Transport{tcpTp}})
		sess := reInviteSess(t, fx, timing)
		dlg := sess.Dialog()
		beforeSeq := dlg.LocalCSeq()

		// Count client transactions registered after the initial
		// exchange and pin the exact registered key.
		var ntx atomic.Int32
		var regKey sip.ClientTransactionKey
		unbind := fx.elm.UseComponent(sip.ClientTransactionHandlerFunc(func(_ context.Context, htx sip.ClientTransaction) {
			ntx.Add(1)
			regKey = htx.Key()
		}))
		defer unbind()

		// Fail the tagged re-INVITE's UDP send with a size error and
		// capture the attempted transaction from its send context.
		var attKey sip.ClientTransactionKey
		capture := fx.tp.send
		fx.tp.send = func(ctx context.Context, req *sip.RequestEnvelope) error {
			if req.Method().Equal(sip.RequestMethodInvite) && memToTag(req.Message()) == "tagB" {
				if tx, _ := sip.ClientTransactionFromContext(ctx); tx != nil {
					attKey = tx.Key()
				}
				return sip.NewMessageTooLargeError(4096)
			}
			return capture(ctx, req)
		}

		call := callReInvite(t.Context(), sess, memOffer)
		got := testutil.WaitResult(t, call, "sess.ReInvite")
		if !errors.Is(got.err, sip.ErrMessageTooLarge) {
			t.Fatalf("Session.DoReInvite() error = %v, want %v", got.err, sip.ErrMessageTooLarge)
		}
		if got.res != nil {
			t.Errorf("Session.DoReInvite() response = %v, want nil", got.res)
		}

		if got := ntx.Load(); got != 1 {
			t.Errorf("registered client transactions = %d, want exactly 1", got)
		}
		if !regKey.Equal(attKey) {
			t.Errorf("registered tx key = %v, want exact attempted key %v", regKey, attKey)
		}
		if got := tcpSends.Load(); got != 0 {
			t.Errorf("TCP sends = %d, want zero fallback sends", got)
		}
		if got := dlg.LocalCSeq(); got != beforeSeq+1 {
			t.Errorf("LocalCSeq after failed first send = %d, want exactly one consumed %d", got, beforeSeq+1)
		}
	})
}

// TestSession_ReInviteFailure covers the rejecting and broken
// exchanges: non-2xx finals return once with no retry and no BYE
// (except 408/481, which close), a malformed answer still receives its
// mandatory ACK before the shared close, and a final-less timeout
// closes the session with a single BYE.
func TestSession_ReInviteFailure(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		sts         sip.ResponseStatus
		wantBye     bool
		answer      Body
		wantErr     bool
		noContact   bool // strip the response Contact: fallback target, no refresh
		wildContact bool // wildcard Contact: malformed, fallback target, close
		dupCT       bool // duplicate valid Content-Type fields
		successAck  bool // a 2xx without close: end-to-end ACK, then quiet
		diffContact bool // Contact at a different endpoint: must never commit on a non-2xx
	}{
		{name: "488 no retry no bye", sts: sip.ResponseStatusNotAcceptableHere, diffContact: true},
		{name: "491 no retry no bye", sts: sip.ResponseStatusRequestPending, diffContact: true},
		{name: "302 no retry no bye", sts: sip.ResponseStatusMovedTemporarily, diffContact: true},
		{name: "401 no retry no bye", sts: sip.ResponseStatusUnauthorized, diffContact: true},
		{name: "407 no retry no bye", sts: sip.ResponseStatusProxyAuthenticationRequired, diffContact: true},
		{name: "408 closes", sts: sip.ResponseStatusRequestTimeout, wantBye: true},
		{name: "481 closes", sts: sip.ResponseStatusCallTransactionDoesNotExist, wantBye: true},
		{name: "empty answer acks then closes", sts: sip.ResponseStatusOK, wantBye: true, wantErr: true},
		{name: "missing contact succeeds on fallback target", sts: sip.ResponseStatusOK, answer: memAnswer, noContact: true, successAck: true},
		{name: "wildcard contact acks then closes", sts: sip.ResponseStatusOK, answer: memAnswer, wildContact: true, wantBye: true, wantErr: true},
		{name: "duplicate content type acks then closes", sts: sip.ResponseStatusOK, answer: memAnswer, dupCT: true, wantBye: true, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				timing := sip.TimingConfig{T1: 50 * time.Millisecond, T4: 100 * time.Millisecond}
				var logs bytes.Buffer
				fx := newInviteMemFixture(t, Options{
					Logger: slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
				})
				sess := reInviteSess(t, fx, timing)

				targetBefore := sess.Dialog().RemoteTarget()
				call := callReInvite(t.Context(), sess, memOffer)
				inv := fx.next(t, sip.RequestMethodInvite, "tagB")
				res := reInviteAnswer(t, inv, tc.sts, tc.answer).WithMessage(func(msg *sip.Response) {
					switch {
					case tc.noContact:
						msg.Headers.Delete("Contact")
					case tc.wildContact:
						msg.Headers.Set(header.Contact{})
					case tc.dupCT:
						ct, err := sip.ParseHeader("Content-Type: application/sdp")
						if err != nil {
							t.Fatalf("sip.ParseHeader() error = %v, want nil", err)
						}
						msg.Headers.Append(ct)
					case tc.diffContact:
						msg.Headers.Set(header.Contact{{URI: inviteAttemptTarget(memLocAddr)}})
					}
				})
				feed(t, inv, res)

				got := testutil.WaitResult(t, call, "sess.ReInvite")
				if tc.wantErr {
					if !errors.Is(got.err, sip.ErrInvalidMessage) {
						t.Fatalf("Session.DoReInvite() error = %v, want a %v-class error", got.err, sip.ErrInvalidMessage)
					}
				} else if got.err != nil {
					t.Fatalf("Session.DoReInvite() error = %v, want nil", got.err)
				}
				if got.res == nil || !got.res.Status().Equal(tc.sts) {
					t.Fatalf("Session.DoReInvite() response = %v, want the %v", got.res, tc.sts)
				}
				if tc.wantErr {
					synctest.Wait()
					if got := logs.String(); !strings.Contains(got, `"msg":"user agent re-invite completed"`) || !strings.Contains(got, `"outcome":"accepted_but_failed"`) {
						t.Errorf("re-INVITE log = %q, want accepted_but_failed", got)
					}
				}
				if target := sess.Dialog().RemoteTarget(); target.String() != targetBefore.String() {
					t.Fatalf("dialog.Dialog.RemoteTarget() = %v, want unchanged %v", target, targetBefore)
				}

				switch {
				case tc.successAck:
					// The accepting exchange ends with its end-to-end
					// ACK on the fallback target, then the wire goes
					// quiet — no close.
					ack := fx.next(t, sip.RequestMethodAck, "tagB")
					if got := ack.env.RemoteAddr(); got != memPeerAddr {
						t.Fatalf("fallback ACK remote addr = %v, want original target %v", got, memPeerAddr)
					}
					time.Sleep(timing.TimeM() + time.Millisecond)
					synctest.Wait()
					fx.quiet(t, "after fallback success")
				case tc.wantBye:
					// The mandatory ACK leaves before the shared close
					// opens the BYE exchange — read the raw capture in
					// order, never filtering past the ACK. A malformed
					// or missing Contact falls back to the original
					// target endpoint.
					first := rawNext(t, fx)
					if !first.env.Message().Method.Equal(sip.RequestMethodAck) {
						t.Fatalf("first wire request after final = %v, want the ACK before any BYE", first.env.Message().Method)
					}
					if got := first.env.RemoteAddr(); got != memPeerAddr {
						t.Fatalf("fallback ACK remote addr = %v, want original target %v", got, memPeerAddr)
					}
					second := rawNext(t, fx)
					if !second.env.Message().Method.Equal(sip.RequestMethodBye) {
						t.Fatalf("second wire request after final = %v, want the close BYE", second.env.Message().Method)
					}
					feed(t, second, resOK(t, second))
					synctest.Wait()
					fx.quiet(t, "after close")
				default:
					// No retry, no BYE: the only lawful wire output is
					// the transaction-owned hop-by-hop ACK, exactly once.
					ack := fx.next(t, sip.RequestMethodAck, "tagB")
					ackCSeq, _ := ack.env.Message().Headers.CSeq()
					invCSeq, _ := inv.env.Message().Headers.CSeq()
					if ackCSeq == nil || ackCSeq.SeqNum != invCSeq.SeqNum {
						t.Fatalf("hop-by-hop ACK CSeq = %+v, want %d", ackCSeq, invCSeq.SeqNum)
					}
					time.Sleep(timing.TimeM() + time.Millisecond)
					synctest.Wait()
					fx.quiet(t, "after failure final")
				}
			})
		})
	}

	t.Run("timeout closes", testSessReInviteTimeout)
	t.Run("forced termination returns error without bye", testSessReInviteForcedTerm)
	t.Run("late canceled success acks and closes", testSessReInviteLateCancel)
	t.Run("ack failure bounded then closes", testSessReInviteAckFailure)
	t.Run("ack failure with forced termination no bye", testSessReInviteAckFailureForced)
}

// failInviteAcks parks the fixture transport so every end-to-end ACK of
// the re-INVITE exchange — tagged requests only, installed after the
// initial handshake — fails with a clear transport error.
func failInviteAcks(fx *inviteMemFixture) {
	capture := fx.tp.send
	fx.tp.send = func(ctx context.Context, req *sip.RequestEnvelope) error {
		if req.Method().Equal(sip.RequestMethodAck) && memToTag(req.Message()) == "tagB" {
			return errors.New("ack transport down")
		}
		return capture(ctx, req)
	}
}

// testSessReInviteAckFailure covers an accepting exchange whose
// end-to-end ACK never leaves: duplicate 2xx retransmissions retry and
// fail again, the result publishes only when the child ACK budget ends
// — not earlier — and the unusable session closes through the shared
// BYE exchange.
func testSessReInviteAckFailure(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		timing := sip.TimingConfig{T1: 50 * time.Millisecond, T4: 100 * time.Millisecond}
		fx := newInviteMemFixture(t, Options{})
		sess := reInviteSess(t, fx, timing)
		failInviteAcks(fx)

		call := callReInvite(t.Context(), sess, memOffer)
		inv := fx.next(t, sip.RequestMethodInvite, "tagB")
		res := reInviteAnswer(t, inv, sip.ResponseStatusOK, memAnswer)
		feed(t, inv, res)

		// The first ACK attempt failed; the caller must not complete
		// while the budget leaves room for retries.
		synctest.Wait()
		select {
		case got := <-call:
			t.Fatalf("Session.DoReInvite() completed early = %+v, want bounded by the ACK budget", got)
		default:
		}

		// Duplicate 2xx retransmissions retry the ACK and fail again —
		// they cannot bypass the deadline.
		feed(t, inv, res)
		feed(t, inv, res)
		synctest.Wait()
		select {
		case got := <-call:
			t.Fatalf("Session.DoReInvite() completed on duplicates = %+v, want bounded by the ACK budget", got)
		default:
		}

		time.Sleep(timing.TimeM() + time.Millisecond)
		got := testutil.WaitResult(t, call, "sess.ReInvite")
		if got.err == nil {
			t.Fatal("Session.DoReInvite() error = nil, want the ACK failure")
		}
		if got.res == nil || !got.res.Status().Equal(sip.ResponseStatusOK) {
			t.Fatalf("Session.DoReInvite() response = %v, want the 200", got.res)
		}

		bye := fx.next(t, sip.RequestMethodBye, "tagB")
		feed(t, bye, resOK(t, bye))
		synctest.Wait()
		fx.quiet(t, "after ack-failure close")
	})
}

// testSessReInviteAckFailureForced covers a failed-ACK exchange cut
// short by a forced transaction termination carrying cause evidence:
// the caller observes the final joined with the failure evidence, and
// no new BYE exchange opens for a teardown already running elsewhere.
func testSessReInviteAckFailureForced(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		timing := sip.TimingConfig{T1: 50 * time.Millisecond, T4: 100 * time.Millisecond}
		fx := newInviteMemFixture(t, Options{})
		sess := reInviteSess(t, fx, timing)
		failInviteAcks(fx)

		call := callReInvite(t.Context(), sess, memOffer)
		inv := fx.next(t, sip.RequestMethodInvite, "tagB")
		feed(t, inv, reInviteAnswer(t, inv, sip.ResponseStatusOK, memAnswer))

		// Let the first ACK attempt fail, then terminate the
		// transaction forcibly with cause evidence.
		synctest.Wait()
		if inv.tx == nil {
			t.Fatal("captured re-INVITE carries no client transaction")
		}
		if err := inv.tx.Terminate(t.Context(), sip.ErrTransportManagerClosed); err != nil {
			t.Fatalf("sip.ClientTransaction.Terminate() error = %v, want nil", err)
		}

		got := testutil.WaitResult(t, call, "sess.ReInvite")
		if got.err == nil {
			t.Fatal("Session.DoReInvite() error = nil, want the failure evidence")
		}
		if got.res == nil || !got.res.Status().Equal(sip.ResponseStatusOK) {
			t.Fatalf("Session.DoReInvite() response = %v, want the 200", got.res)
		}
		time.Sleep(timing.TimeM() + time.Millisecond)
		synctest.Wait()
		fx.quiet(t, "after forced termination with failed ack")
	})
}

// testSessReInviteForcedTerm covers a transaction terminated
// externally — element teardown or forced close — before any final: the
// caller observes the termination evidence as an error, and no new BYE
// exchange opens for an already dead session.
func testSessReInviteForcedTerm(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		timing := sip.TimingConfig{T1: 50 * time.Millisecond, T4: 100 * time.Millisecond}
		fx := newInviteMemFixture(t, Options{})
		sess := reInviteSess(t, fx, timing)

		call := callReInvite(t.Context(), sess, memOffer)
		inv := fx.next(t, sip.RequestMethodInvite, "tagB")
		if inv.tx == nil {
			t.Fatal("captured re-INVITE carries no client transaction")
		}
		if err := inv.tx.Terminate(t.Context(), nil); err != nil {
			t.Fatalf("sip.ClientTransaction.Terminate() error = %v, want nil", err)
		}

		got := testutil.WaitResult(t, call, "sess.ReInvite")
		if got.err == nil {
			t.Fatal("Session.DoReInvite() error = nil, want the termination error")
		}
		time.Sleep(timing.TimeM() + time.Millisecond)
		synctest.Wait()
		fx.quiet(t, "after forced termination")
	})
}

// testSessReInviteLateCancel covers caller cancellation while the
// exchange is in flight: the caller commits its cancellation, but the
// wire work continues — the late 2xx still receives its mandatory ACK,
// and the unusable session closes through the shared BYE exchange.
func testSessReInviteLateCancel(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		timing := sip.TimingConfig{T1: 50 * time.Millisecond, T4: 100 * time.Millisecond}
		fx := newInviteMemFixture(t, Options{})
		sess := reInviteSess(t, fx, timing)

		ctx, cancel := context.WithCancel(t.Context())
		call := callReInvite(ctx, sess, memOffer)
		inv := fx.next(t, sip.RequestMethodInvite, "tagB")
		cancel()

		got := testutil.WaitResult(t, call, "sess.ReInvite")
		if !errors.Is(got.err, ErrCanceled) {
			t.Fatalf("Session.DoReInvite() error = %v, want %v", got.err, ErrCanceled)
		}

		// The late success is still ACKed end-to-end, and the session
		// the caller abandoned closes.
		feed(t, inv, reInviteAnswer(t, inv, sip.ResponseStatusOK, memAnswer))
		first := rawNext(t, fx)
		if !first.env.Message().Method.Equal(sip.RequestMethodAck) {
			t.Fatalf("first wire request after late 200 = %v, want the mandatory ACK", first.env.Message().Method)
		}
		second := rawNext(t, fx)
		if !second.env.Message().Method.Equal(sip.RequestMethodBye) {
			t.Fatalf("second wire request after late 200 = %v, want the shared close BYE", second.env.Message().Method)
		}
		feed(t, second, resOK(t, second))
		synctest.Wait()
		fx.quiet(t, "after late-cancel close")
	})
}

// testSessReInviteTimeout covers a peer that never answers: the
// transaction lifetime expires without a final, the caller observes the
// timeout, and the dead session closes with exactly one BYE. It runs as
// the "timeout closes" subtest of [TestSession_ReInviteFailure].
func testSessReInviteTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		timing := sip.TimingConfig{T1: 50 * time.Millisecond, T4: 100 * time.Millisecond}
		fx := newInviteMemFixture(t, Options{})
		sess := reInviteSess(t, fx, timing)

		call := callReInvite(t.Context(), sess, memOffer)
		fx.next(t, sip.RequestMethodInvite, "tagB")

		// Never answer: Timer B/F inside the transaction fires well
		// before the wire budget, ending the exchange as a timeout.
		got := testutil.WaitResult(t, call, "sess.ReInvite")
		if !errors.Is(got.err, sip.ErrTransactionTimedOut) {
			t.Fatalf("Session.DoReInvite() error = %v, want %v", got.err, sip.ErrTransactionTimedOut)
		}
		if got.res != nil {
			t.Fatalf("Session.DoReInvite() response = %v, want none", got.res)
		}

		bye := fx.next(t, sip.RequestMethodBye, "tagB")
		feed(t, bye, resOK(t, bye))
		synctest.Wait()
		fx.quiet(t, "after timeout close")
	})
}

// TestSession_ReInviteAdmission covers the admission boundary: invalid
// offers and canceled contexts are rejected before any sequence number
// is consumed, and overlapping local calls conflict with
// [ErrReInvitePending] while exactly one exchange occupies the session.
func TestSession_ReInviteAdmission(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		timing := sip.TimingConfig{T1: 50 * time.Millisecond, T4: 100 * time.Millisecond}
		fx := newInviteMemFixture(t, Options{})
		sess := reInviteSess(t, fx, timing)
		dlg := sess.Dialog()
		beforeSeq := dlg.LocalCSeq()

		if _, err := sess.DoReInvite(t.Context(), Body{}); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("Session.DoReInvite(empty) error = %v, want %v", err, ErrInvalidRequest)
		}
		if _, err := sess.DoReInvite(t.Context(), Body{Data: []byte("x"), ContentType: "not valid"}); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("Session.DoReInvite(bad type) error = %v, want %v", err, ErrInvalidRequest)
		}
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := sess.DoReInvite(canceled, memOffer); err == nil {
			t.Fatal("Session.DoReInvite(canceled) error = nil, want cancellation")
		}
		if got := dlg.LocalCSeq(); got != beforeSeq {
			t.Fatalf("dialog.Dialog.LocalCSeq() after rejections = %d, want %d", got, beforeSeq)
		}

		// Park the first exchange's INVITE send so it stays active,
		// then a concurrent call conflicts before consuming a CSeq.
		release := make(chan struct{})
		var once sync.Once
		defer once.Do(func() { close(release) })
		capture := fx.tp.send
		fx.tp.send = func(ctx context.Context, req *sip.RequestEnvelope) error {
			if req.Method().Equal(sip.RequestMethodInvite) && memToTag(req.Message()) == "tagB" {
				<-release
			}
			return capture(ctx, req)
		}

		first := callReInvite(t.Context(), sess, memOffer)
		synctest.Wait()
		if _, err := sess.DoReInvite(t.Context(), memOffer); !errors.Is(err, ErrReInvitePending) {
			t.Fatalf("overlapping Session.DoReInvite() error = %v, want %v", err, ErrReInvitePending)
		}
		if got := dlg.LocalCSeq(); got != beforeSeq+1 {
			t.Fatalf("dialog.Dialog.LocalCSeq() during overlap = %d, want %d", got, beforeSeq+1)
		}

		once.Do(func() { close(release) })
		inv := fx.next(t, sip.RequestMethodInvite, "tagB")
		feed(t, inv, reInviteAnswer(t, inv, sip.ResponseStatusOK, memAnswer))
		got := testutil.WaitResult(t, first, "first sess.ReInvite")
		if got.err != nil {
			t.Fatalf("first Session.DoReInvite() error = %v, want nil", got.err)
		}
		fx.next(t, sip.RequestMethodAck, "tagB")
	})

	t.Run("canceled while parked at the send gate", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			timing := sip.TimingConfig{T1: 50 * time.Millisecond, T4: 100 * time.Millisecond}
			fx := newInviteMemFixture(t, Options{})
			sess := reInviteSess(t, fx, timing)
			dlg := sess.Dialog()
			beforeSeq := dlg.LocalCSeq()

			// Park an ordinary managed send inside the transport: it
			// holds the dialog's shared send gate, so the re-INVITE
			// worker blocks at gate admission behind it.
			release := make(chan struct{})
			var once sync.Once
			defer once.Do(func() { close(release) })
			capture := fx.tp.send
			fx.tp.send = func(ctx context.Context, req *sip.RequestEnvelope) error {
				if req.Method().Equal(sip.RequestMethodInfo) {
					err := capture(ctx, req)
					<-release
					return err
				}
				return capture(ctx, req)
			}

			infoRes := make(chan error, 1)
			go func() {
				_, err := sess.DoRequest(t.Context(), sip.RequestMethodInfo)
				infoRes <- err
			}()
			info := fx.next(t, sip.RequestMethodInfo, "tagB")

			// Start the re-INVITE and let its worker park at the gate,
			// then cancel the caller before the gate opens.
			ctx, cancel := context.WithCancel(t.Context())
			call := callReInvite(ctx, sess, memOffer)
			synctest.Wait()
			cancel()

			got := testutil.WaitResult(t, call, "sess.ReInvite")
			if !errors.Is(got.err, ErrCanceled) {
				t.Fatalf("Session.DoReInvite() error = %v, want %v", got.err, ErrCanceled)
			}

			// Releasing the gate must not produce the re-INVITE: the
			// canceled first-send context stops the worker before any
			// CSeq is consumed.
			once.Do(func() { close(release) })
			feed(t, info, resOK(t, info))
			if err := <-infoRes; err != nil {
				t.Fatalf("Session.DoRequest(INFO) error = %v, want nil", err)
			}
			synctest.Wait()
			if got := dlg.LocalCSeq(); got != beforeSeq+1 {
				t.Fatalf("dialog.Dialog.LocalCSeq() = %d, want %d (INFO only, no re-INVITE)", got, beforeSeq+1)
			}
			fx.quiet(t, "after gate release")
		})
	})
}

// TestSession_ReInviteAckWhileRequestSending covers a 2xx arriving
// while an unrelated managed send is parked inside the transport: the
// target refresh of the received success must not wait for the shared
// send gate, so the mandatory end-to-end ACK still leaves toward the
// refreshed Contact.
func TestSession_ReInviteAckWhileRequestSending(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		timing := sip.TimingConfig{T1: 50 * time.Millisecond, T4: 100 * time.Millisecond}
		fx := newInviteMemFixture(t, Options{})
		sess := reInviteSess(t, fx, timing)

		call := callReInvite(t.Context(), sess, memOffer)
		inv := fx.next(t, sip.RequestMethodInvite, "tagB")

		// Park an unrelated managed send inside the transport: it holds
		// the dialog's send gate while the 2xx arrives.
		entered := make(chan struct{})
		release := make(chan struct{})
		var enteredOnce, releaseOnce sync.Once
		defer releaseOnce.Do(func() { close(release) })
		capture := fx.tp.send
		fx.tp.send = func(ctx context.Context, req *sip.RequestEnvelope) error {
			if req.Method() == sip.RequestMethodOptions {
				enteredOnce.Do(func() { close(entered) })
				<-release
			}
			return capture(ctx, req)
		}
		reqDone := make(chan error, 1)
		go func() {
			_, err := sess.Dialog().DoRequest(t.Context(), sip.RequestMethodOptions)
			reqDone <- err
		}()
		select {
		case <-entered:
		case <-time.After(wireAttemptTimeout):
			t.Fatal("OPTIONS send never entered the transport")
		}

		contact := netip.MustParseAddrPort("127.0.0.1:5099")
		res := reInviteAnswer(t, inv, sip.ResponseStatusOK, memAnswer).
			WithMessage(func(res *sip.Response) {
				res.Headers.Set(header.Contact{{URI: inviteAttemptTarget(contact)}})
			})
		feed(t, inv, res)
		synctest.Wait()

		// The mandatory ACK must not wait for the blocked send's gate:
		// it leaves statelessly toward the refreshed Contact while the
		// OPTIONS is still inside the transport.
		select {
		case ack := <-fx.out:
			if !ack.env.Message().Method.Equal(sip.RequestMethodAck) {
				t.Fatalf("outbound request = %v, want the end-to-end ACK", ack.env.Message().Method)
			}
			if ack.tx != nil {
				t.Errorf("end-to-end ACK carried tx %v, want stateless", ack.tx)
			}
			if got := ack.env.RemoteAddr(); got != contact {
				t.Errorf("ACK remote = %v, want refreshed target %v", got, contact)
			}
		default:
			t.Fatal("no ACK while the OPTIONS send is blocked")
		}

		releaseOnce.Do(func() { close(release) })
		opt := fx.next(t, sip.RequestMethodOptions, "tagB")
		feed(t, opt, resOK(t, opt))
		if err := testutil.WaitResult(t, reqDone, "OPTIONS request"); err != nil {
			t.Fatalf("Session.Dialog().Request(OPTIONS) error = %v, want nil", err)
		}
		got := testutil.WaitResult(t, call, "sess.ReInvite")
		if got.err != nil {
			t.Fatalf("Session.DoReInvite() error = %v, want nil", got.err)
		}
	})
}
