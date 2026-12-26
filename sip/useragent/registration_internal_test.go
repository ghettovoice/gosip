package useragent

import (
	"context"
	"errors"
	"iter"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/pkg/errclass"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/registration"
	"github.com/ghettovoice/gosip/sip/transport"
)

type regStaticLocator struct{}

func (regStaticLocator) LookupRequestAddrs(context.Context, *sip.URI, ...sip.LookupMessageAddrsOptions) iter.Seq[sip.ResolvedAddr] {
	return slices.Values([]sip.ResolvedAddr{{Transport: sip.UDPMetadata().Proto, Addr: memPeerAddr}})
}

func regTestContact() *sip.URI {
	return &sip.URI{
		User: sip.MakeUserInfo("alice"),
		Addr: sip.MakeHostPortAddr(memLocAddr.Addr().String(), memLocAddr.Port()),
	}
}

func newRegMemFixture(tb testing.TB, o Options) *inviteMemFixture {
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

	o.Transports = []sip.Transport{fx.tp}
	if o.Contact == nil {
		o.Contact = regTestContact()
	}

	fx.ua = newInviteAttemptUA(tb, o)
	fx.elm = fx.ua.elm
	fx.elm.ServerLocator = regStaticLocator{}
	tb.Cleanup(func() { _ = fx.ua.Close() })
	return fx
}

func regRes(tb testing.TB, wreq inviteWireReq, contact *sip.URI, expires string) *sip.ResponseEnvelope {
	tb.Helper()

	res, err := wreq.env.NewResponse(sip.ResponseStatusOK)
	if err != nil {
		tb.Fatalf("REGISTER sip.RequestEnvelope.NewResponse() error = %v, want nil", err)
	}

	owned := contact.Clone().(*sip.URI)
	res.WithMessage(func(msg *sip.Response) {
		msg.Headers.Set(header.Contact{{URI: owned, Params: make(sip.Values).Set("expires", expires)}})
	})
	return res
}

func feedReg(tb testing.TB, wreq inviteWireReq, contact *sip.URI) {
	tb.Helper()

	feed(tb, wreq, regRes(tb, wreq, contact, "120"))
}

func registrarURI(tb testing.TB, name string) *sip.URI {
	tb.Helper()

	return mustEndpointURI(tb, "sip:"+name+".example.test")
}

func regByURI(wires []inviteWireReq, registrar *sip.URI) inviteWireReq {
	for _, wire := range wires {
		if uri, ok := wire.env.URI().(*sip.URI); ok && uri.Equal(registrar) {
			return wire
		}
	}

	return inviteWireReq{}
}

func TestUserAgent_RegistrationStart(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		reg1 := registrarURI(t, "registrar-one")
		reg2 := registrarURI(t, "registrar-two")
		fx := newRegMemFixture(t, Options{Registrations: []RegistrationConfig{
			{Registrar: reg1},
			{Registrar: reg2},
		}})
		fx.quiet(t, "after New with configured registrations")
		if got, ok := fx.ua.LookupRegistration(reg1); ok || got != nil {
			t.Fatalf("UserAgent.LookupRegistration(before Start) = (%v, %v), want nil and false", got, ok)
		}

		startCtx, cancelStart := context.WithCancel(t.Context())
		if err := fx.ua.Start(startCtx); err != nil {
			t.Fatalf("UserAgent.Start() error = %v, want nil", err)
		}

		got1, ok := fx.ua.LookupRegistration(reg1)
		if !ok || got1 == nil {
			t.Fatalf("UserAgent.LookupRegistration(first after Start) = (%v, %v), want handle and true", got1, ok)
		}

		got2, ok := fx.ua.LookupRegistration(reg2)
		if !ok || got2 == nil {
			t.Fatalf("UserAgent.LookupRegistration(second after Start) = (%v, %v), want handle and true", got2, ok)
		}

		firstWire := fx.next(t, sip.RequestMethodRegister, "")
		secondWire := fx.next(t, sip.RequestMethodRegister, "")
		wires := []inviteWireReq{firstWire, secondWire}
		if regByURI(wires, reg1).env == nil || regByURI(wires, reg2).env == nil {
			t.Fatalf("captured REGISTER targets = %v, %v, want both configured registrars", firstWire.env.URI(), secondWire.env.URI())
		}

		cancelStart()
		feedReg(t, regByURI(wires, reg1), fx.ua.opts.Contact)
		synctest.Wait()
		if !got1.Bindings()[0].Snapshot().Active {
			t.Error("first configured binding Active = false after late confirmation, want true")
		}
	})
}

