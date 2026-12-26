package registration

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ghettovoice/gosip/pkg/errclass"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

func TestManager_TrackRegistration(t *testing.T) {
	t.Parallel()

	fx := newWireFixture(t, nil)
	opts := validOpts()
	reg := newTestReg(t, fx, opts)
	var mng Manager

	if err := mng.TrackRegistration(reg); err != nil {
		t.Fatalf("Manager.TrackRegistration() error = %v, want nil", err)
	}
	fx.quiet(t, "after mng.TrackRegistration()")

	aor, _, registrar := testURIs()
	if got, ok := mng.LookupRegistration(aor, registrar); !ok || got != reg {
		t.Fatalf("Manager.LookupRegistration() before Start = (%v, %v), want original registration and true", got, ok)
	}
	if err := new(Manager).TrackRegistration(reg); err == nil {
		t.Fatal("Manager.TrackRegistration(owned registration before Start) error = nil, want conflict")
	} else if !errclass.IsConflict(err) {
		t.Errorf("Manager.TrackRegistration(owned registration before Start) error = %v, want conflict class", err)
	}

	done := startAsync(t.Context(), reg)
	wire := fx.next(t)
	if got, ok := mng.LookupRegistration(aor, registrar); !ok || got != reg {
		t.Errorf("Manager.LookupRegistration() during exchange = (%v, %v), want original registration and true", got, ok)
	}
	respond(t, wire, sip.ResponseStatusForbidden)
	if got := awaitStart(t, done); got.err != nil {
		t.Fatalf("Registration.Start() error = %v, want nil for final 403", got.err)
	}
	if got, ok := mng.LookupRegistration(aor, registrar); !ok || got != reg {
		t.Errorf("Manager.LookupRegistration() after settled 403 = (%v, %v), want original registration and true", got, ok)
	}

	t.Run("rejects invalid ownership and duplicates", func(t *testing.T) {
		t.Parallel()

		if err := mng.TrackRegistration(nil); err == nil {
			t.Error("Manager.TrackRegistration(nil) error = nil, want invalid input")
		}
		if err := mng.TrackRegistration(&Registration{}); err == nil {
			t.Error("Manager.TrackRegistration(uninitialized) error = nil, want invalid input")
		}

		if err := mng.TrackRegistration(reg); err == nil {
			t.Error("Manager.TrackRegistration(same registration twice) error = nil, want conflict")
		} else if !errclass.IsConflict(err) {
			t.Errorf("Manager.TrackRegistration(same registration twice) error = %v, want conflict class", err)
		}
		startedFx := newWireFixture(t, nil)
		unowned := newTestReg(t, startedFx, validOpts())
		unownedDone := startAsync(t.Context(), unowned)
		respond(t, startedFx.next(t), sip.ResponseStatusForbidden)
		if got := awaitStart(t, unownedDone); got.err != nil {
			t.Fatalf("unowned Registration.Start() error = %v, want nil for final 403", got.err)
		}
		if err := new(Manager).TrackRegistration(unowned); err == nil {
			t.Error("Manager.TrackRegistration(started unowned registration) error = nil, want conflict")
		} else if !errclass.IsConflict(err) {
			t.Errorf("Manager.TrackRegistration(started unowned registration) error = %v, want conflict class", err)
		}

		duplicateOpts := validOpts()
		duplicateOpts.AOR.Addr = sip.MakeHostAddr("EXAMPLE.test")
		duplicateOpts.Registrar.Addr = sip.MakeHostAddr("REGISTRAR.EXAMPLE.TEST")
		duplicate := newTestReg(t, fx, duplicateOpts)
		if err := mng.TrackRegistration(duplicate); err == nil {
			t.Error("Manager.TrackRegistration(duplicate SIP identity) error = nil, want conflict")
		} else if !errclass.IsConflict(err) {
			t.Errorf("Manager.TrackRegistration(duplicate SIP identity) error = %v, want conflict class", err)
		}

		stopped := newTestReg(t, fx, validOpts())
		stopped.mu.Lock()
		stopped.stopped = true
		stopped.mu.Unlock()
		if err := new(Manager).TrackRegistration(stopped); err == nil {
			t.Error("Manager.TrackRegistration(pre-start stopped) error = nil, want closed error")
		} else if !errclass.IsClosed(err) {
			t.Errorf("Manager.TrackRegistration(pre-start stopped) error = %v, want closed class", err)
		}
	})

	t.Run("tracks distinct SIP identities", func(t *testing.T) {
		t.Parallel()

		distinctRegistrar := validOpts()
		distinctRegistrar.Registrar.Addr = sip.MakeHostAddr("other-registrar.example.test")
		byRegistrar := newTestReg(t, fx, distinctRegistrar)
		if err := mng.TrackRegistration(byRegistrar); err != nil {
			t.Errorf("Manager.TrackRegistration(distinct registrar) error = %v, want nil", err)
		}

		distinctAOR := validOpts()
		distinctAOR.AOR.User = sip.MakeUserInfo("bob")
		byAOR := newTestReg(t, fx, distinctAOR)
		if err := mng.TrackRegistration(byAOR); err != nil {
			t.Errorf("Manager.TrackRegistration(distinct AOR) error = %v, want nil", err)
		}

		independent := newTestReg(t, fx, validOpts())
		independentManager := new(Manager)
		if err := independentManager.TrackRegistration(independent); err != nil {
			t.Errorf("Manager.TrackRegistration(same key in independent manager) error = %v, want nil", err)
		}
	})
}

