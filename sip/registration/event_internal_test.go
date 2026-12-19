package registration

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

func captureEvts() (chan Event, EventHandlerFunc) {
	events := make(chan Event, 16)
	return events, func(event Event) {
		events <- event
	}
}

func nextEvt(tb testing.TB, events <-chan Event) Event {
	tb.Helper()

	select {
	case event := <-events:
		return event
	case <-time.After(wireAttemptTimeout):
		tb.Fatal("event was not delivered")
		return Event{}
	}
}

func assertNoEvt(tb testing.TB, events <-chan Event, what string) {
	tb.Helper()

	select {
	case event := <-events:
		tb.Fatalf("%s event = %+v, want none", what, event)
	default:
	}
}

func TestRegistration_BindEventHandler_Replay(t *testing.T) {
	t.Parallel()

	t.Run("pending before settlement", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			opts := validOpts()
			reg := newTestReg(t, fx, opts)
			initial := initialBinding(t, reg)
			done := startAsync(t.Context(), reg)
			wire := fx.next(t)

			events, handler := captureEvts()
			unbind := reg.BindEventHandler(handler)
			defer unbind()
			replay := nextEvt(t, events)
			if replay.Kind != EventKindReplay {
				t.Fatalf("first event kind = %v, want %v", replay.Kind, EventKindReplay)
			}
			if replay.Binding != initial {
				t.Errorf("replay Binding = %v, want initial handle %v", replay.Binding, initial)
			}
			if !replay.Snapshot.ConfirmedAt.IsZero() || replay.Snapshot.Response != nil || replay.Snapshot.Active {
				t.Errorf("pending replay snapshot = %+v, want unconfirmed pending state", replay.Snapshot)
			}
			if !opts.Contact.Equal(replay.Snapshot.Contact) {
				t.Errorf("replay Contact = %v, want %v", replay.Snapshot.Contact, opts.Contact)
			}

			respondBindingContacts(t, wire, header.Contact{
				bindingContactAddr(opts.Contact, new("120")),
			}, 0)
			if got := awaitStart(t, done); got.err != nil {
				t.Fatalf("Start() error = %v, want nil", got.err)
			}
			confirmed := nextEvt(t, events)
			if confirmed.Kind != EventKindConfirmed {
				t.Fatalf("post-commit event kind = %v, want %v", confirmed.Kind, EventKindConfirmed)
			}
			if !confirmed.Snapshot.Active || confirmed.Snapshot.Response == nil {
				t.Errorf("confirmed snapshot = %+v, want active state with response", confirmed.Snapshot)
			}
		})
	})

	t.Run("committed success replays bindings in admission order", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			opts := validOpts()
			reg := newTestReg(t, fx, opts)
			initial := initialBinding(t, reg)
			startConfirmedTestBinding(t, fx, reg, opts.Contact, "120")

			secondContact := bindingTestURI(t, "sip:alice2@contact.example.test:5060")
			added := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
				return reg.AddBinding(ctx, secondContact)
			})
			addWire := fx.next(t)
			respondBindingContacts(t, addWire, header.Contact{
				bindingContactAddr(secondContact, new("120")),
			}, 0)
			add := awaitBindingControl(t, added)
			if add.err != nil {
				t.Fatalf("Registration.AddBinding() error = %v, want nil", add.err)
			}

			events, handler := captureEvts()
			unbind := reg.BindEventHandler(handler)
			defer unbind()
			first := nextEvt(t, events)
			second := nextEvt(t, events)
			if first.Kind != EventKindReplay || second.Kind != EventKindReplay {
				t.Fatalf("replay kinds = %v, %v, want two %v events", first.Kind, second.Kind, EventKindReplay)
			}
			if first.Binding != initial || second.Binding != add.binding {
				t.Errorf("replay handles = %v, %v, want initial then added", first.Binding, second.Binding)
			}
			for name, event := range map[string]Event{"first": first, "second": second} {
				if !event.Snapshot.Active || event.Snapshot.Response == nil || event.Snapshot.ConfirmedAt.IsZero() {
					t.Errorf("%s replay snapshot = %+v, want confirmed result", name, event.Snapshot)
				}
			}
		})
	})

	t.Run("ordinary rejection is replayed as latest result", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			reg := newTestReg(t, fx, validOpts())
			done := startAsync(t.Context(), reg)
			respond(t, fx.next(t), sip.ResponseStatusForbidden)
			if got := awaitStart(t, done); got.err != nil {
				t.Fatalf("Registration.Start() error = %v, want nil for final 403", got.err)
			}

			events, handler := captureEvts()
			unbind := reg.BindEventHandler(handler)
			defer unbind()
			replay := nextEvt(t, events)
			if replay.Kind != EventKindReplay {
				t.Fatalf("first event kind = %v, want %v", replay.Kind, EventKindReplay)
			}
			if replay.Snapshot.Response == nil || replay.Snapshot.Response.Status() != sip.ResponseStatusForbidden {
				t.Errorf("replay response = %+v, want final 403", replay.Snapshot.Response)
			}
			if replay.Snapshot.Active || replay.Snapshot.Error != nil {
				t.Errorf("403 replay snapshot = %+v, want inactive state with nil error", replay.Snapshot)
			}
		})
	})

	t.Run("nil handlers return no-op unbind", func(t *testing.T) {
		t.Parallel()

		fx := newWireFixture(t, nil)
		reg := newTestReg(t, fx, validOpts())
		reg.BindEventHandler(nil)()
		var nilFunc EventHandlerFunc
		reg.BindEventHandler(nilFunc)()
		new(Registration).BindEventHandler(EventHandlerFunc(func(Event) {}))()
	})
}