type heldListenTransp struct {
	*endpointTransport
	entered    chan struct{}
	release    chan struct{}
	returned   chan struct{}
	once       sync.Once
	returnOnce sync.Once
}

func (tp *heldListenTransp) Listen(ctx context.Context, addr string) (sip.TransportListener, error) {
	tp.once.Do(func() { close(tp.entered) })
	<-tp.release
	lis, err := tp.endpointTransport.Listen(ctx, addr)
	tp.returnOnce.Do(func() { close(tp.returned) })
	return lis, err
}

func TestUserAgent_RegistrationStartupFailure(t *testing.T) {
	t.Parallel()

	t.Run("invalid contact and duplicate registrar reject construction", func(t *testing.T) {
		t.Parallel()

		registrar := registrarURI(t, "registrar")
		_, err := New(&sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("ua.test")}, Options{
			Contact:       &sip.URI{},
			Registrations: []RegistrationConfig{{Registrar: registrar}},
		})
		if !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("New(invalid Contact) error = %v, want ErrInvalidConfig", err)
		}

		_, err = New(&sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("ua.test")}, Options{
			Contact: regTestContact(),
			Registrations: []RegistrationConfig{
				{Registrar: registrar},
				{Registrar: registrar.Clone().(*sip.URI)},
			},
		})
		if !errors.Is(err, ErrInvalidConfig) || !errclass.IsConflict(err) {
			t.Errorf("New(duplicate registrar) error = %v, want invalid config preserving conflict", err)
		}

		aor := &sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("ua.test")}
		eligibleListener := []ListenerConfig{{Protocol: "UDP", Address: "127.0.0.1:0"}}
		_, err = New(aor, Options{
			Listeners: eligibleListener,
			Registrations: []RegistrationConfig{
				{Registrar: registrar},
				{Registrar: registrar.Clone().(*sip.URI)},
			},
		})
		if !errors.Is(err, ErrInvalidConfig) || !errclass.IsConflict(err) {
			t.Errorf("New(duplicate registrar with derived Contact) error = %v, want invalid config preserving conflict", err)
		}

		userinfoRegistrar := mustEndpointURI(t, "sip:user@userinfo-registrar.example.test")
		_, err = New(aor, Options{
			Listeners:     eligibleListener,
			Registrations: []RegistrationConfig{{Registrar: userinfoRegistrar}},
		})
		if !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("New(registrar userinfo) error = %v, want ErrInvalidConfig", err)
		}

		_, err = New(aor, Options{
			Listeners:     eligibleListener,
			Registrations: []RegistrationConfig{{Registrar: registrar, Options: RegisterOptions{TTL: -time.Second}}},
		})
		if !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("New(negative registration TTL) error = %v, want ErrInvalidConfig", err)
		}

		_, err = New(aor, Options{Registrations: []RegistrationConfig{{Registrar: registrar}}})
		if !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("New(registration without reachable Contact) error = %v, want ErrInvalidConfig", err)
		}

		_, err = New(aor, Options{
			Transports:    []sip.Transport{newEndpointTransport(sip.TLSMetadata())},
			Listeners:     []ListenerConfig{{Protocol: "TLS", Address: "127.0.0.1:0"}},
			Registrations: []RegistrationConfig{{Registrar: registrarURI(t, "secured-registrar")}},
		})
		if !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("New(secured transport derivation) error = %v, want ErrInvalidConfig", err)
		}

		sipsAOR := &sip.URI{Secured: true, User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("ua.test")}
		_, err = New(sipsAOR, Options{
			Listeners:     eligibleListener,
			Registrations: []RegistrationConfig{{Registrar: registrarURI(t, "sips-registrar")}},
		})
		if !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("New(SIPS AoR without explicit Contact) error = %v, want ErrInvalidConfig", err)
		}
	})

	t.Run("caller mutation does not change normalized registrar config", func(t *testing.T) {
		t.Parallel()

		registrar := registrarURI(t, "stable-registrar")
		cfg := RegistrationConfig{Registrar: registrar}
		ua, err := New(&sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("ua.test")}, Options{
			Contact:       regTestContact(),
			Registrations: []RegistrationConfig{cfg},
		})
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		registrar.Addr = sip.MakeHostAddr("mutated.example.test")
		cfg.Registrar.Addr = sip.MakeHostAddr("mutated-again.example.test")

		if got := ua.opts.Registrations[0].Registrar; !got.Equal(mustEndpointURI(t, "sip:stable-registrar.example.test")) {
			t.Errorf("normalized Registrar = %v, want original stable registrar", got)
		}
	})

	t.Run("listener failure sends nothing and exposes no handles", func(t *testing.T) {
		t.Parallel()

		bindErr := errors.New("controlled bind failure")
		tp := newEndpointTransport(sip.UDPMetadata())
		tp.listenErrs = []error{bindErr}
		registrar := registrarURI(t, "failed-bind")
		ua := newInviteAttemptUA(t, Options{
			Contact:       regTestContact(),
			Listeners:     []ListenerConfig{{Protocol: "UDP", Address: "127.0.0.1:0"}},
			Transports:    []sip.Transport{tp},
			Registrations: []RegistrationConfig{{Registrar: registrar}},
		})
		t.Cleanup(func() { _ = ua.Close() })

		if err := ua.Start(t.Context()); !errors.Is(err, bindErr) {
			t.Fatalf("UserAgent.Start() error = %v, want bind failure", err)
		}
		if got, ok := ua.LookupRegistration(registrar); ok || got != nil {
			t.Errorf("UserAgent.LookupRegistration(after failed Start) = (%v, %v), want nil and false", got, ok)
		}

		if got := tp.counters().sendCalls; got != 0 {
			t.Errorf("SendRequest calls after failed Start = %d, want 0", got)
		}
	})

	t.Run("cancellation after listener acquisition prevents startup commit", func(t *testing.T) {
		t.Parallel()

		tp := &heldListenTransp{
			endpointTransport: newEndpointTransport(sip.UDPMetadata()),
			entered:           make(chan struct{}),
			release:           make(chan struct{}),
			returned:          make(chan struct{}),
		}

		registrar := registrarURI(t, "cancel-before-commit")
		ua := newInviteAttemptUA(t, Options{
			Contact:       regTestContact(),
			Listeners:     []ListenerConfig{{Protocol: "UDP", Address: "127.0.0.1:0"}},
			Transports:    []sip.Transport{tp},
			Registrations: []RegistrationConfig{{Registrar: registrar}},
		})
		t.Cleanup(func() { _ = ua.Close() })

		startCtx, cancelStart := context.WithCancel(t.Context())
		startDone := make(chan error, 1)
		go func() { startDone <- ua.Start(startCtx) }()
		testutil.WaitClosed(t, tp.entered, "held Listen")

		ua.mu.Lock()
		close(tp.release)
		testutil.WaitClosed(t, tp.returned, "managed listener bind")
		cancelStart()
		ua.mu.Unlock()

		if err := testutil.WaitResult(t, startDone, "canceled UA Start"); !errors.Is(err, context.Canceled) {
			t.Fatalf("UserAgent.Start() error = %v, want context canceled", err)
		}
		if got, ok := ua.LookupRegistration(registrar); ok || got != nil {
			t.Errorf("UserAgent.LookupRegistration(after canceled Start) = (%v, %v), want nil and false", got, ok)
		}

		if got := tp.counters().sendCalls; got != 0 {
			t.Errorf("SendRequest calls after canceled Start = %d, want 0", got)
		}
		if got := tp.counters().serveCalls; got != 0 {
			t.Errorf("listener Serve calls after canceled Start = %d, want 0", got)
		}
	})
}

