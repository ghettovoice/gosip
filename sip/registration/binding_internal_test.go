package registration

import (
	"context"
	"errors"
	"iter"
	"net"
	"net/netip"
	"runtime"
	"slices"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

func bindingTestURI(tb testing.TB, raw string) *sip.URI {
	tb.Helper()
	u, err := sip.ParseURI(raw)
	if err != nil {
		tb.Fatalf("sip.ParseURI(%q) error = %v, want nil", raw, err)
	}
	return u
}

func bindingContactAddr(uri *sip.URI, expires *string) header.ContactAddr {
	addr := header.ContactAddr{URI: uri}
	if expires != nil {
		addr.Params = make(sip.Values).Set("expires", *expires)
	}
	return addr
}

type bindingControlResult struct {
	binding *Binding
	res     *sip.ResponseEnvelope
	err     error
}

func runBindingControl(ctx context.Context, fn func(context.Context) (*Binding, *sip.ResponseEnvelope, error)) <-chan bindingControlResult {
	done := make(chan bindingControlResult, 1)
	go func() {
		binding, res, err := fn(ctx)
		done <- bindingControlResult{binding: binding, res: res, err: err}
	}()
	return done
}

func awaitBindingControl(tb testing.TB, done <-chan bindingControlResult) bindingControlResult {
	tb.Helper()
	select {
	case got := <-done:
		return got
	case <-time.After(wireAttemptTimeout):
		tb.Fatal("binding control did not return")
		return bindingControlResult{}
	}
}

func respondBindingContacts(tb testing.TB, wire wireRequest, contacts header.Contact, resExpires time.Duration) {
	tb.Helper()
	hdrs := []sip.Header{contacts}
	if resExpires > 0 {
		hdrs = append(hdrs, &header.Expires{Duration: resExpires})
	}
	respondWithHdrs(tb, wire, sip.ResponseStatusOK, hdrs...)
}

func initialBinding(tb testing.TB, reg *Registration) *Binding {
	tb.Helper()
	bindings := reg.Bindings()
	if len(bindings) != 1 {
		tb.Fatalf("Registration.Bindings() len = %d, want initial 1", len(bindings))
	}
	return bindings[0]
}

func requestContactAddrs(tb testing.TB, wire wireRequest) header.Contact {
	tb.Helper()
	values := wire.env.Message().Headers.Get("Contact")
	if len(values) != 1 {
		tb.Fatalf("wire Contact header values = %d, want 1", len(values))
	}
	contacts, ok := values[0].(header.Contact)
	if !ok {
		tb.Fatalf("wire Contact header type = %T, want header.Contact", values[0])
	}
	return contacts
}

func contactExpiresParam(tb testing.TB, addr header.ContactAddr) string {
	tb.Helper()
	expires, ok := addr.Params.Last("expires")
	if !ok {
		tb.Fatal("wire Contact expires parameter is missing")
	}
	return expires
}

type unregisterRegistrarLocator struct {
	redirected      *sip.URI
	redirectedAddrs []netip.AddrPort
}

func (l unregisterRegistrarLocator) LookupRequestAddrs(
	_ context.Context,
	target *sip.URI,
	_ ...sip.LookupMessageAddrsOptions,
) iter.Seq[sip.ResolvedAddr] {
	return func(yield func(sip.ResolvedAddr) bool) {
		addrs := []netip.AddrPort{wirePeerAddr}
		if target.Equal(l.redirected) {
			addrs = l.redirectedAddrs
		}
		for _, addr := range addrs {
			if !yield(sip.ResolvedAddr{Transport: sip.UDPMetadata().Proto, Addr: addr}) {
				return
			}
		}
	}
}

func TestBinding_Unregister_Registrar(t *testing.T) {
	t.Parallel()

	t.Run("confirmed refresh does not retarget", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			redirected := bindingTestURI(t, "sip:redirected.example.test")
			opts := validOpts()
			opts.Binding.ManualRefresh = true
			opts.RedirectPolicy = &RedirectPolicy{
				AllowTarget: func(_ context.Context, _ *sip.RequestEnvelope, target *sip.URI) (bool, error) {
					return target.Equal(redirected), nil
				},
			}
			reg := newTestReg(t, fx, opts)
			initial := initialBinding(t, reg)
			configured := sip.CleanRequestURI(opts.Registrar)
			initialWire := startConfirmedTestBinding(t, fx, reg, opts.Contact, "120")
			if !configured.Equal(initialWire.env.URI()) {
				t.Fatalf("initial Request-URI = %v, want configured registrar %v", initialWire.env.URI(), configured)
			}

			refreshed := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
				res, err := initial.Refresh(ctx)
				return initial, res, err
			})
			refreshWire := fx.next(t)
			if !configured.Equal(refreshWire.env.URI()) {
				t.Fatalf("Refresh Request-URI = %v, want configured registrar %v", refreshWire.env.URI(), configured)
			}
			respondRedirect(t, refreshWire, redirected)
			synctest.Wait()
			select {
			case extra := <-fx.out:
				respond(t, extra, sip.ResponseStatusServiceUnavailable)
				synctest.Wait()
				t.Errorf("refresh redirect produced extra request to %v, want no retarget", extra.env.URI())
			default:
			}
			refreshResult := awaitBindingControl(t, refreshed)
			if refreshResult.err != nil {
				t.Fatalf("Binding.Refresh() error = %v, want ordinary 302 outcome", refreshResult.err)
			}
			if refreshResult.res == nil || refreshResult.res.Status() != sip.ResponseStatusMovedTemporarily {
				t.Fatalf("Binding.Refresh() response = %+v, want final 302", refreshResult.res)
			}

			unregistered := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
				res, err := initial.Unregister(ctx)
				return initial, res, err
			})
			removalWire := fx.next(t)
			if !configured.Equal(removalWire.env.URI()) {
				t.Errorf("Binding.Unregister() Request-URI = %v, want confirmed registrar %v", removalWire.env.URI(), configured)
			}
			respond(t, removalWire, sip.ResponseStatusOK)
			if got := awaitBindingControl(t, unregistered); got.err != nil {
				t.Fatalf("Binding.Unregister() error = %v, want nil", got.err)
			}
			if slices.Contains(reg.Bindings(), initial) {
				t.Error("Registration.Bindings() still contains handle after confirmed removal")
			}
		})
	})

	t.Run("failed retransmission keeps initial redirected registrar", func(t *testing.T) {
		t.Parallel()

		tests := []struct {
			name      string
			secondDNS bool
		}{
			{name: "single candidate"},
			{name: "final 503 from second DNS address", secondDNS: true},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()

				synctest.Test(t, func(t *testing.T) {
					redirected := bindingTestURI(t, "sip:redirected.example.test")
					firstRedirectedAddr := wirePeerAddr
					secondRedirectedAddr := netip.MustParseAddrPort("127.0.0.1:5062")
					var locator sip.RemoteServerLocator = staticLocator{}
					if tt.secondDNS {
						locator = unregisterRegistrarLocator{
							redirected:      redirected,
							redirectedAddrs: []netip.AddrPort{firstRedirectedAddr, secondRedirectedAddr},
						}
					}
					fx := newWireFixture(t, locator)
					opts := validOpts()
					opts.Binding.ManualRefresh = true
					opts.RedirectPolicy = &RedirectPolicy{
						AllowTarget: func(_ context.Context, _ *sip.RequestEnvelope, target *sip.URI) (bool, error) {
							return target.Equal(redirected), nil
						},
					}
					writeErr := &net.OpError{Op: "write", Net: "udp", Err: syscall.ECONNRESET}
					var writes atomic.Int32
					fx.tp.send = func(ctx context.Context, req *sip.RequestEnvelope) error {
						if writes.Add(1) == 3 {
							return writeErr
						}
						return fx.captureSend(ctx, req)
					}
					reg := newTestReg(t, fx, opts)
					initial := initialBinding(t, reg)

					started := startAsync(t.Context(), reg)
					initialWire := fx.next(t)
					respondRedirect(t, initialWire, redirected)
					redirectedWire := fx.next(t)
					if !redirected.Equal(redirectedWire.env.URI()) {
						t.Fatalf("redirected Request-URI = %v, want %v", redirectedWire.env.URI(), redirected)
					}
					if got := redirectedWire.env.RemoteAddr(); got != firstRedirectedAddr {
						t.Fatalf("first redirected remote addr = %v, want %v", got, firstRedirectedAddr)
					}

					time.Sleep(600 * time.Millisecond)
					synctest.Wait()
					wantWrites := int32(3)
					if tt.secondDNS {
						wantWrites = 4
					}
					if got := writes.Load(); got != wantWrites {
						t.Fatalf("wire writes = %d, want %d including failed redirected retransmission", got, wantWrites)
					}
					if tt.secondDNS {
						secondWire := fx.next(t)
						if !redirected.Equal(secondWire.env.URI()) {
							t.Fatalf("second DNS Request-URI = %v, want logical redirected registrar %v", secondWire.env.URI(), redirected)
						}
						if got := secondWire.env.RemoteAddr(); got != secondRedirectedAddr {
							t.Fatalf("second DNS remote addr = %v, want distinct %v", got, secondRedirectedAddr)
						}
						respond(t, secondWire, sip.ResponseStatusServiceUnavailable)
						synctest.Wait()
					}

					startedResult := awaitStart(t, started)
					if tt.secondDNS {
						if startedResult.err != nil {
							t.Fatalf("Registration.Start() error = %v, want ordinary final 503 with nil error", startedResult.err)
						}
						if startedResult.res == nil || startedResult.res.Status() != sip.ResponseStatusServiceUnavailable {
							t.Fatalf("Registration.Start() response = %+v, want final 503", startedResult.res)
						}
					} else if !errors.Is(startedResult.err, syscall.ECONNRESET) {
						t.Fatalf("Registration.Start() error = %v, want retransmission connection reset", startedResult.err)
					}
					if initial.Snapshot().Active {
						t.Fatal("Binding.Snapshot().Active = true after failed initial registration")
					}

					unregistered := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
						res, err := initial.Unregister(ctx)
						return initial, res, err
					})
					removalWire := fx.next(t)
					if !redirected.Equal(removalWire.env.URI()) {
						t.Errorf("Binding.Unregister() Request-URI = %v, want redirected registrar %v", removalWire.env.URI(), redirected)
					}
					respond(t, removalWire, sip.ResponseStatusOK)
					if got := awaitBindingControl(t, unregistered); got.err != nil {
						t.Fatalf("Binding.Unregister() error = %v, want nil", got.err)
					}
					if slices.Contains(reg.Bindings(), initial) {
						t.Error("Registration.Bindings() still contains handle after confirmed removal")
					}
				})
			})
		}
	})
}

