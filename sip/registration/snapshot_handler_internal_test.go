package registration

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

func TestRegistration_BindSnapshotHandler(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newWireFixture(t, nil)
		cfg := validOpts()
		reg := newTestReg(t, fx, cfg)
		defer reg.Stop()
		reg.BindSnapshotHandler(nil)()
		reg.BindSnapshotHandler(SnapshotHandlerFunc(nil))()

		var observed []Snapshot
		unbind := reg.BindSnapshotHandler(SnapshotHandlerFunc(func(s Snapshot) {
			observed = append(observed, s)
		}))
		defer unbind()
		synctest.Wait()

		if n := len(observed); n != 0 {
			t.Fatalf("Registration.BindSnapshotHandler() before confirmation got %d callbacks, want 0", n)
		}
		startConfirmedTestBinding(t, fx, reg, cfg.Contact, "120")
		first := readSnap(t, reg)
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })

		var seen []uint64
		stopSlow := reg.BindSnapshotHandler(SnapshotHandlerFunc(func(s Snapshot) {
			seen = append(seen, s.Revision)
			if len(seen) == 1 {
				s.Bindings[0].Contact = "changed"
				got, err := reg.Snapshot()
				if err != nil {
					t.Errorf("Registration.Snapshot() in handler error = %v, want nil", err)
				} else if diff := cmp.Diff(first, got); diff != "" {
					t.Errorf("Registration.Snapshot() in handler (-want +got):\n%s", diff)
				}
				<-release
			}
		}))
		defer stopSlow()
		synctest.Wait()

		if diff := cmp.Diff([]uint64{first.Revision}, seen); diff != "" {
			t.Fatalf("Registration.BindSnapshotHandler() replay (-want +got):\n%s", diff)
		}

		time.Sleep(time.Minute)
		wire := fx.next(t)
		requireUnstableSnap(t, reg)
		var during []Snapshot
		reg.BindSnapshotHandler(SnapshotHandlerFunc(func(s Snapshot) {
			during = append(during, s)
		}))
		synctest.Wait()

		if diff := cmp.Diff([]Snapshot{first}, during); diff != "" {
			t.Errorf("Registration.BindSnapshotHandler() in-flight replay (-want +got):\n%s", diff)
		}

		var raced []uint64
		go func() {
			reg.BindSnapshotHandler(SnapshotHandlerFunc(func(s Snapshot) {
				raced = append(raced, s.Revision)
			}))
		}()
		respondBindingContacts(t, wire, header.Contact{bindingContactAddr(cfg.Contact, new("90"))}, 0)
		synctest.Wait()

		next := readSnap(t, reg)
		if diff := cmp.Diff([]Snapshot{first, next}, observed); diff != "" {
			t.Errorf("Registration.BindSnapshotHandler() independent observer (-want +got):\n%s", diff)
		}

		if diff := cmp.Diff([]Snapshot{first, next}, during); diff != "" {
			t.Errorf("Registration.BindSnapshotHandler() in-flight observer (-want +got):\n%s", diff)
		}
		want := []uint64{first.Revision, next.Revision}
		if !cmp.Equal(want, raced) && !cmp.Equal(want[1:], raced) {
			t.Errorf("Registration.BindSnapshotHandler() raced revisions = %v, want %v or %v", raced, want, want[1:])
		}
		if n := len(seen); n != 1 {
			t.Errorf("blocked handler calls = %d, want 1", n)
		}
		release <- struct{}{}
		synctest.Wait()

		if diff := cmp.Diff(want, seen); diff != "" {
			t.Errorf("Registration.BindSnapshotHandler() revisions (-want +got):\n%s", diff)
		}
	})
}