func TestUserAgent_RegistrationDynamic(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newRegMemFixture(t, Options{})
		registrar := registrarURI(t, "dynamic-registrar")
		if op, err := fx.ua.DoRegister(t.Context(), registrar); op != nil || !errors.Is(err, ErrNotStarted) {
			t.Fatalf("UserAgent.DoRegister(before Start) = (%v, %v), want nil and ErrNotStarted", op, err)
		}

		if err := fx.ua.Start(t.Context()); err != nil {
			t.Fatalf("UserAgent.Start() error = %v, want nil", err)
		}

		foreignTP := newEndpointTransport(sip.UDPMetadata())
		foreignElm := &sip.Element{}
		if err := foreignElm.TrackTransport(foreignTP); err != nil {
			t.Fatalf("sip.Element.TrackTransport() error = %v, want nil", err)
		}
		if err := foreignElm.Start(t.Context()); err != nil {
			t.Fatalf("sip.Element.Start() error = %v, want nil", err)
		}
		defer func() { _ = foreignElm.Close() }()
		foreignCtx := sip.ContextWithElement(t.Context(), foreignElm)

		op, err := fx.ua.DoRegister(foreignCtx, registrar)
		if err != nil {
			t.Fatalf("UserAgent.DoRegister() error = %v, want nil", err)
		}

		wire := fx.next(t, sip.RequestMethodRegister, "")
		feedReg(t, wire, fx.ua.opts.Contact)
		res, err := op.Wait(t.Context())
		if err != nil {
			t.Fatalf("RegisterOperation.Wait() error = %v, want nil", err)
		}
		if res == nil || !res.Status().IsSuccessful() {
			t.Fatalf("RegisterOperation.Response() = %+v, want final 2xx", res)
		}

		got, ok := fx.ua.LookupRegistration(registrar)
		if !ok || got != op.Registration() {
			t.Errorf("UserAgent.LookupRegistration() = (%v, %v), want operation registration and true", got, ok)
		}

		if got := foreignTP.counters().sendCalls; got != 0 {
			t.Errorf("foreign transport SendRequest calls = %d, want 0", got)
		}

		if err := fx.ua.Close(); err != nil {
			t.Fatalf("UserAgent.Close() error = %v, want nil", err)
		}
		if op, err := fx.ua.DoRegister(t.Context(), registrar); op != nil || !errors.Is(err, ErrClosed) {
			t.Errorf("UserAgent.DoRegister(after Close) = (%v, %v), want nil and ErrClosed", op, err)
		}
		if got, ok := fx.ua.LookupRegistration(registrar); ok || got != nil {
			t.Errorf("UserAgent.LookupRegistration(after Close) = (%v, %v), want nil and false", got, ok)
		}
	})
}

