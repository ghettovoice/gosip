package useragent

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

func endpointDispatchReq(tb testing.TB, method sip.RequestMethod, target *sip.URI) *sip.RequestEnvelope {
	tb.Helper()

	caller, err := sip.ParseURI("sip:bob@example.test")
	if err != nil {
		tb.Fatalf("sip.ParseURI(caller) error = %v, want nil", err)
	}
	callee, err := sip.ParseURI("sip:alice@ua.test")
	if err != nil {
		tb.Fatalf("sip.ParseURI(callee) error = %v, want nil", err)
	}
	req, err := sip.NewRequest(method, target, caller, callee)
	if err != nil {
		tb.Fatalf("sip.NewRequest(%v) error = %v, want nil", method, err)
	}
	return sip.NewRequestEnvelope(req).
		SetTransport(sip.UDPMetadata()).
		SetRemoteAddr(memPeerAddr).
		SetLocalAddr(memLocAddr)
}

func endpointDispatchTarget(tb testing.TB, raw string) *sip.URI {
	tb.Helper()

	target, err := sip.ParseURI(raw)
	if err != nil {
		tb.Fatalf("sip.ParseURI(%q) error = %v, want nil", raw, err)
	}
	return target
}

func endpointResTap(fx *inviteMemFixture) <-chan *sip.ResponseEnvelope {
	responses := make(chan *sip.ResponseEnvelope, 8)
	fx.tp.sendRes = func(_ context.Context, res *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
		responses <- res
		return nil
	}
	return responses
}

func endpointRecvRes(tb testing.TB, responses <-chan *sip.ResponseEnvelope) *sip.ResponseEnvelope {
	tb.Helper()
	select {
	case res := <-responses:
		return res
	default:
		tb.Fatal("no response sent")
		return nil
	}
}

func endpointNoResponse(tb testing.TB, responses <-chan *sip.ResponseEnvelope) {
	tb.Helper()
	select {
	case res := <-responses:
		tb.Fatalf("unexpected response %v", res.Status())
	default:
	}
}

func TestUserAgent_EndpointDispatch(t *testing.T) {
	t.Parallel()

	aor := endpointDispatchTarget(t, "sip:alice@ua.test")
	contact := endpointDispatchTarget(t, "sip:contact@ua.test")
	foreign := endpointDispatchTarget(t, "sip:foreign@example.test")

	for _, tc := range []struct {
		name       string
		method     sip.RequestMethod
		target     *sip.URI
		contact    *sip.URI
		alias      bool
		taggedTo   bool
		wantLocal  bool
		wantReason UnhandledReason
	}{
		{name: "aor message invokes handler", method: sip.RequestMethodMessage, target: aor, wantLocal: true},
		{name: "contact message invokes handler", method: sip.RequestMethodMessage, target: contact, contact: contact, wantLocal: true},
		{name: "alias message invokes handler", method: sip.RequestMethodMessage, target: foreign, alias: true, wantLocal: true},
		{name: "foreign uri with local to misses", method: sip.RequestMethodMessage, target: foreign, wantReason: UnhandledReasonNotLocal},
		{name: "tagged invite misses as no exchange", method: sip.RequestMethodInvite, target: aor, taggedTo: true, wantReason: UnhandledReasonNoExchange},
		{name: "unmatched cancel misses as no exchange", method: sip.RequestMethodCancel, target: aor, wantReason: UnhandledReasonNoExchange},
		{name: "local options invokes auto answer", method: sip.RequestMethodOptions, target: aor, wantLocal: true},
		{name: "local unknown method has no handler", method: sip.RequestMethod("FOO"), target: aor, wantReason: UnhandledReasonNoHandler},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var messageCalls atomic.Int32
			var fallbackReasons []UnhandledReason
			var fallbackCalls atomic.Int32
			fx := newInviteMemFixture(t, Options{
				Contact: tc.contact,
				MatchLocalRequest: func(_ context.Context, req *sip.RequestEnvelope) bool {
					req.WithMessage(func(msg *sip.Request) { msg.Method = sip.RequestMethodNotify })
					return tc.alias && req.URI().Equal(tc.target)
				},
				OnMessage: func(ctx context.Context, in *IncomingMessage) error {
					messageCalls.Add(1)
					return in.Respond(ctx, sip.ResponseStatusOK)
				},
				OnUnhandledRequest: func(_ context.Context, req *UnhandledRequest) (bool, error) {
					fallbackCalls.Add(1)
					fallbackReasons = append(fallbackReasons, req.Reason())
					return true, nil
				},
			})
			responses := endpointResTap(fx)

			req := endpointDispatchReq(t, tc.method, tc.target)
			if tc.taggedTo {
				req.WithMessage(func(msg *sip.Request) {
					for _, h := range msg.Headers.Get("To") {
						if to, ok := h.(*header.To); ok {
							tagged := header.To(header.NameAddr(*to).Clone())
							if tagged.Params == nil {
								tagged.Params = header.Values{}
							}
							tagged.Params["tag"] = []string{"remote-tag"}
							msg.Headers.Set(&tagged)
						}
					}
				})
			}
			fx.deliver(t, req)

			if tc.wantLocal {
				if tc.method == sip.RequestMethodMessage && messageCalls.Load() != 1 {
					t.Fatalf("opts.OnMessage calls = %d, want 1", messageCalls.Load())
				}
				if got := endpointRecvRes(t, responses); !got.Status().IsSuccessful() {
					t.Fatalf("response status = %v, want successful", got.Status())
				}
			} else {
				if messageCalls.Load() != 0 {
					t.Fatalf("opts.OnMessage calls = %d, want 0", messageCalls.Load())
				}
				endpointNoResponse(t, responses)
			}

			if tc.wantReason != 0 {
				if fallbackCalls.Load() != 1 {
					t.Fatalf("opts.OnUnhandledRequest calls = %d, want 1", fallbackCalls.Load())
				}
				if got := fallbackReasons[0]; got != tc.wantReason {
					t.Fatalf("fallback reason = %v, want %v", got, tc.wantReason)
				}
			} else if fallbackCalls.Load() != 0 {
				t.Fatalf("opts.OnUnhandledRequest calls = %d, want 0", fallbackCalls.Load())
			}
		})
	}
}

