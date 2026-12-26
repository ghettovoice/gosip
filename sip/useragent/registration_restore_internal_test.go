package useragent

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/pkg/errclass"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/registration"
)

func managedSnap(tb testing.TB, opts Options, registrar *sip.URI) registration.Snapshot {
	tb.Helper()

	source := newRegMemFixture(tb, opts)
	if err := source.ua.Start(tb.Context()); err != nil {
		tb.Fatalf("source UserAgent.Start() error = %v, want nil", err)
	}

	op, err := source.ua.DoRegister(tb.Context(), registrar)
	if err != nil {
		tb.Fatalf("source UserAgent.DoRegister() error = %v, want nil", err)
	}
	feedReg(tb, source.next(tb, sip.RequestMethodRegister, ""), source.ua.opts.Contact)
	if res, err := op.Wait(tb.Context()); err != nil || res == nil || !res.Status().IsSuccessful() {
		tb.Fatalf("source RegisterOperation.Wait() = (%p, %v), want 2xx and nil", res, err)
	}

	snap, err := op.Registration().Snapshot()
	if err != nil {
		tb.Fatalf("registration.Registration.Snapshot() error = %v, want nil", err)
	}
	if err := source.ua.Close(); err != nil {
		tb.Fatalf("source UserAgent.Close() error = %v, want nil", err)
	}

	return snap
}

func restoreImmediate(tb testing.TB, ua *UserAgent, snap registration.Snapshot) *registration.Registration {
	tb.Helper()

	reg, err := ua.RestoreRegistration(snap, registration.RestoreOptions{Policy: registration.RestorePolicyRefreshImmediately})
	if err != nil || reg == nil {
		tb.Fatalf("UserAgent.RestoreRegistration() = (%p, %v), want handle and nil", reg, err)
	}

	return reg
}

func requireRegLookup(tb testing.TB, ua *UserAgent, registrar *sip.URI, want *registration.Registration) {
	tb.Helper()

	if got, ok := ua.LookupRegistration(registrar); got != want || ok != (want != nil) {
		tb.Fatalf("UserAgent.LookupRegistration() = (%p, %t), want (%p, %t)", got, ok, want, want != nil)
	}
}

func requireManagedBlocked(tb testing.TB, reg *registration.Registration, closed bool) {
	tb.Helper()

	ctx := tb.Context()
	binds := reg.Bindings()
	if len(binds) != 1 {
		tb.Fatalf("registration.Registration.Bindings() length = %d, want 1", len(binds))
	}

	check := func(method string, err error) {
		tb.Helper()

		if closed && !errclass.IsClosed(err) {
			tb.Errorf("registration.%s() error = %v, want closed", method, err)
		} else if !closed && !errclass.IsConflict(err) {
			tb.Errorf("registration.%s() error = %v, want conflict", method, err)
		}
	}

	check("Registration.Start", reg.Start(ctx))
	other := inviteAttemptTarget(memPeerAddr)
	_, _, err := reg.AddBinding(ctx, other)
	check("Registration.AddBinding", err)
	_, err = binds[0].Refresh(ctx)
	check("Binding.Refresh", err)
	_, err = binds[0].Replace(ctx, other)
	check("Binding.Replace", err)
	_, err = binds[0].Unregister(ctx)
	check("Binding.Unregister", err)
}