func TestUserAgent_RegistrationShutdown(t *testing.T) {
	t.Parallel()

	t.Run("graceful drain seals manager and uses caller budget", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			registrar := registrarURI(t, "shutdown-registrar")
			fx := newRegMemFixture(t, Options{Registrations: []RegistrationConfig{{Registrar: registrar}}})
			if err := fx.ua.Start(t.Context()); err != nil {
				t.Fatalf("UserAgent.Start() error = %v, want nil", err)
			}

			initialWire := fx.next(t, sip.RequestMethodRegister, "")
			feedReg(t, initialWire, fx.ua.opts.Contact)

			peer := inviteAttemptTarget(memPeerAddr)
			invOp, err := fx.ua.DoInvite(t.Context(), peer, InviteOptions{Offer: memOffer})
			if err != nil {
				t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
			}

			invWire := fx.next(t, sip.RequestMethodInvite, "")
			feed(t, invWire, taggedRes(t, invWire, sip.ResponseStatusOK, "shutdown-tag", memAnswer))
			fx.next(t, sip.RequestMethodAck, "shutdown-tag")
			synctest.Wait()

			if _, err := invOp.First(t.Context()); err != nil {
				t.Fatalf("InviteOperation.First() error = %v, want nil", err)
			}

			time.Sleep(60 * time.Second)
			synctest.Wait()
			_ = fx.next(t, sip.RequestMethodRegister, "")

			shutdownCtx, cancelShutdown := context.WithTimeout(t.Context(), time.Second)
			defer cancelShutdown()
			shutdownDone := make(chan error, 1)
			go func() { shutdownDone <- fx.ua.Shutdown(shutdownCtx) }()
			synctest.Wait()

			if got, ok := fx.ua.LookupRegistration(registrar); ok || got != nil {
				t.Errorf("UserAgent.LookupRegistration(during Shutdown) = (%v, %v), want nil and false", got, ok)
			}
			if bye := fx.next(t, sip.RequestMethodBye, "shutdown-tag"); bye.env == nil {
				t.Fatal("session drain BYE missing")
			}
			select {
			case err := <-shutdownDone:
				t.Fatalf("UserAgent.Shutdown() returned before caller deadline with %v", err)
			default:
			}

			time.Sleep(time.Second)
			if err := testutil.WaitResult(t, shutdownDone, "UA Shutdown"); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("UserAgent.Shutdown() error = %v, want deadline exceeded", err)
			}
		})
	})

	t.Run("forced close ignores silent registrar and independent endpoint still sends", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			registrar := registrarURI(t, "forced-registrar")
			fx := newRegMemFixture(t, Options{Registrations: []RegistrationConfig{{Registrar: registrar}}})
			if err := fx.ua.Start(t.Context()); err != nil {
				t.Fatalf("UserAgent.Start() error = %v, want nil", err)
			}
			_ = fx.next(t, sip.RequestMethodRegister, "")
			if err := fx.ua.Close(); err != nil {
				t.Fatalf("UserAgent.Close() error = %v, want nil", err)
			}

			fx.quiet(t, "after forced Close with silent registrar")

			other := newRegMemFixture(t, Options{})
			if err := other.ua.Start(t.Context()); err != nil {
				t.Fatalf("other UserAgent.Start() error = %v, want nil", err)
			}

			op, err := other.ua.DoRegister(t.Context(), registrar)
			if err != nil {
				t.Fatalf("other UserAgent.DoRegister() error = %v, want nil", err)
			}
			_ = op
			_ = other.next(t, sip.RequestMethodRegister, "")
		})
	})
}

