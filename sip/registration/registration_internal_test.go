package registration

import (
	"bytes"
	"context"
	"log/slog"
	"math"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/pkg/errclass"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

func TestNew(t *testing.T) {
	t.Parallel()

	t.Run("does not send and copies inputs", func(t *testing.T) {
		t.Parallel()

		fx := newWireFixture(t, nil)
		aor, contact, registrar := testURIs()
		policy := &RedirectPolicy{
			AllowTarget: func(context.Context, *sip.RequestEnvelope, *sip.URI) (bool, error) { return true, nil },
		}

		reg, err := New(fx.elm, aor, contact, registrar, Options{RedirectPolicy: policy})
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}

		aor.User = sip.MakeUserInfo("mutated")
		contact.Addr = sip.MakeHostAddr("mutated.example.test")
		registrar.Addr = sip.MakeHostAddr("mutated-registrar.example.test")
		policy.MaxDepth = 99

		wantAOR, wantContact, wantRegistrar := testURIs()
		if !reg.aor.Equal(wantAOR) {
			t.Errorf("reg.aor = %v, want constructor copy %v", reg.aor, wantAOR)
		}
		if !reg.registrar.Equal(wantRegistrar) {
			t.Errorf("reg.registrar = %v, want constructor copy %v", reg.registrar, wantRegistrar)
		}
		if reg.opts.RedirectPolicy.MaxDepth == 99 {
			t.Error("reg.opts.RedirectPolicy reflects caller mutation, want constructor copy")
		}

		bindings := reg.Bindings()
		if len(bindings) != 1 {
			t.Fatalf("Registration.Bindings() = %v, want one inert initial binding", bindings)
		}

		if got := bindings[0].Snapshot().Contact; got == nil || !got.Equal(wantContact) {
			t.Errorf("initial binding Contact = %v, want constructor copy %v", got, wantContact)
		}
		fx.quiet(t, "after New")
	})

	t.Run("no options", func(t *testing.T) {
		t.Parallel()

		fx := newWireFixture(t, nil)
		aor, contact, registrar := testURIs()
		reg, err := New(fx.elm, aor, contact, registrar)
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}

		bindings := reg.Bindings()
		if len(bindings) != 1 || bindings[0].Snapshot().Contact == nil || !bindings[0].Snapshot().Contact.Equal(contact) {
			t.Errorf("Registration.Bindings() = %v, want one inert initial binding with the constructor Contact", bindings)
		}

		if got := reg.opts.Binding.TTL; got != 10*time.Minute {
			t.Errorf("reg.opts.Binding.TTL = %v, want %v", got, 10*time.Minute)
		}
		if got := reg.opts.Binding.RefreshFraction; got != .5 {
			t.Errorf("reg.opts.Binding.RefreshFraction = %v, want %v", got, .5)
		}
		if reg.opts.Binding.ManualRefresh {
			t.Error("reg.opts.Binding.ManualRefresh = true, want false")
		}

		fx.quiet(t, "after New")
	})

	t.Run("last whole options value wins", func(t *testing.T) {
		t.Parallel()

		fx := newWireFixture(t, nil)
		aor, contact, registrar := testURIs()
		first := Options{Binding: BindingOptions{TTL: 10 * time.Second}}
		second := Options{}

		reg, err := New(fx.elm, aor, contact, registrar, first, second)
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}

		if got := reg.opts.Binding.TTL; got != 10*time.Minute {
			t.Errorf("reg.opts.Binding.TTL = %v, want %v", got, 10*time.Minute)
		}
	})

	allowTarget := func(context.Context, *sip.RequestEnvelope, *sip.URI) (bool, error) { return true, nil }
	tests := []struct {
		name   string
		mutate func(*regTestConfig)
	}{
		{"missing AOR", func(o *regTestConfig) { o.AOR = nil }},
		{"invalid AOR", func(o *regTestConfig) { o.AOR = &sip.URI{} }},
		{"missing Contact", func(o *regTestConfig) { o.Contact = nil }},
		{"invalid Contact", func(o *regTestConfig) { o.Contact = &sip.URI{} }},
		{"missing Registrar", func(o *regTestConfig) { o.Registrar = nil }},
		{"invalid Registrar", func(o *regTestConfig) { o.Registrar = &sip.URI{} }},
		{"Registrar with userinfo", func(o *regTestConfig) { o.Registrar.User = sip.MakeUserInfo("registrar") }},
		{"negative TTL", func(o *regTestConfig) { o.Binding.TTL = -time.Second }},
		{"fractional-second TTL", func(o *regTestConfig) { o.Binding.TTL = 1500 * time.Millisecond }},
		{"NaN refresh fraction", func(o *regTestConfig) { o.Binding.RefreshFraction = math.NaN() }},
		{"infinite refresh fraction", func(o *regTestConfig) { o.Binding.RefreshFraction = math.Inf(1) }},
		{"out-of-range refresh fraction", func(o *regTestConfig) { o.Binding.RefreshFraction = 1 }},
		{"negative auth attempts", func(o *regTestConfig) { o.MaxAuthAttempts = -1 }},
		{"negative redirect depth", func(o *regTestConfig) {
			o.RedirectPolicy = &RedirectPolicy{MaxDepth: -1, AllowTarget: allowTarget}
		}},
		{"negative redirect attempts", func(o *regTestConfig) {
			o.RedirectPolicy = &RedirectPolicy{MaxAttempts: -1, AllowTarget: allowTarget}
		}},
		{"negative redirect timeout", func(o *regTestConfig) {
			o.RedirectPolicy = &RedirectPolicy{Timeout: -time.Second, AllowTarget: allowTarget}
		}},
		{"redirect policy without AllowTarget", func(o *regTestConfig) { o.RedirectPolicy = &RedirectPolicy{} }},
		{"outbound instance in Contact URI", func(o *regTestConfig) {
			o.Contact.Params = make(sip.Values).Set("+sip.instance", "urn:uuid:test")
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fx := newWireFixture(t, nil)
			cfg := validOpts()
			tt.mutate(&cfg)
			reg, err := New(fx.elm, cfg.AOR, cfg.Contact, cfg.Registrar, cfg.Options)
			if err == nil {
				t.Fatalf("New() error = nil, want invalid input error")
			}
			if reg != nil {
				t.Errorf("New() registration = %+v, want nil", reg)
			}

			fx.quiet(t, "after rejected New")
		})
	}

	t.Run("nil sender", func(t *testing.T) {
		t.Parallel()

		aor, contact, registrar := testURIs()
		reg, err := New(nil, aor, contact, registrar)
		if reg != nil || !errors.Is(err, errInvalidReg) {
			t.Errorf("New(nil) = %p, %v; want nil, %v", reg, err, errInvalidReg)
		}
	})
}