func TestUserAgent_EndpointDispatchDialogBypassesLocalMatch(t *testing.T) {
	t.Parallel()

	var fallbackCalls atomic.Int32
	fx := newInviteMemFixture(t, Options{
		OnUnhandledRequest: func(context.Context, *UnhandledRequest) (bool, error) {
			fallbackCalls.Add(1)
			return true, nil
		},
	})
	responses := endpointResTap(fx)
	dlg, _ := newSessDiag(t, fx.elm, "dialog-bypass@example.test", sip.ResponseStatusOK)
	if err := fx.ua.dlgMng.RegisterDialog(dlg); err != nil {
		t.Fatalf("dialog.Manager.RegisterDialog() error = %v, want nil", err)
	}

	req := sip.NewRequestEnvelope(sessDiagReq(t, dlg.ID(), sip.RequestMethodMessage, 8)).
		SetTransport(sip.UDPMetadata()).
		SetRemoteAddr(memPeerAddr).
		SetLocalAddr(memLocAddr)
	fx.deliver(t, req)

	if fallbackCalls.Load() != 0 {
		t.Fatalf("opts.OnUnhandledRequest calls = %d, want 0", fallbackCalls.Load())
	}
	if got := endpointRecvRes(t, responses); !got.Status().IsFinal() {
		t.Fatalf("dialog response status = %v, want final", got.Status())
	}
}