func TestUserAgent_RegistrationInbound(t *testing.T) {
	t.Parallel()

	fx := newRegMemFixture(t, Options{})
	if err := fx.ua.Start(t.Context()); err != nil {
		t.Fatalf("UserAgent.Start() error = %v, want nil", err)
	}

	passed := make(chan struct{}, 1)
	fx.deliverTo(t,
		newClaimTestReq(t, sip.RequestMethodRegister),
		sip.RequestReceiverFunc(func(context.Context, *sip.RequestEnvelope) error {
			passed <- struct{}{}
			return nil
		}),
	)
	select {
	case <-passed:
	default:
		t.Fatal("inbound REGISTER did not pass through the existing fallback")
	}

	responses := endpointResTap(fx)
	fx.deliver(t, endpointDispatchReq(t, sip.RequestMethodOptions, endpointDispatchTarget(t, "sip:alice@ua.test")))
	res := endpointRecvRes(t, responses)
	for _, hdr := range res.Headers().Get("Allow") {
		if allow, ok := hdr.(header.Allow); ok && slices.Contains(allow, sip.RequestMethodRegister) {
			t.Fatalf("OPTIONS Allow = %v, want no REGISTER", allow)
		}
	}
}

func newTestRegOper(ctx context.Context, tb testing.TB, ua *UserAgent, registrar *sip.URI) (*RegisterOperation, context.Context, *managedSender) {
	tb.Helper()

	reg, sender, err := ua.newReg(ua.contactURI(), registrar, RegisterOptions{})
	if err != nil {
		tb.Fatalf("UserAgent.newReg() error = %v, want nil", err)
	}
	if err := ua.regMng.TrackRegistration(reg); err != nil {
		tb.Fatalf("registration.Manager.TrackRegistration() error = %v, want nil", err)
	}

	raw, opCtx := newOper(ctx, OperationOptions{})
	return &RegisterOperation{operation: raw, reg: reg}, opCtx, sender
}

func TestRegisterOperation_HandlerIndependence(t *testing.T) {
	t.Parallel()

	t.Run("blocked subscriber", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newRegMemFixture(t, Options{})
			if err := fx.ua.Start(t.Context()); err != nil {
				t.Fatalf("UserAgent.Start() error = %v, want nil", err)
			}

			op, err := fx.ua.DoRegister(t.Context(), registrarURI(t, "blocked"))
			if err != nil {
				t.Fatalf("UserAgent.DoRegister() error = %v, want nil", err)
			}

			wire := fx.next(t, sip.RequestMethodRegister, "")
			entered, release := make(chan struct{}), make(chan struct{})
			defer close(release)
			unbind := op.Registration().BindEventHandler(registration.EventHandlerFunc(func(evt registration.Event) {
				if evt.Kind == registration.EventKindConfirmed {
					close(entered)
					<-release
				}
			}))
			defer unbind()
			waitCtx, cancel := context.WithCancel(t.Context())
			cancel()
			if res, err := op.Wait(waitCtx); res != nil || !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled RegisterOperation.Wait() = (%p, %v), want nil and context canceled", res, err)
			}
			feedReg(t, wire, fx.ua.opts.Contact)
			testutil.WaitClosed(t, entered, "blocked confirmation handler")
			ctx, stop := context.WithTimeout(t.Context(), time.Second)
			defer stop()
			if res, err := op.Wait(ctx); err != nil || res == nil || res.Status() != sip.ResponseStatusOK {
				t.Fatalf("RegisterOperation.Wait() = (%p, %v), want 200 OK and nil while handler blocks", res, err)
			}

			fx.quiet(t, "blocked subscriber")
		})
	})

	for _, outcome := range []string{"confirmed", "rejected", "transport failure"} {
		t.Run(outcome, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				fx := newRegMemFixture(t, Options{})
				sendErr := errors.New("REGISTER send failed")
				if outcome == "transport failure" {
					fx.tp.send = func(ctx context.Context, req *sip.RequestEnvelope) error {
						if err := fx.captureSend(ctx, req); err != nil {
							return err
						}

						return sendErr
					}
				}
				if err := fx.ua.Start(t.Context()); err != nil {
					t.Fatalf("UserAgent.Start() error = %v, want nil", err)
				}

				registrar := registrarURI(t, "evidence")
				op, opCtx, sender := newTestRegOper(t.Context(), t, fx.ua, registrar)
				// Cancel between private startup commit and operation publication.
				committed, publish := make(chan struct{}), make(chan struct{})
				release := sync.OnceFunc(func() { close(publish) })
				defer release()
				go op.run(opCtx, func(ctx context.Context) (*sip.ResponseEnvelope, error) {
					res, err := sender.start(ctx)
					close(committed)
					<-publish
					return res, err
				})
				wire := fx.next(t, sip.RequestMethodRegister, "")
				want := sip.ResponseStatusOK
				switch outcome {
				case "confirmed":
					feedReg(t, wire, fx.ua.opts.Contact)
				case "rejected":
					want = sip.ResponseStatusForbidden
					res, err := wire.env.NewResponse(want)
					if err != nil {
						t.Fatalf("sip.RequestEnvelope.NewResponse() error = %v, want nil", err)
					}
					feed(t, wire, res)
				}
				testutil.WaitClosed(t, committed, "private startup commit")
				if err := op.Cancel(t.Context()); err != nil {
					t.Fatalf("RegisterOperation.Cancel() error = %v, want nil", err)
				}
				release()
				testutil.WaitClosed(t, op.Done(), "operation publication")
				res, err := op.Wait(t.Context())
				if outcome == "transport failure" {
					if res != nil || !errors.Is(err, sendErr) || errors.Is(err, ErrCanceled) {
						t.Fatalf("RegisterOperation.Wait() = (%p, %v), want nil and original send failure", res, err)
					}
				} else if err != nil || res == nil || res.Status() != want {
					t.Fatalf("RegisterOperation.Wait() = (%p, %v), want %v and nil", res, err, want)
				}

				synctest.Wait()
				fx.quiet(t, "after Cancel")
				if outcome == "confirmed" {
					requireRegLookup(t, fx.ua, registrar, op.Registration())
					time.Sleep(time.Minute)
					feedReg(t, fx.next(t, sip.RequestMethodRegister, ""), fx.ua.opts.Contact)
				}
			})
		})
	}
}