type statefulSenderStub func(context.Context, *sip.RequestEnvelope, ...sip.SendRequestStatefulOptions) (sip.ClientTransaction, error)

func (s statefulSenderStub) SendRequestStateful(
	ctx context.Context,
	req *sip.RequestEnvelope,
	opts ...sip.SendRequestStatefulOptions,
) (sip.ClientTransaction, error) {
	return s(ctx, req, opts...)
}

func checkIdleReg(t *testing.T, reg *Registration) {
	t.Helper()

	b := initialBinding(t, reg)
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if reg.state != startupStateIdle || reg.exchangeDone != nil || b.expiryTmr != nil || b.refreshTmr != nil {
		t.Fatalf("state/lease/expiry/refresh = %v/%p/%p/%p, want idle with no lease or timers",
			reg.state, reg.exchangeDone, b.expiryTmr, b.refreshTmr)
	}
}

func TestStart_AdmissionRace(t *testing.T) {
	t.Parallel()

	t.Run("tracking and stop", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			reg, saved := dormantFixture(t, fx)
			var m Manager
			var startErr, trackErr error
			var wg sync.WaitGroup
			gate := make(chan struct{})
			wg.Go(func() {
				<-gate
				startErr = reg.Start(t.Context())
			})
			wg.Go(func() {
				<-gate
				trackErr = m.TrackRegistration(reg)
			})
			wg.Go(func() {
				<-gate
				reg.Stop()
			})
			synctest.Wait()

			close(gate)
			wg.Wait()

			if startErr != nil && !errclass.IsClosed(startErr) {
				t.Errorf("Registration.Start() error = %v, want nil or closed", startErr)
			}
			startWon := startErr == nil && errclass.IsConflict(trackErr)
			if trackErr != nil && !errclass.IsClosed(trackErr) && !startWon {
				t.Errorf("Manager.TrackRegistration() error = %v, want nil, closed or conflict after start", trackErr)
			}

			cfg := validOpts()
			if got, ok := m.LookupRegistration(cfg.AOR, cfg.Registrar); ok || got != nil {
				t.Errorf("Manager.LookupRegistration() after stop = %p/%t, want nil/false", got, ok)
			}
			if n := len(m.regs); n != 0 {
				t.Errorf("tracked registrations after stop = %d, want 0", n)
			}

			if err := reg.Start(t.Context()); !errclass.IsClosed(err) {
				t.Errorf("Registration.Start() after stop error = %v, want closed", err)
			}
			advanceNoWire(t, fx, time.Until(saved.Bindings[0].ExpiresAt)+time.Second, "after stop")
		})
	})

	t.Run("two starts", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			reg, saved := dormantFixture(t, fx)
			gate := make(chan struct{})
			results := make(chan error, 2)
			for range 2 {
				go func() {
					<-gate
					results <- errors.Wrap(reg.Start(t.Context()))
				}()
			}

			synctest.Wait()
			close(gate)
			err1, err2 := <-results, <-results
			if (err1 == nil) == (err2 == nil) {
				t.Fatalf("concurrent Registration.Start() errors = (%v, %v), want exactly one nil", err1, err2)
			}
			if !errclass.IsConflict(err1) && !errclass.IsConflict(err2) {
				t.Fatalf("concurrent Registration.Start() errors = (%v, %v), want one conflict", err1, err2)
			}

			wire := nextRegisterAt(t, fx, saved.Bindings[0].RefreshAt)
			confirmGrant(t, wire, validOpts().Contact)
			fx.quiet(t, "after concurrent starts")
		})
	})
}

