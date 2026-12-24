package useragent

import (
	"bytes"
	"context"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/internal/util"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
	"github.com/ghettovoice/gosip/sip/transport"
)

var (
	memOffer  = Body{Data: []byte("v=0 mem-offer"), ContentType: "application/sdp"}
	memAnswer = Body{Data: []byte("v=0 mem-answer"), ContentType: "application/sdp"}
)

var (
	memLocAddr  = netip.MustParseAddrPort("127.0.0.1:5060")
	memPeerAddr = netip.MustParseAddrPort("127.0.0.1:5061")
)

// inviteWireReq records one request the memory transport captured: the
// detached envelope and, for stateful sends, the client transaction
// carrying it — the same concrete transaction the test answers
// through.
type inviteWireReq struct {
	env *sip.RequestEnvelope
	tx  sip.ClientTransaction
}

// inviteMemTransp captures every request an element hands the
// wire without touching a socket: the embedded connectionless
// transport supplies metadata, the interceptor chain, and Close, while
// SendRequest runs the fixture's send hook so tests can hold or fail
// individual sends and answer them through the captured transaction.
// SendResponse similarly runs sendRes when a test installs one —
// stateful answers an injected inbound transaction produces.
type inviteMemTransp struct {
	sip.Transport
	send    func(context.Context, *sip.RequestEnvelope) error
	sendRes func(context.Context, *sip.ResponseEnvelope, ...sip.SendResponseOptions) error
}

func (tp *inviteMemTransp) SendRequest(ctx context.Context, req *sip.RequestEnvelope, _ ...sip.SendRequestOptions) error {
	return tp.send(ctx, req)
}

func (tp *inviteMemTransp) SendResponse(ctx context.Context, res *sip.ResponseEnvelope, opts ...sip.SendResponseOptions) error {
	if tp.sendRes != nil {
		return tp.sendRes(ctx, res, opts...)
	}
	return nil
}

// inviteMemFixture is a started user agent with an in-memory transport
// and a captured outbound request stream.
type inviteMemFixture struct {
	ua   *UserAgent
	elm  *sip.Element
	base *transport.ConnLessTransport
	tp   *inviteMemTransp
	out  chan inviteWireReq
}

// newInviteMemFixture starts a user agent whose sends use the memory transport.
func newInviteMemFixture(tb testing.TB, o Options) *inviteMemFixture {
	tb.Helper()
	return newLocatedInviteMemFixture(tb, o, nil)
}

// newLocatedInviteMemFixture is newInviteMemFixture with the element's
// candidate resolution driven by lctr instead of DNS.
func newLocatedInviteMemFixture(tb testing.TB, o Options, lctr sip.RemoteServerLocator) *inviteMemFixture {
	tb.Helper()

	base, err := transport.NewConnLessTransport(sip.UDPMetadata(), transport.TransportOptions{
		PublicAddr: sip.MakeHostPortAddr(memLocAddr.Addr().String(), memLocAddr.Port()),
	})
	if err != nil {
		tb.Fatalf("transport.NewConnLessTransport() error = %v, want nil", err)
	}
	fx := &inviteMemFixture{out: make(chan inviteWireReq, 32), base: base}
	fx.tp = &inviteMemTransp{Transport: base}
	fx.tp.send = fx.captureSend

	o.Transports = append([]sip.Transport{fx.tp}, o.Transports...)
	if o.MatchLocalRequest == nil {
		// The shared synthetic INVITE targets bob@bob.example.test. Treating
		// that fixture target as an explicit alias keeps these protocol tests
		// focused on their state machine rather than endpoint identity setup.
		fixtureTarget := &sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("bob.example.test")}
		identityTarget := &sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("example.com")}
		o.MatchLocalRequest = func(_ context.Context, req *sip.RequestEnvelope) bool {
			return req.URI().Equal(fixtureTarget) || req.URI().Equal(identityTarget)
		}
	}
	fx.ua = newInviteAttemptUA(tb, o)
	fx.elm = fx.ua.elm
	fx.elm.ServerLocator = lctr
	if err := fx.ua.Start(tb.Context()); err != nil {
		tb.Fatalf("UserAgent.Start() error = %v, want nil", err)
	}
	tb.Cleanup(func() { _ = fx.ua.Close() })
	return fx
}