func TestUserAgent_RestoreRegistration(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		registrar := registrarURI(t, "restore")
		snap := managedSnap(t, Options{Contact: mustEndpointURI(t, "sip:alice@other.example.test")}, registrar)
		wrong, malformed := snap, snap
		wrong.AOR = "sip:bob@ua.test"
		malformed.CallID = ""
		fx := newRegMemFixture(t, Options{})
		for _, tc := range []struct {
			name string
			snap registration.Snapshot
			opts registration.RestoreOptions
		}{
			{"wrong AOR", wrong, registration.RestoreOptions{}},
			{"malformed", malformed, registration.RestoreOptions{}},
			{"unknown policy", snap, registration.RestoreOptions{Policy: 255}},
			{"authenticator", snap, registration.RestoreOptions{Authenticator: &countingAuthenticator{}}},
			{"attempts", snap, registration.RestoreOptions{MaxAuthAttempts: 1}},
			{"redirect", snap, registration.RestoreOptions{RedirectPolicy: &registration.RedirectPolicy{}}},
			{"logger", snap, registration.RestoreOptions{Logger: slog.Default()}},
		} {
			got, err := fx.ua.RestoreRegistration(tc.snap, tc.opts)
			if got != nil || err == nil || (tc.name == "malformed" && !errors.Is(err, registration.ErrInvalidSnapshot)) {
				t.Errorf("%s: UserAgent.RestoreRegistration() = (%p, %v), want nil and validation error", tc.name, got, err)
			}

			requireRegLookup(t, fx.ua, registrar, nil)
		}
		configured := newRegMemFixture(t, Options{Registrations: []RegistrationConfig{{Registrar: registrar}}})
		if got, err := configured.ua.RestoreRegistration(snap); got != nil || !errclass.IsConflict(err) {
			t.Errorf("configured UserAgent.RestoreRegistration() = (%p, %v), want nil and conflict", got, err)
		}

		requireRegLookup(t, configured.ua, registrar, nil)
		synctest.Wait()
		configured.quiet(t, "configured collision")
		fx.quiet(t, "invalid restore")

		reg := restoreImmediate(t, fx.ua, snap)
		requireRegLookup(t, fx.ua, registrar, reg)
		events := make(chan registration.Event, 4)
		t.Cleanup(reg.BindEventHandler(registration.EventHandlerFunc(func(evt registration.Event) { events <- evt })))
		evt := testutil.WaitResult(t, events, "staged replay")
		if evt.Kind != registration.EventKindReplay || !evt.Snapshot.Active || evt.Snapshot.Response != nil {
			t.Fatalf("staged event = (%v, active %t, response %p), want active replay without response",
				evt.Kind, evt.Snapshot.Active, evt.Snapshot.Response)
		}
		if got, err := fx.ua.RestoreRegistration(snap); got != nil || !errclass.IsConflict(err) {
			t.Fatalf("tracked UserAgent.RestoreRegistration() = (%p, %v), want nil and conflict", got, err)
		}

		requireRegLookup(t, fx.ua, registrar, reg)
		requireManagedBlocked(t, reg, false)
		got, err := reg.Snapshot()
		if err != nil {
			t.Fatalf("registration.Registration.Snapshot() error = %v, want nil", err)
		}

		if diff := cmp.Diff(snap, got); diff != "" {
			t.Fatalf("registration.Registration.Snapshot() mismatch (-want +got):\n%s", diff)
		}
		synctest.Wait()

		fx.quiet(t, "staged restore")
	})
}

func TestUserAgent_StagedRegistrationStopReuse(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		registrar := registrarURI(t, "staged-reuse")
		snap := managedSnap(t, Options{}, registrar)
		fx := newRegMemFixture(t, Options{})
		first := restoreImmediate(t, fx.ua, snap)
		requireRegLookup(t, fx.ua, registrar, first)

		first.Stop()
		requireRegLookup(t, fx.ua, registrar, nil)
		fx.ua.stagedMu.Lock()
		stagedCount := len(fx.ua.stagedRegs)
		fx.ua.stagedMu.Unlock()
		if stagedCount != 0 {
			t.Fatalf("staged registration count after Registration.Stop() = %d, want 0", stagedCount)
		}

		replacement, err := fx.ua.RestoreRegistration(snap, registration.RestoreOptions{Policy: registration.RestorePolicyRefreshImmediately})
		if err != nil || replacement == nil {
			t.Fatalf("UserAgent.RestoreRegistration() = (%p, %v), want replacement and nil", replacement, err)
		}
		if replacement == first {
			t.Fatalf("replacement registration = %p, want a new handle than stopped %p", replacement, first)
		}

		requireRegLookup(t, fx.ua, registrar, replacement)
		if err := fx.ua.Start(t.Context()); err != nil {
			t.Fatalf("UserAgent.Start() error = %v, want nil", err)
		}

		wire := fx.next(t, sip.RequestMethodRegister, "")
		if got := wire.env.URI(); !got.Equal(registrar) {
			t.Fatalf("REGISTER URI = %v, want %v", got, registrar)
		}
		feedReg(t, wire, fx.ua.opts.Contact)
		synctest.Wait()

		fx.quiet(t, "staged replacement startup")
	})
}