type regLockProbeContext struct {
	context.Context
	mu           *sync.Mutex
	errUnderLock atomic.Bool
}

func (ctx *regLockProbeContext) Err() error {
	if ctx.mu.TryLock() {
		ctx.mu.Unlock()
	} else {
		ctx.errUnderLock.Store(true)
	}

	return ctx.Context.Err()
}

func TestRegistration_StartContextErrUnderLock(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newWireFixture(t, nil)
		reg, _ := dormantFixture(t, fx)
		probe := &regLockProbeContext{Context: t.Context(), mu: &reg.mu}

		if err := reg.Start(probe); err != nil {
			t.Fatalf("Registration.Start() error = %v, want nil", err)
		}
		if !probe.errUnderLock.Load() {
			t.Fatal("context Err() was not evaluated under Registration.mu during admission")
		}
	})
}

func TestRegistration_StartAsync(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		manual bool
	}{{"automatic", false}, {"manual", true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				fx := newWireFixture(t, nil)
				cfg := validOpts()
				cfg.Binding.ManualRefresh = tc.manual
				cfg.Binding.TTL = 120 * time.Second
				cfg.Authenticator = new(regAuthenticator)
				cfg.MaxAuthAttempts = 1
				target := bindingTestURI(t, "sip:redirected.example.test")
				cfg.RedirectPolicy = &RedirectPolicy{
					AllowTarget: func(_ context.Context, _ *sip.RequestEnvelope, uri *sip.URI) (bool, error) {
						return uri.Equal(target), nil
					},
				}

				gate := make(chan struct{})
				entered := make(chan struct{}, 1)
				sender := statefulSenderStub(func(ctx context.Context, req *sip.RequestEnvelope,
					opts ...sip.SendRequestStatefulOptions,
				) (sip.ClientTransaction, error) {
					select {
					case entered <- struct{}{}:
					default:
					}
					<-gate
					return errors.Wrap2(fx.elm.SendRequestStateful(ctx, req, opts...))
				})
				reg, err := New(sender, cfg.AOR, cfg.Contact, cfg.Registrar, cfg.Options)
				if err != nil {
					t.Fatalf("New() error = %v, want nil", err)
				}
				defer reg.Stop()
				release := sync.OnceFunc(func() { close(gate) })
				defer release()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if err := startAdmission(ctx, t, reg); err != nil {
					t.Fatalf("Registration.Start() error = %v, want nil", err)
				}
				select {
				case <-entered:
				default:
					t.Fatal("sender not entered, want initial REGISTER in progress")
				}
				release()
				first := fx.next(t)
				lease := reg.exchangeDone

				advanceNoWire(t, fx, time.Millisecond, "before cancellation")
				cancel()
				advanceNoWire(t, fx, time.Millisecond, "after cancellation")
				if err := startAdmission(t.Context(), t, reg); !errclass.IsConflict(err) {
					t.Fatalf("duplicate Registration.Start() error = %v, want conflict", err)
				}

				b := initialBinding(t, reg)
				if lease == nil || reg.exchangeDone != lease || b.expiryTmr != nil || b.refreshTmr != nil {
					t.Fatalf("lease/expiry/refresh = %p/%p/%p, want original lease %p and no timers",
						reg.exchangeDone, b.expiryTmr, b.refreshTmr, lease)
				}

				respondRedirect(t, first, target)
				www, _ := regChals()
				respondWithHdrs(t, fx.next(t), sip.ResponseStatusUnauthorized, www)
				authed := fx.next(t)
				assertRegAuthHdrs(t, authed, 1, 0)
				respondMinExpires(t, authed, 600*time.Second)
				retry := fx.next(t)

				if got := contactExpires(t, retry); got != "600" {
					t.Fatalf("REGISTER Contact expires = %q, want 600", got)
				}
				confirmGrant(t, retry, cfg.Contact)
				if !b.Snapshot().Active {
					t.Fatal("Binding.Snapshot() inactive after retries, want active")
				}
				if tc.manual {
					advanceNoWire(t, fx, time.Minute, "manual maintenance")
				} else {
					time.Sleep(time.Minute)
					confirmGrant(t, fx.next(t), cfg.Contact)
				}
			})
		})
	}

	t.Run("canceled before admission", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			reg := newTestReg(t, fx, validOpts())
			defer reg.Stop()
			ctx, cancel := context.WithCancelCause(t.Context())
			cause := errors.New("withdrawn before start")
			cancel(cause)
			if err := startAdmission(ctx, t, reg); !errors.Is(err, cause) {
				t.Fatalf("Registration.Start() error = %v, want cause %v", err, cause)
			}

			checkIdleReg(t, reg)
			fx.quiet(t, "canceled admission")
			admitRegistration(t, reg)
			confirmGrant(t, fx.next(t), validOpts().Contact)
			if !initialBinding(t, reg).Snapshot().Active {
				t.Fatal("Binding.Snapshot() inactive after retry, want active")
			}
		})
	})

	t.Run("stop drains tracked lease", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			reg := newTestReg(t, fx, validOpts())
			defer reg.Stop()
			var m Manager
			if err := m.TrackRegistration(reg); err != nil {
				t.Fatalf("Manager.TrackRegistration() error = %v, want nil", err)
			}

			admitRegistration(t, reg)
			wire := fx.next(t)
			reg.Stop()
			synctest.Wait()

			if reg.exchangeDone == nil || len(m.regs) != 1 {
				t.Fatalf("pending lease/tracked = %p/%d, want active/1", reg.exchangeDone, len(m.regs))
			}
			fx.quiet(t, "after Stop")
			confirmGrant(t, wire, validOpts().Contact)
			if reg.exchangeDone != nil || len(m.regs) != 0 {
				t.Fatalf("settled lease/tracked = %p/%d, want nil/0", reg.exchangeDone, len(m.regs))
			}

			advanceNoWire(t, fx, 121*time.Second, "after stopped exchange")
		})
	})
}