func TestRegistration_BindEventHandler_CommitRace(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newWireFixture(t, nil)
		opts := validOpts()
		reg := newTestReg(t, fx, opts)
		initial := initialBinding(t, reg)
		done := startAsync(t.Context(), reg)
		wire := fx.next(t)

		events, handler := captureEvts()
		reg.mu.Lock()
		respondBindingContacts(t, wire, header.Contact{
			bindingContactAddr(opts.Contact, new("120")),
		}, 0)
		bindingStarted := make(chan struct{})
		bound := make(chan struct{})
		go func() {
			close(bindingStarted)
			reg.BindEventHandler(handler)
			close(bound)
		}()
		<-bindingStarted
		reg.mu.Unlock()
		<-bound

		if got := awaitStart(t, done); got.err != nil {
			t.Fatalf("Registration.Start() error = %v, want nil", got.err)
		}
		first := nextEvt(t, events)
		if first.Kind != EventKindReplay {
			t.Fatalf("first event kind = %v, want %v", first.Kind, EventKindReplay)
		}
		if first.Snapshot.ConfirmedAt.IsZero() {
			confirmed := nextEvt(t, events)
			if confirmed.Kind != EventKindConfirmed {
				t.Fatalf("pending replay successor kind = %v, want %v", confirmed.Kind, EventKindConfirmed)
			}
		} else {
			synctest.Wait()
			assertNoEvt(t, events, "duplicate after confirmed replay")
		}

		mutantContact := bindingTestURI(t, "sip:mutant@example.test")
		mutated := make(chan struct{})
		var mutateOnce sync.Once
		reg.BindEventHandler(EventHandlerFunc(func(event Event) {
			if event.Snapshot.Response == nil {
				return
			}
			mutateOnce.Do(func() {
				if event.Snapshot.Contact != nil {
					event.Snapshot.Contact.User = sip.MakeUserInfo("mutant")
				}
				event.Snapshot.Response.WithMessage(func(msg *sip.Response) {
					msg.Headers.Set(header.Contact{{URI: mutantContact}})
				})
				close(mutated)
			})
		}))
		select {
		case <-mutated:
		case <-time.After(wireAttemptTimeout):
			t.Fatal("mutating subscriber did not receive a response payload")
		}

		peerEvents, peerHandler := captureEvts()
		reg.BindEventHandler(peerHandler)
		peer := nextEvt(t, peerEvents)
		if !opts.Contact.Equal(peer.Snapshot.Contact) {
			t.Errorf("peer replay Contact = %v, want unmutated %v", peer.Snapshot.Contact, opts.Contact)
		}
		if peer.Snapshot.Response == nil {
			t.Fatal("peer replay response = nil, want confirmed response")
		}
		if match, valid := matchingContact(peer.Snapshot.Response.Headers(), mutantContact); !valid || match != nil {
			t.Error("peer replay response contains mutated Contact header")
		}
		if match, valid := matchingContact(peer.Snapshot.Response.Headers(), opts.Contact); !valid || match == nil {
			t.Error("peer replay response lost original Contact header")
		}
		stored := initial.Snapshot()
		if !opts.Contact.Equal(stored.Contact) {
			t.Errorf("stored Contact = %v, want unmutated %v", stored.Contact, opts.Contact)
		}
	})
}