// captureSend is the default send hook: record the detached request
// and its transaction, then report success without wire work. A full
// capture channel is a loud send failure rather than silent wire loss.
func (fx *inviteMemFixture) captureSend(ctx context.Context, req *sip.RequestEnvelope) error {
	tx, _ := sip.ClientTransactionFromContext(ctx)
	select {
	case fx.out <- inviteWireReq{env: req.Clone().(*sip.RequestEnvelope), tx: tx}:
		return nil
	default:
		return errors.Error("test transport capture queue full")
	}
}

// next returns the first captured request matching method and To tag,
// skipping anything else; it fails the test after one total bounded
// virtual wait instead of hanging.
func (fx *inviteMemFixture) next(tb testing.TB, method sip.RequestMethod, toTag string) inviteWireReq {
	tb.Helper()

	done := time.After(wireAttemptTimeout)
	for {
		select {
		case got := <-fx.out:
			if got.env.Message().Method.Equal(method) && memToTag(got.env.Message()) == toTag {
				return got
			}
		case <-done:
			tb.Fatalf("no %s with To tag %q captured", method, toTag)
		}
	}
}

// quiet fails the test when the capture channel holds any request.
func (fx *inviteMemFixture) quiet(tb testing.TB, what string) {
	tb.Helper()

	select {
	case got := <-fx.out:
		tb.Fatalf("%s: unexpected wire request %v", what, got.env.Message().Method)
	default:
	}
}

// deliver pushes an inbound request through the element's real
// interceptor chain — transaction manager admission, element, and
// component routing — exactly as a transport listener would, except
// the unhandled tail reports success instead of a rejection.
func (fx *inviteMemFixture) deliver(tb testing.TB, req *sip.RequestEnvelope) {
	tb.Helper()

	fx.deliverTo(tb, req, sip.RequestReceiverFunc(func(context.Context, *sip.RequestEnvelope) error {
		return nil
	}))
}

// deliverTo is deliver with the end of the inbound chain supplied by the
// test, so pass-through behavior is observable without remounting the user
// agent on another element.
func (fx *inviteMemFixture) deliverTo(tb testing.TB, req *sip.RequestEnvelope, next sip.RequestReceiver) {
	tb.Helper()

	recv := sip.InterceptInboundRequest(
		slices.Collect(util.SeqFilter(
			fx.base.InboundRequestInterceptors.All(),
			func(i sip.InboundRequestInterceptor) bool { return i != nil },
		)),
		next,
	)
	ctx := sip.ContextWithElement(tb.Context(), fx.elm)
	ctx = sip.ContextWithTransport(ctx, fx.tp)
	if err := recv.RecvRequest(ctx, req); err != nil {
		tb.Fatalf("inbound sip.RequestReceiver.RecvRequest() error = %v, want nil", err)
	}
}

// memToTag reads the To tag of a captured request.
func memToTag(req *sip.Request) string {
	to, _ := req.Headers.To()
	if to == nil {
		return ""
	}
	tag, _ := to.Tag()
	return tag
}