func TestRegistration_StartCanceledWhileWaiting(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newWireFixture(t, nil)
		reg := newTestReg(t, fx, validOpts())
		defer reg.Stop()
		ctx, cancel := context.WithCancelCause(t.Context())
		cause := errors.New("withdrawn during admission")
		starting := make(chan struct{})
		done := make(chan error, 1)

		reg.mu.Lock()
		go func() {
			close(starting)
			done <- reg.Start(ctx)
		}()
		// Mutex contention is not a durable block for synctest.Wait.
		<-starting
		cancel(cause)
		reg.mu.Unlock()

		if err := <-done; !errors.Is(err, cause) {
			t.Fatalf("Registration.Start() error = %v, want cause %v", err, cause)
		}
		synctest.Wait()

		checkIdleReg(t, reg)
		fx.quiet(t, "canceled while waiting for admission")
		admitRegistration(t, reg)
		confirmGrant(t, fx.next(t), validOpts().Contact)
	})
}

func TestRegistration_StartEvents(t *testing.T) {
	t.Parallel()

	sendErr := errors.New("transport failed")
	for _, tc := range []struct {
		name   string
		status sip.ResponseStatus
		err    error
		kind   EventKind
	}{
		{"rejected", sip.ResponseStatusForbidden, nil, EventKindExchangeFailed},
		{"unmatched", sip.ResponseStatusOK, ErrUnconfirmed, EventKindExchangeFailed},
		{"transport", 0, sendErr, EventKindExchangeFailed},
		{"confirmed", sip.ResponseStatusOK, nil, EventKindConfirmed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				fx := newWireFixture(t, nil)
				cfg := validOpts()
				if errors.Is(tc.err, sendErr) {
					fx.tp.send = func(context.Context, *sip.RequestEnvelope) error { return errors.Wrap(sendErr) }
				}

				reg := newTestReg(t, fx, cfg)
				defer reg.Stop()
				b := initialBinding(t, reg)
				block := make(chan struct{})
				defer close(block)
				defer reg.BindEventHandler(EventHandlerFunc(func(evt Event) {
					evt.Snapshot.Contact.User = sip.MakeUserInfo("mutated")
					<-block
				}))()
				events, handler := captureEvts()
				defer reg.BindEventHandler(handler)()
				pending := nextEvt(t, events)
				if pending.Kind != EventKindReplay || pending.Snapshot.Active || pending.Snapshot.Response != nil || pending.Snapshot.Error != nil {
					t.Fatalf("initial event kind/state = %v/%+v, want pending replay", pending.Kind, pending.Snapshot)
				}

				admitRegistration(t, reg)
				switch {
				case tc.kind == EventKindConfirmed:
					confirmGrant(t, fx.next(t), cfg.Contact)
				case !errors.Is(tc.err, sendErr):
					respond(t, fx.next(t), tc.status)
				}

				check := func(evt Event, kind EventKind) {
					t.Helper()

					s := evt.Snapshot
					if evt.Kind != kind || evt.Binding != b || !cfg.Contact.Equal(s.Contact) || s.Active != (tc.kind == EventKindConfirmed) {
						t.Fatalf("event kind/binding/contact/active = %v/%p/%v/%t, want %v/%p/%v/%t",
							evt.Kind, evt.Binding, s.Contact, s.Active, kind, b, cfg.Contact, tc.kind == EventKindConfirmed)
					}
					var status sip.ResponseStatus
					if s.Response != nil {
						status = s.Response.Status()
					}
					if status != tc.status || !errors.Is(s.Error, tc.err) {
						t.Fatalf("event status/error = %v/%v, want %v/%v", status, s.Error, tc.status, tc.err)
					}
				}

				check(nextEvt(t, events), tc.kind)
				late, replay := captureEvts()
				defer reg.BindEventHandler(replay)()
				if tc.kind == EventKindConfirmed {
					time.Sleep(time.Minute)
					confirmGrant(t, fx.next(t), cfg.Contact)
				}

				check(nextEvt(t, late), EventKindReplay)
				if tc.kind == EventKindConfirmed {
					check(nextEvt(t, late), EventKindConfirmed)
					check(nextEvt(t, events), EventKindConfirmed)
				}

				synctest.Wait()
				assertNoEvt(t, events, "after settlement")
				assertNoEvt(t, late, "after replay")
			})
		})
	}
}