func TestBinding_GrantedExpiry(t *testing.T) {
	t.Parallel()

	t.Run("matching contact expiry wins over response fallback and foreign contact", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			opts := validOpts()
			opts.Contact = bindingTestURI(t, "sip:alice@CONTACT.EXAMPLE.TEST:5060")
			reg := newTestReg(t, fx, opts)
			initial := initialBinding(t, reg)

			done := startAsync(t.Context(), reg)
			wire := fx.next(t)
			match := bindingTestURI(t, "sip:alice@contact.example.test:5060")
			foreign := bindingTestURI(t, "sip:foreign@example.test")
			respondBindingContacts(t, wire, header.Contact{
				bindingContactAddr(match, new("120")),
				bindingContactAddr(foreign, new("3600")),
			}, 300*time.Second)
			got := awaitStart(t, done)
			if got.err != nil {
				t.Fatalf("Registration.Start() error = %v, want nil", got.err)
			}

			snap := initial.Snapshot()
			if !snap.Active {
				t.Error("Binding.Snapshot().Active = false, want confirmed active binding")
			}
			if gotTTL := snap.ExpiresAt.Sub(snap.ConfirmedAt); gotTTL != 120*time.Second {
				t.Errorf("Binding.Snapshot() confirmed TTL = %v, want %v", gotTTL, 120*time.Second)
			}
			if !match.Equal(snap.Contact) {
				t.Errorf("Binding.Snapshot().Contact = %v, want %v", snap.Contact, opts.Contact)
			}

			snap.Contact.User = sip.MakeUserInfo("mutated")
			snap.Response.WithMessage(func(msg *sip.Response) {
				msg.Headers.Delete("Contact")
			})
			next := initial.Snapshot()
			if user := next.Contact.User.String(); user != "alice" {
				t.Errorf("next Binding.Snapshot().Contact user = %q after mutation, want %q", user, "alice")
			}
			if len(next.Response.Headers().Get("Contact")) == 0 {
				t.Error("next Binding.Snapshot().Response lost Contact after prior snapshot mutation")
			}
		})
	})

	t.Run("response expires fallback requires absent contact expiry", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			opts := validOpts()
			reg := newTestReg(t, fx, opts)
			initial := initialBinding(t, reg)
			done := startAsync(t.Context(), reg)
			wire := fx.next(t)
			respondBindingContacts(t, wire, header.Contact{
				bindingContactAddr(opts.Contact, nil),
			}, 75*time.Second)
			got := awaitStart(t, done)
			if got.err != nil {
				t.Fatalf("Registration.Start() error = %v, want nil", got.err)
			}
			snap := initial.Snapshot()
			if gotTTL := snap.ExpiresAt.Sub(snap.ConfirmedAt); gotTTL != 75*time.Second {
				t.Errorf("Binding.Snapshot() fallback TTL = %v, want %v", gotTTL, 75*time.Second)
			}
		})
	})

	t.Run("confirmation uses response message time", func(t *testing.T) {
		t.Parallel()

		fx := newWireFixture(t, nil)
		opts := validOpts()
		reg := newTestReg(t, fx, opts)
		initial := initialBinding(t, reg)

		started := startAsync(t.Context(), reg)
		initialWire := fx.next(t)
		respondBindingContacts(t, initialWire, header.Contact{
			bindingContactAddr(opts.Contact, new("600")),
		}, 0)
		if got := awaitStart(t, started); got.err != nil {
			t.Fatalf("Registration.Start() error = %v, want nil", got.err)
		}

		refreshed := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
			res, err := initial.Refresh(ctx)
			return initial, res, err
		})
		refreshWire := fx.next(t)
		reg.mu.Lock()
		locked := true
		defer func() {
			if locked {
				reg.mu.Unlock()
			}
		}()
		respondBindingContacts(t, refreshWire, header.Contact{
			bindingContactAddr(opts.Contact, new("120")),
		}, 0)
		for range 100 {
			runtime.Gosched()
		}
		time.Sleep(20 * time.Millisecond)
		reg.mu.Unlock()
		locked = false

		got := awaitBindingControl(t, refreshed)
		if got.err != nil {
			t.Fatalf("Binding.Refresh() error = %v, want nil", got.err)
		}
		if got.res == nil {
			t.Fatal("Binding.Refresh() response = nil, want final response")
		}
		snap := initial.Snapshot()
		if !snap.ConfirmedAt.Equal(got.res.MessageTime()) {
			t.Errorf("Binding.Snapshot().ConfirmedAt = %v, want response MessageTime %v", snap.ConfirmedAt, got.res.MessageTime())
		}
		if snap.ConfirmedAt.Equal(refreshWire.env.MessageTime()) {
			t.Errorf("Binding.Snapshot().ConfirmedAt = %v, must not substitute request MessageTime", snap.ConfirmedAt)
		}
	})

	t.Run("unconfirmed positive responses", func(t *testing.T) {
		t.Parallel()

		tests := []struct {
			name     string
			expires  *string
			foreign  bool
			response time.Duration
		}{
			{name: "only foreign contact matches expiry data", foreign: true, response: 120 * time.Second},
			{name: "empty expires", expires: new("")},
			{name: "zero expires", expires: new("0")},
			{name: "negative expires", expires: new("-1")},
			{name: "malformed expires", expires: new("bad")},
			{name: "overflowing expires", expires: new("4294967296"), response: 120 * time.Second},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()

				synctest.Test(t, func(t *testing.T) {
					fx := newWireFixture(t, nil)
					opts := validOpts()
					reg := newTestReg(t, fx, opts)
					initial := initialBinding(t, reg)
					done := startAsync(t.Context(), reg)
					wire := fx.next(t)

					contactURI := opts.Contact
					if tt.foreign {
						contactURI = bindingTestURI(t, "sip:foreign@example.test")
					}
					respondBindingContacts(t, wire, header.Contact{
						bindingContactAddr(contactURI, tt.expires),
					}, tt.response)
					got := awaitStart(t, done)
					if got.err == nil {
						t.Fatal("Registration.Start() error = nil, want ErrUnconfirmed")
					}
					if !errors.Is(got.err, ErrUnconfirmed) {
						t.Errorf("Registration.Start() error = %v, want ErrUnconfirmed", got.err)
					}
					if got.res == nil || got.res.Status() != sip.ResponseStatusOK {
						t.Errorf("Registration.Start() response = %+v, want final 200 evidence", got.res)
					}
					snap := initial.Snapshot()
					if snap.Active || !snap.ExpiresAt.IsZero() {
						t.Errorf("Binding.Snapshot() after unconfirmed response = %+v, want inactive with no expiration", snap)
					}
					if !errors.Is(snap.Error, ErrUnconfirmed) {
						t.Errorf("Binding.Snapshot().Error = %v, want ErrUnconfirmed", snap.Error)
					}
				})
			})
		}
	})
}