func TestUserAgent_EndpointFallback(t *testing.T) {
	t.Parallel()

	foreign := endpointDispatchTarget(t, "sip:foreign@example.test")

	t.Run("plain decline passes original request without a transaction", func(t *testing.T) {
		t.Parallel()

		var expired *UnhandledRequest
		fx := newInviteMemFixture(t, Options{
			OnUnhandledRequest: func(_ context.Context, req *UnhandledRequest) (bool, error) {
				expired = req
				return false, nil
			},
		})
		responses := endpointResTap(fx)
		req := endpointDispatchReq(t, sip.RequestMethodMessage, foreign)
		var downstream []*sip.RequestEnvelope
		fx.deliverTo(t, req, sip.RequestReceiverFunc(func(_ context.Context, got *sip.RequestEnvelope) error {
			downstream = append(downstream, got)
			return nil
		}))

		if len(downstream) != 1 || downstream[0] != req {
			t.Fatalf("downstream requests = %v, want exactly the original request %v", downstream, req)
		}
		endpointNoResponse(t, responses)
		key, err := sip.MakeServerTransactionKey(req)
		if err != nil {
			t.Fatalf("sip.MakeServerTransactionKey() error = %v, want nil", err)
		}
		if _, ok := fx.elm.LookupServerTransaction(key); ok {
			t.Fatal("server transaction exists after plain decline, want none")
		}
		if expired == nil {
			t.Fatal("fallback handle = nil, want retained synchronous handle")
		}
		if err := expired.Respond(t.Context(), sip.ResponseStatusNotFound); !errors.Is(err, ErrClosed) {
			t.Fatalf("expired IncomingMessage.Respond() error = %v, want %v", err, ErrClosed)
		}
	})

	for _, tc := range []struct {
		name    string
		handled bool
		hookErr error
	}{
		{name: "answer then false commits once", handled: false},
		{name: "answer then error commits once", handled: false, hookErr: errors.New("post answer failure")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var calls atomic.Int32
			fx := newInviteMemFixture(t, Options{
				OnUnhandledRequest: func(ctx context.Context, req *UnhandledRequest) (bool, error) {
					calls.Add(1)
					view := req.Request()
					view.WithMessage(func(msg *sip.Request) { msg.Method = sip.RequestMethodNotify })
					if err := req.Respond(ctx, sip.ResponseStatusNotFound); err != nil {
						t.Errorf("UnhandledRequest.Respond() error = %v, want nil", err)
					}
					if err := req.Respond(ctx, sip.ResponseStatusOK); !errors.Is(err, ErrResponseFinal) {
						t.Errorf("second UnhandledRequest.Respond() error = %v, want %v", err, ErrResponseFinal)
					}
					return tc.handled, tc.hookErr
				},
			})
			responses := endpointResTap(fx)
			req := endpointDispatchReq(t, sip.RequestMethodMessage, foreign)
			fx.deliver(t, req)

			got := endpointRecvRes(t, responses)
			if got.Status() != sip.ResponseStatusNotFound {
				t.Fatalf("response status = %v, want %v", got.Status(), sip.ResponseStatusNotFound)
			}
			if cseq, ok := got.Message().Headers.CSeq(); !ok || !cseq.Method.Equal(sip.RequestMethodMessage) {
				t.Fatalf("response CSeq method = %v (present %t), want %v", cseq, ok, sip.RequestMethodMessage)
			}
			fx.deliver(t, req)
			if got := endpointRecvRes(t, responses); got.Status() != sip.ResponseStatusNotFound {
				t.Fatalf("replayed response status = %v, want %v", got.Status(), sip.ResponseStatusNotFound)
			}
			if calls.Load() != 1 {
				t.Fatalf("opts.OnUnhandledRequest calls = %d, want 1", calls.Load())
			}
		})
	}

	t.Run("unanswered error rejects statefully", func(t *testing.T) {
		t.Parallel()

		hookErr := errors.New("fallback failure")
		fx := newInviteMemFixture(t, Options{
			OnUnhandledRequest: func(context.Context, *UnhandledRequest) (bool, error) { return false, hookErr },
		})
		responses := endpointResTap(fx)
		req := endpointDispatchReq(t, sip.RequestMethodMessage, foreign)
		fx.deliver(t, req)

		if got := endpointRecvRes(t, responses); got.Status() != sip.ResponseStatusServerInternalError {
			t.Fatalf("response status = %v, want %v", got.Status(), sip.ResponseStatusServerInternalError)
		}
		key, err := sip.MakeServerTransactionKey(req)
		if err != nil {
			t.Fatalf("sip.MakeServerTransactionKey() error = %v, want nil", err)
		}
		if _, ok := fx.elm.LookupServerTransaction(key); !ok {
			t.Fatal("server transaction missing after fallback error, want stateful rejection")
		}
	})

	t.Run("seal during successful send keeps final ownership", func(t *testing.T) {
		t.Parallel()

		var respondErr error
		fx := newInviteMemFixture(t, Options{
			OnUnhandledRequest: func(ctx context.Context, req *UnhandledRequest) (bool, error) {
				respondErr = req.Respond(ctx, sip.ResponseStatusNotFound)
				return false, nil
			},
		})
		responses := make(chan *sip.ResponseEnvelope, 2)
		fx.tp.sendRes = func(_ context.Context, res *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
			responses <- res
			if res.Status() == sip.ResponseStatusNotFound {
				fx.ua.snapshotInviteWork()
			}
			return nil
		}
		fx.deliver(t, endpointDispatchReq(t, sip.RequestMethodMessage, foreign))

		if respondErr != nil {
			t.Fatalf("IncomingMessage.Respond() error = %v, want nil", respondErr)
		}
		if got := endpointRecvRes(t, responses); got.Status() != sip.ResponseStatusNotFound {
			t.Fatalf("response status = %v, want %v", got.Status(), sip.ResponseStatusNotFound)
		}
		endpointNoResponse(t, responses)
	})

	t.Run("ack never receives a response", func(t *testing.T) {
		t.Parallel()

		fx := newInviteMemFixture(t, Options{
			OnUnhandledRequest: func(ctx context.Context, req *UnhandledRequest) (bool, error) {
				if err := req.Respond(ctx, sip.ResponseStatusOK); !errors.Is(err, ErrInvalidRequest) {
					t.Errorf("ACK UnhandledRequest.Respond() error = %v, want %v", err, ErrInvalidRequest)
				}
				return false, nil
			},
		})
		responses := endpointResTap(fx)
		fx.deliver(t, endpointDispatchReq(t, sip.RequestMethodAck, foreign))
		endpointNoResponse(t, responses)
	})
}

