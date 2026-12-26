package registration

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/pkg/errclass"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

func dormantFixture(tb testing.TB, fx *wireFixture, opts ...RestoreOptions) (*Registration, Snapshot) {
	tb.Helper()

	src, saved := confirmedSnap(tb, fx)
	src.Stop()
	return restoreSaved(tb, fx, saved, opts...), saved
}

func restoreSaved(tb testing.TB, fx *wireFixture, saved Snapshot, opts ...RestoreOptions) *Registration {
	tb.Helper()

	data, err := json.Marshal(saved)
	if err != nil {
		tb.Fatalf("json.Marshal() error = %v, want nil", err)
	}
	var input Snapshot
	if err := json.Unmarshal(data, &input); err != nil {
		tb.Fatalf("json.Unmarshal() error = %v, want nil", err)
	}

	reg, err := Restore(fx.elm, input, opts...)
	if err != nil || reg == nil {
		tb.Fatalf("Restore() registration/error = %p/%v, want handle/nil", reg, err)
	}
	tb.Cleanup(reg.Stop)
	clear(input.Bindings)
	clear(input.IntervalFloors)

	if diff := cmp.Diff(saved, readSnap(tb, reg)); diff != "" {
		tb.Fatalf("Registration.Snapshot() after input mutation (-want +got):\n%s", diff)
	}
	return reg
}

func TestRestore_TerminalFailureResetsBackoff(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newWireFixture(t, nil)
		live, snap := confirmedSnap(t, fx)
		time.Sleep(time.Until(snap.Bindings[0].RefreshAt))
		respond(t, fx.next(t), sip.ResponseStatusServiceUnavailable)
		synctest.Wait()

		time.Sleep(time.Second)
		respond(t, fx.next(t), sip.ResponseStatusForbidden)
		synctest.Wait()
		saved := readSnap(t, live)
		restored := restoreSaved(t, fx, saved)

		admitRegistration(t, restored)
		for _, tc := range []struct {
			name string
			reg  *Registration
		}{{"live", live}, {"restored", restored}} {
			b := initialBinding(t, tc.reg)
			done := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
				res, err := b.Refresh(ctx)
				return b, res, err
			})
			respond(t, fx.next(t), sip.ResponseStatusServiceUnavailable)

			if got := awaitBindingControl(t, done); got.err != nil {
				t.Fatalf("%s Binding.Refresh() error = %v, want nil", tc.name, got.err)
			}
			synctest.Wait()

			got := readSnap(t, tc.reg).Bindings[0]
			if delay := time.Until(got.RetryAt); delay != time.Second || got.RecoveryDelay != time.Second {
				t.Errorf("%s retry/backoff = %v/%v, want 1s/1s", tc.name, delay, got.RecoveryDelay)
			}
		}
	})
}