func TestRegistration_BindEventHandler_Lifecycle(t *testing.T) {
	t.Parallel()

	t.Run("manual refresh failure then expiry", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			opts := validOpts()
			opts.Binding.ManualRefresh = true
			reg := newTestReg(t, fx, opts)
			startConfirmedTestBinding(t, fx, reg, opts.Contact, "120")

			events, handler := captureEvts()
			unbind := reg.BindEventHandler(handler)
			defer unbind()
			if event := nextEvt(t, events); event.Kind != EventKindReplay {
				t.Fatalf("first event kind = %v, want %v", event.Kind, EventKindReplay)
			}

			initial := initialBinding(t, reg)
			refreshed := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
				res, err := initial.Refresh(ctx)
				return initial, res, err
			})
			respond(t, fx.next(t), sip.ResponseStatusServerInternalError)
			if got := awaitBindingControl(t, refreshed); got.err != nil {
				t.Fatalf("Binding.Refresh() error = %v, want nil for final 500", got.err)
			}
			failed := nextEvt(t, events)
			if failed.Kind != EventKindExchangeFailed {
				t.Fatalf("failure event kind = %v, want %v", failed.Kind, EventKindExchangeFailed)
			}
			if !failed.Snapshot.Active {
				t.Error("failure snapshot Active = false, want previously confirmed true")
			}

			time.Sleep(120 * time.Second)
			synctest.Wait()
			expired := nextEvt(t, events)
			if expired.Kind != EventKindExpired {
				t.Fatalf("expiry event kind = %v, want %v", expired.Kind, EventKindExpired)
			}
			if expired.Snapshot.Active {
				t.Error("expired snapshot Active = true, want false")
			}
			fx.quiet(t, "after manual binding expiry")
		})
	})

	t.Run("removal event only after confirmed removal", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			opts := validOpts()
			reg := newTestReg(t, fx, opts)
			startConfirmedTestBinding(t, fx, reg, opts.Contact, "120")
			initial := initialBinding(t, reg)

			events, handler := captureEvts()
			unbind := reg.BindEventHandler(handler)
			defer unbind()
			if event := nextEvt(t, events); event.Kind != EventKindReplay {
				t.Fatalf("first event kind = %v, want %v", event.Kind, EventKindReplay)
			}

			first := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
				res, err := initial.Unregister(ctx)
				return initial, res, err
			})
			respondBindingContacts(t, fx.next(t), header.Contact{
				bindingContactAddr(opts.Contact, new("120")),
			}, 0)
			if got := awaitBindingControl(t, first); got.err == nil {
				t.Fatal("first Binding.Unregister() error = nil, want unconfirmed")
			}
			if event := nextEvt(t, events); event.Kind != EventKindExchangeFailed {
				t.Fatalf("unconfirmed removal event kind = %v, want %v", event.Kind, EventKindExchangeFailed)
			}

			second := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
				res, err := initial.Unregister(ctx)
				return initial, res, err
			})
			respondBindingContacts(t, fx.next(t), header.Contact{
				bindingContactAddr(opts.Contact, new("0")),
			}, 0)
			if got := awaitBindingControl(t, second); got.err != nil {
				t.Fatalf("confirmed Binding.Unregister() error = %v, want nil", got.err)
			}
			removed := nextEvt(t, events)
			if removed.Kind != EventKindRemoved {
				t.Fatalf("confirmed removal event kind = %v, want %v", removed.Kind, EventKindRemoved)
			}
			if removed.Snapshot.Active || !removed.Snapshot.ExpiresAt.IsZero() {
				t.Errorf("removed snapshot = %+v, want inactive state without expiration", removed.Snapshot)
			}
		})
	})
}