// taggedRes builds a dialog-establishing reply to a captured request:
// To tag tag, a Contact pointing at the numeric peer, and the optional
// body with its media type.
func taggedRes(
	tb testing.TB,
	wreq inviteWireReq,
	sts sip.ResponseStatus,
	tag string,
	body Body,
) *sip.ResponseEnvelope {
	tb.Helper()

	hdrs := make(sip.Headers).Set(header.Contact{{URI: inviteAttemptTarget(memPeerAddr)}})
	if len(body.Data) > 0 {
		ct, err := sip.ParseHeader("Content-Type: " + body.ContentType)
		if err != nil {
			tb.Fatalf("sip.ParseHeader(Content-Type %q) error = %v, want nil", body.ContentType, err)
		}
		hdrs.Set(ct)
	}
	res, err := wreq.env.NewResponse(sts, sip.ResponseOptions{
		LocalTag: tag,
		Headers:  hdrs,
		Body:     body.Data,
	})
	if err != nil {
		tb.Fatalf("sip.RequestEnvelope.NewResponse(%v) error = %v, want nil", sts, err)
	}
	return res
}

// feed delivers res to the captured request's own transaction inside
// the virtual bubble.
func feed(tb testing.TB, wreq inviteWireReq, res *sip.ResponseEnvelope) {
	tb.Helper()

	if wreq.tx == nil {
		tb.Fatal("captured request carries no client transaction")
	}
	if err := wreq.tx.RecvResponse(tb.Context(), res); err != nil {
		tb.Fatalf("sip.ClientTransaction.RecvResponse() error = %v, want nil", err)
	}
}

// TestInviteOperation_RejectsUnusableAnswer covers the offerless
// exchange's answer admission: only a valid nonempty answer may ride
// the ACK — and even then a negotiator error keeps the fork on the
// cleanup path — while an empty or unbuildable answer can never
// publish a session.
func TestInviteOperation_RejectsUnusableAnswer(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		answer      Body
		answerErr   error
		wantAckBody bool
	}{
		{
			name:        "answer and error ride the cleanup ACK",
			answer:      memAnswer,
			answerErr:   errors.Error("answer rejected"),
			wantAckBody: true,
		},
		{name: "empty answer never publishes"},
		{
			name:   "invalid answer never publishes",
			answer: Body{Data: []byte("not an offer"), ContentType: "not a media type"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				timing := sip.TimingConfig{T1: 50 * time.Millisecond, T4: 100 * time.Millisecond}
				var logs bytes.Buffer
				fx := newInviteMemFixture(t, Options{
					Logger:     slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
					Negotiator: &offerSpy{answer: tc.answer, answerErr: tc.answerErr},
				})

				op, err := fx.ua.DoInvite(
					sip.ContextWithElement(t.Context(), fx.elm),
					inviteAttemptTarget(memPeerAddr),
					InviteOptions{Timing: timing, Offerless: true},
				)
				if err != nil {
					t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
				}

				inv := fx.next(t, sip.RequestMethodInvite, "")
				if body := inv.env.Message().Body; len(body) > 0 {
					t.Fatalf("offerless INVITE body = %q, want empty", body)
				}

				// The remote offer arrives in the 2xx; the negotiated
				// answer decides both the ACK payload and usability.
				feed(t, inv, taggedRes(t, inv, sip.ResponseStatusOK, "tagB", memOffer))
				ack := fx.next(t, sip.RequestMethodAck, "tagB")
				if tc.wantAckBody {
					if got := ack.env.Message().Body; !bytes.Equal(got, tc.answer.Data) {
						t.Fatalf("ACK body = %q, want negotiated answer %q", got, tc.answer.Data)
					}
				} else if got := ack.env.Message().Body; len(got) > 0 {
					t.Fatalf("ACK body = %q, want empty for an unusable answer", got)
				}

				bye := fx.next(t, sip.RequestMethodBye, "tagB")
				if got := len(op.Sessions()); got != 0 {
					t.Fatalf("InviteOperation.Sessions() len = %d, want 0 for an unusable answer", got)
				}

				// Settle the cleanup BYE and let Timer M close
				// observation; the operation reports no usable fork.
				feed(t, bye, resOK(t, bye))
				time.Sleep(timing.TimeM() + time.Millisecond)
				synctest.Wait()
				res, err := op.Wait(t.Context())
				if !errors.Is(err, ErrInviteNoUsableSession) {
					t.Fatalf("InviteOperation.Wait() error = %v, want %v", err, ErrInviteNoUsableSession)
				}
				if res == nil || !res.Status().Equal(sip.ResponseStatusOK) {
					t.Fatalf("InviteOperation.Wait() response = %v, want the accepted 200", res)
				}
				if got := logs.String(); !strings.Contains(got, `"msg":"user agent invite completed"`) || !strings.Contains(got, `"outcome":"no_usable_session"`) {
					t.Errorf("INVITE log = %q, want no usable session outcome", got)
				}
			})
		})
	}
}

