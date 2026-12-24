package useragent

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
)

var reInviteServerTiming = sip.TimingConfig{T1: 50 * time.Millisecond}

func testSnapInbound(t *testing.T) {
	t.Helper()

	fx, sess, calls := reInviteAckFixture(t)
	checkExchangeSnap(t, sess, false)
	captureReInviteRess(fx, func(ctx context.Context, _ *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
		if got, err := sess.Dialog().Snapshot(); got != nil || !errors.Is(err, dialogcore.ErrSnapshotUnstable) {
			t.Errorf("dialog.Dialog.Snapshot() during response = (%+v, %v), want (nil, dialogcore.ErrSnapshotUnstable)", got, err)
		}
		return ctx.Err()
	})
	id := sess.Dialog().ID()
	fx.deliver(t, inReInviteEnvelope(sessDiagReq(t, id, sip.RequestMethodInfo, 1)))
	synctest.Wait()
	checkExchangeSnap(t, sess, false)
	fx.deliver(t, inReInviteEnvelope(inReInvite(t, sess, 2)))
	synctest.Wait()
	checkExchangeSnap(t, sess, true)
	acceptReInvite(t, calls)
	checkExchangeSnap(t, sess, true)
	fx.deliver(t, inReInviteEnvelope(sessDiagReq(t, id, sip.RequestMethodAck, 2)))
	synctest.Wait()
	checkExchangeSnap(t, sess, false)
	fx.deliver(t, inReInviteEnvelope(inReInvite(t, sess, 3)))
	in := testutil.WaitResult(t, calls, "OnReInvite")
	checkExchangeSnap(t, sess, true)
	if err := in.Decline(t.Context()); err != nil {
		t.Fatalf("IncomingReInvite.Decline() error = %v, want nil", err)
	}
	synctest.Wait()
	checkExchangeSnap(t, sess, false)
}

func inReInvite(t *testing.T, sess *Session, seq uint) *sip.Request {
	t.Helper()

	req := sessDiagReq(t, sess.Dialog().ID(), sip.RequestMethodInvite, seq)
	req.Headers.Set(&header.ContentType{Type: "application", Subtype: "sdp"})
	req.Headers.Set(header.Contact{{URI: sessPeerURI(memPeerAddr, "refreshed")}})
	req.Body = bytes.Clone(memOffer.Data)
	return req
}

func inReInviteEnvelope(req *sip.Request) *sip.RequestEnvelope {
	return sip.NewRequestEnvelope(req).
		SetTransport(sip.UDPMetadata()).
		SetLocalAddr(memLocAddr).
		SetRemoteAddr(memPeerAddr)
}

func captureReInviteRess(fx *inviteMemFixture, send sip.ResponseSenderFunc) {
	fx.tp.sendRes = func(ctx context.Context, res *sip.ResponseEnvelope, opts ...sip.SendResponseOptions) error {
		return sip.InterceptOutboundResponse(
			slices.Collect(fx.base.OutboundResponseInterceptors.All()),
			send,
		).SendResponse(ctx, res, opts...)
	}
}

func reInviteFinal(t *testing.T, responses <-chan *sip.ResponseEnvelope, want sip.ResponseStatus) *sip.Response {
	t.Helper()

	res := testutil.WaitResult(t, responses, "re-INVITE final").Message()
	if res.Status != want {
		t.Fatalf("final response status = %v, want %v", res.Status, want)
	}
	return res
}