func TestRegistration_BindEventHandler_Unbind(t *testing.T) {
	t.Parallel()

	t.Run("discards queued work while peer continues", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			opts := validOpts()
			reg := newTestReg(t, fx, opts)
			startConfirmedTestBinding(t, fx, reg, opts.Contact, "120")
			initial := initialBinding(t, reg)

			firstEvents := make(chan Event, 4)
			entered := make(chan struct{})
			release := make(chan struct{})
			var enteredOnce sync.Once
			unbind := reg.BindEventHandler(EventHandlerFunc(func(event Event) {
				firstEvents <- event
				if event.Kind == EventKindReplay {
					enteredOnce.Do(func() { close(entered) })
					<-release
				}
			}))
			peerEvents, peerHandler := captureEvts()
			peerUnbind := reg.BindEventHandler(peerHandler)
			defer peerUnbind()
			<-entered
			if event := nextEvt(t, firstEvents); event.Kind != EventKindReplay {
				t.Fatalf("blocked first event kind = %v, want %v", event.Kind, EventKindReplay)
			}
			if event := nextEvt(t, peerEvents); event.Kind != EventKindReplay {
				t.Fatalf("peer first event kind = %v, want %v", event.Kind, EventKindReplay)
			}

			refreshed := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
				res, err := initial.Refresh(ctx)
				return initial, res, err
			})
			respondBindingContacts(t, fx.next(t), header.Contact{
				bindingContactAddr(opts.Contact, new("120")),
			}, 0)
			if got := awaitBindingControl(t, refreshed); got.err != nil {
				t.Fatalf("Binding.Refresh() error = %v, want nil", got.err)
			}
			if event := nextEvt(t, peerEvents); event.Kind != EventKindConfirmed {
				t.Fatalf("peer commit event kind = %v, want %v", event.Kind, EventKindConfirmed)
			}

			unbind()
			unbind()
			close(release)
			synctest.Wait()
			assertNoEvt(t, firstEvents, "queued after unbind")

			secondRefresh := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
				res, err := initial.Refresh(ctx)
				return initial, res, err
			})
			respondBindingContacts(t, fx.next(t), header.Contact{
				bindingContactAddr(opts.Contact, new("120")),
			}, 0)
			if got := awaitBindingControl(t, secondRefresh); got.err != nil {
				t.Fatalf("second Binding.Refresh() error = %v, want nil", got.err)
			}
			if event := nextEvt(t, peerEvents); event.Kind != EventKindConfirmed {
				t.Fatalf("peer later commit event kind = %v, want %v", event.Kind, EventKindConfirmed)
			}
			synctest.Wait()
			assertNoEvt(t, firstEvents, "subsequent after unbind")
		})
	})

	t.Run("self unbind and stop do not wait for callbacks", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fx := newWireFixture(t, nil)
			opts := validOpts()
			reg := newTestReg(t, fx, opts)
			startConfirmedTestBinding(t, fx, reg, opts.Contact, "120")

			assigned := make(chan struct{})
			selfUnbound := make(chan struct{})
			var unbind func()
			unbind = reg.BindEventHandler(EventHandlerFunc(func(event Event) {
				if event.Kind != EventKindReplay {
					return
				}
				<-assigned
				unbind()
				close(selfUnbound)
			}))
			close(assigned)
			select {
			case <-selfUnbound:
			case <-time.After(wireAttemptTimeout):
				t.Fatal("self-unbind callback did not finish")
			}

			blockedEvents := make(chan Event, 4)
			entered := make(chan struct{})
			release := make(chan struct{})
			var once sync.Once
			reg.BindEventHandler(EventHandlerFunc(func(event Event) {
				blockedEvents <- event
				if event.Kind == EventKindReplay {
					once.Do(func() { close(entered) })
					<-release
				}
			}))
			<-entered
			if event := nextEvt(t, blockedEvents); event.Kind != EventKindReplay {
				t.Fatalf("blocked first event kind = %v, want %v", event.Kind, EventKindReplay)
			}

			initial := initialBinding(t, reg)
			refreshed := runBindingControl(t.Context(), func(ctx context.Context) (*Binding, *sip.ResponseEnvelope, error) {
				res, err := initial.Refresh(ctx)
				return initial, res, err
			})
			respondBindingContacts(t, fx.next(t), header.Contact{
				bindingContactAddr(opts.Contact, new("120")),
			}, 0)
			if got := awaitBindingControl(t, refreshed); got.err != nil {
				t.Fatalf("Binding.Refresh() error = %v, want nil", got.err)
			}
			reg.Stop()
			close(release)
			synctest.Wait()
			assertNoEvt(t, blockedEvents, "queued after Stop")
		})
	})
}