func TestUserAgent_StagedRegistrationStartStopRace(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		registrar := registrarURI(t, "staged-race")
		tp := &heldListenTransp{
			endpointTransport: newEndpointTransport(sip.UDPMetadata()),
			entered:           make(chan struct{}), release: make(chan struct{}), returned: make(chan struct{}),
		}

		ua := newInviteAttemptUA(t, Options{
			Contact: regTestContact(), Transports: []sip.Transport{tp},
			Listeners: []ListenerConfig{{Protocol: "UDP", Address: "127.0.0.1:0"}},
		})
		t.Cleanup(func() {
			if err := ua.Close(); err != nil {
				t.Errorf("UserAgent.Close() error = %v, want nil", err)
			}
		})
		reg := restoreImmediate(t, ua, managedSnap(t, Options{}, registrar))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		started := make(chan error, 1)
		go func() { started <- ua.Start(ctx) }()
		testutil.WaitClosed(t, tp.entered, "held listener")

		barrier := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); <-barrier; reg.Stop() }()
		go func() { defer wg.Done(); <-barrier; cancel() }()
		close(barrier)
		wg.Wait()
		close(tp.release)
		if err := testutil.WaitResult(t, started, "startup cancellation"); !errors.Is(err, context.Canceled) {
			t.Fatalf("UserAgent.Start() error = %v, want context.Canceled", err)
		}

		requireRegLookup(t, ua, registrar, nil)
		synctest.Wait()
		if got := tp.counters().sendCalls; got != 0 {
			t.Errorf("SendRequest calls = %d, want 0", got)
		}
	})
}