func TestIncomingReInvite_Dispatch(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		edit   func(*sip.Request)
		action string
		want   sip.ResponseStatus
		off    bool
	}{
		{name: "declined", action: "decline", want: sip.ResponseStatusNotAcceptableHere},
		{name: "handler returned", action: "return", want: sip.ResponseStatusNotAcceptableHere},
		{name: "handler timed out", action: "timeout", want: sip.ResponseStatusNotAcceptableHere},
		{name: "bodyless", edit: func(req *sip.Request) {
			req.Body = nil
			req.Headers.Delete("Content-Type")
		}, want: sip.ResponseStatusNotAcceptableHere},
		{name: "malformed body", edit: func(req *sip.Request) {
			req.Headers.Delete("Content-Type")
		}, want: sip.ResponseStatusBadRequest},
		{name: "malformed contact", edit: func(req *sip.Request) {
			req.Headers.Set(header.Contact{})
		}, want: sip.ResponseStatusBadRequest},
		{name: "requires 100rel", edit: func(req *sip.Request) {
			req.Headers.Set(header.Require{"100rel"})
		}, want: sip.ResponseStatusBadExtension},
		{name: "no handler", want: sip.ResponseStatusMethodNotAllowed, off: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				type callback struct {
					ctx context.Context
					in  *IncomingReInvite
				}
				calls := make(chan callback, 2)
				proceed := make(chan struct{})
				defer close(proceed)
				results := make(chan error, 1)
				opts := Options{InviteServerTiming: reInviteServerTiming}
				if !tt.off {
					opts.OnReInvite = func(ctx context.Context, in *IncomingReInvite) {
						calls <- callback{ctx, in}
						switch tt.action {
						case "decline":
							<-proceed
							results <- in.Decline(ctx)
						case "timeout":
							<-proceed // Intentionally ignore ctx cancellation.
						}
					}
				}
				fx := newInviteMemFixture(t, opts)
				sess := reInviteSess(t, fx, reInviteServerTiming)
				responses := make(chan *sip.ResponseEnvelope, 8)
				captureReInviteRess(fx, func(ctx context.Context, res *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
					if err := ctx.Err(); err != nil {
						return err
					}
					if res.Status().IsFinal() {
						responses <- res
					}
					return nil
				})

				if fx.ua.capabils().SupportsMethod(sip.RequestMethodInvite) ||
					fx.elm.Capabilities().SupportsMethod(sip.RequestMethodInvite) {
					t.Fatal("OnReInvite unexpectedly advertises initial INVITE")
				}
				info := sessDiagReq(t, sess.Dialog().ID(), sip.RequestMethodInfo, 1)
				fx.deliver(t, inReInviteEnvelope(info))
				allow := reInviteFinal(t, responses, sip.ResponseStatusMethodNotAllowed).Headers.Get("Allow")
				if len(allow) != 1 || strings.Contains(allow[0].RenderValue(), "INVITE") == tt.off {
					t.Fatalf("dialog Allow = %v, want INVITE advertised = %t", allow, !tt.off)
				}

				req := inReInvite(t, sess, 2)
				if tt.edit != nil {
					tt.edit(req)
				}
				env := inReInviteEnvelope(req)
				start := time.Now()
				fx.deliver(t, env)
				if tt.action != "" {
					call := testutil.WaitResult(t, calls, "OnReInvite")
					if got := call.in.Session(); got != sess {
						t.Fatalf("IncomingReInvite.Session() = %p, want established session %p", got, sess)
					}
					view := call.in.Request()
					if view == nil || view.Method() != sip.RequestMethodInvite {
						t.Fatalf("IncomingReInvite.Request() = %v, want inbound re-INVITE", view)
					}
					view.WithMessage(func(req *sip.Request) { req.Headers.Delete("To") })
					if got := call.in.Request().Headers().Get("To"); len(got) != 1 || got[0].RenderValue() != req.Headers.Get("To")[0].RenderValue() {
						t.Fatalf("IncomingReInvite.Request() To after mutating the first copy = %v, want original To", got)
					}
					offer := call.in.Offer()
					offer.Data[0] = '!'
					env.WithMessage(func(req *sip.Request) { req.Body[0] = '?' })
					if got := call.in.Offer(); !bytes.Equal(got.Data, memOffer.Data) || got.ContentType != memOffer.ContentType {
						t.Fatalf("IncomingReInvite.Offer() after mutation = %+v, want %+v", got, memOffer)
					}
					if tt.action == "decline" {
						proceed <- struct{}{}
						if err := testutil.WaitResult(t, results, "Decline"); err != nil {
							t.Fatalf("IncomingReInvite.Decline() error = %v, want nil", err)
						}
					}
					if tt.action == "timeout" {
						testutil.WaitClosed(t, call.ctx.Done(), "decision context")
						if got := time.Since(start); got != reInviteServerTiming.TimeL() {
							t.Fatalf("decision budget = %v, want %v", got, reInviteServerTiming.TimeL())
						}
					}
				}
				final := reInviteFinal(t, responses, tt.want)
				if got := final.Headers.Get("To")[0].RenderValue(); got != req.Headers.Get("To")[0].RenderValue() {
					t.Errorf("response To = %q, want original To", got)
				}
				if tt.want == sip.ResponseStatusBadExtension {
					unsupported := final.Headers.Get("Unsupported")
					if len(unsupported) != 1 || unsupported[0].RenderValue() != "100rel" {
						t.Errorf("Unsupported = %v, want 100rel", unsupported)
					}
				}
				if tt.action == "decline" {
					// The callback is canceled after the decision, but Timer G
					// must still be able to send the transaction's response.
					reInviteFinal(t, responses, tt.want)
				}
				synctest.Wait()
				if len(calls) != 0 {
					t.Error("unexpected OnReInvite call")
				}
			})
		})
	}
}

