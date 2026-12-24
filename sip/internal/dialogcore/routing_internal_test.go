package dialogcore

import (
	"context"
	"testing"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/uri"
)

// newReInviteUAC builds a confirmed, registered caller-side dialog for
// target refresh tests. The zero element never routes traffic, so no
// sockets are involved.
func newReInviteUAC(tb testing.TB) *Dialog {
	tb.Helper()

	callerURI := &sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("alice.example.test")}
	calleeURI := &sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("example.test")}
	peerURI := &sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("bob.example.test")}
	inv, err := sip.NewRequest(sip.RequestMethodInvite, calleeURI, callerURI, calleeURI, sip.RequestOptions{
		CallID:   "reinvite@example.test",
		LocalTag: "alice",
		SeqNum:   1,
	})
	if err != nil {
		tb.Fatalf("sip.NewRequest() error = %v, want nil", err)
	}
	inv.Headers.Set(header.Contact{{URI: callerURI}})

	res, err := inv.NewResponse(sip.ResponseStatusOK, sip.ResponseOptions{
		LocalTag: "bob",
		Headers:  make(sip.Headers).Set(header.Contact{{URI: peerURI}}),
	})
	if err != nil {
		tb.Fatalf("sip.Request.NewResponse() error = %v, want nil", err)
	}

	dlg, err := NewUAC(&sip.Element{}, inv, res)
	if err != nil {
		tb.Fatalf("NewUAC() error = %v, want nil", err)
	}
	owner := new(struct{})
	if !AcquireRegistration(dlg, owner, 1, nil) {
		tb.Fatal("AcquireRegistration() = false, want true")
	}
	if !ActivateRegistration(dlg, owner, 1) {
		tb.Fatal("ActivateRegistration() = false, want true")
	}
	return dlg
}

func newReInviteTarget() *sip.URI {
	return &sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostPortAddr("new.example.test", 5070)}
}

func testTargetRev(t *testing.T) {
	t.Helper()

	dlg := newReInviteUAC(t)
	MarkUACAckSent(dlg)
	target := newReInviteTarget()
	if changed, err := SendReInviteSuccess(t.Context(), dlg, target, nil); err != nil || !changed {
		t.Fatalf("SendReInviteSuccess() = (%t, %v), want (true, nil)", changed, err)
	}
	second := snapAtRev(t, dlg, 2)
	if got := second.RemoteTarget.String(); got != target.String() {
		t.Fatalf("Dialog.Snapshot() target = %s, want %s", got, target)
	}
	for _, same := range []*sip.URI{nil, newReInviteTarget()} {
		if changed, err := RefreshReInviteTarget(t.Context(), dlg, same); err != nil || changed {
			t.Fatalf("RefreshReInviteTarget() = (%t, %v), want (false, nil)", changed, err)
		}
		snapAtRev(t, dlg, 2)
	}
	release := BeginExchange(dlg)
	for _, next := range []*sip.URI{{Addr: sip.MakeHostAddr("temporary.example.test")}, target} {
		if changed, err := RefreshReInviteTarget(t.Context(), dlg, next); err != nil || !changed {
			t.Fatalf("RefreshReInviteTarget() = (%t, %v), want (true, nil)", changed, err)
		}
	}
	release()
	snapAtRev(t, dlg, 2)
}