func TestBindingContactConfirmation_MalformedOrWildcard(t *testing.T) {
	t.Parallel()

	contact := bindingTestURI(t, "sip:alice@example.test")
	tests := []struct {
		name string
		hdr  sip.Header
	}{
		{name: "malformed contact mixed with match", hdr: &header.Any{Name: "Contact", Value: "not a contact"}},
		{name: "wildcard mixed with match", hdr: header.Contact{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			hdrs := make(sip.Headers)
			hdrs.Append(tt.hdr, header.Contact{bindingContactAddr(contact, new("120"))})
			if _, ok := confirmedBindingTTL(hdrs, contact); ok {
				t.Error("confirmedBindingTTL() = true, want malformed or wildcard Contact data unconfirmed")
			}
			if bindingRemovalConfirmed(hdrs, contact) {
				t.Error("bindingRemovalConfirmed() = true, want malformed or wildcard Contact data unconfirmed")
			}
		})
	}
}

func TestBinding_IndependentControls(t *testing.T) {
	t.Parallel()

	t.Run("canceled before commit", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			opts := validOpts()
			reg := newTestReg(t, fx, opts)
			initial := initialBinding(t, reg)

			started := startAsync(t.Context(), reg)
			initialWire := fx.next(t)
			respondBindingContacts(t, initialWire, header.Contact{
				bindingContactAddr(opts.Contact, new("600")),
			}, 0)
			if got := awaitStart(t, started); got.err != nil {
				t.Fatalf("Registration.Start() error = %v, want nil", got.err)
			}
			priorDeadline := initial.Snapshot().ExpiresAt

			ctx, cancel := context.WithCancel(t.Context())
			refreshed := runBindingControl(ctx, func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
				res, err := initial.Refresh(ctx)
				return initial, res, err
			})
			refreshWire := fx.next(t)

			reg.mu.Lock()
			locked := true
			defer func() {
				if locked {
					reg.mu.Unlock()
				}
			}()
			respondBindingContacts(t, refreshWire, header.Contact{
				bindingContactAddr(opts.Contact, new("120")),
			}, 0)
			// Mutex waits are not durably blocked for synctest.Wait. Give the
			// refresh worker bounded scheduling opportunities to pass its pre-lock
			// cancellation check and reach the commit lock before cancellation.
			for range 100 {
				runtime.Gosched()
			}
			cancel()
			reg.mu.Unlock()
			locked = false

			got := awaitBindingControl(t, refreshed)
			if !errors.Is(got.err, context.Canceled) {
				t.Errorf("Binding.Refresh(canceled before commit) error = %v, want context.Canceled", got.err)
			}
			if got.res == nil || got.res.Status() != sip.ResponseStatusOK {
				t.Errorf("Binding.Refresh(canceled before commit) response = %+v, want final 200 evidence", got.res)
			}
			if deadline := initial.Snapshot().ExpiresAt; !deadline.Equal(priorDeadline) {
				t.Errorf("Binding.Snapshot().ExpiresAt = %v after canceled commit, want unchanged %v", deadline, priorDeadline)
			}
		})
	})

	t.Run("registrar redirect is binding scoped", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			redirected := bindingTestURI(t, "sip:redirected.example.test")
			opts := validOpts()
			opts.Binding.ManualRefresh = true
			opts.RedirectPolicy = &RedirectPolicy{
				AllowTarget: func(_ context.Context, _ *sip.RequestEnvelope, target *sip.URI) (bool, error) {
					return target.Equal(redirected), nil
				},
			}
			reg := newTestReg(t, fx, opts)
			first := initialBinding(t, reg)

			started := startAsync(t.Context(), reg)
			initialWire := fx.next(t)
			if !opts.Registrar.Equal(initialWire.env.URI()) {
				t.Fatalf("Registration.Start() Request-URI = %v, want configured registrar %v", initialWire.env.URI(), opts.Registrar)
			}
			respondBindingContacts(t, initialWire, header.Contact{
				bindingContactAddr(opts.Contact, new("600")),
			}, 0)
			if got := awaitStart(t, started); got.err != nil {
				t.Fatalf("Registration.Start() error = %v, want nil", got.err)
			}

			secondContact := bindingTestURI(t, "sip:second@example.test")
			added := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
				return reg.AddBinding(ctx, secondContact)
			})
			addWire := fx.next(t)
			if !opts.Registrar.Equal(addWire.env.URI()) {
				t.Fatalf("Registration.AddBinding() Request-URI = %v, want configured registrar %v", addWire.env.URI(), opts.Registrar)
			}
			respondRedirect(t, addWire, redirected)
			redirectedWire := fx.next(t)
			if !redirected.Equal(redirectedWire.env.URI()) {
				t.Fatalf("redirected Registration.AddBinding() Request-URI = %v, want %v", redirectedWire.env.URI(), redirected)
			}
			respondBindingContacts(t, redirectedWire, header.Contact{
				bindingContactAddr(secondContact, new("300")),
			}, 0)
			add := awaitBindingControl(t, added)
			if add.err != nil {
				t.Fatalf("Registration.AddBinding() error = %v, want nil", add.err)
			}
			second := add.binding

			unregister := func() bindingControlResult {
				done := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
					res, err := first.Unregister(ctx)
					return first, res, err
				})
				wire := fx.next(t)
				if !opts.Registrar.Equal(wire.env.URI()) {
					t.Fatalf("Binding.Unregister() Request-URI = %v, want original registrar %v", wire.env.URI(), opts.Registrar)
				}
				contacts := requestContactAddrs(t, wire)
				if len(contacts) != 1 || !opts.Contact.Equal(contacts[0].URI) || contactExpiresParam(t, contacts[0]) != "0" {
					t.Fatalf("Binding.Unregister() Contacts = %+v, want first Contact at zero", contacts)
				}
				respondRedirect(t, wire, redirected)
				return awaitBindingControl(t, done)
			}
			redirectedRemoval := unregister()
			if redirectedRemoval.err != nil {
				t.Fatalf("Binding.Unregister() redirect error = %v, want ordinary SIP outcome", redirectedRemoval.err)
			}
			if redirectedRemoval.res == nil || redirectedRemoval.res.Status() != sip.ResponseStatusMovedTemporarily {
				t.Fatalf("Binding.Unregister() redirect response = %+v, want final 302", redirectedRemoval.res)
			}
			if !slices.Contains(reg.Bindings(), first) {
				t.Fatal("Registration.Bindings() lost first handle after redirected removal")
			}
			fx.quiet(t, "after redirected removal")

			removed := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
				res, err := first.Unregister(ctx)
				return first, res, err
			})
			removalWire := fx.next(t)
			if !opts.Registrar.Equal(removalWire.env.URI()) {
				t.Fatalf("second Binding.Unregister() Request-URI = %v, want original registrar %v", removalWire.env.URI(), opts.Registrar)
			}
			respond(t, removalWire, sip.ResponseStatusOK)
			if got := awaitBindingControl(t, removed); got.err != nil {
				t.Fatalf("second Binding.Unregister() error = %v, want nil", got.err)
			}

			refreshed := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
				res, err := second.Refresh(ctx)
				return second, res, err
			})
			refreshWire := fx.next(t)
			if !redirected.Equal(refreshWire.env.URI()) {
				t.Fatalf("second Binding.Refresh() Request-URI = %v, want redirected registrar %v", refreshWire.env.URI(), redirected)
			}
			respondBindingContacts(t, refreshWire, header.Contact{
				bindingContactAddr(secondContact, new("300")),
			}, 0)
			if got := awaitBindingControl(t, refreshed); got.err != nil {
				t.Fatalf("second Binding.Refresh() error = %v, want nil", got.err)
			}
		})
	})

	t.Run("unconfirmed binding stays at its registrar", func(t *testing.T) {
		t.Parallel()

		tests := []struct {
			name                string
			failRedirectedWrite bool
		}{
			{name: "unconfirmed success"},
			{name: "deadline without final", failRedirectedWrite: true},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()

				synctest.Test(t, func(t *testing.T) {
					fx := newWireFixture(t, nil)
					redirected := bindingTestURI(t, "sip:redirected.example.test")
					third := bindingTestURI(t, "sip:third.example.test")
					opts := validOpts()
					opts.Binding.ManualRefresh = true
					opts.RedirectPolicy = &RedirectPolicy{
						AllowTarget: func(_ context.Context, _ *sip.RequestEnvelope, target *sip.URI) (bool, error) {
							return target.Equal(redirected) || target.Equal(third), nil
						},
					}
					var writes atomic.Int32
					fx.tp.send = func(ctx context.Context, req *sip.RequestEnvelope) error {
						if writes.Add(1) == 2 && tt.failRedirectedWrite {
							return context.DeadlineExceeded
						}
						return fx.captureSend(ctx, req)
					}
					reg := newTestReg(t, fx, opts)
					first := initialBinding(t, reg)

					started := startAsync(t.Context(), reg)
					initialWire := fx.next(t)
					respondRedirect(t, initialWire, redirected)
					if tt.failRedirectedWrite {
						got := awaitStart(t, started)
						if !errors.Is(got.err, context.DeadlineExceeded) {
							t.Fatalf("Registration.Start() error = %v, want redirected write deadline", got.err)
						}
					} else {
						redirectedWire := fx.next(t)
						if !redirected.Equal(redirectedWire.env.URI()) {
							t.Fatalf("redirected Request-URI = %v, want %v", redirectedWire.env.URI(), redirected)
						}
						respond(t, redirectedWire, sip.ResponseStatusOK)
						got := awaitStart(t, started)
						if !errors.Is(got.err, ErrUnconfirmed) {
							t.Fatalf("Registration.Start() error = %v, want ErrUnconfirmed", got.err)
						}
					}
					if first.Snapshot().Active {
						t.Fatal("Binding.Snapshot().Active = true after unconfirmed start")
					}

					unregistered := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
						res, err := first.Unregister(ctx)
						return first, res, err
					})
					removalWire := fx.next(t)
					if !redirected.Equal(removalWire.env.URI()) {
						t.Fatalf("Binding.Unregister() Request-URI = %v, want unconfirmed registrar %v", removalWire.env.URI(), redirected)
					}
					respondRedirect(t, removalWire, third)
					redirectedRemoval := awaitBindingControl(t, unregistered)
					if redirectedRemoval.err != nil {
						t.Fatalf("Binding.Unregister() redirect error = %v, want ordinary SIP outcome", redirectedRemoval.err)
					}
					if redirectedRemoval.res == nil || redirectedRemoval.res.Status() != sip.ResponseStatusMovedTemporarily {
						t.Fatalf("Binding.Unregister() redirect response = %+v, want final 302", redirectedRemoval.res)
					}
					if !slices.Contains(reg.Bindings(), first) {
						t.Fatal("Registration.Bindings() lost unconfirmed handle after redirected removal")
					}
					fx.quiet(t, "after redirected unconfirmed removal")

					removed := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
						res, err := first.Unregister(ctx)
						return first, res, err
					})
					retryWire := fx.next(t)
					if !redirected.Equal(retryWire.env.URI()) {
						t.Fatalf("retry Binding.Unregister() Request-URI = %v, want unconfirmed registrar %v", retryWire.env.URI(), redirected)
					}
					respond(t, retryWire, sip.ResponseStatusOK)
					if got := awaitBindingControl(t, removed); got.err != nil {
						t.Fatalf("retry Binding.Unregister() error = %v, want nil", got.err)
					}
				})
			})
		}
	})

	synctest.Test(t, func(t *testing.T) {
		redirected := bindingTestURI(t, "sip:redirected.example.test")
		fx := newWireFixture(t, nil)
		opts := validOpts()
		opts.RedirectPolicy = &RedirectPolicy{
			AllowTarget: func(_ context.Context, _ *sip.RequestEnvelope, target *sip.URI) (bool, error) {
				return target.Equal(redirected), nil
			},
		}
		reg := newTestReg(t, fx, opts)
		initial := initialBinding(t, reg)

		prestart := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
			res, err := initial.Refresh(ctx)
			return initial, res, err
		})
		if got := awaitBindingControl(t, prestart); got.err == nil {
			t.Fatal("initial Binding.Refresh() before Start error = nil, want rejection")
		}
		fx.quiet(t, "after pre-start refresh rejection")

		started := startAsync(t.Context(), reg)
		initialWire := fx.next(t)
		respondRedirect(t, initialWire, redirected)
		redirectedWire := fx.next(t)
		respondBindingContacts(t, redirectedWire, header.Contact{
			bindingContactAddr(opts.Contact, new("600")),
		}, 0)
		start := awaitStart(t, started)
		if start.err != nil {
			t.Fatalf("Registration.Start() error = %v, want nil", start.err)
		}
		initialSnapshot := initial.Snapshot()
		if !initialSnapshot.Active {
			t.Fatal("initial Binding.Snapshot().Active = false after confirmed Start")
		}
		duplicate := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
			return reg.AddBinding(ctx, opts.Contact)
		})
		if got := awaitBindingControl(t, duplicate); got.err == nil || got.binding != nil {
			t.Errorf("Registration.AddBinding(duplicate) = (%v, %v), want nil handle and error", got.binding, got.err)
		}
		fx.quiet(t, "after duplicate AddBinding rejection")

		secondContact := bindingTestURI(t, "sip:second@example.test")
		added := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
			return reg.AddBinding(ctx, secondContact)
		})
		addWire := fx.next(t)
		if !opts.Registrar.Equal(addWire.env.URI()) {
			t.Errorf("Registration.AddBinding() Request-URI = %v, want configured registrar %v", addWire.env.URI(), opts.Registrar)
		}
		if got := addWire.env.RemoteAddr(); got != wirePeerAddr {
			t.Errorf("Registration.AddBinding() remote addr = %v, want saved route %v", got, wirePeerAddr)
		}
		addContacts := requestContactAddrs(t, addWire)
		if len(addContacts) != 1 || !secondContact.Equal(addContacts[0].URI) {
			t.Fatalf("Registration.AddBinding() Contacts = %+v, want only %v", addContacts, secondContact)
		}
		if got := contactExpiresParam(t, addContacts[0]); got != "600" {
			t.Errorf("Registration.AddBinding() Contact expires = %q, want inherited default %q", got, "600")
		}
		respondBindingContacts(t, addWire, header.Contact{
			bindingContactAddr(secondContact, new("300")),
		}, 0)
		add := awaitBindingControl(t, added)
		if add.err != nil {
			t.Fatalf("Registration.AddBinding() error = %v, want nil", add.err)
		}
		second := add.binding
		fx.elm.ServerLocator = emptyLocator{}
		if second == nil || second == initial {
			t.Fatalf("Registration.AddBinding() handle = %v, want distinct non-nil handle", second)
		}
		firstDeadline := initial.Snapshot().ExpiresAt
		secondDeadline := second.Snapshot().ExpiresAt
		if !second.Snapshot().Active || secondDeadline.Equal(firstDeadline) {
			t.Errorf("independent deadlines first/second = %v/%v, want active distinct deadlines", firstDeadline, secondDeadline)
		}

		refreshed := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
			res, err := initial.Refresh(ctx)
			return initial, res, err
		})
		refreshWire := fx.next(t)
		if !redirected.Equal(refreshWire.env.URI()) {
			t.Errorf("Refresh Request-URI = %v, want confirmed redirected target %v", refreshWire.env.URI(), redirected)
		}
		if got := refreshWire.env.RemoteAddr(); got != wirePeerAddr {
			t.Errorf("Binding.Refresh() remote addr = %v, want saved route %v", got, wirePeerAddr)
		}
		refreshContacts := requestContactAddrs(t, refreshWire)
		if len(refreshContacts) != 1 || !opts.Contact.Equal(refreshContacts[0].URI) {
			t.Fatalf("Binding.Refresh() Contacts = %+v, want only initial Contact", refreshContacts)
		}
		respondBindingContacts(t, refreshWire, header.Contact{
			bindingContactAddr(opts.Contact, new("120")),
		}, 0)
		if got := awaitBindingControl(t, refreshed); got.err != nil {
			t.Fatalf("Binding.Refresh() error = %v, want nil", got.err)
		}
		if got := second.Snapshot().ExpiresAt; !got.Equal(secondDeadline) {
			t.Errorf("sibling Binding.Snapshot().ExpiresAt = %v after first refresh, want unchanged %v", got, secondDeadline)
		}

		replacement := bindingTestURI(t, "sip:replacement@example.test")
		replaceOnce := func(respond func(wireRequest)) bindingControlResult {
			done := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
				res, err := initial.Replace(ctx, replacement)
				return initial, res, err
			})
			wire := fx.next(t)
			contacts := requestContactAddrs(t, wire)
			if len(contacts) != 2 {
				t.Fatalf("Binding.Replace() Contacts len = %d, want old removal and new addition", len(contacts))
			}
			if !opts.Contact.Equal(contacts[0].URI) || contactExpiresParam(t, contacts[0]) != "0" {
				t.Errorf("Binding.Replace() old Contact = %+v, want original Contact with expires=0", contacts[0])
			}
			if !replacement.Equal(contacts[1].URI) || contactExpiresParam(t, contacts[1]) != "600" {
				t.Errorf("Binding.Replace() new Contact = %+v, want replacement with positive expires=600", contacts[1])
			}
			respond(wire)
			return awaitBindingControl(t, done)
		}
		beforeReplaceContact := initial.Snapshot().Contact
		beforeReplaceDeadline := initial.Snapshot().ExpiresAt
		assertReplaceUnchanged := func() {
			t.Helper()
			snap := initial.Snapshot()
			if !beforeReplaceContact.Equal(snap.Contact) {
				t.Errorf("Binding.Snapshot().Contact = %v after failed replacement, want unchanged %v", snap.Contact, beforeReplaceContact)
			}
			if !snap.ExpiresAt.Equal(beforeReplaceDeadline) {
				t.Errorf("Binding.Snapshot().ExpiresAt = %v after failed replacement, want unchanged %v", snap.ExpiresAt, beforeReplaceDeadline)
			}
		}

		got403 := replaceOnce(func(wire wireRequest) { respond(t, wire, sip.ResponseStatusForbidden) })
		if got403.err != nil {
			t.Errorf("Binding.Replace() 403 error = %v, want nil ordinary SIP outcome", got403.err)
		}
		assertReplaceUnchanged()

		missingNew := replaceOnce(func(wire wireRequest) {
			respondBindingContacts(t, wire, header.Contact{
				bindingContactAddr(opts.Contact, new("0")),
			}, 0)
		})
		if !errors.Is(missingNew.err, ErrUnconfirmed) {
			t.Errorf("Binding.Replace() missing-new error = %v, want ErrUnconfirmed", missingNew.err)
		}
		assertReplaceUnchanged()

		oldActive := replaceOnce(func(wire wireRequest) {
			respondBindingContacts(t, wire, header.Contact{
				bindingContactAddr(opts.Contact, new("90")),
				bindingContactAddr(replacement, new("180")),
			}, 0)
		})
		if !errors.Is(oldActive.err, ErrUnconfirmed) {
			t.Errorf("Binding.Replace() old-active error = %v, want ErrUnconfirmed", oldActive.err)
		}
		assertReplaceUnchanged()

		confirmed := replaceOnce(func(wire wireRequest) {
			respondBindingContacts(t, wire, header.Contact{
				bindingContactAddr(opts.Contact, new("0")),
				bindingContactAddr(replacement, new("180")),
			}, 0)
		})
		if confirmed.err != nil {
			t.Fatalf("Binding.Replace() confirming error = %v, want nil", confirmed.err)
		}
		if !replacement.Equal(initial.Snapshot().Contact) {
			t.Errorf("Binding.Snapshot().Contact = %v after confirmed replacement, want %v", initial.Snapshot().Contact, replacement)
		}
		if got := second.Snapshot().ExpiresAt; !got.Equal(secondDeadline) {
			t.Errorf("sibling Binding.Snapshot().ExpiresAt = %v after replacement, want unchanged %v", got, secondDeadline)
		}

		unregisterOnce := func(respond func(wireRequest)) bindingControlResult {
			done := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
				res, err := initial.Unregister(ctx)
				return initial, res, err
			})
			wire := fx.next(t)
			contacts := requestContactAddrs(t, wire)
			if len(contacts) != 1 || !replacement.Equal(contacts[0].URI) || contactExpiresParam(t, contacts[0]) != "0" {
				t.Fatalf("Unregister Contacts = %+v, want only replacement Contact at zero", contacts)
			}
			respond(wire)
			return awaitBindingControl(t, done)
		}
		assertHandleRetained := func() {
			t.Helper()
			if !slices.Contains(reg.Bindings(), initial) {
				t.Error("Registration.Bindings() no longer contains handle after failed or indeterminate unregister")
			}
		}

		unregister403 := unregisterOnce(func(wire wireRequest) { respond(t, wire, sip.ResponseStatusForbidden) })
		if unregister403.err != nil {
			t.Errorf("Binding.Unregister() 403 error = %v, want nil ordinary SIP outcome", unregister403.err)
		}
		assertHandleRetained()

		indeterminate := unregisterOnce(func(wire wireRequest) {
			respondBindingContacts(t, wire, header.Contact{
				bindingContactAddr(replacement, new("90")),
			}, 0)
		})
		if !errors.Is(indeterminate.err, ErrUnconfirmed) {
			t.Errorf("Binding.Unregister() active-contact error = %v, want ErrUnconfirmed", indeterminate.err)
		}
		assertHandleRetained()

		confirmedRemoval := unregisterOnce(func(wire wireRequest) {
			respondBindingContacts(t, wire, header.Contact{
				bindingContactAddr(replacement, new("0")),
			}, 0)
		})
		if confirmedRemoval.err != nil {
			t.Fatalf("Binding.Unregister() confirming error = %v, want nil", confirmedRemoval.err)
		}
		for _, binding := range reg.Bindings() {
			if binding == initial {
				t.Fatal("Registration.Bindings() contains removed handle after confirmed unregister")
			}
		}
		removedSnapshot := initial.Snapshot()
		if !replacement.Equal(removedSnapshot.Contact) || removedSnapshot.Response == nil {
			t.Errorf("removed Binding.Snapshot() = %+v, want retained Contact and final response", removedSnapshot)
		}
		if _, err := initial.Refresh(t.Context()); err == nil {
			t.Error("Binding.Refresh() on removed binding error = nil, want rejection")
		}
		if _, err := initial.Replace(t.Context(), secondContact); err == nil {
			t.Error("Binding.Replace() on removed binding error = nil, want rejection")
		}
		if _, err := initial.Unregister(t.Context()); err == nil {
			t.Error("Binding.Unregister() on removed binding error = nil, want rejection")
		}
		if bindings := reg.Bindings(); len(bindings) != 1 || bindings[0] != second {
			t.Errorf("Registration.Bindings() after removal = %v, want only second handle", bindings)
		}
	})
}