func TestUserAgent_RestoreRegistrationLifecycle(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"listener failure", "cancel during startup"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				registrar := registrarURI(t, "staged")
				configured := registrarURI(t, "configured")
				other := registrarURI(t, "during-start")
				late := managedSnap(t, Options{}, other)
				tp := &heldListenTransp{
					endpointTransport: newEndpointTransport(sip.UDPMetadata()),
					entered:           make(chan struct{}), release: make(chan struct{}), returned: make(chan struct{}),
				}

				wantErr := context.Canceled
				if mode == "listener failure" {
					wantErr = errors.New("listener unavailable")
					tp.listenErrs = []error{wantErr}
				}

				ua := newInviteAttemptUA(t, Options{
					Contact: regTestContact(), Transports: []sip.Transport{tp},
					Listeners:     []ListenerConfig{{Protocol: "UDP", Address: "127.0.0.1:0"}},
					Registrations: []RegistrationConfig{{Registrar: configured}},
				})
				t.Cleanup(func() {
					if err := ua.Close(); err != nil {
						t.Errorf("UserAgent.Close() error = %v, want nil", err)
					}
				})
				reg := restoreImmediate(t, ua, managedSnap(t, Options{}, registrar))
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				release := sync.OnceFunc(func() { close(tp.release) })
				defer release()
				done := make(chan error, 1)
				go func() { done <- ua.Start(ctx) }()
				testutil.WaitClosed(t, tp.entered, "held listener")
				requireRegLookup(t, ua, configured, nil)
				requireManagedBlocked(t, reg, false)
				if got, err := ua.RestoreRegistration(late); got != nil || err == nil {
					t.Errorf("during startup UserAgent.RestoreRegistration() = (%p, %v), want nil and error", got, err)
				}

				requireRegLookup(t, ua, other, nil)
				if mode == "cancel during startup" {
					cancel()
				}
				release()
				if err := testutil.WaitResult(t, done, "startup rollback"); !errors.Is(err, wantErr) {
					t.Fatalf("UserAgent.Start() error = %v, want %v", err, wantErr)
				}

				requireRegLookup(t, ua, registrar, nil)
				requireManagedBlocked(t, reg, true)
				synctest.Wait()
				if got := tp.counters().sendCalls; got != 0 {
					t.Errorf("SendRequest calls = %d, want 0", got)
				}
			})
		})
	}

	for _, mode := range []string{"close before start", "already canceled", "mixed startup"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				registrar := registrarURI(t, "restore")
				configured := registrarURI(t, "fresh")
				fx := newRegMemFixture(t, Options{Registrations: []RegistrationConfig{{Registrar: configured}}})
				snap := managedSnap(t, Options{}, registrar)
				reg := restoreImmediate(t, fx.ua, snap)
				switch mode {
				case "already canceled":
					ctx, cancel := context.WithCancel(t.Context())
					cancel()

					if err := fx.ua.Start(ctx); !errors.Is(err, context.Canceled) {
						t.Fatalf("UserAgent.Start() error = %v, want context canceled", err)
					}
					requireRegLookup(t, fx.ua, registrar, nil)
					requireManagedBlocked(t, reg, true)
					synctest.Wait()

					fx.quiet(t, "pre-canceled startup")
					if err := fx.ua.Start(t.Context()); err != nil {
						t.Fatalf("retry UserAgent.Start() error = %v, want nil", err)
					}
					if req := fx.next(t, sip.RequestMethodRegister, ""); !req.env.URI().Equal(configured) {
						t.Fatalf("retry REGISTER URI = %v, want %v", req.env.URI(), configured)
					}
				case "mixed startup":
					done := make(chan error, 1)
					go func() { done <- fx.ua.Start(t.Context()) }()
					synctest.Wait()

					select {
					case err := <-done:
						if err != nil {
							t.Fatalf("UserAgent.Start() error = %v, want nil", err)
						}
					default:
						t.Fatal("UserAgent.Start() blocked waiting for REGISTER response")
					}

					requireRegLookup(t, fx.ua, registrar, reg)
					wires := []inviteWireReq{fx.next(t, sip.RequestMethodRegister, ""), fx.next(t, sip.RequestMethodRegister, "")}
					for _, uri := range []*sip.URI{registrar, configured} {
						wire := regByURI(wires, uri)
						if wire.env == nil {
							t.Fatalf("missing REGISTER to %v, want one per registrar", uri)
						}
						feedReg(t, wire, fx.ua.opts.Contact)
					}

					synctest.Wait()
					fx.quiet(t, "mixed startup")
				}
				if err := fx.ua.Close(); err != nil {
					t.Fatalf("UserAgent.Close() error = %v, want nil", err)
				}

				requireRegLookup(t, fx.ua, registrar, nil)
				requireManagedBlocked(t, reg, true)
				if got, err := fx.ua.RestoreRegistration(snap); got != nil || !errors.Is(err, ErrClosed) {
					t.Fatalf("closed UserAgent.RestoreRegistration() = (%p, %v), want nil and ErrClosed", got, err)
				}

				time.Sleep(2 * time.Minute)
				synctest.Wait()
				fx.quiet(t, "after close")
			})
		})
	}
}

type regLookupHandler struct {
	slog.Handler
	lookup func()
	onStop func()
}

func (h *regLookupHandler) Enabled(context.Context, slog.Level) bool { return h.onStop != nil }

func (h *regLookupHandler) Handle(_ context.Context, rec slog.Record) error {
	if rec.Message == "registration stopped" && h.onStop != nil {
		h.onStop()
	}

	return nil
}

func (h *regLookupHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	for _, attr := range attrs {
		if attr.Key == "registration" && h.lookup != nil {
			h.lookup()
		}
	}

	return h
}