func TestReInviteTarget_Commit(t *testing.T) {
	t.Parallel()

	sendErr := errors.New("send failed")
	okSend := func(*Dialog, context.CancelFunc) error { return nil }
	tests := []struct {
		name        string
		target      func() *sip.URI // nil means a nil target refresh
		send        func(dlg *Dialog, cancel context.CancelFunc) error
		wantChanged bool
		wantErr     error
	}{
		{
			"failed send cannot write", newReInviteTarget,
			func(*Dialog, context.CancelFunc) error { return sendErr }, false, sendErr,
		},
		{
			"teardown during send blocks the commit", newReInviteTarget,
			func(dlg *Dialog, _ context.CancelFunc) error {
				Finish(dlg, TerminationReasonRemoteBye, nil, nil)
				return nil
			}, false, ErrTerminated,
		},
		{
			"cancellation after successful send still commits", newReInviteTarget,
			func(_ *Dialog, cancel context.CancelFunc) error { cancel(); return nil }, true, nil,
		},
		{"nil target still sends and leaves the target unchanged", nil, okSend, false, nil},
		{"successful send commits the new target", newReInviteTarget, okSend, true, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dlg := newReInviteUAC(t)
			before := dlg.RemoteTarget().String()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			var target *sip.URI
			if tt.target != nil {
				target = tt.target()
			}
			wantTarget := before
			if tt.wantChanged {
				wantTarget = target.String()
			}

			sent := false
			var duringSend string
			changed, err := SendReInviteSuccess(ctx, dlg, target, func(context.Context) error {
				sent = true
				duringSend = dlg.RemoteTarget().String()
				return tt.send(dlg, cancel)
			})
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("SendReInviteSuccess() error = %v, want %v", err, tt.wantErr)
			}
			if changed != tt.wantChanged {
				t.Errorf("SendReInviteSuccess() changed = %v, want %v", changed, tt.wantChanged)
			}
			if !sent {
				t.Error("send callback not invoked, want invoked exactly once")
			}
			if duringSend != before {
				t.Errorf("remote target during send = %q, want pre-commit %q", duringSend, before)
			}
			if got := dlg.RemoteTarget().String(); got != wantTarget {
				t.Errorf("remote target after call = %q, want %q", got, wantTarget)
			}
		})
	}

	t.Run("failed send releases the gate", func(t *testing.T) {
		t.Parallel()

		dlg := newReInviteUAC(t)
		if _, err := SendReInviteSuccess(t.Context(), dlg, newReInviteTarget(), func(context.Context) error {
			return errors.New("send failed")
		}); err == nil {
			t.Fatal("SendReInviteSuccess() error = nil, want send error")
		}
		// A following refresh must be admitted: the gate was released.
		changed, err := SendReInviteSuccess(t.Context(), dlg, newReInviteTarget(), nil)
		if err != nil {
			t.Fatalf("SendReInviteSuccess() after failure error = %v, want nil", err)
		}
		if !changed {
			t.Error("SendReInviteSuccess() after failure changed = false, want true")
		}
	})

	t.Run("extension param refresh republishes the exact contact", func(t *testing.T) {
		t.Parallel()

		dlg := newReInviteUAC(t)
		base := dlg.RemoteTarget()

		// A URI differing only by a non-special extension param compares
		// equal under URI rules but must still refresh the stored exact
		// Contact and report the change.
		target, _ := base.Clone().(*sip.URI)
		target.Params = make(header.Values).Set("x-ext", "1")
		if !base.Equal(target) {
			t.Fatal("fixture premise: extension-param URI compares unequal, want equal")
		}

		changed, err := SendReInviteSuccess(t.Context(), dlg, target, nil)
		if err != nil {
			t.Fatalf("SendReInviteSuccess() error = %v, want nil", err)
		}
		if !changed {
			t.Error("SendReInviteSuccess() changed = false, want true for a new extension param")
		}
		if got, _ := dlg.RemoteTarget().Params.First("x-ext"); got != "1" {
			t.Errorf("stored target param x-ext = %q, want %q", got, "1")
		}

		changed, err = SendReInviteSuccess(t.Context(), dlg, target, nil)
		if err != nil {
			t.Fatalf("SendReInviteSuccess() repeat error = %v, want nil", err)
		}
		if changed {
			t.Error("SendReInviteSuccess() repeat changed = true, want false")
		}
	})
}

func TestReInviteTarget_PeerContact(t *testing.T) {
	t.Parallel()

	validContact := header.Contact{
		{URI: &sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("alice.example.test")}},
	}
	tests := []struct {
		name        string
		hdr         sip.Header // nil means no Contact header at all
		wantErr     bool
		wantSecured bool
		checkDetach bool // mutate the message contact and recheck the extraction
	}{
		{"absent contact is no refresh", nil, false, false, false},
		{"valid SIP contact", validContact, false, false, true},
		{"valid SIPS contact", header.Contact{
			{URI: &sip.URI{Secured: true, User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("alice.example.test")}},
		}, false, true, false},
		{"wildcard contact", header.Contact{}, true, false, false},
		{"duplicate contact URIs", header.Contact{
			{URI: &sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("alice.example.test")}},
			{URI: &sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("bob.example.test")}},
		}, true, false, false},
		{"wrong-typed contact", &header.Any{Name: "Contact", Value: "sip:alice@alice.example.test"}, true, false, false},
		{"non-SIP contact URI", header.Contact{{URI: &uri.Tel{Number: "+123456"}}}, true, false, false},
		{"nil SIP contact URI", header.Contact{{URI: (*sip.URI)(nil)}}, true, false, false},
		{"invalid SIP contact URI", header.Contact{{URI: &sip.URI{}}}, true, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			hdrs := make(sip.Headers)
			if tt.hdr != nil {
				hdrs.Set(tt.hdr.Clone())
			}
			target, err := PeerContact(hdrs)
			if tt.wantErr {
				if !errors.Is(err, ErrInvalidMessage) {
					t.Fatalf("PeerContact() error = %v, want %v", err, ErrInvalidMessage)
				}
				return
			}
			if err != nil {
				t.Fatalf("PeerContact() error = %v, want nil", err)
			}
			if tt.hdr == nil {
				if target != nil {
					t.Errorf("PeerContact() = %v, want nil", target)
				}
				return
			}
			if target == nil {
				t.Fatal("PeerContact() = nil, want contact URI")
			}
			if got := target.Addr.Host(); got != "alice.example.test" {
				t.Errorf("target host = %q, want %q", got, "alice.example.test")
			}
			if target.Secured != tt.wantSecured {
				t.Errorf("target secured = %v, want %v", target.Secured, tt.wantSecured)
			}

			if !tt.checkDetach {
				return
			}
			for c := range hdrs.Contacts() {
				if u, ok := c.URI.(*sip.URI); ok {
					u.Addr = sip.MakeHostAddr("evil.example.test")
				}
			}
			if got := target.Addr.Host(); got != "alice.example.test" {
				t.Errorf("target host after contact mutation = %q, want %q", got, "alice.example.test")
			}
		})
	}
}