func TestRestore_Dormant(t *testing.T) {
	t.Parallel()

	t.Run("tracked", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			reg, saved := dormantFixture(t, fx, RestoreOptions{Policy: RestorePolicyRefreshImmediately, MaxAuthAttempts: -1}, RestoreOptions{})
			var m Manager
			if err := m.TrackRegistration(reg); err != nil {
				t.Fatalf("Manager.TrackRegistration() error = %v, want nil", err)
			}
			var second Manager
			if err := second.TrackRegistration(reg); !errclass.IsConflict(err) {
				t.Fatalf("second Manager.TrackRegistration() error = %v, want conflict", err)
			}

			cfg := validOpts()
			if got, ok := m.LookupRegistration(cfg.AOR, cfg.Registrar); !ok || got != reg {
				t.Fatalf("Manager.LookupRegistration() = %p/%t, want %p/true", got, ok, reg)
			}

			events, handler := captureEvts()
			defer reg.BindEventHandler(handler)()
			b := initialBinding(t, reg)
			evt := nextEvt(t, events)
			s := evt.Snapshot
			if evt.Kind != EventKindReplay || evt.Binding != b || !s.Active || s.Response != nil || s.Error != nil ||
				!s.ExpiresAt.Equal(saved.Bindings[0].ExpiresAt) || !cfg.Contact.Equal(s.Contact) {
				t.Fatalf("restored event kind/state = %v/%+v, want active replay without exchange evidence", evt.Kind, s)
			}

			ctx := t.Context()
			other := bindingTestURI(t, "sip:other@example.test")
			check := func(method string, err error) {
				t.Helper()

				if !errclass.IsConflict(err) {
					t.Errorf("%s before start error = %v, want conflict", method, err)
				}
			}

			_, err := b.Refresh(ctx)
			check("Binding.Refresh()", err)
			_, _, err = reg.AddBinding(ctx, other)
			check("Registration.AddBinding()", err)
			_, err = b.Replace(ctx, other)
			check("Binding.Replace()", err)
			_, err = b.Unregister(ctx)
			check("Binding.Unregister()", err)
			canceled, cancel := context.WithCancelCause(ctx)
			cause := errors.Error("restore canceled")
			cancel(cause)
			if err := startAdmission(canceled, t, reg); !errors.Is(err, cause) {
				t.Fatalf("canceled Registration.Start() error = %v, want %v", err, cause)
			}

			advanceNoWire(t, fx, time.Second, "dormant")
			checkIdleReg(t, reg)
			admitRegistration(t, reg)
			if err := startAdmission(ctx, t, reg); !errclass.IsConflict(err) {
				t.Fatalf("duplicate Registration.Start() error = %v, want conflict", err)
			}

			fx.quiet(t, "restored admission")
			assertNoEvt(t, events, "restored admission")
			if diff := cmp.Diff(saved, readSnap(t, reg)); diff != "" {
				t.Fatalf("Registration.Snapshot() after admission (-want +got):\n%s", diff)
			}

			reg.Stop()
			if err := startAdmission(ctx, t, reg); !errclass.IsClosed(err) {
				t.Fatalf("Registration.Start() after stop error = %v, want closed", err)
			}

			advanceNoWire(t, fx, 121*time.Second, "stopped")
		})
	})
	t.Run("invalid input", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			src, saved := confirmedSnap(t, fx)
			unregisterSnapBinding(t, fx, initialBinding(t, src))
			terminal := readSnap(t, src)
			src.Stop()

			reject := func(name string, sender StatefulRequestSender, snap Snapshot, want error, opts ...RestoreOptions) {
				t.Helper()

				reg, err := Restore(sender, snap, opts...)
				if reg != nil {
					reg.Stop()
				}
				if err != nil && strings.Contains(err.Error(), snapSecret) {
					t.Fatal("Restore() leaked password, want redaction")
				}
				if reg != nil || !errors.Is(err, want) {
					t.Errorf("Restore() %s registration/error = %p/%v, want nil/%v", name, reg, err, want)
				}
			}
			reject("nil sender", nil, saved, errInvalidReg)
			reject("terminal", fx.elm, terminal, ErrInvalidSnapshot)
			reject("policy", fx.elm, saved, errInvalidReg, RestoreOptions{}, RestoreOptions{Policy: 255})
			reject("auth", fx.elm, saved, errInvalidReg, RestoreOptions{MaxAuthAttempts: -1})
			reject("redirect", fx.elm, saved, errInvalidReg, RestoreOptions{RedirectPolicy: &RedirectPolicy{}})
			for _, tc := range []struct {
				name   string
				mutate func(*Snapshot)
			}{
				{"version", func(s *Snapshot) { s.Version++ }},
				{"revision", func(s *Snapshot) { s.Revision = 0 }},
				{"maximum revision", func(s *Snapshot) { s.Revision = math.MaxUint64 }},
				{"CSeq", func(s *Snapshot) { s.CSeq = 1 << 31 }},
				{"SIPS with SIP effective registrar", func(s *Snapshot) { s.Registrar = "sips:registrar.example.test" }},
				{"SIPS with SIP interval floor", func(s *Snapshot) {
					s.Registrar = "sips:registrar.example.test"
					s.Bindings[0].EffectiveRegistrar = s.Registrar
					s.IntervalFloors = []IntervalFloor{{Registrar: "sip:registrar.example.test", TTL: 600 * time.Second}}
				}},
				{"zero binding default TTL", func(s *Snapshot) { s.BindingDefaults.TTL = 0 }},
				{"zero binding default fraction", func(s *Snapshot) { s.BindingDefaults.RefreshFraction = 0 }},
				{"tag", func(s *Snapshot) { s.LocalTag = "invalid tag" }},
				{"Call-ID", func(s *Snapshot) { s.CallID = "invalid id" }},
				{"credentials", func(s *Snapshot) { s.AOR = "sip:alice:" + snapSecret + "@example.test" }},
				{"target", func(s *Snapshot) { s.Bindings[0].EffectiveRegistrar = "sip:user@example.test" }},
				{"duplicate", func(s *Snapshot) { s.Bindings = append(s.Bindings, s.Bindings[0]) }},
				{"Outbound", func(s *Snapshot) { s.Bindings[0].Contact += ";reg-id=1" }},
				{"expiry", func(s *Snapshot) { s.Bindings[0].ExpiresAt = s.CommittedAt }},
				{"manual deadline", func(s *Snapshot) { s.Bindings[0].ManualRefresh = true }},
				{"retry", func(s *Snapshot) { s.Bindings[0].RetryAt = s.CommittedAt }},
				{"floor", func(s *Snapshot) { s.IntervalFloors = []IntervalFloor{{Registrar: s.Registrar}} }},
				{"removed grant", func(s *Snapshot) { s.Bindings[0].Removed = true }},
			} {
				bad := cloneSnap(saved)
				tc.mutate(&bad)
				reject(tc.name, fx.elm, bad, ErrInvalidSnapshot)
			}

			advanceNoWire(t, fx, 121*time.Second, "invalid restores")
		})
	})
}

