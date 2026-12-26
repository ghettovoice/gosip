package registration

import (
	"context"
	stderrors "errors"
	"net"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ghettovoice/gosip/pkg/errclass"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/transport"
)

func startConfirmedTestBinding(
	tb testing.TB,
	fx *wireFixture,
	reg *Registration,
	contact *sip.URI,
	grant string,
) wireRequest {
	tb.Helper()

	started := startAsync(tb.Context(), reg)
	wire := fx.next(tb)
	respondBindingContacts(tb, wire, header.Contact{
		bindingContactAddr(contact, &grant),
	}, 0)

	if got := awaitStart(tb, started); got.err != nil {
		tb.Fatalf("initial confirmation error = %v, want nil", got.err)
	}
	// Binding events can precede release of the sequence's exchange lease.
	synctest.Wait()

	return wire
}

func advanceNoWire(tb testing.TB, fx *wireFixture, delay time.Duration, what string) {
	tb.Helper()

	time.Sleep(delay)
	synctest.Wait()
	fx.quiet(tb, what)
}

func storedBindingActive(tb testing.TB, b *Binding) bool {
	tb.Helper()

	r := b.reg
	r.mu.Lock()
	defer r.mu.Unlock()
	return b.snap.Active
}

func sleepUntil(tb testing.TB, deadline time.Time, margin time.Duration) {
	tb.Helper()

	delay := time.Until(deadline) - margin
	if delay < 0 {
		tb.Fatalf("deadline %v is already closer than margin %v", deadline, margin)
	}

	time.Sleep(delay)
}

func TestBinding_rescheduleLockedRuntimeDeadline(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newWireFixture(t, nil)
		cfg := validOpts()
		reg := newTestReg(t, fx, cfg)
		defer reg.Stop()
		startConfirmedTestBinding(t, fx, reg, cfg.Contact, "120")
		b := initialBinding(t, reg)
		savedAt := time.Now().Add(time.Hour)

		reg.mu.Lock()
		b.refreshAt = savedAt
		b.rescheduleLocked(time.Now(), time.Now())
		reg.mu.Unlock()

		synctest.Wait()
		wire := fx.next(t)
		reg.mu.Lock()
		got := b.refreshAt
		reg.mu.Unlock()

		if !got.Equal(savedAt) {
			t.Fatalf("binding refreshAt = %s, want saved %s", got, savedAt)
		}
		respondBindingContacts(t, wire, header.Contact{bindingContactAddr(cfg.Contact, new("120"))}, 0)
		synctest.Wait()
	})
}

func TestBinding_RefreshSchedule(t *testing.T) {
	t.Parallel()

	t.Run("automatic refresh follows granted lifetime", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			opts := validOpts()
			reg := newTestReg(t, fx, opts)
			initial := initialBinding(t, reg)
			initialWire := startConfirmedTestBinding(t, fx, reg, opts.Contact, "120")

			advanceNoWire(t, fx, 59*time.Second, "at 59s after 120s grant")
			time.Sleep(time.Second)
			synctest.Wait()

			wire := fx.next(t)
			assertNextLogicalRegister(t, initialWire, wire)
			contacts := requestContactAddrs(t, wire)
			if len(contacts) != 1 || !opts.Contact.Equal(contacts[0].URI) {
				t.Fatalf("automatic refresh Contacts = %+v, want only initial Contact", contacts)
			}

			respondBindingContacts(t, wire, header.Contact{
				bindingContactAddr(opts.Contact, new("120")),
			}, 0)
			synctest.Wait()

			if !initial.Snapshot().Active {
				t.Error("Binding.Snapshot().Active = false after automatic refresh confirmation")
			}
		})
	})

	t.Run("superseded automatic refresh sends nothing", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			opts := validOpts()
			reg := newTestReg(t, fx, opts)
			initial := initialBinding(t, reg)
			startConfirmedTestBinding(t, fx, reg, opts.Contact, "120")

			advanceNoWire(t, fx, 59*time.Second+900*time.Millisecond, "before manual refresh across due callback")
			manual := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
				res, err := initial.Refresh(ctx)
				return initial, res, err
			})
			manualWire := fx.next(t)

			time.Sleep(200 * time.Millisecond)
			synctest.Wait()
			respondBindingContacts(t, manualWire, header.Contact{
				bindingContactAddr(opts.Contact, new("240")),
			}, 0)

			if got := awaitBindingControl(t, manual); got.err != nil {
				t.Fatalf("manual Binding.Refresh() error = %v, want nil", got.err)
			}
			synctest.Wait()

			fx.quiet(t, "after superseded automatic refresh callback")

			confirmedAt := initial.Snapshot().ConfirmedAt
			nextDue := confirmedAt.Add(120 * time.Second)
			sleepUntil(t, nextDue, time.Second)
			synctest.Wait()

			fx.quiet(t, "one second before replacement grant refresh")
			time.Sleep(time.Second)
			synctest.Wait()
			wire := fx.next(t)
			respondBindingContacts(t, wire, header.Contact{
				bindingContactAddr(opts.Contact, new("240")),
			}, 0)
		})
	})

	t.Run("start context cancellation does not cancel automatic schedule", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			opts := validOpts()
			reg := newTestReg(t, fx, opts)
			ctx, cancel := context.WithCancel(t.Context())
			started := startAsync(ctx, reg)
			wire := fx.next(t)
			respondBindingContacts(t, wire, header.Contact{
				bindingContactAddr(opts.Contact, new("120")),
			}, 0)

			if got := awaitStart(t, started); got.err != nil {
				t.Fatalf("Registration.Start() error = %v, want nil", got.err)
			}
			cancel()

			time.Sleep(60 * time.Second)
			synctest.Wait()
			autoWire := fx.next(t)
			respondBindingContacts(t, autoWire, header.Contact{
				bindingContactAddr(opts.Contact, new("120")),
			}, 0)
		})
	})
}

