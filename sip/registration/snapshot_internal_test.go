package registration

import (
	"context"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/pkg/errclass"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

func readSnap(tb testing.TB, reg *Registration) Snapshot {
	tb.Helper()

	snap, err := reg.Snapshot()
	if err != nil {
		tb.Fatalf("Registration.Snapshot() error = %v, want nil", err)
	}

	return snap
}

func confirmedSnap(tb testing.TB, fx *wireFixture) (*Registration, Snapshot) {
	tb.Helper()

	cfg := validOpts()
	reg := newTestReg(tb, fx, cfg)
	tb.Cleanup(reg.Stop)
	startConfirmedTestBinding(tb, fx, reg, cfg.Contact, "120")
	return reg, readSnap(tb, reg)
}

func requireUnstableSnap(t *testing.T, reg *Registration) {
	t.Helper()

	if _, err := reg.Snapshot(); !errors.Is(err, ErrSnapshotUnstable) {
		t.Fatalf("Registration.Snapshot() error = %v, want ErrSnapshotUnstable", err)
	}
}

func TestRegistration_Snapshot(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newWireFixture(t, nil)
		aor, contact, registrar := testURIs()
		reg := newTestReg(t, fx, validOpts())
		defer reg.Stop()
		requireUnstableSnap(t, reg)
		wire := startConfirmedTestBinding(t, fx, reg, contact, "120")
		first := readSnap(t, reg)
		if first.Version != 1 {
			t.Fatalf("first snapshot version = %d, want 1", first.Version)
		}
		if first.Revision == 0 {
			t.Fatal("first snapshot revision = 0, want positive")
		}
		if len(first.Bindings) != 1 {
			t.Fatalf("first snapshot binding count = %d, want 1", len(first.Bindings))
		}

		b := first.Bindings[0]
		if got := b.RefreshAt.Sub(b.ConfirmedAt); got != 60*time.Second {
			t.Fatalf("first refresh delay = %v, want 1m0s", got)
		}

		hdrs := wire.env.Message().Headers
		callID, ok := hdrs.CallID()
		if !ok {
			t.Fatal("initial REGISTER missing Call-ID")
		}

		from, ok := hdrs.From()
		if !ok {
			t.Fatal("initial REGISTER missing From")
		}

		tag, ok := from.Tag()
		if !ok {
			t.Fatal("initial REGISTER missing From tag")
		}

		seq, _ := logicalReqIdent(t, wire)
		now := time.Now().UTC()
		want := Snapshot{
			Version: 1, Revision: first.Revision, CommittedAt: now,
			AOR: aor.String(), Registrar: registrar.String(), BindingDefaults: BindingOptions{TTL: 10 * time.Minute, RefreshFraction: 0.5},
			CallID: string(callID), LocalTag: tag, CSeq: seq,
			Bindings: []SavedBinding{{
				Contact: contact.String(), EffectiveRegistrar: registrar.String(),
				TTL: 10 * time.Minute, GrantedTTL: 120 * time.Second, RefreshFraction: 0.5,
				ConfirmedAt: now, ExpiresAt: now.Add(120 * time.Second), RefreshAt: now.Add(60 * time.Second),
			}},
		}
		if n := len(first.IntervalFloors); n != 0 {
			t.Fatalf("Registration.Snapshot() initial floor count = %d, want 0", n)
		}
		first.IntervalFloors = nil

		if diff := cmp.Diff(want, first); diff != "" {
			t.Fatalf("Registration.Snapshot() first grant (-want +got):\n%s", diff)
		}
		for _, at := range []time.Time{first.CommittedAt, b.ConfirmedAt, b.ExpiresAt, b.RefreshAt} {
			if at.Location() != time.UTC {
				t.Errorf("Registration.Snapshot() timestamp location = %v, want UTC", at.Location())
			}
		}

		second := bindingTestURI(t, "sip:second@example.test")
		added := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
			return reg.AddBinding(ctx, second)
		})
		wire = fx.next(t)
		requireUnstableSnap(t, reg)
		respond(t, wire, sip.ResponseStatusForbidden)
		got := awaitBindingControl(t, added)
		if got.err != nil || got.binding == nil {
			t.Fatalf("Registration.AddBinding() binding = %p, error = %v, want retained handle, nil", got.binding, got.err)
		}

		requireUnstableSnap(t, reg)
		refreshed := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
			res, err := got.binding.Refresh(ctx)
			return got.binding, res, err
		})
		respondBindingContacts(t, fx.next(t), header.Contact{bindingContactAddr(second, new("90"))}, 0)
		if result := awaitBindingControl(t, refreshed); result.err != nil {
			t.Fatalf("Binding.Refresh() error = %v, want nil", result.err)
		}

		both := readSnap(t, reg)
		if both.Revision != first.Revision+1 || !both.CommittedAt.Equal(first.CommittedAt) {
			t.Fatalf("Registration.Snapshot() revision/time = %d/%v, want %d/%v",
				both.Revision, both.CommittedAt, first.Revision+1, first.CommittedAt)
		}

		next := b
		next.Contact = second.String()
		next.GrantedTTL = 90 * time.Second
		next.ExpiresAt = now.Add(90 * time.Second)
		next.RefreshAt = now.Add(45 * time.Second)

		if diff := cmp.Diff([]SavedBinding{b, next}, both.Bindings); diff != "" {
			t.Fatalf("Registration.Snapshot() grants in admission order (-want +got):\n%s", diff)
		}
	})
}