// TestInviteOperation_DetachesEarlyMediaPreview covers the preview
// copy the early-media callback receives: mutating it must not corrupt
// the branch's stored answer preview, so the matching 2xx still
// publishes a session on the same dialog.
func TestInviteOperation_DetachesEarlyMediaPreview(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		timing := sip.TimingConfig{T1: 50 * time.Millisecond, T4: 100 * time.Millisecond}
		fx := newInviteMemFixture(t, Options{})

		seen := make(chan *dialog.Dialog, 1)
		op, err := fx.ua.DoInvite(
			sip.ContextWithElement(t.Context(), fx.elm),
			inviteAttemptTarget(memPeerAddr),
			InviteOptions{
				Timing: timing,
				Offer:  memOffer,
				OnEarlyMedia: func(_ context.Context, d *dialog.Dialog, preview Body) {
					// Mutating the delivered preview must not corrupt
					// the branch's stored copy.
					preview.Data[0] = 'X'
					seen <- d
				},
			},
		)
		if err != nil {
			t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
		}
		inv := fx.next(t, sip.RequestMethodInvite, "")

		// The 183 preview is delivered — and mutated — before the
		// matching 200 arrives.
		feed(t, inv, taggedRes(t, inv, sip.ResponseStatusSessionProgress, "tagB", memAnswer))
		previewed := testutil.WaitResult(t, seen, "early-media preview")
		feed(t, inv, taggedRes(t, inv, sip.ResponseStatusOK, "tagB", memAnswer))

		fx.next(t, sip.RequestMethodAck, "tagB")
		sess, err := op.First(t.Context())
		if err != nil {
			t.Fatalf("InviteOperation.First() error = %v, want a published session", err)
		}
		if got := sess.Dialog(); got != previewed {
			t.Fatalf("session dialog = %v, want the previewed dialog %v", got, previewed)
		}
	})
}

