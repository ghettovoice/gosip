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
		wantErr         error
	}{
		{name: "message without handler passes through", method: sip.RequestMethodMessage, wantErr: errClaimNext},
		{name: "options without auto answer passes through", method: sip.RequestMethodOptions, disableAutoOpts: true, wantErr: errClaimNext},
		{name: "ack passes through", method: sip.RequestMethodAck, onMessage: true, wantErr: errClaimNext},
		{name: "cancel passes through", method: sip.RequestMethodCancel, onMessage: true, wantErr: errClaimNext},
		{name: "unknown method passes through", method: sip.RequestMethod("FOO"), onMessage: true, onOptions: true, wantErr: errClaimNext},
		{name: "closed passes through", method: sip.RequestMethodMessage, onMessage: true, closed: true, wantErr: errClaimNext},
		{name: "zero value passes through", method: sip.RequestMethodMessage, zero: true, wantErr: errClaimNext},
		{name: "message claimed", method: sip.RequestMethodMessage, onMessage: true, wantErr: ErrMissingElement},
		{name: "options claimed", method: sip.RequestMethodOptions, onOptions: true, wantErr: ErrMissingElement},
		{name: "options auto answer claimed", method: sip.RequestMethodOptions, wantErr: ErrMissingElement},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var handlerCalls atomic.Int32
			handler := RequestHandler(func(context.Context, *IncomingMessage) error {
				handlerCalls.Add(1)
				return nil
			})

			var ua *UserAgent
			if tt.zero {
				ua = new(UserAgent)
			} else {
				opts := Options{AOR: aor, DisableOptionsAutoAnswer: tt.disableAutoOpts}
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
				if tt.closed {
					if err := ua.Close(); err != nil {
						t.Fatalf("UserAgent.Close() error = %v, want nil", err)
					}
				}
			}

			ctx := t.Context()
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
			if errors.Is(err, ErrMissingElement) && (nextCalls.Load() != 0 || handlerCalls.Load() != 0) {
				t.Fatal("missing-element claim reached next or the handler")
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

//nolint:tparallel // subtests share the synthetic element context
func TestIncomingInvite_Claim(t *testing.T) {
	t.Parallel()

	aor := sessAOR(t)
	elm := &sip.Element{}
	t.Cleanup(func() { _ = elm.Close() })
	if err := elm.TrackTransport(&recordingTransp{meta: sip.UDPMetadata()}); err != nil {
		t.Fatalf("sip.Element.TrackTransport() error = %v, want nil", err)
	}
	ctx := sip.ContextWithElement(t.Context(), elm)

	t.Run("unclaimed without handler reaches next unchanged", func(t *testing.T) { //nolint:paralleltest // shares the synthetic element context
		ua, err := New(Options{AOR: aor})
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		t.Cleanup(func() { _ = ua.Close() })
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

	t.Run("claimed invite invokes handler once", func(t *testing.T) { //nolint:paralleltest // shares the synthetic element context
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

	t.Run("tagged invite falls through", func(t *testing.T) { //nolint:paralleltest // shares the synthetic element context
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