func TestUserAgent_RegistrationLoggerReentry(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"restore", "dynamic", "startup during restore", "close during dynamic"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				registrar := registrarURI(t, "reentrant")
				snap := managedSnap(t, Options{}, registrar)
				handler := &regLookupHandler{Handler: slog.DiscardHandler}
				fx := newRegMemFixture(t, Options{Logger: slog.New(handler)})
				ua := fx.ua
				dynamic := mode == "dynamic" || mode == "close during dynamic"
				if dynamic {
					if err := ua.Start(t.Context()); err != nil {
						t.Fatalf("UserAgent.Start() error = %v, want nil", err)
					}
				}

				synctest.Wait()
				called := false
				handler.lookup = func() {
					called = true
					// Fail rather than deadlock if the constructor holds the lock.
					if !ua.mu.TryLock() {
						t.Error("slog.Handler.WithAttrs() found UserAgent.mu locked, want unlocked for lookup")
						return
					}
					ua.mu.Unlock()
					requireRegLookup(t, ua, registrar, nil)
					switch mode {
					case "startup during restore":
						if err := ua.Start(t.Context()); err != nil {
							t.Fatalf("UserAgent.Start() error = %v, want nil", err)
						}
					case "close during dynamic":
						if err := ua.Close(); err != nil {
							t.Fatalf("UserAgent.Close() error = %v, want nil", err)
						}
					}
				}
				var reg *registration.Registration
				if dynamic {
					op, err := ua.DoRegister(t.Context(), registrar)
					if mode == "close during dynamic" {
						if op != nil || !errors.Is(err, ErrClosed) {
							t.Fatalf("UserAgent.DoRegister() = (%p, %v), want nil and ErrClosed", op, err)
						}
					} else if err != nil || op == nil {
						t.Fatalf("UserAgent.DoRegister() = (%p, %v), want operation and nil", op, err)
					}
					reg = op.Registration()
				} else {
					got, err := ua.RestoreRegistration(snap)
					if mode == "startup during restore" {
						if got != nil || !errclass.IsConflict(err) {
							t.Fatalf("UserAgent.RestoreRegistration() = (%p, %v), want nil and conflict", got, err)
						}
					} else if err != nil || got == nil {
						t.Fatalf("UserAgent.RestoreRegistration() = (%p, %v), want handle and nil", got, err)
					}
					reg = got
				}
				if !called {
					t.Fatal("slog.Handler.WithAttrs() registration calls = 0, want reentrant lookup")
				}

				requireRegLookup(t, ua, registrar, reg)
				synctest.Wait()
				if mode != "dynamic" {
					fx.quiet(t, "registration construction")
				}
			})
		})
	}
}

func TestUserAgent_RegistrationStopLoggerReentry(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		registrar := registrarURI(t, "stop-log")
		snap := managedSnap(t, Options{}, registrar)
		var ua *UserAgent
		calls := 0
		handler := &regLookupHandler{Handler: slog.DiscardHandler, onStop: func() {
			calls++
			if !ua.mu.TryLock() {
				t.Error("slog.Handler.Handle() found UserAgent.mu locked, want unlocked for lookup")
				return
			}
			ua.mu.Unlock()
			requireRegLookup(t, ua, registrar, nil)
		}}
		ua = newRegMemFixture(t, Options{Logger: slog.New(handler)}).ua
		reg, err := ua.RestoreRegistration(snap)
		if err != nil {
			t.Fatalf("UserAgent.RestoreRegistration() error = %v, want nil", err)
		}
		if err := ua.Start(t.Context()); err != nil {
			t.Fatalf("UserAgent.Start() error = %v, want nil", err)
		}

		synctest.Wait()
		requireRegLookup(t, ua, registrar, reg)
		if err := ua.Close(); err != nil {
			t.Fatalf("UserAgent.Close() error = %v, want nil", err)
		}
		if calls != 1 {
			t.Errorf("slog.Handler.Handle() stop calls = %d, want 1 before close returns", calls)
		}
	})
}