// TestInviteOperation_ForcedCloseStopsQueuedAck covers a forced
// teardown landing while a stateless ACK send is in flight and a
// sibling 2xx sits queued: the admitted ACK observes the wire-context
// cancellation, the queued event is never processed — no second ACK,
// no BYE, no late publication — and the operation settles canceled.
// The wire-teardown-only subtest ends just the operation's
// wire-cleanup window, so the terminal outcome must come from the
// forced commit flag, not the operation context.
func TestInviteOperation_ForcedCloseStopsQueuedAck(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		wireOnly bool // endWire alone; the full Close runs in cleanup
		ackErr   bool // ACK send reports the cancellation; nil models an admitted successful send
	}{
		{name: "forced close", ackErr: true},
		{name: "wire teardown only", wireOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				timing := sip.TimingConfig{T1: 50 * time.Millisecond, T4: 100 * time.Millisecond}
				fx := newInviteMemFixture(t, Options{})

				ackSeen := make(chan struct{}, 1)
				var ackCanceled atomic.Bool
				release := make(chan struct{})
				open := sync.OnceFunc(func() { close(release) })
				t.Cleanup(open)
				capture := fx.tp.send
				fx.tp.send = func(ctx context.Context, req *sip.RequestEnvelope) error {
					if req.Method().Equal(sip.RequestMethodAck) &&
						memToTag(req.Message()) == "tagA" {
						select {
						case ackSeen <- struct{}{}:
						default:
						}
						select {
						case <-ctx.Done():
							ackCanceled.Store(true)
							if tc.ackErr {
								return errors.Wrap(ctx.Err())
							}
							return nil
						case <-release:
						}
					}
					return capture(ctx, req)
				}

				op, err := fx.ua.DoInvite(
					sip.ContextWithElement(t.Context(), fx.elm),
					inviteAttemptTarget(memPeerAddr),
					InviteOptions{Timing: timing, Offer: memOffer},
				)
				if err != nil {
					t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
				}
				inv := fx.next(t, sip.RequestMethodInvite, "")

				// The first 2xx parks the coordinator inside A's ACK
				// send.
				feed(t, inv, taggedRes(t, inv, sip.ResponseStatusOK, "tagA", memAnswer))
				testutil.WaitClosed(t, ackSeen, "ACK send attempt")

				// The sibling 2xx reaches the transaction and the
				// observation queue while the ACK send is still
				// blocked.
				feed(t, inv, taggedRes(t, inv, sip.ResponseStatusOK, "tagB", memAnswer))
				synctest.Wait()
				op.obs.mu.Lock()
				queued := len(op.obs.queue)
				op.obs.mu.Unlock()
				if queued == 0 {
					t.Fatal("sibling 2xx never reached the observation queue")
				}

				if tc.wireOnly {
					op.endWire()
				} else if err := fx.ua.Close(); err != nil {
					t.Fatalf("UserAgent.Close() error = %v, want nil", err)
				}
				synctest.Wait()
				if !ackCanceled.Load() {
					t.Fatal("in-flight ACK send context never observed forced cancellation")
				}
				open()
				synctest.Wait()

				fx.quiet(t, "after forced teardown")
				res, err := op.Wait(t.Context())
				if !errors.Is(err, ErrCanceled) {
					t.Fatalf("InviteOperation.Wait() error = %v, want %v", err, ErrCanceled)
				}
				if res != nil {
					t.Fatalf("InviteOperation.Wait() response = %v, want nil for a canceled operation", res)
				}
				if got := len(op.Sessions()); got != 0 {
					t.Fatalf("InviteOperation.Sessions() len = %d after forced teardown, want 0", got)
				}
				testutil.WaitClosed(t, op.exited, "op.exited")
			})
		})
	}
}

// TestInviteOperation_ReleasesResponseState covers the operation's
// exit retaining no response-observation state: once the response
// window closes, the branch map and the event queue are released while
// the published session, its live dialog, and the recorded outcome
// stay usable.
func TestInviteOperation_ReleasesResponseState(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		timing := sip.TimingConfig{T1: 50 * time.Millisecond, T4: 100 * time.Millisecond}
		fx := newInviteMemFixture(t, Options{})

		op, err := fx.ua.DoInvite(
			sip.ContextWithElement(t.Context(), fx.elm),
			inviteAttemptTarget(memPeerAddr),
			InviteOptions{Timing: timing, Offer: memOffer},
		)
		if err != nil {
			t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
		}
		inv := fx.next(t, sip.RequestMethodInvite, "")

		res := taggedRes(t, inv, sip.ResponseStatusOK, "tagA", memAnswer)
		feed(t, inv, res)
		fx.next(t, sip.RequestMethodAck, "tagA")
		synctest.Wait()
		if got := len(op.Sessions()); got != 1 {
			t.Fatalf("InviteOperation.Sessions() len = %d, want 1", got)
		}

		// A replayed 2xx still works while observation stays live: the
		// prepared ACK is re-sent without another publication.
		feed(t, inv, res)
		fx.next(t, sip.RequestMethodAck, "tagA")
		synctest.Wait()
		if got := len(op.Sessions()); got != 1 {
			t.Fatalf("InviteOperation.Sessions() len = %d after replay, want 1", got)
		}

		// Timer M ends the response window: the operation exits and
		// releases every branch and event record.
		time.Sleep(timing.TimeM() + time.Millisecond)
		synctest.Wait()
		testutil.WaitClosed(t, op.exited, "op.exited")
		op.mu.Lock()
		branches := len(op.branches)
		op.mu.Unlock()
		if branches != 0 {
			t.Fatalf("op.branches retained %d entries after exit, want released", branches)
		}
		op.obs.mu.Lock()
		queued := len(op.obs.queue)
		op.obs.mu.Unlock()
		if queued != 0 {
			t.Fatalf("op.obs.queue retained %d events after exit, want released", queued)
		}

		res2, err := op.Wait(t.Context())
		if err != nil || res2 == nil || !res2.Status().Equal(sip.ResponseStatusOK) {
			t.Fatalf("InviteOperation.Wait() = %v, %v, want the accepted 200", res2, err)
		}
		sess, err := op.First(t.Context())
		if err != nil {
			t.Fatalf("InviteOperation.First() error = %v, want the published session", err)
		}
		if got := len(op.Sessions()); got != 1 {
			t.Fatalf("InviteOperation.Sessions() len = %d, want 1", got)
		}
		select {
		case <-sess.Dialog().Done():
			t.Fatal("published dialog finished with the operation")
		default:
		}
	})
}