func addManualSnapBinding(tb testing.TB, fx *wireFixture, reg *Registration, contact *sip.URI) *Binding {
	tb.Helper()

	done := runBindingControl(tb.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
		return reg.AddBinding(ctx, contact, BindingOptions{ManualRefresh: true})
	})
	respondBindingContacts(tb, fx.next(tb), header.Contact{bindingContactAddr(contact, new("2"))}, 0)
	got := awaitBindingControl(tb, done)
	if got.err != nil || got.binding == nil {
		tb.Fatalf("Registration.AddBinding() binding = %p, error = %v, want handle, nil", got.binding, got.err)
	}

	return got.binding
}

func TestSnapshot_RoundTrip(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newWireFixture(t, nil)
		cfg := validOpts()
		cfg.Binding.TTL = 120 * time.Second
		cfg.Authenticator = new(regAuthenticator)
		redirect := bindingTestURI(t, "sip:redirected.example.test")
		cfg.RedirectPolicy = &RedirectPolicy{
			AllowTarget: func(_ context.Context, _ *sip.RequestEnvelope, target *sip.URI) (bool, error) {
				return redirect.Equal(target), nil
			},
		}

		reg := newTestReg(t, fx, cfg)
		defer reg.Stop()
		initial := initialBinding(t, reg)
		done := startAsync(t.Context(), reg)
		respondRedirect(t, fx.next(t), redirect)
		www, _ := regChals()

		respondWithHdrs(t, fx.next(t), sip.ResponseStatusUnauthorized, www)
		authed := fx.next(t)
		assertRegAuthHdrs(t, authed, 1, 0)
		respondMinExpires(t, authed, 600*time.Second)
		retry := fx.next(t)

		if got := contactExpires(t, retry); got != "600" {
			t.Fatalf("interval retry Contact expires = %q, want 600", got)
		}
		respondBindingContacts(t, retry, header.Contact{bindingContactAddr(cfg.Contact, new("600"))}, 0)

		if got := awaitStart(t, done); got.err != nil {
			t.Fatalf("Registration.Start() error = %v, want nil", got.err)
		}
		manual := bindingTestURI(t, "sip:manual@example.test")
		addManualSnapBinding(t, fx, reg, manual)
		before := readSnap(t, reg)

		advanceNoWire(t, fx, time.Second, "before failed refresh")
		refresh := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
			res, err := initial.Refresh(ctx)
			return initial, res, err
		})
		wire := fx.next(t)
		requireUnstableSnap(t, reg)

		respondWithHdrs(t, wire, sip.ResponseStatusServiceUnavailable, &header.RetryAfter{Delay: 10 * time.Second})
		if got := awaitBindingControl(t, refresh); got.err != nil {
			t.Fatalf("Binding.Refresh() error = %v, want nil", got.err)
		}

		saved := readSnap(t, reg)
		if len(before.Bindings) != 2 || len(saved.Bindings) != 2 {
			t.Fatalf("Registration.Snapshot() binding counts = %d, %d, want 2, 2", len(before.Bindings), len(saved.Bindings))
		}
		if saved.CSeq <= before.CSeq {
			t.Fatalf("CSeq after failed refresh = %d, want > %d", saved.CSeq, before.CSeq)
		}
		if saved.Revision <= before.Revision {
			t.Fatalf("revision after failed refresh = %v, want > %v", saved.Revision, before.Revision)
		}
		if !saved.Bindings[0].ExpiresAt.Equal(before.Bindings[0].ExpiresAt) {
			t.Fatalf("expiry after failed refresh = %v, want %v", saved.Bindings[0].ExpiresAt, before.Bindings[0].ExpiresAt)
		}
		if !saved.CommittedAt.After(before.CommittedAt) {
			t.Fatalf("commit after failed refresh = %v, want after %v", saved.CommittedAt, before.CommittedAt)
		}

		seq, branch := logicalReqIdent(t, wire)
		if saved.CSeq != seq {
			t.Fatalf("Registration.Snapshot() CSeq = %d, want wire CSeq %d", saved.CSeq, seq)
		}

		floors := []IntervalFloor{{Registrar: redirect.String(), TTL: 600 * time.Second}}
		if diff := cmp.Diff(floors, saved.IntervalFloors); diff != "" {
			t.Fatalf("Registration.Snapshot() floors (-want +got):\n%s", diff)
		}

		b := saved.Bindings[0]
		if b.TTL != cfg.Binding.TTL || b.GrantedTTL != 600*time.Second {
			t.Fatalf("requested/granted TTL = %v/%v, want %v/10m0s", b.TTL, b.GrantedTTL, cfg.Binding.TTL)
		}
		if b.EffectiveRegistrar != redirect.String() || saved.Registrar != cfg.Registrar.String() {
			t.Fatalf("effective/configured registrar = %q/%q, want %q/%q", b.EffectiveRegistrar, saved.Registrar, redirect, cfg.Registrar)
		}
		if !b.RetryAt.Equal(time.Now().Add(10*time.Second)) || b.RecoveryDelay != time.Second || !b.RefreshAt.IsZero() {
			t.Fatalf("retry/next refresh = %v/%v, backoff = %v, want retry in 10s only, backoff 1s", b.RetryAt, b.RefreshAt, b.RecoveryDelay)
		}
		if m := saved.Bindings[1]; m.Contact != manual.String() || !m.ManualRefresh || !m.RefreshAt.IsZero() || !m.RetryAt.IsZero() {
			t.Fatalf("second grant = %+v, want manual %v with no maintenance", m, manual)
		}

		checkSnapJSON(t, reg, saved, branch)
	})
}