func TestRegistration_Start_CustomSender(t *testing.T) {
	t.Parallel()

	wantErr := errors.New("injected send failure")
	sender := statefulSenderStub(func(ctx context.Context, req *sip.RequestEnvelope, opts ...sip.SendRequestStatefulOptions) (sip.ClientTransaction, error) {
		if got := req.Method(); got != sip.RequestMethodRegister {
			t.Errorf("request method = %v, want REGISTER", got)
		}
		if len(opts) != 1 || opts[0].BeforeAttempt == nil || !opts[0].BeforeAttempt(ctx, &sip.RequestAttempt{Request: req}) {
			t.Error("expected the live registration to admit the send attempt")
		}

		return nil, wantErr
	})
	cfg := validOpts()
	reg, err := New(sender, cfg.AOR, cfg.Contact, cfg.Registrar, cfg.Options)
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}
	t.Cleanup(reg.Stop)

	if got := awaitStart(t, startAsync(t.Context(), reg)); got.res != nil || !errors.Is(got.err, wantErr) {
		t.Errorf("initial event response/error = %v/%v, want nil/%v", got.res, got.err, wantErr)
	}
}

func TestRegistration_Start_Logger(t *testing.T) {
	t.Parallel()

	for _, withLogger := range []bool{false, true} {
		name := "use default logger"
		if withLogger {
			name = "use registration logger"
		}

		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var sink bytes.Buffer
			var opts Options
			if withLogger {
				opts.Logger = slog.New(slog.NewJSONHandler(&sink, nil))
			}

			wantErr := errors.New("injected send failure")
			sender := statefulSenderStub(func(ctx context.Context, _ *sip.RequestEnvelope, opts ...sip.SendRequestStatefulOptions) (sip.ClientTransaction, error) {
				if len(opts) != 1 || opts[0].Logger == nil {
					t.Errorf("send options = %+v, want one options value with a logger", opts)
				} else if withLogger {
					opts[0].Logger.InfoContext(ctx, "register probe")
				}

				return nil, wantErr
			})
			aor, contact, registrar := testURIs()
			aor.User = sip.MakeUserPasswordInfo("alice", "test-password")
			reg, err := New(sender, aor, contact, registrar, opts)
			if err != nil {
				t.Fatalf("New() error = %v, want nil", err)
			}
			t.Cleanup(reg.Stop)

			if got := awaitStart(t, startAsync(t.Context(), reg)); !errors.Is(got.err, wantErr) {
				t.Fatalf("initial event error = %v, want %v", got.err, wantErr)
			}
			if withLogger {
				got := sink.String()
				if !strings.Contains(got, `"aor":"sip:alice:***@example.test"`) || strings.Contains(got, "test-password") {
					t.Errorf("registration log = %q, want masked AoR password", got)
				}
			}
		})
	}
}