// TestInviteOperation_IndependentForkCleanup covers fork cleanup
// independence: while one branch's BYE exchange waits for its final
// response, a usable sibling still ACKs and publishes its session, and
// the operation completes once the pending cleanup settles — all
// inside the virtual clock so no scheduler or socket timing matters.
func TestInviteOperation_IndependentForkCleanup(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		timing := sip.TimingConfig{T1: 50 * time.Millisecond, T4: 100 * time.Millisecond}
		fx := newInviteMemFixture(t, Options{
			Negotiator: &offerSpy{onAnswer: func(_ context.Context, id dialog.ID, _ Body) error {
				if id.RemoteTag == "tagB" {
					return errors.Error("answer rejected")
				}
				return nil
			}},
		})

		op, err := fx.ua.DoInvite(
			sip.ContextWithElement(t.Context(), fx.elm),
			inviteAttemptTarget(memPeerAddr),
			InviteOptions{Timing: timing, Offer: memOffer},
		)
		if err != nil {
			t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
		}
		inv := fx.next(t, sip.RequestMethodInvite, "")

		// The rejected fork is ACKed then BYE'd; its BYE final stays
		// withheld while the sibling works.
		feed(t, inv, taggedRes(t, inv, sip.ResponseStatusOK, "tagB", memAnswer))
		fx.next(t, sip.RequestMethodAck, "tagB")
		byeB := fx.next(t, sip.RequestMethodBye, "tagB")

		feed(t, inv, taggedRes(t, inv, sip.ResponseStatusOK, "tagC", memAnswer))
		fx.next(t, sip.RequestMethodAck, "tagC")
		sess, err := op.First(t.Context())
		if err != nil {
			t.Fatalf("InviteOperation.First() error = %v, want the usable sibling session", err)
		}
		if id := sess.Dialog().ID(); id.RemoteTag != "tagC" {
			t.Fatalf("published session remote tag = %q, want tagC", id.RemoteTag)
		}
		if st := inv.tx.State(); st != sip.TransactionStateAccepted {
			t.Fatalf("INVITE transaction state = %v, want %v", st, sip.TransactionStateAccepted)
		}
		fx.quiet(t, "while the B BYE is pending")

		// Answering B's BYE lets the cleanup finish; Timer M then ends
		// observation and the operation reports its accepted outcome.
		feed(t, byeB, resOK(t, byeB))
		time.Sleep(timing.TimeM() + time.Millisecond)
		synctest.Wait()
		res, err := op.Wait(t.Context())
		if err != nil {
			t.Fatalf("InviteOperation.Wait() error = %v, want nil", err)
		}
		if res == nil || !res.Status().Equal(sip.ResponseStatusOK) {
			t.Fatalf("InviteOperation.Wait() response = %v, want the accepted 200", res)
		}
	})
}