func TestSnapshot_BindingDefaultsJSON(t *testing.T) {
	t.Parallel()

	defaults := BindingOptions{TTL: 10 * time.Minute, RefreshFraction: 0.5, ManualRefresh: true}
	data, err := json.Marshal(Snapshot{BindingDefaults: defaults})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v, want nil", err)
	}

	text := string(data)
	for _, key := range []string{`"binding_defaults"`, `"ttl"`, `"refresh_fraction"`, `"manual_refresh"`} {
		if !strings.Contains(text, key) {
			t.Errorf("snapshot JSON missing %s: %s", key, text)
		}
	}
	if strings.Contains(text, `"TTL"`) || strings.Contains(text, `"refreshFraction"`) || strings.Contains(text, `"manualRefresh"`) {
		t.Errorf("snapshot JSON uses non-normalized binding default fields: %s", text)
	}
	var decoded Snapshot
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("json.Unmarshal() error = %v, want nil", err)
	}

	if diff := cmp.Diff(defaults, decoded.BindingDefaults); diff != "" {
		t.Fatalf("Snapshot.BindingDefaults round trip (-want +got):\n%s", diff)
	}
}

func TestSnapshot_RevisionExhaustion(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newWireFixture(t, nil)
		reg, _ := confirmedSnap(t, fx)
		reg.mu.Lock()
		reg.lastSnap.Revision = math.MaxUint64 - 1
		reg.snapDirty = true
		reg.commitSnapLocked(time.Now().UTC())
		snapErr := reg.snapErr
		revision := reg.lastSnap.Revision
		reg.mu.Unlock()

		if !errors.Is(snapErr, ErrInvalidSnapshot) {
			t.Fatalf("commit snapshot error = %v, want ErrInvalidSnapshot", snapErr)
		}
		if revision != math.MaxUint64-1 {
			t.Fatalf("Snapshot.Revision = %d, want unchanged %d", revision, uint64(math.MaxUint64-1))
		}
		if _, err := reg.Snapshot(); !errors.Is(err, ErrInvalidSnapshot) {
			t.Fatalf("Registration.Snapshot() error = %v, want ErrInvalidSnapshot", err)
		}
	})
}