func TestBinding_ManualSchedule(t *testing.T) {
	t.Parallel()

	t.Run("manual binding expires without background work", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			opts := validOpts()
			opts.Binding.ManualRefresh = true
			reg := newTestReg(t, fx, opts)
			initial := initialBinding(t, reg)
			startConfirmedTestBinding(t, fx, reg, opts.Contact, "2")

			advanceNoWire(t, fx, time.Second, "one second before manual binding expiry")
			time.Sleep(time.Second)
			synctest.Wait()
			fx.quiet(t, "at manual binding expiry")
			if storedBindingActive(t, initial) {
				t.Error("stored Binding.Snapshot().Active = true at manual binding expiry, want false")
			}

			manual := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
				res, err := initial.Refresh(ctx)
				return initial, res, err
			})
			wire := fx.next(t)
			respondBindingContacts(t, wire, header.Contact{
				bindingContactAddr(opts.Contact, new("4")),
			}, 0)

			if got := awaitBindingControl(t, manual); got.err != nil {
				t.Fatalf("manual Binding.Refresh() error = %v, want nil", got.err)
			}
		})
	})

	t.Run("manual binding does not recover automatically", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			opts := validOpts()
			opts.Binding.ManualRefresh = true
			reg := newTestReg(t, fx, opts)
			initial := initialBinding(t, reg)

			started := startAsync(t.Context(), reg)
			wire := fx.next(t)
			respond(t, wire, sip.ResponseStatusServerInternalError)
			if got := awaitStart(t, started); got.err != nil {
				t.Fatalf("Registration.Start() error = %v, want ordinary 500 outcome", got.err)
			}

			advanceNoWire(t, fx, 35*time.Second, "after manual-mode retryable rejection")

			manual := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
				res, err := initial.Refresh(ctx)
				return initial, res, err
			})
			refreshWire := fx.next(t)
			respondBindingContacts(t, refreshWire, header.Contact{
				bindingContactAddr(opts.Contact, new("10")),
			}, 0)

			if got := awaitBindingControl(t, manual); got.err != nil {
				t.Fatalf("manual Binding.Refresh() error = %v, want nil", got.err)
			}
		})
	})
}