func nextRegisterAt(t *testing.T, fx *wireFixture, at time.Time) wireRequest {
	t.Helper()

	if delay := time.Until(at); delay > 0 {
		advanceNoWire(t, fx, delay-time.Nanosecond, "before deadline")
		time.Sleep(time.Nanosecond)
	}

	synctest.Wait()
	wire := fx.next(t)
	if got := time.Now(); !got.Equal(at) {
		t.Fatalf("REGISTER time = %v, want %v", got, at)
	}

	if got := wire.env.Method(); got != sip.RequestMethodRegister {
		t.Fatalf("request method = %v, want REGISTER", got)
	}
	fx.quiet(t, "single due REGISTER")
	return wire
}

func TestRestore_Policy(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		opts []RestoreOptions
	}{
		{"default", nil},
		{"immediate", []RestoreOptions{{Policy: RestorePolicyRefreshImmediately}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				fx := newWireFixture(t, nil)
				reg, saved := dormantFixture(t, fx, tc.opts...)
				advanceNoWire(t, fx, 40*time.Second, "dormant")
				want := saved.Bindings[0].RefreshAt
				if tc.opts != nil {
					want = time.Now()
				}

				admitRegistration(t, reg)
				confirmGrant(t, nextRegisterAt(t, fx, want), validOpts().Contact)
				got := readSnap(t, reg).Bindings[0]
				if !got.ExpiresAt.Equal(want.Add(120*time.Second)) || !got.RefreshAt.Equal(want.Add(time.Minute)) {
					t.Fatalf("expiry/refresh = %v/%v, want +120s/+60s from %v", got.ExpiresAt, got.RefreshAt, want)
				}

				advanceNoWire(t, fx, 20*time.Second, "after new grant")
			})
		})
	}
}