func checkSnapJSON(t *testing.T, reg *Registration, saved Snapshot, branch string) {
	t.Helper()

	data, err := json.Marshal(saved)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v, want nil", err)
	}

	text := strings.ToLower(string(data))
	for _, forbidden := range []string{
		"registration-test-token", "www-nonce", "authorization", "authenticate", "password", "credentials",
		"response", "service unavailable", "transaction", "transport", "remoteaddr", "remote_addr", "connection", "sender",
		`"error"`, `"timer"`, `"via"`, `"branch"`,
		strings.ToLower(branch),
	} {
		if strings.Contains(text, forbidden) {
			t.Fatal("json.Marshal() included credentials, response or runtime data, want portable state only")
		}
	}
	var decoded Snapshot
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("json.Unmarshal() error = %v, want nil", err)
	}

	if diff := cmp.Diff(saved, decoded); diff != "" {
		t.Fatalf("round trip (-want +got):\n%s", diff)
	}
	want := decoded
	want.IntervalFloors = slices.Clone(decoded.IntervalFloors)
	want.Bindings = slices.Clone(decoded.Bindings)
	decoded.IntervalFloors[0].TTL = 0
	decoded.Bindings[0].Contact = ""
	saved.IntervalFloors[0].Registrar = ""
	saved.Bindings[1].Contact = ""

	if diff := cmp.Diff(want, readSnap(t, reg)); diff != "" {
		t.Fatalf("Registration.Snapshot() after mutations (-want +got):\n%s", diff)
	}
}

func unregisterSnapBinding(tb testing.TB, fx *wireFixture, b *Binding) {
	tb.Helper()

	done := runBindingControl(tb.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
		res, err := b.Unregister(ctx)
		return b, res, err
	})
	respond(tb, fx.next(tb), sip.ResponseStatusOK)

	if got := awaitBindingControl(tb, done); got.err != nil {
		tb.Fatalf("Binding.Unregister() error = %v, want nil", got.err)
	}
}

func TestSnapshot_UnchangedLease(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newWireFixture(t, nil)
		reg, first := confirmedSnap(t, fx)
		advanceNoWire(t, fx, time.Second, "before duplicate addition")
		_, _, err := reg.AddBinding(t.Context(), initialBinding(t, reg).Snapshot().Contact)
		if !errclass.IsConflict(err) {
			t.Fatalf("Registration.AddBinding() error = %v, want conflict", err)
		}

		if diff := cmp.Diff(first, readSnap(t, reg)); diff != "" {
			t.Fatalf("Registration.Snapshot() after duplicate addition (-want +got):\n%s", diff)
		}
	})
}

func TestSnapshot_ExpiryBeforeTimer(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newWireFixture(t, nil)
		reg, _ := confirmedSnap(t, fx)
		manual := addManualSnapBinding(t, fx, reg, bindingTestURI(t, "sip:manual@example.test"))
		before := readSnap(t, reg)

		// Force replay to notice the expiry before the timer callback can run.
		reg.mu.Lock()
		manual.stopScheduleLocked()
		reg.mu.Unlock()

		advanceNoWire(t, fx, 2*time.Second, "manual expiry")
		unbind := reg.BindEventHandler(EventHandlerFunc(func(Event) {}))
		defer unbind()
		after := readSnap(t, reg)
		if after.Revision != before.Revision+1 || !after.Bindings[1].Expired {
			t.Fatalf("Registration.Snapshot() revision/expired = %d/%t, want %d/true",
				after.Revision, after.Bindings[1].Expired, before.Revision+1)
		}
	})
}