func TestUserAgent_RegistrationStoppedConfiguredKey(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		registrar := registrarURI(t, "reuse")
		snap := managedSnap(t, Options{}, registrar)
		fx := newRegMemFixture(t, Options{Registrations: []RegistrationConfig{{Registrar: registrar}}})

		if err := fx.ua.Start(t.Context()); err != nil {
			t.Fatalf("UserAgent.Start() error = %v, want nil", err)
		}
		feedReg(t, fx.next(t, sip.RequestMethodRegister, ""), fx.ua.opts.Contact)
		synctest.Wait()

		reg, ok := fx.ua.LookupRegistration(registrar)
		if !ok || reg == nil {
			t.Fatalf("UserAgent.LookupRegistration() = (%p, %t), want configured handle and true", reg, ok)
		}

		reg.Stop()
		requireRegLookup(t, fx.ua, registrar, nil)
		if got, err := fx.ua.RestoreRegistration(snap); got != nil || !errclass.IsConflict(err) {
			t.Fatalf("UserAgent.RestoreRegistration() = (%p, %v), want nil and conflict", got, err)
		}

		op, err := fx.ua.DoRegister(t.Context(), registrar)
		if err != nil || op == nil {
			t.Fatalf("UserAgent.DoRegister() = (%p, %v), want operation and nil", op, err)
		}

		requireRegLookup(t, fx.ua, registrar, op.Registration())
		feedReg(t, fx.next(t, sip.RequestMethodRegister, ""), fx.ua.opts.Contact)
	})
}

func TestUserAgent_RegistrationSeal(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		registrar := registrarURI(t, "seal")
		snap := managedSnap(t, Options{}, registrar)
		fx := newRegMemFixture(t, Options{})

		if err := fx.ua.Start(t.Context()); err != nil {
			t.Fatalf("UserAgent.Start() error = %v, want nil", err)
		}
		reg, err := fx.ua.RestoreRegistration(snap)
		if err != nil {
			t.Fatalf("UserAgent.RestoreRegistration() error = %v, want nil", err)
		}
		// Hold the interval between the endpoint seal and manager cleanup open.
		fx.ua.regSealed.Store(true)
		time.Sleep(time.Until(snap.Bindings[0].RefreshAt))
		synctest.Wait()

		requireRegLookup(t, fx.ua, registrar, reg)
		fx.quiet(t, "due refresh before manager cleanup")
		requireManagedBlocked(t, reg, true)
		synctest.Wait()

		fx.quiet(t, "manual controls before manager cleanup")
	})
}