// resOK builds an untagged 200 reply to a captured in-dialog request.
func resOK(tb testing.TB, wreq inviteWireReq) *sip.ResponseEnvelope {
	tb.Helper()

	res, err := wreq.env.NewResponse(sip.ResponseStatusOK)
	if err != nil {
		tb.Fatalf("sip.RequestEnvelope.NewResponse(200) error = %v, want nil", err)
	}
	return res
}

// TestInviteOperation_AckGateExpiresWithoutBye covers the UAC
// close-gate deadline on a registered dialog whose initial ACK was
// marked pending but never reported sent: the parked Terminate opens
// no BYE exchange — nothing reaches the wire — and the gate budget
// expires into a local deadline finish that retires the route.
func TestInviteOperation_AckGateExpiresWithoutBye(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		timing := sip.TimingConfig{T1: 50 * time.Millisecond, T4: 100 * time.Millisecond}
		fx := newInviteMemFixture(t, Options{})

		invite := sessInvite(t, "ack-gate@example.test")
		res := sessInviteRes(t, invite, sip.ResponseStatusOK)
		dlg, err := dialog.NewUAC(fx.elm, invite, res)
		if err != nil {
			t.Fatalf("dialog.NewUAC() error = %v, want nil", err)
		}
		dialogcore.SetTiming(dlg, timing)
		dialogcore.SetUACAckPending(dlg)
		if err := fx.ua.dlgMng.RegisterDialog(dlg); err != nil {
			t.Fatalf("dialog.Manager.RegisterDialog() error = %v, want nil", err)
		}

		termRes := make(chan error, 1)
		go func() { termRes <- dlg.Terminate(t.Context(), nil) }()
		synctest.Wait()

		// Just short of the gate budget nothing may commit or leave
		// the transport.
		time.Sleep(timing.TimeL() + timing.TimeF() - time.Millisecond)
		synctest.Wait()
		select {
		case <-dlg.Done():
			t.Fatal("dialog finished before the gate deadline")
		default:
		}
		time.Sleep(2 * time.Millisecond)
		synctest.Wait()
		outcome := testutil.WaitResult(t, termRes, "dlg.Terminate result")
		if !errors.Is(outcome, context.DeadlineExceeded) {
			t.Fatalf("dialog.Dialog.Terminate() error = %v, want %v", outcome, context.DeadlineExceeded)
		}
		fx.quiet(t, "gate expiry")
		if _, ok := fx.ua.dlgMng.LookupDialog(dlg.ID()); ok {
			t.Fatal("route still visible after the gate-deadline finish")
		}
	})
}

func TestInviteOperation_AckEvidence(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fx := newInviteMemFixture(t, Options{})
		op, err := fx.ua.DoInvite(sip.ContextWithElement(t.Context(), fx.elm),
			inviteAttemptTarget(memPeerAddr), InviteOptions{Offer: memOffer})
		if err != nil {
			t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
		}
		inv := fx.next(t, sip.RequestMethodInvite, "")
		res := taggedRes(t, inv, sip.ResponseStatusOK, "tagA", memAnswer)
		for range 2 {
			feed(t, inv, res)
			fx.next(t, sip.RequestMethodAck, "tagA")
			synctest.Wait()
			sessions := op.Sessions()
			if len(sessions) != 1 {
				t.Fatalf("InviteOperation.Sessions() count = %d, want 1", len(sessions))
			}
			dlg := sessions[0].Dialog()
			if err := dlg.SendAck(t.Context()); !errors.Is(err, dialog.ErrInvalidState) {
				t.Fatalf("dialog.Dialog.SendAck() on managed branch error = %v, want dialog.ErrInvalidState", err)
			}
			if snap, err := dlg.Snapshot(); err != nil || !snap.Restorable() || snap.Revision != 1 {
				t.Fatalf("dialog.Dialog.Snapshot() after managed ACK = %+v, %v, want restorable revision 1, nil", snap, err)
			}
		}
	})
}