func TestSnapshot_Removals(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newWireFixture(t, nil)
		reg, _ := confirmedSnap(t, fx)
		old := initialBinding(t, reg)
		contact := old.Snapshot().Contact
		manual := addManualSnapBinding(t, fx, reg, bindingTestURI(t, "sip:manual@example.test"))
		grant := manual.Snapshot()

		advanceNoWire(t, fx, 2*time.Second, "manual expiry")
		atExpiry := readSnap(t, reg)
		if len(atExpiry.Bindings) != 2 || !atExpiry.Bindings[1].Expired {
			t.Fatalf("Registration.Snapshot() at expiry = %+v, want expired manual sibling", atExpiry.Bindings)
		}
		unregisterSnapBinding(t, fx, old)
		snap := readSnap(t, reg)
		if len(snap.Bindings) != 2 || !snap.Bindings[0].Removed || snap.Bindings[0].Contact != contact.String() {
			t.Fatalf("Registration.Snapshot() bindings = %+v, want initial tombstone and expired sibling", snap.Bindings)
		}

		expired := snap.Bindings[1]
		if !expired.Expired || expired.Removed || expired.Contact != grant.Contact.String() ||
			!expired.ConfirmedAt.Equal(grant.ConfirmedAt) || !expired.ExpiresAt.Equal(grant.ExpiresAt) {
			t.Fatalf("expired grant = %+v, want %v confirmed %v until %v", expired, grant.Contact, grant.ConfirmedAt, grant.ExpiresAt)
		}

		readded := addManualSnapBinding(t, fx, reg, contact)
		if got := reg.Bindings(); old == readded || len(got) != 2 || got[0] != manual || got[1] != readded {
			t.Fatalf("Registration.Bindings() = %p, want manual and fresh handles %p, %p excluding %p", got, manual, readded, old)
		}
		if _, err := old.Refresh(t.Context()); !errclass.IsClosed(err) {
			t.Fatalf("retired Binding.Refresh() error = %v, want closed", err)
		}

		live := 0
		reused := readSnap(t, reg)
		if n := len(reused.Bindings); n != 2 {
			t.Fatalf("Registration.Snapshot() count after reuse = %d, want 2 without stale markers", n)
		}

		for _, b := range reused.Bindings {
			if !b.Removed && contact.Equal(bindingTestURI(t, b.Contact)) {
				live++
			}
		}
		if live != 1 {
			t.Fatalf("Registration.Snapshot() live bindings for re-added Contact = %d, want 1", live)
		}
		unregisterSnapBinding(t, fx, manual)
		unregisterSnapBinding(t, fx, readded)
		terminal := readSnap(t, reg)
		if len(terminal.Bindings) != 2 || terminal.Revision <= snap.Revision {
			t.Fatalf("terminal bindings = %d, revision = %d, want 2 tombstones and revision > %d",
				len(terminal.Bindings), terminal.Revision, snap.Revision)
		}

		for _, b := range terminal.Bindings {
			if !b.Removed {
				t.Errorf("terminal binding = %+v, want removed", b)
			}
		}
		if n := len(reg.Bindings()); n != 0 {
			t.Errorf("Registration.Bindings() terminal count = %d, want 0", n)
		}
	})
}

const snapSecret = "snap-test-password"

type snapSpy struct{ calls atomic.Int32 }

func (s *snapSpy) HandleSnapshot(Snapshot) { s.calls.Add(1) }