func TestUserAgent_EndpointFallbackRejectsSuccessfulInvite(t *testing.T) {
	t.Parallel()

	foreign := endpointDispatchTarget(t, "sip:foreign@example.test")

	t.Run("direct respond rejects success without a transaction", func(t *testing.T) {
		t.Parallel()

		var inviteCalls atomic.Int32
		var reasons []UnhandledReason
		fx := newInviteMemFixture(t, Options{
			OnInvite: func(context.Context, *IncomingInvite) { inviteCalls.Add(1) },
			OnUnhandledRequest: func(ctx context.Context, req *UnhandledRequest) (bool, error) {
				reasons = append(reasons, req.Reason())
				if err := req.Respond(ctx, sip.ResponseStatusOK); !errors.Is(err, ErrInvalidRequest) {
					t.Errorf("UnhandledRequest.Respond(200) error = %v, want %v", err, ErrInvalidRequest)
				}
				return true, nil
			},
		})
		responses := endpointResTap(fx)
		req := endpointDispatchReq(t, sip.RequestMethodInvite, foreign)
		fx.deliver(t, req)

		endpointNoResponse(t, responses)
		key, err := sip.MakeServerTransactionKey(req)
		if err != nil {
			t.Fatalf("sip.MakeServerTransactionKey() error = %v, want nil", err)
		}
		if _, ok := fx.elm.LookupServerTransaction(key); ok {
			t.Fatal("server transaction exists after rejected successful INVITE response, want none")
		}
		if len(reasons) != 1 || reasons[0] != UnhandledReasonNotLocal {
			t.Fatalf("fallback reasons = %v, want [%v]", reasons, UnhandledReasonNotLocal)
		}
		if got := inviteCalls.Load(); got != 0 {
			t.Fatalf("opts.OnInvite calls = %d, want 0", got)
		}
	})

	for _, tc := range []struct {
		name   string
		status sip.ResponseStatus
		want   sip.ResponseStatus
	}{
		{name: "provisional", status: sip.ResponseStatusRinging, want: sip.ResponseStatusServerInternalError},
		{name: "successful", status: sip.ResponseStatusOK, want: sip.ResponseStatusServerInternalError},
		{name: "valid final", status: sip.ResponseStatusNotFound, want: sip.ResponseStatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var inviteCalls atomic.Int32
			var reasons []UnhandledReason
			fx := newInviteMemFixture(t, Options{
				OnInvite: func(context.Context, *IncomingInvite) { inviteCalls.Add(1) },
				OnUnhandledRequest: func(_ context.Context, req *UnhandledRequest) (bool, error) {
					reasons = append(reasons, req.Reason())
					return false, sip.NewRequestRejectedError(errors.New("application rejection"), slog.LevelWarn, tc.status)
				},
			})
			responses := endpointResTap(fx)
			fx.deliver(t, endpointDispatchReq(t, sip.RequestMethodInvite, foreign))

			if got := endpointRecvRes(t, responses); got.Status() != tc.want {
				t.Fatalf("response status = %v, want %v", got.Status(), tc.want)
			}
			if len(reasons) != 1 || reasons[0] != UnhandledReasonNotLocal {
				t.Fatalf("fallback reasons = %v, want [%v]", reasons, UnhandledReasonNotLocal)
			}
			if got := inviteCalls.Load(); got != 0 {
				t.Fatalf("opts.OnInvite calls = %d, want 0", got)
			}
		})
	}

	t.Run("non-success invite final remains allowed", func(t *testing.T) {
		t.Parallel()

		fx := newInviteMemFixture(t, Options{
			OnUnhandledRequest: func(ctx context.Context, req *UnhandledRequest) (bool, error) {
				if err := req.Respond(ctx, sip.ResponseStatusNotFound); err != nil {
					t.Errorf("UnhandledRequest.Respond(404) error = %v, want nil", err)
				}
				return true, nil
			},
		})
		responses := endpointResTap(fx)
		fx.deliver(t, endpointDispatchReq(t, sip.RequestMethodInvite, foreign))

		if got := endpointRecvRes(t, responses); got.Status() != sip.ResponseStatusNotFound {
			t.Fatalf("response status = %v, want %v", got.Status(), sip.ResponseStatusNotFound)
		}
	})
}