func TestRegistration_Start(t *testing.T) {
	t.Parallel()

	t.Run("zero value", func(t *testing.T) {
		t.Parallel()

		var reg Registration
		if err := reg.Start(t.Context()); err == nil {
			t.Fatal("zero Registration.Start() error = nil, want invalid registration error")
		}
	})

	fx := newWireFixture(t, nil)
	opts := validOpts()
	reg := newTestReg(t, fx, opts)
	fx.quiet(t, "before Start")

	foreign := &sip.Element{}
	ctx := sip.ContextWithElement(t.Context(), foreign)
	firstDone := startAsync(ctx, reg)
	wire := fx.next(t)

	secondDuring := make(chan error, 1)
	go func() {
		err := reg.Start(t.Context())
		secondDuring <- err
	}()
	select {
	case err := <-secondDuring:
		if err == nil {
			t.Fatal("second Start during first exchange error = nil, want conflict")
		} else if !errclass.IsConflict(err) {
			t.Errorf("second Start during first exchange error = %v, want conflict class", err)
		}
	case <-time.After(wireAttemptTimeout):
		t.Fatal("second Start during first exchange did not return")
	}

	assertInitialRegister(t, wire, opts.AOR, opts.Contact, opts.Registrar)
	respond(t, wire, sip.ResponseStatusForbidden)
	got := awaitStart(t, firstDone)
	if got.err != nil {
		t.Fatalf("first Start() error = %v, want nil for final 403", got.err)
	}
	if got.res == nil {
		t.Fatal("first Start() response = nil, want final 403")
	}
	if status := got.res.Status(); status != sip.ResponseStatusForbidden {
		t.Errorf("first Start() response status = %v, want %v", status, sip.ResponseStatusForbidden)
	}

	if err := reg.Start(t.Context()); err == nil {
		t.Fatal("second Start after settlement error = nil, want conflict")
	} else if !errclass.IsConflict(err) {
		t.Errorf("second Start after settlement error = %v, want conflict class", err)
	}

	fx.quiet(t, "after duplicate Starts")
}