func TestBinding_Recovery(t *testing.T) {
	t.Parallel()

	t.Run("retry after is honored without shortening", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			opts := validOpts()
			reg := newTestReg(t, fx, opts)
			startConfirmedTestBinding(t, fx, reg, opts.Contact, "2")

			time.Sleep(time.Second)
			synctest.Wait()
			wire := fx.next(t)
			respondWithHdrs(t, wire, sip.ResponseStatusServiceUnavailable, &header.RetryAfter{Delay: 5 * time.Second})

			advanceNoWire(t, fx, 4*time.Second+900*time.Millisecond, "before Retry-After delay")
			time.Sleep(100 * time.Millisecond)
			synctest.Wait()
			retryWire := fx.next(t)
			respondBindingContacts(t, retryWire, header.Contact{
				bindingContactAddr(opts.Contact, new("20")),
			}, 0)
		})
	})

	t.Run("backoff is bounded and resets after success", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			opts := validOpts()
			reg := newTestReg(t, fx, opts)
			startConfirmedTestBinding(t, fx, reg, opts.Contact, "2")

			time.Sleep(time.Second)
			synctest.Wait()
			wire := fx.next(t)
			respond(t, wire, sip.ResponseStatusServiceUnavailable)

			for _, delay := range []time.Duration{
				time.Second,
				2 * time.Second,
				4 * time.Second,
				8 * time.Second,
				16 * time.Second,
				30 * time.Second,
			} {
				advanceNoWire(t, fx, delay-100*time.Millisecond, "before recovery backoff")
				time.Sleep(100 * time.Millisecond)
				synctest.Wait()

				wire = fx.next(t)
				respond(t, wire, sip.ResponseStatusServiceUnavailable)
			}

			advanceNoWire(t, fx, 29*time.Second+900*time.Millisecond, "before capped recovery backoff")
			time.Sleep(100 * time.Millisecond)
			synctest.Wait()
			wire = fx.next(t)
			respondBindingContacts(t, wire, header.Contact{
				bindingContactAddr(opts.Contact, new("20")),
			}, 0)

			advanceNoWire(t, fx, 9*time.Second+900*time.Millisecond, "before post-success regular refresh")
			time.Sleep(100 * time.Millisecond)
			synctest.Wait()
			wire = fx.next(t)
			respondBindingContacts(t, wire, header.Contact{
				bindingContactAddr(opts.Contact, new("20")),
			}, 0)
		})
	})

	t.Run("failed explicit controls preserve existing schedules", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			opts := validOpts()
			reg := newTestReg(t, fx, opts)
			initial := initialBinding(t, reg)
			startConfirmedTestBinding(t, fx, reg, opts.Contact, "2")

			secondContact := bindingTestURI(t, "sip:second@example.test")
			added := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
				return reg.AddBinding(ctx, secondContact)
			})
			addWire := fx.next(t)
			respondBindingContacts(t, addWire, header.Contact{
				bindingContactAddr(secondContact, new("20")),
			}, 0)
			add := awaitBindingControl(t, added)
			if add.err != nil {
				t.Fatalf("Registration.AddBinding() error = %v, want nil", add.err)
			}

			second := add.binding
			initialDeadline := initial.Snapshot().ExpiresAt
			secondDeadline := second.Snapshot().ExpiresAt

			replacement := bindingTestURI(t, "sip:replacement@example.test")
			replaced := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
				res, err := initial.Replace(ctx, replacement)
				return initial, res, err
			})
			replaceWire := fx.next(t)
			respond(t, replaceWire, sip.ResponseStatusForbidden)

			if got := awaitBindingControl(t, replaced); got.err != nil {
				t.Fatalf("Binding.Replace() 403 error = %v, want ordinary SIP outcome", got.err)
			}
			if got := initial.Snapshot().ExpiresAt; !got.Equal(initialDeadline) {
				t.Errorf("initial ExpiresAt = %v after failed explicit replace, want unchanged %v", got, initialDeadline)
			}

			if got := second.Snapshot().ExpiresAt; !got.Equal(secondDeadline) {
				t.Errorf("sibling ExpiresAt = %v after failed explicit replace, want unchanged %v", got, secondDeadline)
			}

			time.Sleep(time.Second)
			synctest.Wait()
			initialWire := fx.next(t)
			initialContacts := requestContactAddrs(t, initialWire)
			if len(initialContacts) != 1 || !opts.Contact.Equal(initialContacts[0].URI) {
				t.Fatalf("initial automatic refresh Contacts = %+v, want original Contact", initialContacts)
			}

			respondBindingContacts(t, initialWire, header.Contact{
				bindingContactAddr(opts.Contact, new("100")),
			}, 0)
			synctest.Wait()

			time.Sleep(9 * time.Second)
			synctest.Wait()
			secondWire := fx.next(t)
			secondContacts := requestContactAddrs(t, secondWire)
			if len(secondContacts) != 1 || !secondContact.Equal(secondContacts[0].URI) {
				t.Fatalf("sibling automatic refresh Contacts = %+v, want sibling Contact", secondContacts)
			}

			respondBindingContacts(t, secondWire, header.Contact{
				bindingContactAddr(secondContact, new("20")),
			}, 0)
		})
	})

	t.Run("permanent rejection creates no retry", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			opts := validOpts()
			reg := newTestReg(t, fx, opts)
			initial := initialBinding(t, reg)
			startConfirmedTestBinding(t, fx, reg, opts.Contact, "2")

			time.Sleep(time.Second)
			synctest.Wait()
			wire := fx.next(t)
			respond(t, wire, sip.ResponseStatusForbidden)

			advanceNoWire(t, fx, 35*time.Second, "after permanent rejection")
			if storedBindingActive(t, initial) {
				t.Error("stored Binding.Snapshot().Active = true after expiry following permanent rejection")
			}
		})
	})

	t.Run("binding expires independently while refresh is occupied", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			opts := validOpts()
			opts.Binding.ManualRefresh = true
			reg := newTestReg(t, fx, opts)
			initial := initialBinding(t, reg)
			startConfirmedTestBinding(t, fx, reg, opts.Contact, "120")
			synctest.Wait()

			deadline := initial.Snapshot().ExpiresAt
			sleepUntil(t, deadline, 100*time.Millisecond)
			manual := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
				res, err := initial.Refresh(ctx)
				return initial, res, err
			})
			manualWire := fx.next(t)
			time.Sleep(200 * time.Millisecond)
			synctest.Wait()

			if storedBindingActive(t, initial) {
				t.Error("stored Binding.Snapshot().Active = true past deadline while refresh occupied permit")
			}

			respondBindingContacts(t, manualWire, header.Contact{
				bindingContactAddr(opts.Contact, new("120")),
			}, 0)
			if got := awaitBindingControl(t, manual); got.err != nil {
				t.Fatalf("Binding.Refresh() across deadline error = %v, want nil", got.err)
			}
			if !initial.Snapshot().Active {
				t.Error("Binding.Snapshot().Active = false after successful refresh across deadline")
			}
		})
	})

	tests := []struct {
		name    string
		failure error
	}{
		{
			name:    "initial temporary execution failure recovers",
			failure: errclass.Classify(stderrors.New("temporary test transport failure"), errclass.ClassTemporary),
		},
		{
			name: "TCP connection refused",
			failure: &net.OpError{
				Op:  "dial",
				Net: "tcp",
				Err: &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				fx := newWireFixture(t, nil)
				var failSends atomic.Bool
				failSends.Store(true)
				fx.tp.send = func(ctx context.Context, req *sip.RequestEnvelope) error {
					if failSends.Load() {
						return tt.failure
					}

					return fx.captureSend(ctx, req)
				}
				opts := validOpts()
				reg := newTestReg(t, fx, opts)

				started := startAsync(t.Context(), reg)
				if got := awaitStart(t, started); got.err == nil {
					t.Fatal("Registration.Start() error = nil, want temporary execution failure")
				}
				failSends.Store(false)

				advanceNoWire(t, fx, 900*time.Millisecond, "before initial recovery delay")
				time.Sleep(100 * time.Millisecond)
				synctest.Wait()
				wire := fx.next(t)
				respondBindingContacts(t, wire, header.Contact{
					bindingContactAddr(opts.Contact, new("20")),
				}, 0)
			})
		})
	}

	t.Run("connection closes during refresh", func(t *testing.T) {
		t.Parallel()

		tests := []struct {
			name      string
			failure   error
			wantRetry bool
		}{
			{name: "network closed", failure: transport.NewNetworkClosedError(net.ErrClosed), wantRetry: true},
			{
				name: "connection reset",
				failure: &net.OpError{
					Op:  "write",
					Net: "tcp",
					Err: &os.SyscallError{Syscall: "write", Err: syscall.ECONNRESET},
				},
				wantRetry: true,
			},
			{name: "transport closed", failure: transport.NewTransportClosedError()},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()

				synctest.Test(t, func(t *testing.T) {
					fx := newWireFixture(t, nil)
					var failSends atomic.Bool
					fx.tp.send = func(ctx context.Context, req *sip.RequestEnvelope) error {
						if failSends.CompareAndSwap(true, false) {
							return tt.failure
						}

						return fx.captureSend(ctx, req)
					}
					opts := validOpts()
					reg := newTestReg(t, fx, opts)
					initial := initialBinding(t, reg)
					startConfirmedTestBinding(t, fx, reg, opts.Contact, "2")
					failSends.Store(true)

					time.Sleep(time.Second)
					synctest.Wait()
					if err := initial.Snapshot().Error; err == nil {
						t.Fatal("Binding.Snapshot().Error = nil after failed refresh write")
					}

					advanceNoWire(t, fx, 900*time.Millisecond, "before connection recovery delay")
					time.Sleep(100 * time.Millisecond)
					synctest.Wait()
					if !tt.wantRetry {
						time.Sleep(1200 * time.Millisecond)
						synctest.Wait()

						fx.quiet(t, "after non-retryable closed transport failure")
						return
					}
					wire := fx.next(t)
					respondBindingContacts(t, wire, header.Contact{
						bindingContactAddr(opts.Contact, new("20")),
					}, 0)
				})
			})
		}
	})
}