func TestSnapshot_UsernameControls(t *testing.T) {
	t.Parallel()

	for _, field := range []string{"AOR", "Contact"} {
		for _, escape := range []string{"%0D", "%0A", "%00"} {
			t.Run(field+"/"+escape, func(t *testing.T) {
				t.Parallel()

				synctest.Test(t, func(t *testing.T) {
					fx := newWireFixture(t, nil)
					src, saved := confirmedSnap(t, fx)
					src.Stop()

					raw := "sip:" + snapSecret + escape + "@example.test"
					u, err := sip.ParseURI(raw)
					if err != nil {
						t.Fatal("sip.ParseURI() rejected escaped username")
					}

					cfg := validOpts()
					if field == "AOR" {
						cfg.AOR, saved.AOR = u, raw
					} else {
						cfg.Contact, saved.Bindings[0].Contact = u, raw
					}

					check := func(call string, err error) {
						t.Helper()

						if err != nil && strings.Contains(err.Error(), snapSecret) {
							t.Fatalf("%s leaked username in error", call)
						}
						if !errors.Is(err, ErrInvalidSnapshot) {
							t.Errorf("%s error = %v, want ErrInvalidSnapshot", call, err)
						}
					}
					_, err = Restore(fx.elm, saved)
					check("Restore()", err)
					reg := newTestReg(t, fx, cfg)
					defer reg.Stop()
					startConfirmedTestBinding(t, fx, reg, cfg.Contact, "120")
					_, err = reg.Snapshot()
					check("Registration.Snapshot()", err)
				})
			})
		}
	}
}