func TestRegisterOperation_Wait(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newRegMemFixture(t, Options{})
		if err := fx.ua.Start(t.Context()); err != nil {
			t.Fatalf("UserAgent.Start() error = %v, want nil", err)
		}

		registrar := registrarURI(t, "wait-registrar")
		op, err := fx.ua.DoRegister(t.Context(), registrar)
		if err != nil {
			t.Fatalf("UserAgent.DoRegister() error = %v, want nil", err)
		}

		wire := fx.next(t, sip.RequestMethodRegister, "")

		waitCtx, cancelWait := context.WithCancel(t.Context())
		waitDone := make(chan error, 1)
		go func() {
			_, err := op.Wait(waitCtx)
			waitDone <- err
		}()
		cancelWait()
		if err := testutil.WaitResult(t, waitDone, "canceled Wait"); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled RegisterOperation.Wait() error = %v, want context canceled", err)
		}

		feedReg(t, wire, fx.ua.opts.Contact)
		<-op.Done()
		first, err := op.Wait(t.Context())
		if err != nil {
			t.Fatalf("first RegisterOperation.Wait() error = %v, want nil", err)
		}

		second, err := op.Wait(t.Context())
		if err != nil {
			t.Fatalf("second RegisterOperation.Wait() error = %v, want nil", err)
		}
		if first == nil || second == nil || first == second {
			t.Fatalf("repeated Wait responses = %p, %p, want independent non-nil clones", first, second)
		}
		first.WithMessage(func(msg *sip.Response) {
			msg.Headers.Set(header.Contact{{URI: registrar}})
		})
		if match, valid := matchingUATestContact(second.Headers(), fx.ua.opts.Contact); !valid || match == nil {
			t.Error("second Wait response changed after mutating first clone")
		}
	})
}

func matchingUATestContact(hdrs sip.Headers, contact *sip.URI) (*header.ContactAddr, bool) {
	for _, raw := range hdrs.Get("Contact") {
		group, ok := raw.(header.Contact)
		if !ok || len(group) == 0 || !group.IsValid() {
			return nil, false
		}

		for i := range group {
			uri, ok := group[i].URI.(*sip.URI)
			if ok && uri != nil && uri.Equal(contact) {
				return &group[i], true
			}
		}
	}

	return nil, true
}

