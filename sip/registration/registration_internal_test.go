package registration

import (
	"context"
	"errors"
	"math"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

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
		reg := newTestReg(t, fx, Options{
			AOR:            aor,
			Contact:        contact,
			Registrar:      registrar,
			RedirectPolicy: policy,
		})

		aor.User = sip.MakeUserInfo("mutated")
		contact.Addr = sip.MakeHostAddr("mutated.example.test")
		registrar.Addr = sip.MakeHostAddr("mutated-registrar.example.test")
		policy.MaxDepth = 99

		wantAOR, wantContact, wantRegistrar := testURIs()
		if !reg.opts.AOR.Equal(wantAOR) {
			t.Errorf("reg.opts.AOR = %v, want constructor copy %v", reg.opts.AOR, wantAOR)
		}
		if !reg.opts.Contact.Equal(wantContact) {
			t.Errorf("reg.opts.Contact = %v, want constructor copy %v", reg.opts.Contact, wantContact)
		}
		if !reg.opts.Registrar.Equal(wantRegistrar) {
			t.Errorf("reg.opts.Registrar = %v, want constructor copy %v", reg.opts.Registrar, wantRegistrar)
		}
		if reg.opts.RedirectPolicy.MaxDepth == 99 {
			t.Error("reg.opts.RedirectPolicy reflects caller mutation, want constructor copy")
		}
		if bindings := reg.Bindings(); len(bindings) != 1 || bindings[0].Snapshot().Contact == nil {
			t.Errorf("Registration.Bindings() = %v, want one inert initial binding with Contact", bindings)
		}
		fx.quiet(t, "after New")
	})

	t.Run("last whole options value wins", func(t *testing.T) {
		t.Parallel()

		fx := newWireFixture(t, nil)
		first := validOpts()
		first.Binding.TTL = 10 * time.Second
		first.Contact.User = sip.MakeUserInfo("first")
		second := validOpts()
		second.Contact.User = sip.MakeUserInfo("second")

		reg := newTestReg(t, fx, first, second)
		if got := reg.opts.Binding.TTL; got != 10*time.Minute {
			t.Errorf("reg.opts.Binding.TTL = %v, want %v", got, 10*time.Minute)
		}
		if user := reg.opts.Contact.User.String(); user != "second" {
			t.Errorf("reg.opts.Contact user = %q, want %q", user, "second")
		}
	})

	allowTarget := func(context.Context, *sip.RequestEnvelope, *sip.URI) (bool, error) { return true, nil }
	tests := []struct {
		name   string
		mutate func(*Options)
	}{
		{"missing AOR", func(o *Options) { o.AOR = nil }},
		{"invalid AOR", func(o *Options) { o.AOR = &sip.URI{} }},
		{"missing Contact", func(o *Options) { o.Contact = nil }},
		{"invalid Contact", func(o *Options) { o.Contact = &sip.URI{} }},
		{"missing Registrar", func(o *Options) { o.Registrar = nil }},
		{"invalid Registrar", func(o *Options) { o.Registrar = &sip.URI{} }},
		{"Registrar with userinfo", func(o *Options) { o.Registrar.User = sip.MakeUserInfo("registrar") }},
		{"negative TTL", func(o *Options) { o.Binding.TTL = -time.Second }},
		{"fractional-second TTL", func(o *Options) { o.Binding.TTL = 1500 * time.Millisecond }},
		{"NaN refresh fraction", func(o *Options) { o.Binding.RefreshFraction = math.NaN() }},
		{"infinite refresh fraction", func(o *Options) { o.Binding.RefreshFraction = math.Inf(1) }},
		{"out-of-range refresh fraction", func(o *Options) { o.Binding.RefreshFraction = 1 }},
		{"negative auth attempts", func(o *Options) { o.MaxAuthAttempts = -1 }},
		{"negative redirect depth", func(o *Options) {
			o.RedirectPolicy = &RedirectPolicy{MaxDepth: -1, AllowTarget: allowTarget}
		}},
		{"negative redirect attempts", func(o *Options) {
			o.RedirectPolicy = &RedirectPolicy{MaxAttempts: -1, AllowTarget: allowTarget}
		}},
		{"negative redirect timeout", func(o *Options) {
			o.RedirectPolicy = &RedirectPolicy{Timeout: -time.Second, AllowTarget: allowTarget}
		}},
		{"redirect policy without AllowTarget", func(o *Options) { o.RedirectPolicy = &RedirectPolicy{} }},
		{"outbound instance in Contact URI", func(o *Options) {
			o.Contact.Params = make(sip.Values).Set("+sip.instance", "urn:uuid:test")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fx := newWireFixture(t, nil)
			opts := validOpts()
			tt.mutate(&opts)
			reg, err := New(fx.elm, opts)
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

		var elm *sip.Element
		if reg, err := New(elm, validOpts()); reg != nil || !errors.Is(err, errInvalidReg) {
			t.Errorf("New(nil *sip.Element) = %p, %v; want nil, %v", reg, err, errInvalidReg)
		}
		reg, err := New(nil, validOpts())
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
	reg, err := New(sender, validOpts())
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}
	t.Cleanup(reg.Stop)
	if res, err := reg.Start(t.Context()); res != nil || !errors.Is(err, wantErr) {
		t.Errorf("Registration.Start() = %v, %v; want nil, %v", res, err, wantErr)
	}
}

func TestRegistration_Start(t *testing.T) {
	t.Parallel()

	t.Run("zero value", func(t *testing.T) {
		t.Parallel()

		var reg Registration
		res, err := reg.Start(t.Context())
		if err == nil {
			t.Fatal("zero Registration.Start() error = nil, want invalid registration error")
		}
		if res != nil {
			t.Errorf("zero Registration.Start() response = %+v, want nil", res)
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
		_, err := reg.Start(t.Context())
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

	if _, err := reg.Start(t.Context()); err == nil {
		t.Fatal("second Start after settlement error = nil, want conflict")
	} else if !errclass.IsConflict(err) {
		t.Errorf("second Start after settlement error = %v, want conflict class", err)
	}
	fx.quiet(t, "after duplicate Starts")
}

func TestRegistration_Start_Canceled(t *testing.T) {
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
		res, err := reg.Start(ctx)
		if err == nil {
			t.Fatal("Registration.Start(pre-canceled) error = nil, want context cancellation")
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Registration.Start(pre-canceled) error = %v, want context.Canceled", err)
		}
		if res != nil {
			t.Errorf("Registration.Start(pre-canceled) response = %+v, want nil", res)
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
			done := startAsync(ctx, reg)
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
				t.Fatal("Registration.Start(canceled before commit) error = nil, want context cancellation")
			}
			if !errors.Is(got.err, context.Canceled) {
				t.Errorf("Registration.Start(canceled before commit) error = %v, want context.Canceled", got.err)
			}
			if got.res == nil {
				t.Fatal("Registration.Start(canceled before commit) response = nil, want final 403 evidence")
			}
			if status := got.res.Status(); status != sip.ResponseStatusForbidden {
				t.Errorf("Registration.Start(canceled before commit) response status = %v, want %v", status, sip.ResponseStatusForbidden)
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
		done := startAsync(ctx, reg)
		select {
		case <-locator.entered:
		case <-time.After(wireAttemptTimeout):
			t.Fatal("remote locator was not entered")
		}
		cancel(cancelCause)

		got := awaitStart(t, done)
		if got.err == nil {
			t.Fatal("Registration.Start(blocked, canceled) error = nil, want context cancellation")
		}
		if !errors.Is(got.err, context.Canceled) {
			t.Errorf("Registration.Start(blocked, canceled) error = %v, want context.Canceled", got.err)
		}
		if !errors.Is(got.err, cancelCause) {
			t.Errorf("Registration.Start(blocked, canceled) error = %v, want cancellation cause %v", got.err, cancelCause)
		}
		if got.res != nil {
			t.Errorf("Registration.Start(blocked, canceled) response = %+v, want nil", got.res)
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