func TestSnapshot_Invalid(t *testing.T) {
	t.Parallel()

	t.Run("password in live identity", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			cfg := validOpts()
			cfg.AOR.User = sip.MakeUserPasswordInfo("alice", snapSecret)
			reg := newTestReg(t, fx, cfg)
			defer reg.Stop()
			spy := new(snapSpy)
			unbind := reg.BindSnapshotHandler(spy)
			defer unbind()
			startConfirmedTestBinding(t, fx, reg, cfg.Contact, "120")
			got, err := reg.Snapshot()
			if err != nil && strings.Contains(err.Error(), snapSecret) {
				t.Fatal("Registration.Snapshot() leaked password in error, want redaction")
			}
			if !errors.Is(err, ErrInvalidSnapshot) {
				t.Errorf("Registration.Snapshot() error = %v, want ErrInvalidSnapshot", err)
			}
			if !cmp.Equal(got, Snapshot{}) {
				t.Error("Registration.Snapshot() returned data for unsafe identity, want zero value")
			}

			synctest.Wait()
			if calls := spy.calls.Load(); calls != 0 {
				t.Errorf("snapSpy.HandleSnapshot() calls = %d, want 0", calls)
			}
		})
	})

	const unsafeURI = "sip:alice:" + snapSecret + "@example.test"
	const userinfo = "sip:alice@registrar.example.test"
	aor, contact, registrar := testURIs()
	now := time.Now().UTC()
	valid := Snapshot{
		Version: 1, Revision: 1, CommittedAt: now,
		AOR: aor.String(), Registrar: registrar.String(), BindingDefaults: BindingOptions{TTL: 10 * time.Minute, RefreshFraction: 0.5},
		CallID: "test@example.test", LocalTag: "local", CSeq: 2,
		IntervalFloors: []IntervalFloor{{Registrar: registrar.String(), TTL: 600 * time.Second}},
		Bindings: []SavedBinding{{
			Contact: contact.String(), EffectiveRegistrar: registrar.String(),
			TTL: 10 * time.Minute, GrantedTTL: 120 * time.Second, RefreshFraction: 0.5,
			ConfirmedAt: now, ExpiresAt: now.Add(120 * time.Second), RefreshAt: now.Add(60 * time.Second),
		}},
	}
	if err := validateSnap(valid); err != nil {
		t.Errorf("validateSnap() baseline error = %v, want nil", err)
	}

	retry := valid
	retry.Bindings = slices.Clone(valid.Bindings)
	retry.Bindings[0].RefreshAt = time.Time{}
	retry.Bindings[0].RetryAt = now.Add(3 * time.Minute)
	retry.Bindings[0].RecoveryDelay = time.Second
	if err := validateSnap(retry); err != nil {
		t.Errorf("validateSnap() retry beyond expiry error = %v, want nil", err)
	}

	for _, tt := range []struct {
		name   string
		mutate func(*Snapshot)
	}{
		{"zero version", func(s *Snapshot) { s.Version = 0 }},
		{"future version", func(s *Snapshot) { s.Version = 2 }},
		{"zero revision", func(s *Snapshot) { s.Revision = 0 }},
		{"missing commit time", func(s *Snapshot) { s.CommittedAt = time.Time{} }},
		{"future confirmation", func(s *Snapshot) { s.CommittedAt = now.Add(-time.Second) }},
		{"missing bindings", func(s *Snapshot) { s.Bindings = nil }},
		{"nonfinite fraction", func(s *Snapshot) { s.Bindings[0].RefreshFraction = math.NaN() }},
		{"removed with grant", func(s *Snapshot) { s.Bindings[0].Removed = true }},
		{"premature expiry", func(s *Snapshot) { s.Bindings[0].Expired = true }},
		{"grant mismatch", func(s *Snapshot) { s.Bindings[0].GrantedTTL++ }},
		{"late refresh", func(s *Snapshot) { s.Bindings[0].RefreshAt = s.Bindings[0].ExpiresAt.Add(time.Second) }},
		{"duplicate floor", func(s *Snapshot) {
			s.IntervalFloors = append(s.IntervalFloors, IntervalFloor{Registrar: strings.ToUpper(s.Registrar), TTL: time.Second})
		}},
		{"authorization header", func(s *Snapshot) { s.AOR += "?%41uthorization=" + snapSecret }},
		{"proxy credentials", func(s *Snapshot) { s.Bindings[0].Contact += "?Proxy-Authorization=" + snapSecret }},
		{"invalid local tag", func(s *Snapshot) { s.LocalTag = "invalid tag" }},
		{"invalid Call-ID", func(s *Snapshot) { s.CallID = "invalid id" }},
		{"zero CSeq", func(s *Snapshot) { s.CSeq = 0 }},
		{"large CSeq", func(s *Snapshot) { s.CSeq = 1 << 31 }},
		{"equivalent live Contacts", func(s *Snapshot) {
			s.Bindings[0].Contact = "sip:alice@example.test"
			dup := s.Bindings[0]
			dup.Contact = "sip:alice@EXAMPLE.test"
			s.Bindings = append(s.Bindings, dup)
		}},
		{"invalid floor", func(s *Snapshot) { s.IntervalFloors[0].TTL = -time.Second }},
		{"reversed expiry", func(s *Snapshot) { s.Bindings[0].ExpiresAt = s.Bindings[0].ConfirmedAt.Add(-time.Second) }},
		{"retry and refresh", func(s *Snapshot) {
			s.Bindings[0].RetryAt = s.CommittedAt.Add(time.Second)
			s.Bindings[0].RecoveryDelay = time.Second
		}},
		{"retry without backoff", func(s *Snapshot) {
			s.Bindings[0].RefreshAt = time.Time{}
			s.Bindings[0].RetryAt = s.CommittedAt.Add(time.Second)
		}},
		{"manual refresh deadline", func(s *Snapshot) { s.Bindings[0].ManualRefresh = true }},
		{"password in AOR", func(s *Snapshot) { s.AOR = unsafeURI }},
		{"password in registrar", func(s *Snapshot) { s.Registrar = unsafeURI }},
		{"password in effective registrar", func(s *Snapshot) { s.Bindings[0].EffectiveRegistrar = unsafeURI }},
		{"password in floor registrar", func(s *Snapshot) { s.IntervalFloors[0].Registrar = unsafeURI }},
		{"password in Contact", func(s *Snapshot) { s.Bindings[0].Contact = unsafeURI }},
		{"registrar userinfo", func(s *Snapshot) { s.Registrar = userinfo }},
		{"effective registrar userinfo", func(s *Snapshot) { s.Bindings[0].EffectiveRegistrar = userinfo }},
		{"floor registrar userinfo", func(s *Snapshot) { s.IntervalFloors[0].Registrar = userinfo }},
		{"Outbound Contact", func(s *Snapshot) { s.Bindings[0].Contact += ";reg-id=1" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			bad := valid
			bad.Bindings = slices.Clone(valid.Bindings)
			bad.IntervalFloors = slices.Clone(valid.IntervalFloors)
			tt.mutate(&bad)
			err := validateSnap(bad)
			if err != nil && strings.Contains(err.Error(), snapSecret) {
				t.Fatal("validateSnap() leaked password in error, want redaction")
			}
			if !errors.Is(err, ErrInvalidSnapshot) {
				t.Fatalf("validateSnap() error = %v, want ErrInvalidSnapshot", err)
			}
		})
	}
}