func checkRestoredRegister(t *testing.T, wire wireRequest, saved Snapshot, seq uint, branches map[string]bool) *sip.URI {
	t.Helper()

	h := wire.env.Message().Headers
	if id, ok := h.CallID(); !ok || string(id) != saved.CallID {
		t.Fatalf("REGISTER Call-ID = %q, want %q", id, saved.CallID)
	}

	from, ok := h.From()
	if !ok {
		t.Fatal("REGISTER missing From, want saved tag")
	}
	if tag, ok := from.Tag(); !ok || tag != saved.LocalTag {
		t.Fatalf("REGISTER From tag = %q, want %q", tag, saved.LocalTag)
	}

	got, branch := logicalReqIdent(t, wire)
	if got != seq || branches[branch] {
		t.Fatalf("REGISTER CSeq/reused branch = %d/%t, want %d/false", got, branches[branch], seq)
	}
	branches[branch] = true
	contacts := requestContactAddrs(t, wire)
	if len(contacts) != 1 || contacts[0].URI == nil {
		t.Fatalf("REGISTER Contacts = %v, want one URI", contacts)
	}

	for _, b := range saved.Bindings {
		contact := bindingTestURI(t, b.Contact)
		if b.Removed || !contact.Equal(contacts[0].URI) {
			continue
		}

		if got := wire.env.URI(); !bindingTestURI(t, b.EffectiveRegistrar).Equal(got) {
			t.Fatalf("REGISTER target = %v, want %q", got, b.EffectiveRegistrar)
		}
		want := "120"
		if b.EffectiveRegistrar != saved.Registrar {
			want = "600"
		}

		if got := contactExpires(t, wire); got != want {
			t.Fatalf("REGISTER Contact expires = %q, want %q", got, want)
		}
		return contact
	}
	t.Fatalf("REGISTER Contact = %v, want live saved Contact", contacts[0].URI)
	return nil
}

func TestRestore_BindingDefaultsAfterInitialRemoval(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newWireFixture(t, nil)
		cfg := validOpts()
		src := newTestReg(t, fx, cfg)
		initial := initialBinding(t, src)
		startConfirmedTestBinding(t, fx, src, cfg.Contact, "600")

		manualContact := bindingTestURI(t, "sip:manual@example.test")
		manualAdd := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
			return src.AddBinding(ctx, manualContact, BindingOptions{TTL: 2 * time.Minute, ManualRefresh: true})
		})
		respondBindingContacts(t, fx.next(t), header.Contact{bindingContactAddr(manualContact, new("120"))}, 0)

		if got := awaitBindingControl(t, manualAdd); got.err != nil {
			t.Fatalf("Registration.AddBinding() error = %v, want nil", got.err)
		}
		unregisterSnapBinding(t, fx, initial)
		saved := readSnap(t, src)
		src.Stop()

		reg := restoreSaved(t, fx, saved, RestoreOptions{Policy: RestorePolicyRefreshImmediately})
		manual := initialBinding(t, reg)
		if got := manual.opts; !got.ManualRefresh || got.TTL != 2*time.Minute {
			t.Fatalf("restored manual binding options = %+v, want manual 2m0s", got)
		}

		admitRegistration(t, reg)
		fx.quiet(t, "manual-only restored admission")

		addedContact := bindingTestURI(t, "sip:added@example.test")
		added := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
			return reg.AddBinding(ctx, addedContact)
		})
		wire := fx.next(t)

		if got := contactExpires(t, wire); got != "600" {
			t.Fatalf("REGISTER Contact expires = %q, want 600", got)
		}
		respondBindingContacts(t, wire, header.Contact{bindingContactAddr(addedContact, new("600"))}, 0)

		if got := awaitBindingControl(t, added); got.err != nil || got.binding == nil {
			t.Fatalf("Registration.AddBinding() binding/error = %p/%v, want handle and nil", got.binding, got.err)
		} else if got.binding.opts.ManualRefresh {
			t.Fatalf("added binding options = %+v, want automatic inherited defaults", got.binding.opts)
		}
	})
}