func TestRegistration_StartManaged_Canceled(t *testing.T) {
	t.Parallel()

	t.Run("pre-canceled context", func(t *testing.T) {
		t.Parallel()

		fx := newWireFixture(t, nil)
		reg := newTestReg(t, fx, validOpts())
		var mng Manager
		if err := mng.TrackRegistration(reg); err != nil {
			t.Fatalf("Manager.TrackRegistration() error = %v, want nil", err)
		}

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		res, err := reg.startManaged(ctx)
		if err == nil {
			t.Fatal("pre-canceled Registration.startManaged() error = nil, want context cancellation")
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("pre-canceled Registration.startManaged() error = %v, want context.Canceled", err)
		}
		if res != nil {
			t.Errorf("pre-canceled Registration.startManaged() response = %+v, want nil", res)
		}

		aor, _, registrar := testURIs()
		if got, ok := mng.LookupRegistration(aor, registrar); ok || got != nil {
			t.Errorf("Manager.LookupRegistration() = (%v, %v) after canceled Start, want (nil, false)", got, ok)
		}

		fx.quiet(t, "after pre-canceled Start")
	})

	t.Run("canceled before commit", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			reg := newTestReg(t, fx, validOpts())
			var mng Manager
			if err := mng.TrackRegistration(reg); err != nil {
				t.Fatalf("Manager.TrackRegistration() error = %v, want nil", err)
			}

			ctx, cancel := context.WithCancel(t.Context())
			done := startManagedAsync(ctx, reg)
			wire := fx.next(t)

			reg.mu.Lock()
			locked := true
			defer func() {
				if locked {
					reg.mu.Unlock()
				}
			}()

			respond(t, wire, sip.ResponseStatusForbidden)
			// Mutex waits are not durably blocked for synctest.Wait. Give the
			// start worker bounded scheduling opportunities to reach the commit
			// lock before cancellation wins the race.
			for range 100 {
				runtime.Gosched()
			}
			cancel()
			reg.mu.Unlock()

			locked = false

			got := awaitStart(t, done)
			if got.err == nil {
				t.Fatal("Registration.startManaged() canceled before commit error = nil, want context cancellation")
			}
			if !errors.Is(got.err, context.Canceled) {
				t.Errorf("Registration.startManaged() canceled before commit error = %v, want context.Canceled", got.err)
			}
			if got.res == nil {
				t.Fatal("Registration.startManaged() canceled before commit response = nil, want final 403 evidence")
			}
			if sts := got.res.Status(); sts != sip.ResponseStatusForbidden {
				t.Errorf("Registration.startManaged() canceled before commit response status = %v, want %v", sts, sip.ResponseStatusForbidden)
			}

			committed := reg.Bindings()[0].Snapshot().Response
			if committed != nil {
				t.Errorf("initial binding Binding.Snapshot().Response = %+v after cancellation, want no committed outcome", committed)
			}

			aor, _, registrar := testURIs()
			if got, ok := mng.LookupRegistration(aor, registrar); ok || got != nil {
				t.Errorf("Manager.LookupRegistration() = (%v, %v) after pre-commit cancellation, want (nil, false)", got, ok)
			}
		})
	})

	t.Run("blocked before send", func(t *testing.T) {
		t.Parallel()

		locator := &blockingLocator{entered: make(chan struct{})}
		fx := newWireFixture(t, locator)
		reg := newTestReg(t, fx, validOpts())
		var mng Manager
		if err := mng.TrackRegistration(reg); err != nil {
			t.Fatalf("Manager.TrackRegistration() error = %v, want nil", err)
		}

		cancelCause := errors.New("test cancellation cause")
		ctx, cancel := context.WithCancelCause(t.Context())
		done := startManagedAsync(ctx, reg)
		select {
		case <-locator.entered:
		case <-time.After(wireAttemptTimeout):
			t.Fatal("remote locator was not entered")
		}
		cancel(cancelCause)

		got := awaitStart(t, done)
		if got.err == nil {
			t.Fatal("blocked Registration.startManaged() error = nil, want context cancellation")
		}
		if !errors.Is(got.err, context.Canceled) {
			t.Errorf("blocked Registration.startManaged() error = %v, want context.Canceled", got.err)
		}
		if !errors.Is(got.err, cancelCause) {
			t.Errorf("blocked Registration.startManaged() error = %v, want cancellation cause %v", got.err, cancelCause)
		}
		if got.res != nil {
			t.Errorf("blocked Registration.startManaged() response = %+v, want nil", got.res)
		}

		aor, _, registrar := testURIs()
		if got, ok := mng.LookupRegistration(aor, registrar); ok || got != nil {
			t.Errorf("Manager.LookupRegistration() = (%v, %v) after blocked cancellation, want (nil, false)", got, ok)
		}

		fx.quiet(t, "after blocked cancellation")
	})
}

