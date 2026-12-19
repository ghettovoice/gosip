package useragent

import (
	"context"
	"net/netip"
	"sync/atomic"
	"testing"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/sip"
)

var errClaimNext = errors.New("next interceptor reached")

func newClaimTestReq(tb testing.TB, method sip.RequestMethod) *sip.RequestEnvelope {
	tb.Helper()

	target := &sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("example.com")}
	caller := &sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("voip.test")}
	req, err := sip.NewRequest(method, target, caller, target)
	if err != nil {
		tb.Fatalf("sip.NewRequest(%q) error = %v, want nil", method, err)
	}
	return sip.NewRequestEnvelope(req).
		SetTransport(sip.UDPMetadata()).
		SetRemoteAddr(netip.MustParseAddrPort("127.0.0.1:5060")).
		SetLocalAddr(netip.MustParseAddrPort("127.0.0.1:5061"))
}

func TestUserAgent_Claiming(t *testing.T) {
	t.Parallel()

	aor := sessAOR(t)
	tests := []struct {
		name            string
		method          sip.RequestMethod
		onMessage       bool
		onOptions       bool
		disableAutoOpts bool
		closed          bool
		zero            bool
		foreign         bool
		wantErr         error
		wantCalls       int
	}{
		{name: "message without handler passes through", method: sip.RequestMethodMessage, wantErr: errClaimNext},
		{name: "options without auto answer passes through", method: sip.RequestMethodOptions, disableAutoOpts: true, wantErr: errClaimNext},
		{name: "ack passes through", method: sip.RequestMethodAck, onMessage: true, wantErr: errClaimNext},
		{name: "cancel passes through", method: sip.RequestMethodCancel, onMessage: true, wantErr: errClaimNext},
		{name: "unknown method passes through", method: sip.RequestMethod("FOO"), onMessage: true, onOptions: true, wantErr: errClaimNext},
		{name: "closed passes through", method: sip.RequestMethodMessage, onMessage: true, closed: true, wantErr: errClaimNext},
		{name: "zero value passes through", method: sip.RequestMethodMessage, zero: true, wantErr: errClaimNext},
		{name: "message claimed without context element", method: sip.RequestMethodMessage, onMessage: true, wantCalls: 1},
		{name: "options claimed without context element", method: sip.RequestMethodOptions, onOptions: true, wantCalls: 1},
		{name: "options auto answer claimed without context element", method: sip.RequestMethodOptions},
		{name: "foreign element passes through", method: sip.RequestMethodMessage, onMessage: true, foreign: true, wantErr: errClaimNext},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var ua *UserAgent
			var handlerCalls atomic.Int32
			handler := RequestHandler(func(ctx context.Context, in *IncomingMessage) error {
				handlerCalls.Add(1)
				if got, _ := sip.ElementFromContext(ctx); got != ua.elm {
					t.Errorf("handler context element = %v, want the owning user agent element", got)
				}
				return in.Respond(ctx, sip.ResponseStatusOK)
			})

			if tt.zero {
				ua = new(UserAgent)
			} else {
				opts := Options{
					AOR:                      aor,
					DisableOptionsAutoAnswer: tt.disableAutoOpts,
					Transports:               []sip.Transport{&recordingTransp{meta: sip.UDPMetadata()}},
				}
				if tt.onMessage {
					opts.OnMessage = handler
				}
				if tt.onOptions {
					opts.OnOptions = handler
				}
				var err error
				ua, err = New(opts)
				if err != nil {
					t.Fatalf("New() error = %v, want nil", err)
				}
				t.Cleanup(func() { _ = ua.Close() })
				if err := ua.Start(t.Context()); err != nil {
					t.Fatalf("UserAgent.Start() error = %v, want nil", err)
				}
				if tt.closed {
					if err := ua.Close(); err != nil {
						t.Fatalf("UserAgent.Close() error = %v, want nil", err)
					}
				}
			}

			ctx := t.Context()
			if tt.foreign {
				// A foreign element marker — one that does not even carry
				// the request's UDP transport — must pass the request
				// through untouched instead of claiming it.
				foreignElm := &sip.Element{}
				t.Cleanup(func() { _ = foreignElm.Close() })
				ctx = sip.ContextWithElement(ctx, foreignElm)
			}
			req := newClaimTestReq(t, tt.method)
			var nextCalls atomic.Int32
			var gotReq *sip.RequestEnvelope
			var sameCtx atomic.Bool
			next := sip.RequestReceiverFunc(func(nextCtx context.Context, nextReq *sip.RequestEnvelope) error {
				nextCalls.Add(1)
				gotReq = nextReq
				sameCtx.Store(nextCtx == ctx)
				return errClaimNext
			})

			err := ua.interceptInboundRequest(ctx, next, req)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("UserAgent.interceptInboundRequest() error = %v, want %v", err, tt.wantErr)
			}
			if errors.Is(err, errClaimNext) && (nextCalls.Load() != 1 || gotReq != req || !sameCtx.Load()) {
				t.Fatal("pass-through replaced the request envelope or context")
			}
			if tt.wantErr == nil && nextCalls.Load() != 0 {
				t.Errorf("next receiver calls = %d, want 0 for a claimed request", nextCalls.Load())
			}
			if got := handlerCalls.Load(); got != int32(tt.wantCalls) {
				t.Errorf("handler calls = %d, want %d", got, tt.wantCalls)
			}
		})
	}
}