func TestIncomingReInvite_Overlap(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		calls := make(chan *IncomingReInvite, 3)
		release := make(chan struct{})
		defer close(release)
		fx := newInviteMemFixture(t, Options{
			InviteServerTiming: reInviteServerTiming,
			OnReInvite: func(_ context.Context, in *IncomingReInvite) {
				calls <- in
				<-release
			},
		})
		sess := reInviteSess(t, fx, reInviteServerTiming)
		responses := make(chan *sip.ResponseEnvelope, 8)
		captureReInviteRess(fx, func(_ context.Context, res *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
			if res.Status().IsFinal() {
				responses <- res
			}
			return nil
		})

		local := callReInvite(t.Context(), sess, memOffer)
		wire := fx.next(t, sip.RequestMethodInvite, sess.Dialog().ID().RemoteTag)
		fx.deliver(t, inReInviteEnvelope(inReInvite(t, sess, 1)))
		if retry := reInviteFinal(t, responses, sip.ResponseStatusRequestPending).Headers.Get("Retry-After"); len(retry) != 0 {
			t.Errorf("491 Retry-After = %v, want absent", retry)
		}
		feed(t, wire, reInviteAnswer(t, wire, sip.ResponseStatusOK, memAnswer))
		if result := testutil.WaitResult(t, local, "local re-INVITE"); result.err != nil {
			t.Fatalf("DoReInvite() error = %v, want nil", result.err)
		}
		fx.next(t, sip.RequestMethodAck, sess.Dialog().ID().RemoteTag)
		synctest.Wait()
		if len(calls) != 0 {
			t.Fatal("crossed request reached OnReInvite")
		}

		remote := inReInviteEnvelope(inReInvite(t, sess, 2))
		fx.deliver(t, remote)
		in := testutil.WaitResult(t, calls, "first remote re-INVITE")
		fx.deliver(t, remote)
		fx.deliver(t, inReInviteEnvelope(inReInvite(t, sess, 3)))
		retryHdrs := reInviteFinal(t, responses, sip.ResponseStatusServerInternalError).Headers.Get("Retry-After")
		if len(retryHdrs) != 1 {
			t.Fatalf("Retry-After = %v, want one field", retryHdrs)
		}
		retry, _ := retryHdrs[0].(*header.RetryAfter)
		if retry == nil || retry.Delay < 0 || retry.Delay > 10*time.Second {
			t.Fatalf("Retry-After = %v, want 0 through 10 seconds", retry)
		}
		synctest.Wait()
		if len(calls) != 0 {
			t.Error("duplicate or overlapping request reached OnReInvite")
		}
		if err := in.Decline(t.Context()); err != nil {
			t.Fatalf("IncomingReInvite.Decline() on in error = %v, want nil", err)
		}
		reInviteFinal(t, responses, sip.ResponseStatusNotAcceptableHere)
	})
}

func TestIncomingReInvite_AcceptSend(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name       string
		sendErr    error
		cancel     bool
		beforeWire bool
	}{
		{name: "sent"},
		{name: "failed", sendErr: errors.Error("test 2xx send failure")},
		{name: "canceled while queued", sendErr: context.Canceled, cancel: true},
		{name: "rejected before transport chain", sendErr: errors.Error("test pre-transport failure"), beforeWire: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				testIncomingReInviteAcceptSend(t, tt.sendErr, tt.cancel, tt.beforeWire)
			})
		})
	}
	t.Run("canceled while sending", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, testIncomingReInviteAcceptInFlight)
	})
}