func optionsForUser(user string) regTestConfig {
	opts := validOpts()
	opts.AOR.User = sip.MakeUserInfo(user)
	opts.Contact.User = sip.MakeUserInfo(user)
	return opts
}

func TestManager_Close(t *testing.T) {
	t.Parallel()

	t.Run("seals tracked work without draining", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			var mng Manager

			inert := newTestReg(t, fx, optionsForUser("inert"))
			timerReg := newTestReg(t, fx, optionsForUser("timer"))
			active := newTestReg(t, fx, optionsForUser("active"))
			for _, reg := range []*Registration{inert, timerReg, active} {
				if err := mng.TrackRegistration(reg); err != nil {
					t.Fatalf("Manager.TrackRegistration() error = %v, want nil", err)
				}
			}

			timerOpts := optionsForUser("timer")
			timerStart := startAsync(t.Context(), timerReg)
			respondBindingContacts(t, fx.next(t), header.Contact{
				bindingContactAddr(timerOpts.Contact, new("120")),
			}, 0)
			if got := awaitStart(t, timerStart); got.err != nil {
				t.Fatalf("timer Registration.Start() error = %v, want nil", got.err)
			}

			time.Sleep(60 * time.Second)
			synctest.Wait()
			timerWire := fx.next(t)

			activeStart := startManagedAsync(t.Context(), active)
			activeWire := fx.next(t)

			timerBinding := timerReg.Bindings()[0]
			queued := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
				res, err := timerBinding.Refresh(ctx)
				return timerBinding, res, err
			})
			synctest.Wait()

			if err := mng.Close(); err != nil {
				t.Fatalf("Manager.Close() error = %v, want nil", err)
			}
			if err := mng.Close(); err != nil {
				t.Fatalf("second Manager.Close() error = %v, want nil", err)
			}

			for user, reg := range map[string]*Registration{"inert": inert, "timer": timerReg, "active": active} {
				if got, ok := mng.LookupRegistration(reg.aor, reg.registrar); ok || got != nil {
					t.Errorf("Manager.LookupRegistration(%s after Close) = (%v, %v), want nil and false", user, got, ok)
				}
			}
			fresh := newTestReg(t, fx, optionsForUser("fresh"))
			if err := mng.TrackRegistration(fresh); err == nil {
				t.Error("Manager.TrackRegistration(after Close) error = nil, want closed error")
			} else if !errclass.IsClosed(err) {
				t.Errorf("Manager.TrackRegistration(after Close) error = %v, want closed class", err)
			}

			if err := inert.Start(t.Context()); err == nil {
				t.Error("inert Registration.Start() after Manager.Close() error = nil, want closed error")
			} else if !errclass.IsClosed(err) {
				t.Errorf("inert Registration.Start() after Manager.Close() error = %v, want closed class", err)
			}
			if _, err := timerBinding.Refresh(t.Context()); err == nil {
				t.Error("Binding.Refresh(after Close) error = nil, want closed error")
			} else if !errclass.IsClosed(err) {
				t.Errorf("Binding.Refresh(after Close) error = %v, want closed class", err)
			}

			activeOpts := optionsForUser("active")
			respondBindingContacts(t, activeWire, header.Contact{
				bindingContactAddr(activeOpts.Contact, new("120")),
			}, 0)
			respondBindingContacts(t, timerWire, header.Contact{
				bindingContactAddr(timerOpts.Contact, new("120")),
			}, 0)

			if got := awaitStart(t, activeStart); got.err == nil {
				t.Error("active Registration.startManaged() after Manager.Close() error = nil, want closed error")
			}
			if got := awaitBindingControl(t, queued); got.err == nil {
				t.Error("queued Binding.Refresh(after Close) error = nil, want closed error")
			}

			time.Sleep(61 * time.Second)
			synctest.Wait()
			fx.quiet(t, "after late successful finals")
		})
	})

	t.Run("blocked redirect policy cannot resume", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			var mng Manager
			entered := make(chan struct{})
			release := make(chan struct{})
			opts := optionsForUser("redirect")
			opts.RedirectPolicy = &RedirectPolicy{
				AllowTarget: func(context.Context, *sip.RequestEnvelope, *sip.URI) (bool, error) {
					close(entered)
					<-release
					return true, nil
				},
			}
			reg := newTestReg(t, fx, opts)
			if err := mng.TrackRegistration(reg); err != nil {
				t.Fatalf("Manager.TrackRegistration() error = %v, want nil", err)
			}

			done := startManagedAsync(t.Context(), reg)
			target := bindingTestURI(t, "sip:redirected.example.test;transport=udp")
			respondRedirect(t, fx.next(t), target)
			select {
			case <-entered:
			case <-time.After(wireAttemptTimeout):
				t.Fatal("redirect policy was not entered")
			}

			if err := mng.Close(); err != nil {
				t.Fatalf("Manager.Close() with blocked policy error = %v, want nil", err)
			}
			close(release)
			synctest.Wait()
			if got := awaitStart(t, done); got.err == nil {
				t.Error("Registration.startManaged() after sealed redirect error = nil, want error")
			}
			fx.quiet(t, "after releasing redirect policy")
		})
	})
}