func TestRestore_Sequence(t *testing.T) {
	t.Parallel()

	t.Run("serialized", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			old, rebound := new(regAuthenticator), new(regAuthenticator)
			cfg := validOpts()
			cfg.Authenticator = old
			cfg.Binding.TTL = 120 * time.Second
			target := bindingTestURI(t, "sip:redirected.example.test")
			cfg.RedirectPolicy = &RedirectPolicy{
				AllowTarget: func(_ context.Context, _ *sip.RequestEnvelope, u *sip.URI) (bool, error) {
					return target.Equal(u), nil
				},
			}

			src := newTestReg(t, fx, cfg)
			defer src.Stop()
			start := startAsync(t.Context(), src)
			respondRedirect(t, fx.next(t), target)
			respondMinExpires(t, fx.next(t), 600*time.Second)
			initial := fx.next(t)
			confirmGrant(t, initial, cfg.Contact)

			if got := awaitStart(t, start); got.err != nil {
				t.Fatalf("Registration.Start() error = %v, want nil", got.err)
			}
			other := bindingTestURI(t, "sip:other@example.test")
			add := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
				return src.AddBinding(ctx, other, cfg.Binding)
			})
			added := fx.next(t)
			confirmGrant(t, added, other)

			if got := awaitBindingControl(t, add); got.err != nil {
				t.Fatalf("Registration.AddBinding() error = %v, want nil", got.err)
			}
			removed := addManualSnapBinding(t, fx, src, bindingTestURI(t, "sip:removed@example.test"))
			unregisterSnapBinding(t, fx, removed)
			saved := readSnap(t, src)
			src.Stop()

			reg := restoreSaved(t, fx, saved, RestoreOptions{Policy: RestorePolicyRefreshImmediately, Authenticator: rebound})
			if n := len(reg.Bindings()); n != 2 {
				t.Fatalf("Registration.Bindings() count = %d, want 2 live handles", n)
			}

			_, firstBranch := logicalReqIdent(t, initial)
			_, otherBranch := logicalReqIdent(t, added)
			branches := map[string]bool{firstBranch: true, otherBranch: true}
			var revisions []uint64
			defer reg.BindSnapshotHandler(SnapshotHandlerFunc(func(s Snapshot) {
				revisions = append(revisions, s.Revision)
			}))()

			admitRegistration(t, reg)
			at := time.Now()
			first := nextRegisterAt(t, fx, at)
			a := checkRestoredRegister(t, first, saved, saved.CSeq+1, branches)

			advanceNoWire(t, fx, time.Millisecond, "sibling waiting for lease")
			firstGrantAt := time.Now()
			confirmGrant(t, first, a)
			second := nextRegisterAt(t, fx, time.Now())
			b := checkRestoredRegister(t, second, saved, saved.CSeq+2, branches)
			if a.Equal(b) {
				t.Fatalf("second REGISTER Contact = %v, want sibling of %v", b, a)
			}
			// Separate the grants so the first refresh has a unique deadline.
			advanceNoWire(t, fx, time.Millisecond, "before sibling confirmation")
			confirmGrant(t, second, b)
			want := []uint64{saved.Revision, saved.Revision + 1, saved.Revision + 2}

			if diff := cmp.Diff(want, revisions); diff != "" {
				t.Fatalf("Registration.BindSnapshotHandler() serialized revisions (-want +got):\n%s", diff)
			}
			refresh := nextRegisterAt(t, fx, firstGrantAt.Add(time.Minute))
			checkRestoredRegister(t, refresh, saved, saved.CSeq+3, branches)
			assertRegAuthHdrs(t, refresh, 0, 0)
			www, _ := regChals()

			respondWithHdrs(t, refresh, sip.ResponseStatusUnauthorized, www)
			retry := fx.next(t)
			assertRegAuthHdrs(t, retry, 1, 0)
			if got := checkRestoredRegister(t, retry, saved, saved.CSeq+4, branches); !a.Equal(got) {
				t.Fatalf("authenticated Contact = %v, want %v", got, a)
			}

			confirmGrant(t, retry, a)
			if old.calls.Load() != 0 || rebound.calls.Load() != 1 {
				t.Fatalf("source/rebound authenticator calls = %d/%d, want 0/1", old.calls.Load(), rebound.calls.Load())
			}

			fx.quiet(t, "after authenticated refresh")
		})
	})
	t.Run("exhausted", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			src, saved := confirmedSnap(t, fx)
			src.Stop()

			saved.CSeq = math.MaxInt32
			reg := restoreSaved(t, fx, saved, RestoreOptions{Policy: RestorePolicyRefreshImmediately})
			events, h := captureEvts()
			defer reg.BindEventHandler(h)()
			if evt := nextEvt(t, events); evt.Kind != EventKindReplay {
				t.Fatalf("initial event = %v, want replay", evt.Kind)
			}

			admitRegistration(t, reg)
			evt := nextEvt(t, events)
			if evt.Kind != EventKindExchangeFailed || !errors.Is(evt.Snapshot.Error, errRegIncomplete) {
				t.Fatalf("exhaustion event/error = %v/%v, want failed/%v", evt.Kind, evt.Snapshot.Error, errRegIncomplete)
			}

			synctest.Wait()
			if seq := readSnap(t, reg).CSeq; seq != math.MaxInt32 {
				t.Fatalf("Registration.Snapshot() CSeq = %d, want %d", seq, math.MaxInt32)
			}

			fx.quiet(t, "exhausted sequence")
		})
	})
}