func claimInviteReq(tb testing.TB, toTag string) *sip.RequestEnvelope {
	tb.Helper()

	target := &sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("example.com")}
	caller := &sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("voip.test")}
	req, err := sip.NewRequest(sip.RequestMethodInvite, target, caller, target, sip.RequestOptions{RemoteTag: toTag})
	if err != nil {
		tb.Fatalf("sip.NewRequest(INVITE) error = %v, want nil", err)
	}
	return sip.NewRequestEnvelope(req).
		SetTransport(sip.UDPMetadata()).
		SetRemoteAddr(netip.MustParseAddrPort("127.0.0.1:5060")).
		SetLocalAddr(netip.MustParseAddrPort("127.0.0.1:5061"))
}

func claimCallID(tb testing.TB, req *sip.RequestEnvelope) string {
	tb.Helper()
	callID, ok := req.Headers().CallID()
	if !ok {
		tb.Fatal("request has no Call-ID header")
	}
	return string(callID)
}

func TestIncomingInvite_Claim(t *testing.T) {
	t.Parallel()

	aor := sessAOR(t)

	t.Run("unclaimed without handler reaches next unchanged", func(t *testing.T) {
		t.Parallel()

		ua, err := New(Options{AOR: aor})
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		t.Cleanup(func() { _ = ua.Close() })
		ctx := t.Context()
		req := claimInviteReq(t, "")
		var nextCalls atomic.Int32
		var gotReq *sip.RequestEnvelope
		next := sip.RequestReceiverFunc(func(_ context.Context, nextReq *sip.RequestEnvelope) error {
			nextCalls.Add(1)
			gotReq = nextReq
			return errClaimNext
		})
		if err := ua.interceptInboundRequest(ctx, next, req); !errors.Is(err, errClaimNext) {
			t.Fatalf("UserAgent.interceptInboundRequest() error = %v, want %v", err, errClaimNext)
		}
		if got := nextCalls.Load(); got != 1 {
			t.Errorf("next receiver calls = %d, want 1", got)
		}
		if gotReq != req {
			t.Error("next receiver request changed, want the same envelope")
		}
	})

	t.Run("claimed invite invokes handler once", func(t *testing.T) {
		t.Parallel()

		var calls atomic.Int32
		gotIn := make(chan *IncomingInvite, 1)
		ua, err := New(Options{
			AOR: aor,
			OnInvite: func(_ context.Context, in *IncomingInvite) {
				calls.Add(1)
				gotIn <- in
			},
		})
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		t.Cleanup(func() { _ = ua.Close() })
		if err := ua.elm.TrackTransport(&recordingTransp{meta: sip.UDPMetadata()}); err != nil {
			t.Fatalf("sip.Element.TrackTransport() error = %v, want nil", err)
		}
		ctx := t.Context()
		req := claimInviteReq(t, "")
		var nextCalls atomic.Int32
		next := sip.RequestReceiverFunc(func(context.Context, *sip.RequestEnvelope) error {
			nextCalls.Add(1)
			return errClaimNext
		})
		if err := ua.interceptInboundRequest(ctx, next, req); err != nil {
			t.Fatalf("UserAgent.interceptInboundRequest() error = %v, want nil", err)
		}
		if got := calls.Load(); got != 1 {
			t.Errorf("opts.OnInvite calls = %d, want 1", got)
		}
		if got := nextCalls.Load(); got != 0 {
			t.Errorf("next receiver calls = %d, want 0", got)
		}
		in := testutil.WaitResult(t, gotIn, "incoming INVITE")
		if got, want := claimCallID(t, in.Request()), claimCallID(t, req); got != want {
			t.Errorf("IncomingInvite.Request() on in Call-ID = %q, want %q", got, want)
		}
		if err := ua.interceptInboundRequest(ctx, next, req); err != nil {
			t.Fatalf("duplicate INVITE interception error = %v, want nil", err)
		}
		if got := calls.Load(); got != 1 {
			t.Errorf("opts.OnInvite calls after duplicate = %d, want 1", got)
		}
		if got := nextCalls.Load(); got != 0 {
			t.Errorf("next receiver calls after duplicate = %d, want 0", got)
		}
	})

	t.Run("tagged invite falls through", func(t *testing.T) {
		t.Parallel()

		var calls atomic.Int32
		ua, err := New(Options{
			AOR: aor,
			OnInvite: func(context.Context, *IncomingInvite) {
				calls.Add(1)
			},
		})
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		t.Cleanup(func() { _ = ua.Close() })
		ctx := t.Context()
		req := claimInviteReq(t, "foreign")
		var nextCalls atomic.Int32
		next := sip.RequestReceiverFunc(func(context.Context, *sip.RequestEnvelope) error {
			nextCalls.Add(1)
			return errClaimNext
		})
		if err := ua.interceptInboundRequest(ctx, next, req); !errors.Is(err, errClaimNext) {
			t.Fatalf("UserAgent.interceptInboundRequest() error = %v, want %v", err, errClaimNext)
		}
		if got := calls.Load(); got != 0 {
			t.Errorf("opts.OnInvite calls = %d, want 0", got)
		}
		if got := nextCalls.Load(); got != 1 {
			t.Errorf("next receiver calls = %d, want 1", got)
		}
	})
}