func TestManager_Shutdown_DrainBudget(t *testing.T) {
	t.Parallel()

	t.Run("deadline expires while final is absent", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			var mng Manager
			reg := newTestReg(t, fx, validOpts())
			if err := mng.TrackRegistration(reg); err != nil {
				t.Fatalf("Manager.TrackRegistration() error = %v, want nil", err)
			}

			done := startManagedAsync(t.Context(), reg)
			_ = fx.next(t)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			err := mng.Shutdown(ctx)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Manager.Shutdown() error = %v, want deadline exceeded", err)
			}
			if got := awaitStart(t, done); got.err == nil {
				t.Error("Registration.startManaged() after Manager.Shutdown() error = nil, want error")
			}

			time.Sleep(sip.TimingConfig{}.TimeF() + time.Second)
			synctest.Wait()
		})
	})

	t.Run("final response completes drain before deadline", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			var mng Manager
			reg := newTestReg(t, fx, validOpts())
			if err := mng.TrackRegistration(reg); err != nil {
				t.Fatalf("Manager.TrackRegistration() error = %v, want nil", err)
			}

			done := startManagedAsync(t.Context(), reg)
			wire := fx.next(t)
			if err := mng.Close(); err != nil {
				t.Fatalf("Manager.Close() error = %v, want nil", err)
			}

			shutdownDone := make(chan error, 1)
			go func() {
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				shutdownDone <- mng.Shutdown(ctx)
			}()
			synctest.Wait()
			select {
			case err := <-shutdownDone:
				t.Fatalf("Manager.Shutdown() returned before final response with error = %v", err)
			default:
			}
			respond(t, wire, sip.ResponseStatusForbidden)
			select {
			case err := <-shutdownDone:
				if err != nil {
					t.Fatalf("Manager.Shutdown() error = %v, want nil", err)
				}
			case <-time.After(wireAttemptTimeout):
				t.Fatal("Manager.Shutdown() did not return after final response")
			}
			if got := awaitStart(t, done); got.err == nil {
				t.Error("Registration.startManaged() after Manager.Close() error = nil, want error")
			}

			reused := newTestReg(t, fx, validOpts())
			reusedDone := startAsync(t.Context(), reused)
			respond(t, fx.next(t), sip.ResponseStatusForbidden)
			if got := awaitStart(t, reusedDone); got.err != nil {
				t.Fatalf("untracked Registration.Start() on borrowed Element error = %v, want nil", got.err)
			}
		})
	})
}