func TestRegistration_Stop(t *testing.T) {
	t.Parallel()

	t.Run("untracked handle stops maintenance without wire removal", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			opts := validOpts()
			reg := newTestReg(t, fx, opts)
			done := startAsync(t.Context(), reg)
			respondBindingContacts(t, fx.next(t), header.Contact{
				bindingContactAddr(opts.Contact, new("120")),
			}, 0)

			if got := awaitStart(t, done); got.err != nil {
				t.Fatalf("Start() error = %v, want nil", got.err)
			}

			reg.Stop()
			reg.Stop()
			if _, err := reg.Bindings()[0].Refresh(t.Context()); err == nil {
				t.Error("Binding.Refresh(after Stop) error = nil, want closed error")
			} else if !errclass.IsClosed(err) {
				t.Errorf("Binding.Refresh(after Stop) error = %v, want closed class", err)
			}

			time.Sleep(61 * time.Second)
			synctest.Wait()
			fx.quiet(t, "after stopped registration refresh deadline")
		})
	})

	t.Run("tracked stop retires one key without affecting sibling", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			var mng Manager
			firstOpts := optionsForUser("first")
			secondOpts := optionsForUser("second")
			first := newTestReg(t, fx, firstOpts)
			second := newTestReg(t, fx, secondOpts)
			for _, reg := range []*Registration{first, second} {
				if err := mng.TrackRegistration(reg); err != nil {
					t.Fatalf("TrackRegistration() error = %v, want nil", err)
				}
			}

			firstStart := startAsync(t.Context(), first)
			respondBindingContacts(t, fx.next(t), header.Contact{
				bindingContactAddr(firstOpts.Contact, new("120")),
			}, 0)

			if got := awaitStart(t, firstStart); got.err != nil {
				t.Fatalf("first Start() error = %v, want nil", got.err)
			}
			secondStart := startAsync(t.Context(), second)
			respondBindingContacts(t, fx.next(t), header.Contact{
				bindingContactAddr(secondOpts.Contact, new("120")),
			}, 0)

			if got := awaitStart(t, secondStart); got.err != nil {
				t.Fatalf("second Start() error = %v, want nil", got.err)
			}

			first.Stop()
			if got, ok := mng.LookupRegistration(firstOpts.AOR, firstOpts.Registrar); ok || got != nil {
				t.Errorf("Manager.LookupRegistration(stopped first) = (%v, %v), want nil and false", got, ok)
			}
			if got, ok := mng.LookupRegistration(secondOpts.AOR, secondOpts.Registrar); !ok || got != second {
				t.Errorf("Manager.LookupRegistration(second sibling) = (%v, %v), want original registration and true", got, ok)
			}

			time.Sleep(60 * time.Second)
			synctest.Wait()
			wire := fx.next(t)
			if got := wire.env.Message().Method; got != sip.RequestMethodRegister {
				t.Fatalf("wire method after sibling refresh = %v, want REGISTER", got)
			}

			if got := contactExpires(t, wire); got == "0" {
				t.Error("wire Contact expires = 0 after Stop, want no targeted removal")
			}
			contacts := wire.env.Message().Headers.Get("Contact")
			if len(contacts) != 1 || !contacts[0].(header.Contact)[0].URI.Equal(secondOpts.Contact) {
				t.Errorf("wire Contact after sibling refresh = %+v, want second binding Contact", contacts)
			}

			respondBindingContacts(t, wire, header.Contact{
				bindingContactAddr(secondOpts.Contact, new("120")),
			}, 0)
			synctest.Wait()

			fx.quiet(t, "after sibling refresh response")
		})
	})
}