func testIncomingReInviteAcceptSend(t *testing.T, wantErr error, cancelQueued, beforeWire bool) {
	t.Helper()

	calls := make(chan *IncomingReInvite, 1)
	handlerDone := make(chan struct{})
	defer close(handlerDone)
	fx := newInviteMemFixture(t, Options{
		InviteServerTiming: reInviteServerTiming,
		OnReInvite: func(_ context.Context, in *IncomingReInvite) {
			calls <- in
			<-handlerDone
		},
	})
	sess := reInviteSess(t, fx, reInviteServerTiming)
	before := sess.Dialog().RemoteTarget().String()
	trying := make(chan struct{})
	releaseTrying := make(chan struct{})
	var release sync.Once
	defer release.Do(func() { close(releaseTrying) })
	responses := make(chan *sip.ResponseEnvelope, 1)
	captureReInviteRess(fx, func(ctx context.Context, res *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
		if res.Status() == sip.ResponseStatusTrying {
			close(trying)
			<-releaseTrying
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if res.Status() == sip.ResponseStatusOK {
			responses <- res
			return wantErr
		}
		return nil
	})
	if beforeWire {
		send := fx.tp.sendRes
		fx.tp.sendRes = func(ctx context.Context, res *sip.ResponseEnvelope, opts ...sip.SendResponseOptions) error {
			if res.Status() == sip.ResponseStatusOK {
				return wantErr
			}
			return send(ctx, res, opts...)
		}
	}
	req := inReInvite(t, sess, 1)
	fx.deliver(t, inReInviteEnvelope(req))
	in := testutil.WaitResult(t, calls, "OnReInvite")
	for _, invalid := range []Body{{}, {Data: []byte("bad"), ContentType: "not mime"}} {
		if err := in.Accept(t.Context(), invalid); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("IncomingReInvite.Accept(invalid) on in error = %v, want %v", err, ErrInvalidRequest)
		}
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := in.Accept(canceled, memAnswer); !errors.Is(err, context.Canceled) {
		t.Fatalf("IncomingReInvite.Accept(canceled) on in error = %v, want cancellation", err)
	}

	// The automatic 100 owns the FSM pump. A nil SendResponse while
	// this is parked means queued, not sent.
	testutil.WaitClosed(t, trying, "automatic 100 send")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	accepted := make(chan error, 1)
	answer := Body{Data: bytes.Clone(memAnswer.Data), ContentType: memAnswer.ContentType}
	go func() { accepted <- in.Accept(ctx, answer) }()
	synctest.Wait()
	select {
	case err := <-accepted:
		t.Fatalf("IncomingReInvite.Accept() on in already returned %v before 2xx send", err)
	default:
	}
	if got := sess.Dialog().RemoteTarget().String(); got != before {
		t.Fatalf("queued target = %s, want %s", got, before)
	}
	answer.Data[0] = '!'
	beforeSend := time.Now()
	if cancelQueued {
		cancel()
	} else {
		release.Do(func() { close(releaseTrying) })
	}
	if err := testutil.WaitResult(t, accepted, "Accept without ACK"); !errors.Is(err, wantErr) {
		t.Fatalf("IncomingReInvite.Accept() on in error = %v, want %v", err, wantErr)
	}
	if elapsed := time.Since(beforeSend); elapsed != 0 {
		t.Errorf("IncomingReInvite.Accept() on in took %v after the pending send resolved, want no ACK or timer wait", elapsed)
	}
	release.Do(func() { close(releaseTrying) })
	wantTarget := before
	if cancelQueued || beforeWire {
		synctest.Wait()
		if len(responses) != 0 {
			t.Error("unexpected 2xx reached the wire")
		}
	} else {
		final := reInviteFinal(t, responses, sip.ResponseStatusOK)
		contact := slices.Collect(final.Headers.Contacts())
		if len(contact) != 1 || !contact[0].URI.Equal(fx.ua.inviteContact()) {
			t.Errorf("2xx Contact = %v, want UA Contact %s", contact, fx.ua.inviteContact())
		}
		if got, _ := final.Headers.ContentType(); got == nil || got.RenderValue() != memAnswer.ContentType || !bytes.Equal(final.Body, memAnswer.Data) {
			t.Errorf("2xx body = %q (%v), want %q (%s)", final.Body, got, memAnswer.Data, memAnswer.ContentType)
		}
		if wantErr == nil {
			wantTarget = sessPeerURI(memPeerAddr, "refreshed").String()
		}
	}
	if got := sess.Dialog().RemoteTarget().String(); got != wantTarget {
		t.Errorf("target after IncomingReInvite.Accept() on in = %s, want %s", got, wantTarget)
	}
	if wantErr != nil {
		checkLocalReInviteReady(t, sess)
	}
	if err := in.Decline(t.Context()); !errors.Is(err, ErrResponseFinal) {
		t.Errorf("Decline() after IncomingReInvite.Accept() on in error = %v, want %v", err, ErrResponseFinal)
	}
}

func testIncomingReInviteAcceptInFlight(t *testing.T) {
	calls := make(chan *IncomingReInvite, 1)
	handlerDone := make(chan struct{})
	defer close(handlerDone)
	fx := newInviteMemFixture(t, Options{
		InviteServerTiming: reInviteServerTiming,
		OnReInvite: func(_ context.Context, in *IncomingReInvite) {
			calls <- in
			<-handlerDone
		},
	})
	sess := reInviteSess(t, fx, reInviteServerTiming)
	before := sess.Dialog().RemoteTarget().String()
	trying, releaseTrying := make(chan struct{}), make(chan struct{})
	started, releaseSend := make(chan struct{}), make(chan struct{})
	unblockTrying := sync.OnceFunc(func() { close(releaseTrying) })
	unblockSend := sync.OnceFunc(func() { close(releaseSend) })
	defer unblockTrying()
	defer unblockSend()
	responses := make(chan *sip.ResponseEnvelope, 1)
	captureReInviteRess(fx, func(ctx context.Context, res *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
		if res.Status() == sip.ResponseStatusTrying {
			close(trying)
			<-releaseTrying
		}
		if res.Status() == sip.ResponseStatusOK {
			close(started)
			<-ctx.Done()
			// The write succeeded, but its transport result has not been reported.
			responses <- res
			<-releaseSend
		}
		return nil
	})
	fx.deliver(t, inReInviteEnvelope(inReInvite(t, sess, 1)))
	in := testutil.WaitResult(t, calls, "OnReInvite")
	testutil.WaitClosed(t, trying, "automatic 100 send")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	accepted := make(chan error, 1)
	go func() { accepted <- in.Accept(ctx, memAnswer) }()
	synctest.Wait() // The 2xx is queued on the automatic 100's FSM pump.
	unblockTrying()
	testutil.WaitClosed(t, started, "2xx send start")
	cancel()
	reInviteFinal(t, responses, sip.ResponseStatusOK)

	infoResult := make(chan error, 1)
	go func() {
		_, err := sess.DoRequest(t.Context(), sip.RequestMethodInfo)
		infoResult <- err
	}()
	synctest.Wait()
	select {
	case err := <-accepted:
		t.Fatalf("IncomingReInvite.Accept() on in returned %v while the 2xx transport result was pending", err)
	default:
	}
	fx.quiet(t, "while the accepting send holds the dialog gate")
	if got := sess.Dialog().RemoteTarget().String(); got != before {
		t.Fatalf("target before transport result = %s, want %s", got, before)
	}

	unblockSend()
	if err := testutil.WaitResult(t, accepted, "Accept after successful send"); err != nil {
		t.Fatalf("IncomingReInvite.Accept() on in error = %v, want nil after successful send", err)
	}
	wantTarget := sessPeerURI(memPeerAddr, "refreshed")
	if got := sess.Dialog().RemoteTarget().String(); got != wantTarget.String() {
		t.Errorf("target after IncomingReInvite.Accept() on in = %s, want %s", got, wantTarget)
	}
	info := fx.next(t, sip.RequestMethodInfo, sess.Dialog().ID().RemoteTag)
	if got := info.env.Message().URI; !got.Equal(wantTarget) {
		t.Errorf("INFO target = %s, want refreshed target %s", got, wantTarget)
	}
	feed(t, info, resOK(t, info))
	if err := testutil.WaitResult(t, infoResult, "INFO result"); err != nil {
		t.Errorf("Session.DoRequest(INFO) error = %v, want nil", err)
	}
}

var reInviteAckTiming = sip.TimingConfig{T1: 10 * time.Millisecond, T2: 40 * time.Millisecond}

func reInviteAckFixture(t *testing.T) (*inviteMemFixture, *Session, <-chan *IncomingReInvite) {
	t.Helper()
	calls := make(chan *IncomingReInvite, 8)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	fx := newInviteMemFixture(t, Options{
		InviteServerTiming: reInviteAckTiming,
		OnReInvite: func(_ context.Context, in *IncomingReInvite) {
			calls <- in
			<-release
		},
	})
	return fx, reInviteSess(t, fx, reInviteAckTiming), calls
}

func acceptReInvite(t *testing.T, calls <-chan *IncomingReInvite) *IncomingReInvite {
	t.Helper()
	in := testutil.WaitResult(t, calls, "OnReInvite")
	if err := in.Accept(t.Context(), memAnswer); err != nil {
		t.Fatalf("IncomingReInvite.Accept() error = %v, want nil", err)
	}
	return in
}

func TestIncomingReInvite_LocalAdmissionAfterAckDispatch(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fx, sess, _ := reInviteAckFixture(t)
		dlg := sess.Dialog()
		const seq = 1
		slot, status := sess.reInvite.beginRemote(seq)
		if status != 0 {
			t.Fatalf("beginRemote() status = %v, want 0", status)
		}
		trackAck, release := sess.reInvite.holdRmtBoundary(seq)
		defer release()
		acked, untrack := dialogcore.TrackReInviteAck(dlg, seq)
		defer untrack()
		trackAck(acked)
		sess.reInvite.finish(slot)
		// No replay worker is running to release the hold after dispatch.
		if _, err := sess.reInvite.beginLocal(); !errors.Is(err, ErrReInvitePending) {
			t.Fatalf("local admission before ACK = %v, want %v", err, ErrReInvitePending)
		}
		fx.deliver(t, inReInviteEnvelope(sessDiagReq(t, dlg.ID(), sip.RequestMethodAck, seq)))
		select {
		case <-acked:
		default:
			t.Fatal("matching ACK was not dispatched")
		}
		checkLocalReInviteReady(t, sess)
	})
}