func TestRegisterOperation_Cancel(t *testing.T) {
	t.Parallel()

	t.Run("cancellation before start still retires inert handle without send", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newRegMemFixture(t, Options{})
			if err := fx.ua.Start(t.Context()); err != nil {
				t.Fatalf("UserAgent.Start() error = %v, want nil", err)
			}

			registrar := registrarURI(t, "prestart-cancel")
			op, opCtx, sender := newTestRegOper(t.Context(), t, fx.ua, registrar)
			if err := op.reg.Start(t.Context()); !errclass.IsConflict(err) {
				t.Fatalf("managed registration.Registration.Start() error = %v, want conflict", err)
			}

			entered := make(chan struct{})
			release := make(chan struct{})
			runDone := make(chan struct{})
			go func() {
				defer close(runDone)
				op.run(opCtx, func(ctx context.Context) (*sip.ResponseEnvelope, error) {
					close(entered)
					<-release
					return sender.start(ctx)
				})
			}()
			<-entered
			if err := op.Cancel(t.Context()); err != nil {
				t.Fatalf("RegisterOperation.Cancel() error = %v, want nil", err)
			}

			close(release)
			<-op.Done()
			if _, err := op.Wait(t.Context()); !errors.Is(err, ErrCanceled) || !errors.Is(err, context.Canceled) {
				t.Errorf("RegisterOperation.Wait() error = %v, want ErrCanceled preserving context canceled", err)
			}

			synctest.Wait()
			if got, ok := fx.ua.LookupRegistration(registrar); ok || got != nil {
				t.Errorf("UserAgent.LookupRegistration(canceled inert) = (%v, %v), want nil and false", got, ok)
			}

			fx.quiet(t, "after pre-start cancellation")
		})
	})

	t.Run("late deadline preserves committed exchange timeout", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newRegMemFixture(t, Options{RedirectPolicy: &RedirectPolicy{
				Timeout: 100 * time.Millisecond,
				AllowTarget: func(context.Context, *sip.RequestEnvelope, *sip.URI) (bool, error) {
					return true, nil
				},
			}})

			if err := fx.ua.Start(t.Context()); err != nil {
				t.Fatalf("UserAgent.Start() error = %v, want nil", err)
			}
			registrar := registrarURI(t, "late-deadline")
			parent, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			op, opCtx, sender := newTestRegOper(parent, t, fx.ua, registrar)

			type startOutcome struct {
				res *sip.ResponseEnvelope
				err error
			}

			outcomes := make(chan startOutcome, 1)
			release := make(chan struct{})
			go op.run(opCtx, func(ctx context.Context) (*sip.ResponseEnvelope, error) {
				res, err := sender.start(ctx)
				outcomes <- startOutcome{res: res, err: err}
				<-release
				return res, err
			})
			_ = fx.next(t, sip.RequestMethodRegister, "")

			time.Sleep(100 * time.Millisecond)
			synctest.Wait()
			outcome := <-outcomes
			if !errors.Is(outcome.err, context.DeadlineExceeded) {
				t.Fatalf("committed managed startup error = %v, want context deadline", outcome.err)
			}

			time.Sleep(900 * time.Millisecond)
			synctest.Wait()
			close(release)
			<-op.Done()
			if _, err := op.Wait(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("RegisterOperation.Wait() error = %v, want context deadline", err)
			} else if errors.Is(err, ErrCanceled) {
				t.Fatalf("RegisterOperation.Wait() error = %v, must not be classified as ErrCanceled", err)
			}
			if got, ok := fx.ua.LookupRegistration(registrar); !ok || got != op.Registration() {
				t.Errorf("UserAgent.LookupRegistration(committed timeout) = (%v, %v), want operation registration and true", got, ok)
			}
		})
	})

	t.Run("nested startup cancellation is not operation cancellation", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			var nestedErr error
			fx := newRegMemFixture(t, Options{RedirectPolicy: &RedirectPolicy{
				AllowTarget: func(context.Context, *sip.RequestEnvelope, *sip.URI) (bool, error) {
					return false, nestedErr
				},
			}})

			if err := fx.ua.Start(t.Context()); err != nil {
				t.Fatalf("UserAgent.Start() error = %v, want nil", err)
			}

			nestedReg, sender, err := fx.ua.newReg(fx.ua.opts.Contact, registrarURI(t, "nested-startup"), RegisterOptions{})
			if err != nil {
				t.Fatalf("UserAgent.newReg() error = %v, want nil", err)
			}
			defer nestedReg.Stop()
			canceledCtx, cancelNested := context.WithCancel(t.Context())
			cancelNested()
			_, nestedStartErr := sender.start(canceledCtx)
			if !errors.Is(nestedStartErr, registration.ErrStartupCanceled) || !errors.Is(nestedStartErr, context.Canceled) {
				t.Fatalf("nested managed startup error = %v, want startup cancellation preserving context canceled", nestedStartErr)
			}
			nestedErr = nestedStartErr

			registrar := registrarURI(t, "nested-outer")
			op, err := fx.ua.DoRegister(t.Context(), registrar)
			if err != nil {
				t.Fatalf("UserAgent.DoRegister() error = %v, want nil", err)
			}

			wire := fx.next(t, sip.RequestMethodRegister, "")
			target := registrarURI(t, "nested-target")
			res, err := wire.env.NewResponse(sip.ResponseStatusMovedTemporarily, sip.ResponseOptions{
				Headers: make(sip.Headers).Set(header.Contact{{URI: target}}),
			})
			if err != nil {
				t.Fatalf("REGISTER redirect sip.RequestEnvelope.NewResponse() error = %v, want nil", err)
			}
			feed(t, wire, res)
			<-op.Done()
			if _, err := op.Wait(t.Context()); !errors.Is(err, registration.ErrStartupCanceled) || !errors.Is(err, context.Canceled) {
				t.Fatalf("RegisterOperation.Wait() error = %v, want nested startup cancellation preserving context canceled", err)
			} else if errors.Is(err, ErrCanceled) {
				t.Fatalf("RegisterOperation.Wait() error = %v, must not be classified as operation ErrCanceled", err)
			}
			if got, ok := fx.ua.LookupRegistration(registrar); !ok || got != op.Registration() {
				t.Errorf("UserAgent.LookupRegistration(outer) = (%v, %v), want operation registration and true", got, ok)
			}
		})
	})

	t.Run("cancel after send abandons exchange without SIP cancel", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newRegMemFixture(t, Options{})
			if err := fx.ua.Start(t.Context()); err != nil {
				t.Fatalf("UserAgent.Start() error = %v, want nil", err)
			}

			registrar := registrarURI(t, "sent-cancel")
			op, err := fx.ua.DoRegister(t.Context(), registrar)
			if err != nil {
				t.Fatalf("UserAgent.DoRegister() error = %v, want nil", err)
			}
			_ = fx.next(t, sip.RequestMethodRegister, "")
			if err := op.Cancel(t.Context()); err != nil {
				t.Fatalf("RegisterOperation.Cancel() error = %v, want nil", err)
			}
			<-op.Done()
			if _, err := op.Wait(t.Context()); !errors.Is(err, context.Canceled) {
				t.Errorf("RegisterOperation.Wait() error = %v, want context canceled", err)
			}

			fx.quiet(t, "after canceling sent REGISTER")
		})
	})

	t.Run("cancel after confirmation cannot rewrite committed result", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newRegMemFixture(t, Options{})
			if err := fx.ua.Start(t.Context()); err != nil {
				t.Fatalf("UserAgent.Start() error = %v, want nil", err)
			}

			registrar := registrarURI(t, "confirmed-cancel")
			op, opCtx, sender := newTestRegOper(t.Context(), t, fx.ua, registrar)
			returned := make(chan struct{})
			release := make(chan struct{})
			go op.run(opCtx, func(ctx context.Context) (*sip.ResponseEnvelope, error) {
				res, err := sender.start(ctx)
				close(returned)
				<-release
				return res, err
			})
			wire := fx.next(t, sip.RequestMethodRegister, "")
			feedReg(t, wire, fx.ua.opts.Contact)
			<-returned
			if err := op.Cancel(t.Context()); err != nil {
				t.Fatalf("RegisterOperation.Cancel() error = %v, want nil", err)
			}

			close(release)
			<-op.Done()
			res, err := op.Wait(t.Context())
			if err != nil || res == nil || !res.Status().IsSuccessful() {
				t.Fatalf("RegisterOperation.Wait() after post-commit cancel = (%+v, %v), want confirmed success", res, err)
			}
			if got, ok := fx.ua.LookupRegistration(registrar); !ok || got != op.Registration() {
				t.Errorf("UserAgent.LookupRegistration(confirmed) = (%v, %v), want operation registration and true", got, ok)
			}
			if err := op.Cancel(t.Context()); err != nil {
				t.Fatalf("RegisterOperation.Cancel(after Done) error = %v, want nil", err)
			}

			time.Sleep(60 * time.Second)
			synctest.Wait()
			refresh := fx.next(t, sip.RequestMethodRegister, "")
			feedReg(t, refresh, fx.ua.opts.Contact)
			synctest.Wait()
		})
	})
}