// TestInviteOperation_ByeWaitsForAck parks the first ACK send inside the
// transport hook and checks that an in-dialog request is rejected before
// the ACK lands, and that a parked Terminate emits exactly one BYE only
// after the send gate opens.
func TestInviteOperation_ByeWaitsForAck(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		fx := newInviteMemFixture(t, Options{})

		// Hold the first ACK send inside the transport hook until the
		// test releases the barrier.
		holdAck := make(chan struct{})
		ackEntered := make(chan struct{})
		release := sync.OnceFunc(func() { close(holdAck) })
		defer release()
		capture := fx.tp.send
		var first sync.Once
		fx.tp.send = func(ctx context.Context, req *sip.RequestEnvelope) error {
			if req.Method().Equal(sip.RequestMethodAck) {
				first.Do(func() { close(ackEntered); <-holdAck })
			}
			return capture(ctx, req)
		}
		dlgs := make(chan *dialog.Dialog, 4)
		t.Cleanup(fx.ua.BindDialogHandler(DialogHandlerFunc(func(_ context.Context, d *dialog.Dialog) { dlgs <- d })))

		if _, err := fx.ua.DoInvite(
			sip.ContextWithElement(ctx, fx.elm),
			inviteAttemptTarget(memPeerAddr),
			InviteOptions{Timing: sip.TimingConfig{T1: 50 * time.Millisecond}},
		); err != nil {
			t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
		}
		inv := fx.next(t, sip.RequestMethodInvite, "")
		feed(t, inv, taggedRes(t, inv, sip.ResponseStatusOK, "tagB", Body{}))
		dlgB := testutil.WaitResult(t, dlgs, "B setup")
		testutil.WaitClosed(t, ackEntered, "ACK send entered")
		if snap, err := dlgB.Snapshot(); snap != nil || !errors.Is(err, dialog.ErrSnapshotUnstable) {
			t.Fatalf("dialog.Dialog.Snapshot() before handoff = %+v, %v, want nil, dialog.ErrSnapshotUnstable", snap, err)
		}

		// An ordinary in-dialog request is rejected while the initial ACK
		// is pending — before it can consume a CSeq number.
		seqBefore := dlgB.LocalCSeq()
		if _, err := dlgB.DoRequest(ctx, sip.RequestMethodInfo); err == nil {
			t.Error("dialog.Dialog.DoRequest(INFO) on dlgB = nil error, want rejection while ACK pending")
		} else if !errors.Is(err, dialog.ErrInvalidState) {
			t.Errorf("dialog.Dialog.DoRequest(INFO) on dlgB error = %v, want dialog.ErrInvalidState", err)
		}
		if got := dlgB.LocalCSeq(); got != seqBefore {
			t.Fatalf("dlgB dialog.Dialog.LocalCSeq() = %d after gated rejection, want %d (no allocation)", got, seqBefore)
		}

		// A termination started on the registered branch emits no BYE
		// until the ACK send succeeds, then exactly one.
		termDone := make(chan error, 1)
		go func() { termDone <- dlgB.Terminate(ctx, nil) }()
		synctest.Wait()
		fx.quiet(t, "while ACK held")

		release()
		fx.next(t, sip.RequestMethodAck, "tagB")
		bye := fx.next(t, sip.RequestMethodBye, "tagB")
		feed(t, bye, resOK(t, bye))
		if err := testutil.WaitResult(t, termDone, "Terminate result"); err != nil {
			t.Errorf("dialog.Dialog.Terminate() on dlgB error = %v, want nil", err)
		}
		synctest.Wait()
		fx.quiet(t, "after BYE settled")
	})
}