func TestIncomingReInvite_AckWindow(t *testing.T) {
	t.Parallel()
	for _, firstSendAck := range []bool{false, true} {
		name := "replay until matching ACK"
		if firstSendAck {
			name = "ACK during first send"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				fx, sess, calls := reInviteAckFixture(t)
				id := sess.Dialog().ID()
				ack := inReInviteEnvelope(sessDiagReq(t, id, sip.RequestMethodAck, 1))
				var first *sip.ResponseEnvelope
				var last time.Time
				var intervals []time.Duration
				captureReInviteRess(fx, func(ctx context.Context, res *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
					if res.Status() != sip.ResponseStatusOK {
						return nil
					}
					now := time.Now()
					if first == nil {
						first = res
						if firstSendAck {
							fx.deliver(t, ack)
						}
					} else {
						if res != first {
							t.Error("replay did not use the original response envelope")
						}
						intervals = append(intervals, now.Sub(last))
					}
					last = now
					return ctx.Err()
				})
				req := inReInviteEnvelope(inReInvite(t, sess, 1))
				fx.deliver(t, req)
				acceptReInvite(t, calls)
				fx.deliver(t, req)
				synctest.Wait()
				if len(calls) != 0 || len(intervals) != 0 {
					t.Fatal("duplicate INVITE redispatched the offer or sent an extra 2xx")
				}
				if firstSendAck {
					checkLocalReInviteReady(t, sess)
				} else {
					foreign := id
					foreign.CallID += "-foreign"
					fx.deliver(t, inReInviteEnvelope(sessDiagReq(t, foreign, sip.RequestMethodAck, 1)))
					fx.deliver(t, inReInviteEnvelope(sessDiagReq(t, id, sip.RequestMethodAck, 2)))
					want := []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond, 40 * time.Millisecond}
					time.Sleep(110 * time.Millisecond)
					synctest.Wait()
					if diff := cmp.Diff(want, intervals); diff != "" {
						t.Errorf("2xx replay intervals (-want +got):\n%s", diff)
					}
					fx.deliver(t, ack)
				}
				replays := len(intervals)
				time.Sleep(reInviteAckTiming.TimeL())
				synctest.Wait()
				if got := len(intervals); got != replays {
					t.Errorf("replay count after matching ACK = %d, want %d", got, replays)
				}
				fx.quiet(t, "after an acknowledged re-INVITE")
			})
		})
	}
}