func TestUserAgent_RestoreRegistrationRace(t *testing.T) {
	t.Parallel()

	t.Run("dynamic collision", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			registrar := registrarURI(t, "collision")
			snap := managedSnap(t, Options{}, registrar)
			fx := newRegMemFixture(t, Options{})

			if err := fx.ua.Start(t.Context()); err != nil {
				t.Fatalf("UserAgent.Start() error = %v, want nil", err)
			}
			var reg *registration.Registration
			var op *RegisterOperation
			var restoreErr, dynamicErr error
			var wg sync.WaitGroup
			start := make(chan struct{})
			wg.Go(func() {
				<-start
				reg, restoreErr = fx.ua.RestoreRegistration(snap, registration.RestoreOptions{Policy: registration.RestorePolicyRefreshImmediately})
			})
			wg.Go(func() {
				<-start
				op, dynamicErr = fx.ua.DoRegister(t.Context(), registrar)
			})
			close(start)
			wg.Wait()
			switch {
			case reg != nil && restoreErr == nil && op == nil && errclass.IsConflict(dynamicErr):
				requireRegLookup(t, fx.ua, registrar, reg)
			case op != nil && dynamicErr == nil && reg == nil && errclass.IsConflict(restoreErr):
				requireRegLookup(t, fx.ua, registrar, op.Registration())
			default:
				t.Fatalf("UserAgent.RestoreRegistration() = (%p, %v), UserAgent.DoRegister() = (%p, %v), want one winner and one conflict",
					reg, restoreErr, op, dynamicErr)
			}
			feedReg(t, fx.next(t, sip.RequestMethodRegister, ""), fx.ua.opts.Contact)
			synctest.Wait()

			fx.quiet(t, "concurrent admission")
		})
	})

	t.Run("shutdown during due refresh", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			registrar := registrarURI(t, "drain")
			snap := managedSnap(t, Options{}, registrar)
			other := registrarURI(t, "late")
			late := managedSnap(t, Options{}, other)
			fx := newRegMemFixture(t, Options{})

			if err := fx.ua.Start(t.Context()); err != nil {
				t.Fatalf("UserAgent.Start() error = %v, want nil", err)
			}
			reg, err := fx.ua.RestoreRegistration(snap)
			if err != nil || reg == nil {
				t.Fatalf("UserAgent.RestoreRegistration() = (%p, %v), want handle and nil", reg, err)
			}

			requireRegLookup(t, fx.ua, registrar, reg)
			var manager registration.Manager
			standalone, err := registration.Restore(fx.elm, snap)
			if err != nil {
				t.Fatalf("registration.Restore() error = %v, want nil", err)
			}
			if err := manager.TrackRegistration(standalone); err != nil {
				t.Fatalf("registration.Manager.TrackRegistration() error = %v, want nil", err)
			}
			defer func() {
				if err := manager.Close(); err != nil {
					t.Errorf("registration.Manager.Close() error = %v, want nil", err)
				}
			}()
			synctest.Wait()

			fx.quiet(t, "before saved deadline")
			time.Sleep(time.Until(snap.Bindings[0].RefreshAt))
			synctest.Wait()
			refresh := fx.next(t, sip.RequestMethodRegister, "")
			contact, ok := matchingUATestContact(refresh.env.Headers(), fx.ua.opts.Contact)
			if !ok || contact == nil {
				t.Fatal("due REGISTER missing saved Contact")
			}
			if ttl, ok := contact.Expires(); !ok || ttl <= 0 {
				t.Fatalf("due REGISTER expires = (%v, %t), want positive TTL", ttl, ok)
			}

			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- fx.ua.Shutdown(ctx) }()
			synctest.Wait()

			requireRegLookup(t, fx.ua, registrar, nil)
			if got, err := fx.ua.RestoreRegistration(late); got != nil || !errors.Is(err, ErrClosed) {
				t.Fatalf("sealed UserAgent.RestoreRegistration() = (%p, %v), want nil and ErrClosed", got, err)
			}
			if op, err := fx.ua.DoRegister(t.Context(), other); op != nil || !errors.Is(err, ErrClosed) {
				t.Fatalf("sealed UserAgent.DoRegister() = (%p, %v), want nil and ErrClosed", op, err)
			}

			time.Sleep(time.Second)
			synctest.Wait()
			select {
			case err := <-done:
				if err != nil && !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("UserAgent.Shutdown() error = %v, want nil or deadline exceeded", err)
				}
			default:
				t.Fatal("UserAgent.Shutdown() still blocked after drain budget")
			}

			requireManagedBlocked(t, reg, true)
			if got, ok := manager.LookupRegistration(mustEndpointURI(t, snap.AOR), registrar); !ok || got != standalone {
				t.Fatalf("registration.Manager.LookupRegistration() = (%p, %t), want (%p, true)", got, ok, standalone)
			}
			// Timer E can retransmit the unanswered UDP refresh during drain.
			// No new transaction (including deregistration) may be admitted.
			for len(fx.out) > 0 {
				wire := <-fx.out
				if wire.tx == nil || wire.tx != refresh.tx || !wire.env.Message().Method.Equal(sip.RequestMethodRegister) {
					t.Fatalf("shutdown sent %v, want only retransmissions of the active REGISTER", wire.env.Message().Method)
				}
			}

			time.Sleep(time.Minute)
			synctest.Wait()
			fx.quiet(t, "after shutdown")
		})
	})
}
