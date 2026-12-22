package useragent_test

import (
	"context"
	"net/netip"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/pkg/errclass"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/useragent"
	"github.com/ghettovoice/gosip/uri"
)

// collectAllow flattens every Allow header element of res into a single
// method list.
func collectAllow(res *sip.ResponseEnvelope) header.Allow {
	var allow header.Allow
	for _, h := range res.Headers().Get("Allow") {
		if a, ok := h.(header.Allow); ok {
			allow = append(allow, a...)
		}
	}
	return allow
}

func TestUserAgent_DoOptionsOperation_Integration(t *testing.T) {
	t.Parallel()

	t.Run("user agent to user agent", func(t *testing.T) {
		t.Parallel()

		contact, err := sip.ParseURI("sip:alice@pc.ua.test")
		if err != nil {
			t.Fatalf("sip.ParseURI() error = %v, want nil", err)
		}
		fxA := newMsgSender(t)

		// The capture probe is a configured endpoint component, so it
		// observes the OPTIONS request before the private user-agent
		// adapter and still passes it to the auto answer.
		reqCh := make(chan *sip.RequestEnvelope, 1)
		probe := sip.InboundRequestInterceptorFunc(func(ctx context.Context, next sip.RequestReceiver, req *sip.RequestEnvelope) error {
			reqCh <- req
			return next.RecvRequest(ctx, req)
		})

		bob, err := sip.ParseURI("sip:bob@ua.test")
		if err != nil {
			t.Fatalf("sip.ParseURI() error = %v, want nil", err)
		}
		endpointB := newWireUAWithLocContact(t, bob, useragent.Options{
			OnMessage:  noopReqHandler,
			Components: []sip.ElementComponent{probe},
		})

		ctx := t.Context()
		op, err := fxA.ua.DoOptions(ctx, uriFor(endpointB.addr))
		if err != nil {
			t.Fatalf("UserAgent.DoOptions() on uaA error = %v, want nil", err)
		}
		if op == nil {
			t.Fatal("UserAgent.DoOptions() on uaA op = nil, want non-nil")
		}

		var captured *sip.RequestEnvelope
		select {
		case captured = <-reqCh:
		case <-time.After(wireReadTimeout):
			t.Fatal("capture probe did not observe the OPTIONS request")
		}

		// The OPTIONS request carries no body, and it carries a Contact
		// only because the sender user agent configured one.
		if got := len(captured.Body()); got != 0 {
			t.Errorf("captured OPTIONS body length = %d, want 0", got)
		}
		contacts := slices.Collect(captured.Headers().Contacts())
		if len(contacts) != 1 {
			t.Fatalf("captured OPTIONS carried %d Contact headers, want 1", len(contacts))
		}
		if !contacts[0].URI.Equal(contact) {
			t.Errorf("Contact URI = %v, want %v", contacts[0].URI, contact)
		}

		res, err := op.Wait(ctx)
		if err != nil {
			t.Fatalf("OptionsOperation.Wait() error = %v, want nil", err)
		}
		if got := res.Status(); got != sip.ResponseStatusOK {
			t.Fatalf("OptionsOperation.Wait() status = %v, want %v", got, sip.ResponseStatusOK)
		}

		// The auto answer advertises uaB's own methods: the MESSAGE
		// handler and the OPTIONS auto answer.
		wantAllow := header.Allow{sip.RequestMethodMessage, sip.RequestMethodOptions, sip.RequestMethodBye}
		if diff := cmp.Diff(wantAllow, collectAllow(res)); diff != "" {
			t.Fatalf("Allow header mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("request contact follows configuration", func(t *testing.T) {
		t.Parallel()

		contact, err := sip.ParseURI("sip:alice@pc.ua.test")
		if err != nil {
			t.Fatalf("sip.ParseURI() error = %v, want nil", err)
		}

		tests := []struct {
			name         string
			contact      *sip.URI
			wantDerived  bool
			outboundOnly bool
		}{
			{name: "configured contact is carried", contact: contact},
			{name: "derived contact is carried", wantDerived: true},
			{name: "outbound only without contact carries none", outboundOnly: true},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()

				var ua *useragent.UserAgent
				var bound netip.AddrPort
				if tt.outboundOnly {
					var err error
					ua, err = useragent.New(msgAOR(t))
					if err != nil {
						t.Fatalf("New() error = %v, want nil", err)
					}
					t.Cleanup(func() { _ = ua.Close() })
					if err := ua.Start(t.Context()); err != nil {
						t.Fatalf("UserAgent.Start() error = %v, want nil", err)
					}
				} else {
					endpoint := newWireUA(t, msgAOR(t), useragent.Options{Contact: tt.contact})
					ua, bound = endpoint.ua, endpoint.addr
				}
				peer := newRawPeer(t)
				target := uriFor(msgPeerAddr(t, peer))

				ctx := t.Context()
				op, err := ua.DoOptions(ctx, target)
				if err != nil {
					t.Fatalf("UserAgent.DoOptions() error = %v, want nil", err)
				}
				if op == nil {
					t.Fatal("UserAgent.DoOptions() op = nil, want non-nil")
				}

				captured, src := readReq(t, peer)
				if mtd := captured.Method(); !mtd.Equal(sip.RequestMethodOptions) {
					t.Errorf("captured method = %v, want %v", mtd, sip.RequestMethodOptions)
				}
				if !captured.URI().Equal(target) {
					t.Errorf("captured URI = %v, want %v", captured.URI(), target)
				}
				if got := len(captured.Body()); got != 0 {
					t.Errorf("captured OPTIONS body length = %d, want 0", got)
				}
				if _, ok := captured.Headers().ContentType(); ok {
					t.Error("captured OPTIONS carried a Content-Type header, want none")
				}

				contacts := slices.Collect(captured.Headers().Contacts())
				want := tt.contact
				if tt.wantDerived {
					want = &sip.URI{
						User: sip.MakeUserInfo("alice"),
						Addr: sip.MakeHostPortAddr(bound.Addr().String(), bound.Port()),
					}
				}
				switch {
				case want == nil:
					if len(contacts) != 0 {
						t.Fatalf("captured OPTIONS carried %d Contact headers, want 0", len(contacts))
					}
				case len(contacts) != 1:
					t.Fatalf("captured OPTIONS carried %d Contact headers, want 1", len(contacts))
				case !contacts[0].URI.Equal(want):
					t.Errorf("Contact URI = %v, want %v", contacts[0].URI, want)
				}

				replyPeerRes(t, peer, captured, src, sip.ResponseStatusOK)
				res, err := op.Wait(t.Context())
				if err != nil {
					t.Fatalf("OptionsOperation.Wait() error = %v, want nil", err)
				}
				if got := res.Status(); got != sip.ResponseStatusOK {
					t.Fatalf("OptionsOperation.Wait() status = %v, want %v", got, sip.ResponseStatusOK)
				}
			})
		}
	})

	t.Run("progress and completion callbacks", func(t *testing.T) {
		t.Parallel()

		fx := newMsgSender(t)
		peer := newRawPeer(t)
		progCh := make(chan sip.ResponseStatus, 4)
		var progressCalls atomic.Int32
		complete := make(chan struct{}, 1)

		ctx := t.Context()
		op, err := fx.ua.DoOptions(ctx, uriFor(msgPeerAddr(t, peer)), useragent.OptionsOperationOptions{
			OnProgress: func(_ context.Context, res *sip.ResponseEnvelope) {
				progressCalls.Add(1)
				progCh <- res.Status()
				// The callback owns a cloned envelope: mutating it
				// must never reach the operation's outcome.
				res.WithMessage(func(msg *sip.Response) {
					msg.Status = sip.ResponseStatusBusyHere
				})
			},
			OnComplete: func(_ context.Context, _ useragent.Result) {
				complete <- struct{}{}
			},
		})
		if err != nil {
			t.Fatalf("UserAgent.DoOptions() error = %v, want nil", err)
		}
		if op == nil {
			t.Fatal("UserAgent.DoOptions() op = nil, want non-nil")
		}

		captured, src := readReq(t, peer)
		replyPeerRes(t, peer, captured, src, sip.ResponseStatusSessionProgress)

		select {
		case sts := <-progCh:
			if sts != sip.ResponseStatusSessionProgress {
				t.Fatalf("progress status = %v, want %v", sts, sip.ResponseStatusSessionProgress)
			}
		case <-time.After(wireReadTimeout):
			t.Fatal("opts.OnProgress not called for the provisional response")
		}

		// The provisional response is progress only: the operation
		// stays pending until the final response arrives. The
		// provisional's progress callback already ran, so nothing is
		// left that could resolve the operation.
		select {
		case <-op.Done():
			t.Fatal("OptionsOperation.Done() closed after a provisional response")
		default:
		}

		replyPeerRes(t, peer, captured, src, sip.ResponseStatusOK)
		res, err := op.Wait(t.Context())
		if err != nil || res.Status() != sip.ResponseStatusOK {
			t.Fatalf("OptionsOperation.Wait() = %v, %v, want 200", res, err)
		}

		// Outcome publication precedes the completion callback, so the
		// barrier channel — not Done or Wait — proves OnComplete ran.
		select {
		case <-complete:
		case <-time.After(2 * time.Second):
			t.Fatal("opts.OnComplete never fired")
		}
		if got := progressCalls.Load(); got != 1 {
			t.Fatalf("opts.OnProgress calls = %d, want 1", got)
		}
	})

	t.Run("bare final response emits no progress", func(t *testing.T) {
		t.Parallel()

		fx := newMsgSender(t)
		peer := newRawPeer(t)
		var progressCalls atomic.Int32

		ctx := t.Context()
		op, err := fx.ua.DoOptions(ctx, uriFor(msgPeerAddr(t, peer)), useragent.OptionsOperationOptions{
			OnProgress: func(_ context.Context, _ *sip.ResponseEnvelope) {
				progressCalls.Add(1)
			},
		})
		if err != nil {
			t.Fatalf("UserAgent.DoOptions() error = %v, want nil", err)
		}
		if op == nil {
			t.Fatal("UserAgent.DoOptions() op = nil, want non-nil")
		}

		captured, src := readReq(t, peer)
		replyPeerRes(t, peer, captured, src, sip.ResponseStatusOK)

		res, err := op.Wait(t.Context())
		if err != nil {
			t.Fatalf("OptionsOperation.Wait() error = %v, want nil", err)
		}
		if got := res.Status(); got != sip.ResponseStatusOK {
			t.Fatalf("OptionsOperation.Wait() status = %v, want %v", got, sip.ResponseStatusOK)
		}
		if got := progressCalls.Load(); got != 0 {
			t.Fatalf("opts.OnProgress calls = %d, want 0", got)
		}
	})

	t.Run("synchronous failures", func(t *testing.T) {
		t.Parallel()

		fx := newMsgSender(t)
		peer := newRawPeer(t)
		// The tap counts every send attempt: a synchronous rejection
		// must start no worker, so the count stays at zero.
		tap := newWireTap(t, fx.elm)
		elmCtx := t.Context()
		target := uriFor(msgPeerAddr(t, peer))

		closedUA, err := useragent.New(msgAOR(t))
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		if err := closedUA.Close(); err != nil {
			t.Fatalf("UserAgent.Close() on closedUA error = %v, want nil", err)
		}
		unstartedUA, err := useragent.New(msgAOR(t))
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}

		var nilSIPURI *uri.SIP
		tests := []struct {
			name   string
			ua     *useragent.UserAgent
			ctx    context.Context
			target sip.AnyURI
			want   error
			class  func(error) bool
		}{
			{
				name: "nil target",
				want: useragent.ErrInvalidRequest,
			},
			{
				name:   "typed nil target",
				target: nilSIPURI,
				want:   useragent.ErrInvalidRequest,
			},
			{
				name:   "invalid target",
				target: &uri.SIP{},
				want:   useragent.ErrInvalidRequest,
			},
			{
				name:   "unstarted user agent",
				ua:     unstartedUA,
				target: target,
				want:   useragent.ErrNotStarted,
			},
			{
				name:   "zero user agent",
				ua:     &useragent.UserAgent{},
				target: target,
				want:   useragent.ErrClosed,
				class:  errclass.IsClosed,
			},
			{
				name:   "closed user agent",
				ua:     closedUA,
				target: target,
				want:   useragent.ErrClosed,
				class:  errclass.IsClosed,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()

				u := tt.ua
				if u == nil {
					u = fx.ua
				}
				ctx := tt.ctx
				if ctx == nil {
					ctx = elmCtx
				}

				op, err := u.DoOptions(ctx, tt.target)
				if op != nil {
					t.Fatalf("UserAgent.DoOptions() op = %v, want nil", op)
				}
				if !errors.Is(err, tt.want) {
					t.Fatalf("UserAgent.DoOptions() error = %v, want %v", err, tt.want)
				}
				if tt.class != nil && !tt.class(err) {
					t.Errorf("UserAgent.DoOptions() error = %v does not satisfy the expected class", err)
				}
			})
		}

		// No synchronous rejection may reach the wire: every failing
		// case returns before an operation worker is started.
		if got := len(tap.getReqs()); got != 0 {
			t.Fatalf("outbound request attempts = %d, want 0", got)
		}
	})

	t.Run("pre-canceled context", func(t *testing.T) {
		t.Parallel()

		fx := newMsgSender(t)
		peer := newRawPeer(t)
		tap := newWireTap(t, fx.elm)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		op, err := fx.ua.DoOptions(ctx, uriFor(msgPeerAddr(t, peer)))
		if op != nil {
			t.Fatalf("UserAgent.DoOptions() op = %v, want nil", op)
		}
		if !errors.Is(err, useragent.ErrCanceled) || !errclass.IsCanceled(err) {
			t.Fatalf("UserAgent.DoOptions() error = %v, want canceled %v", err, useragent.ErrCanceled)
		}
		if got := len(tap.getReqs()); got != 0 {
			t.Fatalf("outbound request attempts = %d, want 0", got)
		}
	})
}