func TestIncomingReInvite_AckTimeout(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		force     bool
		cause     error
		noRefresh bool
		newer     string
		overlap   bool
		wantBye   bool
	}{
		{name: "normal expiry", wantBye: true},
		{name: "forced termination", force: true},
		{name: "error termination", force: true, cause: errors.Error("test termination")},
		{name: "refreshed then newer valid offer", newer: "valid"},
		{name: "refreshed then newer malformed offer", newer: "invalid", wantBye: true},
		{name: "unchanged target then newer valid offer", noRefresh: true, newer: "valid", wantBye: true},
		{name: "pre-final overlap", overlap: true, wantBye: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				fx, sess, calls := reInviteAckFixture(t)
				var successes int
				var rejected []*sip.ResponseEnvelope
				captureReInviteRess(fx, func(_ context.Context, res *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
					if res.Status() == sip.ResponseStatusOK {
						successes++
					} else if res.Status().IsFinal() {
						rejected = append(rejected, res)
					}
					return nil
				})
				req := inReInvite(t, sess, 1)
				if tt.noRefresh {
					req.Headers.Set(header.Contact{{URI: sess.Dialog().RemoteTarget()}})
				}
				fx.deliver(t, inReInviteEnvelope(req))
				var in *IncomingReInvite
				if tt.overlap {
					in = testutil.WaitResult(t, calls, "first re-INVITE offer")
					fx.deliver(t, inReInviteEnvelope(inReInvite(t, sess, 2)))
					synctest.Wait()
					if len(rejected) != 1 || rejected[0].Status() != sip.ResponseStatusServerInternalError {
						t.Fatalf("overlap finals = %v, want exactly one 500", rejected)
					}
					if retry := rejected[0].Message().Headers.Get("Retry-After"); len(retry) != 1 {
						t.Errorf("overlap 500 Retry-After = %v, want one field", retry)
					}
					if len(calls) != 0 {
						t.Error("overlapping offer reached OnReInvite")
					}
					if err := in.Accept(t.Context(), memAnswer); err != nil {
						t.Fatalf("IncomingReInvite.Accept() on in error = %v, want nil", err)
					}
				} else {
					in = acceptReInvite(t, calls)
				}

				if tt.force {
					if err := in.tx.Terminate(t.Context(), tt.cause); err != nil {
						t.Fatalf("transaction Terminate() error = %v, want nil", err)
					}
					synctest.Wait()
					checkLocalReInviteReady(t, sess)
				}
				if tt.newer != "" {
					newer := inReInvite(t, sess, 2)
					if tt.newer == "invalid" {
						newer.Headers.Delete("Content-Type")
					}
					fx.deliver(t, inReInviteEnvelope(newer))
					if tt.newer == "valid" {
						next := testutil.WaitResult(t, calls, "higher-CSeq offer")
						if err := next.Decline(t.Context()); err != nil {
							t.Fatalf("Decline() error = %v, want nil", err)
						}
					}
				}

				time.Sleep(reInviteAckTiming.TimeL() - time.Nanosecond)
				synctest.Wait()
				fx.quiet(t, "before Timer L")
				wantSends := 18 // First 2xx, then at 10ms, 30ms and every 40ms from 70ms through 630ms.
				if tt.force {
					wantSends = 1
				}
				if successes != wantSends {
					t.Errorf("2xx sends before Timer L = %d, want %d", successes, wantSends)
				}
				time.Sleep(time.Nanosecond)
				synctest.Wait()
				if tt.wantBye {
					bye := fx.next(t, sip.RequestMethodBye, sess.Dialog().ID().RemoteTag)
					feed(t, bye, resOK(t, bye))
					testutil.WaitClosed(t, sess.Done(), "dialog after missing-ACK BYE")
				}
				time.Sleep(reInviteAckTiming.TimeL())
				synctest.Wait()
				fx.quiet(t, "after Timer L")
				if successes != wantSends {
					t.Errorf("2xx sends after Timer L = %d, want %d", successes, wantSends)
				}
			})
		})
	}
}