func TestRestore_LeaseExpiry(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newWireFixture(t, nil)
		cfg := validOpts()
		cfg.Binding.ManualRefresh = true
		cfg.Binding.TTL = 120 * time.Second
		src := newTestReg(t, fx, cfg)
		startConfirmedTestBinding(t, fx, src, cfg.Contact, "120")
		saved := readSnap(t, src)
		src.Stop()

		reg := restoreSaved(t, fx, saved)
		b := initialBinding(t, reg)
		var seen []Snapshot
		defer reg.BindSnapshotHandler(SnapshotHandlerFunc(func(s Snapshot) {
			seen = append(seen, s)
		}))()

		admitRegistration(t, reg)

		// Cross expiry before the first retransmission. Canceling the caller
		// leaves the transaction, not Binding.Refresh, holding the lease.
		sleepUntil(t, saved.Bindings[0].ExpiresAt, 100*time.Millisecond)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := runBindingControl(ctx, func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
			res, err := b.Refresh(ctx)
			return b, res, err
		})
		wire := fx.next(t)
		checkRestoredRegister(t, wire, saved, saved.CSeq+1, make(map[string]bool))
		requireUnstableSnap(t, reg)

		reg.mu.Lock()
		lease := reg.exchangeDone
		reg.mu.Unlock()
		if lease == nil {
			t.Fatal("Binding.Refresh() lease = nil, want active")
		}
		cancel()

		if got := awaitBindingControl(t, done); !errors.Is(got.err, context.Canceled) {
			t.Fatalf("Binding.Refresh() error = %v, want context.Canceled", got.err)
		}
		requireUnstableSnap(t, reg)

		advanceNoWire(t, fx, 150*time.Millisecond, "expired with unsettled refresh")
		if storedBindingActive(t, b) {
			t.Fatal("binding active after expiry = true, want false")
		}
		select {
		case <-lease:
			t.Fatal("Binding.Refresh() lease released before final response, want active")
		default:
		}

		requireUnstableSnap(t, reg)
		if diff := cmp.Diff([]Snapshot{saved}, seen); diff != "" {
			t.Fatalf("Registration.BindSnapshotHandler() before settlement (-want +got):\n%s", diff)
		}

		want := cloneSnap(saved)
		want.Revision++
		want.CSeq++
		want.CommittedAt = time.Now().UTC()
		want.Bindings[0].Expired = true

		respondWithHdrs(t, wire, sip.ResponseStatusForbidden)
		synctest.Wait()
		select {
		case <-lease:
		default:
			t.Fatal("Binding.Refresh() lease active after final response, want released")
		}

		if diff := cmp.Diff(want, readSnap(t, reg)); diff != "" {
			t.Errorf("Registration.Snapshot() after settlement (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff([]Snapshot{saved, want}, seen); diff != "" {
			t.Errorf("Registration.BindSnapshotHandler() after settlement (-want +got):\n%s", diff)
		}
	})
}