func TestRegistration_BindSnapshotHandler_DiscardPending(t *testing.T) {
	t.Parallel()

	for _, action := range []string{"unbind twice", "stop"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				fx := newWireFixture(t, nil)
				reg, first := confirmedSnap(t, fx)
				release := make(chan struct{})

				var seen []uint64
				unbind := reg.BindSnapshotHandler(SnapshotHandlerFunc(func(s Snapshot) {
					seen = append(seen, s.Revision)
					<-release
				}))
				synctest.Wait()

				addManualSnapBinding(t, fx, reg, bindingTestURI(t, "sip:second@example.test"))
				if action == "stop" {
					reg.Stop()
					spy := new(snapSpy)
					reg.BindSnapshotHandler(spy)
					synctest.Wait()

					if n := spy.calls.Load(); n != 0 {
						t.Errorf("Registration.BindSnapshotHandler() after stop got %d calls, want 0", n)
					}
				} else {
					unbind()
					unbind()
				}

				close(release)
				synctest.Wait()
				if diff := cmp.Diff([]uint64{first.Revision}, seen); diff != "" {
					t.Errorf("Registration.BindSnapshotHandler() revisions (-want +got):\n%s", diff)
				}
			})
		})
	}
}

func TestRegistration_BindSnapshotHandler_LatestOnly(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newWireFixture(t, nil)
		reg, _ := confirmedSnap(t, fx)
		reg.mu.Lock()
		reg.lastSnap.Revision = 10
		reg.mu.Unlock()

		claimed := make(chan struct{})
		release := make(chan struct{})
		defer close(release)
		var seen []uint64
		unbind := reg.BindSnapshotHandler(SnapshotHandlerFunc(func(s Snapshot) {
			seen = append(seen, s.Revision)
			if len(seen) == 1 {
				close(claimed)
				<-release
			}
		}))
		defer unbind()
		<-claimed
		for range 3 {
			reg.mu.Lock()
			reg.snapDirty = true
			reg.commitSnapLocked(time.Now().UTC())
			reg.mu.Unlock()
		}
		release <- struct{}{}
		synctest.Wait()

		if diff := cmp.Diff([]uint64{10, 13}, seen); diff != "" {
			t.Fatalf("delivered snapshot revisions (-want +got):\n%s", diff)
		}
	})
}

func TestRegistration_SnapshotUnbindRace(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newWireFixture(t, nil)
		reg, saved := dormantFixture(t, fx)
		claimed := make(chan struct{})
		release := make(chan struct{})
		defer close(release)

		var seen []uint64
		unbind := reg.BindSnapshotHandler(SnapshotHandlerFunc(func(s Snapshot) {
			seen = append(seen, s.Revision)
			if len(seen) == 1 {
				close(claimed)
				<-release
			}
		}))
		<-claimed

		admitRegistration(t, reg)
		confirmGrant(t, nextRegisterAt(t, fx, saved.Bindings[0].RefreshAt), validOpts().Contact)
		if got := readSnap(t, reg).Revision; got != saved.Revision+1 {
			t.Fatalf("Registration.Snapshot() revision = %d, want %d", got, saved.Revision+1)
		}

		unbind()
		stopped := make(chan struct{})
		go func() {
			reg.Stop()
			close(stopped)
		}()
		synctest.Wait()

		select {
		case <-stopped:
		default:
			t.Error("Registration.Stop() blocked, want return before handler release")
		}
		release <- struct{}{}
		synctest.Wait()

		if diff := cmp.Diff([]uint64{saved.Revision}, seen); diff != "" {
			t.Errorf("Registration.BindSnapshotHandler() revisions after unbind (-want +got):\n%s", diff)
		}
	})
}

func TestRegistration_BindSnapshotHandler_UnsafeReplay(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newWireFixture(t, nil)
		cfg := validOpts()
		cfg.AOR.User = sip.MakeUserPasswordInfo("alice", snapSecret)
		reg := newTestReg(t, fx, cfg)
		defer reg.Stop()
		startConfirmedTestBinding(t, fx, reg, cfg.Contact, "120")
		spy := new(snapSpy)
		reg.BindSnapshotHandler(spy)
		synctest.Wait()

		if n := spy.calls.Load(); n != 0 {
			t.Errorf("Registration.BindSnapshotHandler() unsafe replay calls = %d, want 0", n)
		}
	})
}