func TestIncomingReInvite_FinalBoundary(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fx, sess, calls := reInviteAckFixture(t)
		id := sess.Dialog().ID()
		var sent []uint
		captureReInviteRess(fx, func(_ context.Context, res *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
			if res.Status() == sip.ResponseStatusOK {
				seq, _ := res.Message().Headers.CSeq()
				sent = append(sent, seq.SeqNum)
			}
			return nil
		})
		expectPending := func() {
			t.Helper()
			if _, err := sess.DoReInvite(t.Context(), memOffer); !errors.Is(err, ErrReInvitePending) {
				t.Errorf("Session.DoReInvite() while awaiting ACK error = %v, want %v", err, ErrReInvitePending)
			}
		}
		fx.deliver(t, inReInviteEnvelope(inReInvite(t, sess, 1)))
		acceptReInvite(t, calls)
		newer := inReInvite(t, sess, 2)
		via, _ := newer.Headers.FirstVia()
		via.Params = via.Params.Set("branch", "legacy-reinvite")
		fx.deliver(t, inReInviteEnvelope(newer))
		next := acceptReInvite(t, calls)
		fx.deliver(t, inReInviteEnvelope(inReInvite(t, sess, 3)))
		declined := testutil.WaitResult(t, calls, "offer to decline")
		if err := declined.Decline(t.Context()); err != nil {
			t.Fatalf("IncomingReInvite.Decline() error = %v, want nil", err)
		}
		expectPending()

		fx.deliver(t, inReInviteEnvelope(sessDiagReq(t, id, sip.RequestMethodAck, 1)))
		time.Sleep(reInviteAckTiming.TimeA())
		synctest.Wait()
		if diff := cmp.Diff([]uint{1, 2, 2}, sent); diff != "" {
			t.Errorf("2xx sends after old ACK (-want +got):\n%s", diff)
		}
		expectPending()

		// The legacy same-transaction 2xx ACK must reach the same matcher.
		legacyAck := sessDiagReq(t, id, sip.RequestMethodAck, 2)
		legacyAck.Headers.Set(header.Via{via.Clone()})
		if err := next.tx.RecvRequest(t.Context(), inReInviteEnvelope(legacyAck)); err != nil {
			t.Fatalf("sip.ServerTransaction.RecvRequest(legacy ACK) error = %v, want nil", err)
		}
		synctest.Wait()
		expectPending()

		// A non-2xx ACK belongs only to its transaction.
		rejectAck := sessDiagReq(t, id, sip.RequestMethodAck, 3)
		rejectVia, _ := declined.req.Message().Headers.FirstVia()
		rejectAck.Headers.Set(header.Via{rejectVia.Clone()})
		start := time.Now()
		fx.deliver(t, inReInviteEnvelope(rejectAck))
		synctest.Wait()
		local := callReInvite(t.Context(), sess, memOffer)
		wire := fx.next(t, sip.RequestMethodInvite, id.RemoteTag)
		if elapsed := time.Since(start); elapsed != 0 {
			t.Errorf("local admission after last ACK took %v, want no replay-clock wait", elapsed)
		}
		feed(t, wire, reInviteAnswer(t, wire, sip.ResponseStatusOK, memAnswer))
		if result := testutil.WaitResult(t, local, "local re-INVITE"); result.err != nil {
			t.Fatalf("Session.DoReInvite() error = %v, want nil", result.err)
		}
	})
}

func checkLocalReInviteReady(t *testing.T, sess *Session) {
	t.Helper()
	slot, err := sess.reInvite.beginLocal()
	if err != nil {
		t.Fatalf("local admission error = %v, want nil", err)
	}
	sess.reInvite.finish(slot)
}