func TestRestore_ExpiredWithFutureRetry(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name         string
		policy       RestorePolicy
		overdue      bool
		waitForRetry bool
	}{
		{"resume waits for future retry", RestorePolicyResume, false, true},
		{"immediate refreshes before future retry", RestorePolicyRefreshImmediately, false, false},
		{"resume overdue retry", RestorePolicyResume, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				fx := newWireFixture(t, nil)
				src, first := confirmedSnap(t, fx)
				wire := nextRegisterAt(t, fx, first.Bindings[0].RefreshAt)

				respondWithHdrs(t, wire, sip.ResponseStatusServiceUnavailable, &header.RetryAfter{Delay: 300 * time.Second})
				synctest.Wait()
				saved := readSnap(t, src)
				src.Stop()

				retryAt := first.Bindings[0].RefreshAt.Add(300 * time.Second)
				if got := saved.Bindings[0].RetryAt; !got.Equal(retryAt) {
					t.Fatalf("saved retry deadline = %v, want Retry-After deadline %v", got, retryAt)
				}

				admitAt := first.Bindings[0].ExpiresAt.Add(time.Minute)
				if tc.overdue {
					admitAt = retryAt.Add(time.Second)
				}

				reg := restoreSaved(t, fx, saved, RestoreOptions{Policy: tc.policy})
				binding := initialBinding(t, reg)
				advanceNoWire(t, fx, time.Until(admitAt), "expired dormant retry")
				if binding.Snapshot().Active {
					t.Fatal("Binding.Snapshot().Active = true after grant expiry, want false")
				}

				admitRegistration(t, reg)
				want := admitAt
				if tc.waitForRetry {
					want = retryAt
				}

				confirmGrant(t, nextRegisterAt(t, fx, want), validOpts().Contact)
				if !binding.Snapshot().Active {
					t.Fatal("Binding.Snapshot().Active = false after retry confirmation, want true")
				}

				fx.quiet(t, "after retry confirmation")
			})
		})
	}
}

func TestRestore_Deadlines(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		delay  time.Duration
		policy RestorePolicy
	}{
		{"overdue", 61 * time.Second, RestorePolicyResume},
		{"exact expiry", 120 * time.Second, RestorePolicyResume},
		{"expired", 121 * time.Second, RestorePolicyResume},
		{"expired immediate", 121 * time.Second, RestorePolicyRefreshImmediately},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				fx := newWireFixture(t, nil)
				reg, saved := dormantFixture(t, fx, RestoreOptions{Policy: tc.policy})
				b := initialBinding(t, reg)

				advanceNoWire(t, fx, tc.delay, "before admission")
				at := time.Now()
				admitRegistration(t, reg)
				wire := nextRegisterAt(t, fx, at)
				want := at.Before(saved.Bindings[0].ExpiresAt)

				if got := storedBindingActive(t, b); got != want || b.Snapshot().Active != want {
					t.Fatalf("stored/visible active = %t/%t, want %t", got, b.Snapshot().Active, want)
				}
				confirmGrant(t, wire, validOpts().Contact)
				if !b.Snapshot().Active {
					t.Fatal("Binding.Snapshot() inactive after confirmation, want active")
				}

				fx.quiet(t, "after confirmation")
			})
		})
	}

	for _, tc := range []struct {
		name   string
		policy RestorePolicy
	}{
		{"manual resume", RestorePolicyResume}, {"manual immediate", RestorePolicyRefreshImmediately},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				fx := newWireFixture(t, nil)
				cfg := validOpts()
				cfg.Binding.ManualRefresh = true
				src := newTestReg(t, fx, cfg)
				startConfirmedTestBinding(t, fx, src, cfg.Contact, "120")
				saved := readSnap(t, src)
				src.Stop()

				reg := restoreSaved(t, fx, saved, RestoreOptions{Policy: tc.policy})
				events, h := captureEvts()
				defer reg.BindEventHandler(h)()
				if evt := nextEvt(t, events); evt.Kind != EventKindReplay || !evt.Snapshot.Active {
					t.Fatalf("manual replay kind/active = %v/%t, want replay/true", evt.Kind, evt.Snapshot.Active)
				}

				admitRegistration(t, reg)
				advanceNoWire(t, fx, 120*time.Second-time.Nanosecond, "manual before expiry")
				assertNoEvt(t, events, "before expiry")
				advanceNoWire(t, fx, time.Nanosecond, "manual expiry")
				if evt := nextEvt(t, events); evt.Kind != EventKindExpired || evt.Snapshot.Active || !readSnap(t, reg).Bindings[0].Expired {
					t.Fatalf("manual expiry kind/active = %v/%t, want committed expiry/false", evt.Kind, evt.Snapshot.Active)
				}

				advanceNoWire(t, fx, time.Minute, "expired manual")
			})
		})
	}

	t.Run("retry after", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			src, first := confirmedSnap(t, fx)
			wire := nextRegisterAt(t, fx, first.Bindings[0].RefreshAt)

			respondWithHdrs(t, wire, sip.ResponseStatusServiceUnavailable, &header.RetryAfter{Delay: 10 * time.Second})
			synctest.Wait()
			saved := readSnap(t, src)
			src.Stop()

			reg := restoreSaved(t, fx, saved)
			advanceNoWire(t, fx, 4*time.Second, "dormant retry")
			admitRegistration(t, reg)
			retry := nextRegisterAt(t, fx, first.Bindings[0].RefreshAt.Add(10*time.Second))
			respond(t, retry, sip.ResponseStatusServiceUnavailable)
			synctest.Wait()

			got := readSnap(t, reg).Bindings[0]
			at := time.Now().Add(2 * time.Second)
			if !got.ExpiresAt.Equal(first.Bindings[0].ExpiresAt) || got.RecoveryDelay != 2*time.Second || !got.RetryAt.Equal(at) {
				t.Fatalf("expiry/backoff/retry = %v/%v/%v, want %v/2s/%v", got.ExpiresAt, got.RecoveryDelay, got.RetryAt, first.Bindings[0].ExpiresAt, at)
			}

			confirmGrant(t, nextRegisterAt(t, fx, at), validOpts().Contact)
		})
	})
	t.Run("failed immediate", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			reg, saved := dormantFixture(t, fx, RestoreOptions{Policy: RestorePolicyRefreshImmediately})
			advanceNoWire(t, fx, 40*time.Second, "dormant")

			admitRegistration(t, reg)
			respond(t, nextRegisterAt(t, fx, time.Now()), sip.ResponseStatusForbidden)
			advanceNoWire(t, fx, 20*time.Second, "superseded refresh")
			got := readSnap(t, reg).Bindings[0]
			if !got.ExpiresAt.Equal(saved.Bindings[0].ExpiresAt) || !got.RefreshAt.IsZero() {
				t.Fatalf("expiry/refresh = %v/%v, want %v/zero", got.ExpiresAt, got.RefreshAt, saved.Bindings[0].ExpiresAt)
			}
		})
	})
}
