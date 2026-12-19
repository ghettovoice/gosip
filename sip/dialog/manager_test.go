package dialog_test

import (
	"context"
	"iter"
	"testing"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
)

// attemptProducerStub is a test-only [dialog.RequestAttemptProducer]:
// constructor-bound dialogs must store it without ever invoking it
// outside a managed send, so any invocation fails the test.
type attemptProducerStub struct {
	t testing.TB
}

func (p *attemptProducerStub) ProduceRequestAttempts(context.Context, *sip.RequestEnvelope, ...sip.LookupMessageAddrsOptions) (iter.Seq[*sip.RequestAttempt], error) {
	p.t.Error("attemptProducerStub.ProduceRequestAttempts() invoked, want never")
	return nil, errors.Error("test stub must not produce attempts")
}

func TestDialog_ConstructorAttemptProducer(t *testing.T) {
	t.Parallel()

	invite, _ := newInvite(t)
	res200B := newInviteRes(t, invite, sip.ResponseStatusOK, "fork-b")

	// Both constructors accept any request attempt producer; the same
	// stub instance serves both roles and is never invoked.
	stub := &attemptProducerStub{t: t}
	for _, tt := range []struct {
		name     string
		new      func() (*dialog.Dialog, error)
		wantRole dialog.Role
	}{
		{"UAC", func() (*dialog.Dialog, error) { return dialog.NewUAC(stub, invite, res200B) }, dialog.RoleUAC},
		{"UAS", func() (*dialog.Dialog, error) { return dialog.NewUAS(stub, invite, res200B) }, dialog.RoleUAS},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dlg, err := tt.new()
			if err != nil {
				t.Fatalf("dialog constructor error = %v, want nil", err)
			}
			if dlg == nil {
				t.Fatal("dialog constructor returned nil dialog, want non-nil")
			}
			snap := dlg.Snapshot()
			if snap.Role != tt.wantRole || snap.State != dialog.StateConfirmed {
				t.Errorf("(Dialog.Snapshot().Role, Dialog.Snapshot().State) = (%v, %v), want (%v, %v)",
					snap.Role, snap.State, tt.wantRole, dialog.StateConfirmed)
			}
		})
	}
}

func TestDialog_RequiresAttemptProducer(t *testing.T) {
	t.Parallel()

	invite, _ := newInvite(t)
	res180B := newInviteRes(t, invite, sip.ResponseStatusRinging, "fork-b")
	res200B := newInviteRes(t, invite, sip.ResponseStatusOK, "fork-b")

	// A missing request attempt producer — untyped nil or an interface
	// carrying a typed-nil provider — is rejected before a dialog
	// exists, for both roles and both establishment phases, with an
	// unclassified error: a nil producer is a caller wiring error, not
	// a dialog failure.
	producers := map[string]dialog.RequestAttemptProducer{
		"nil":       nil,
		"typed nil": (*attemptProducerStub)(nil),
	}
	for pname, producer := range producers {
		for name, res := range map[string]*sip.Response{"provisional": res180B, "final": res200B} {
			for cname, constructor := range map[string]func() (*dialog.Dialog, error){
				"NewUAC": func() (*dialog.Dialog, error) { return dialog.NewUAC(producer, invite, res) },
				"NewUAS": func() (*dialog.Dialog, error) { return dialog.NewUAS(producer, invite, res) },
			} {
				dlg, err := constructor()
				if dlg != nil {
					t.Errorf("dialog.%s(%s producer, %s res) dlg = %v, want nil", cname, pname, name, dlg)
				}
				if err == nil {
					t.Errorf("dialog.%s(%s producer, %s res) error = nil, want non-nil", cname, pname, name)
				}
				if dialog.IsError(err) {
					t.Errorf("dialog.%s(%s producer, %s res) error = %v, want unclassified error", cname, pname, name, err)
				}
				if errors.Is(err, sip.ErrClassElement) {
					t.Errorf("dialog.%s error = %v, want no element error class", cname, err)
				}
			}
		}
	}
}

func TestManager_Registration(t *testing.T) {
	t.Parallel()

	elmA, elmB := newElem(t), newElem(t)
	invite, _ := newInvite(t)
	res200B := newInviteRes(t, invite, sip.ResponseStatusOK, "fork-b")
	res200C := newInviteRes(t, invite, sip.ResponseStatusOK, "fork-c")

	// Two distinct dialogs built from the same establishing exchange on
	// different outbound elements share one dialog identity.
	dlgA, err := dialog.NewUAC(elmA, invite, res200B)
	if err != nil {
		t.Fatalf("NewUAC(elm A) error = %v, want nil", err)
	}
	dlgB, err := dialog.NewUAC(elmB, invite, res200B)
	if err != nil {
		t.Fatalf("NewUAC(elm B) error = %v, want nil", err)
	}

	var mng dialog.Manager
	if err := mng.RegisterDialog(dlgA); err != nil {
		t.Fatalf("Manager.RegisterDialog(dlg A) error = %v, want nil", err)
	}
	if got, ok := mng.LookupDialog(dlgA.ID()); !ok || got != dlgA {
		t.Fatalf("Manager.LookupDialog() = (%v, %v), want (%v, true)", got, ok, dlgA)
	}

	// A second dialog under the same ID is refused and the original
	// entry is left intact.
	if err := mng.RegisterDialog(dlgB); !errors.Is(err, dialog.ErrDuplicateRegistration) {
		t.Fatalf("Manager.RegisterDialog(duplicate ID) error = %v, want %v", err, dialog.ErrDuplicateRegistration)
	}
	if got, ok := mng.LookupDialog(dlgA.ID()); !ok || got != dlgA {
		t.Fatalf("Manager.LookupDialog() after duplicate = (%v, %v), want (%v, true)", got, ok, dlgA)
	}

	// A separate manager accepts the same dialog identity.
	var other dialog.Manager
	if err := other.RegisterDialog(dlgB); err != nil {
		t.Fatalf("Manager.RegisterDialog(dlg B) on other error = %v, want nil", err)
	}
	if got, ok := other.LookupDialog(dlgB.ID()); !ok || got != dlgB {
		t.Fatalf("Manager.LookupDialog() on other = (%v, %v), want (%v, true)", got, ok, dlgB)
	}

	// The same live instance cannot belong to two managers at once: a
	// third manager refuses it while the first registration stands, and
	// after an explicit detach a fresh registration succeeds.
	var lease dialog.Manager
	if err := lease.RegisterDialog(dlgA); !errors.Is(err, dialog.ErrDuplicateRegistration) {
		t.Fatalf("Manager.RegisterDialog(owned dlg A) on lease error = %v, want %v", err, dialog.ErrDuplicateRegistration)
	}
	if got, ok := mng.LookupDialog(dlgA.ID()); !ok || got != dlgA {
		t.Fatalf("Manager.LookupDialog() after owned re-register = (%v, %v), want (%v, true)", got, ok, dlgA)
	}
	if !mng.UnregisterDialog(dlgA) {
		t.Fatal("Manager.UnregisterDialog(dlg A) = false, want true")
	}
	if err := lease.RegisterDialog(dlgA); err != nil {
		t.Fatalf("Manager.RegisterDialog(detached dlg A) on lease error = %v, want nil", err)
	}
	if got, ok := lease.LookupDialog(dlgA.ID()); !ok || got != dlgA {
		t.Fatalf("Manager.LookupDialog() on lease after re-register = (%v, %v), want (%v, true)", got, ok, dlgA)
	}

	// Nil, uninitialized, and terminated dialogs are refused without an
	// entry.
	if err := mng.RegisterDialog(nil); !errors.Is(err, dialog.ErrInvalidRegistration) {
		t.Errorf("Manager.RegisterDialog(nil) error = %v, want %v", err, dialog.ErrInvalidRegistration)
	}
	if err := mng.RegisterDialog(&dialog.Dialog{}); !errors.Is(err, dialog.ErrInvalidRegistration) {
		t.Errorf("Manager.RegisterDialog(uninitialized) error = %v, want %v", err, dialog.ErrInvalidRegistration)
	}
	term, err := dialog.NewUAC(elmA, invite, res200C)
	if err != nil {
		t.Fatalf("NewUAC(fork-c) error = %v, want nil", err)
	}
	if err := term.Terminate(t.Context(), nil); err != nil {
		t.Fatalf("Dialog.Terminate() on term error = %v, want nil", err)
	}
	if err := mng.RegisterDialog(term); !errors.Is(err, dialog.ErrInvalidRegistration) {
		t.Errorf("Manager.RegisterDialog(terminated) error = %v, want %v", err, dialog.ErrInvalidRegistration)
	}
	if got, ok := mng.LookupDialog(term.ID()); ok || got != nil {
		t.Errorf("Manager.LookupDialog(terminated ID) = (%v, %v), want (nil, false)", got, ok)
	}
}

func TestManager_StaleRegistration(t *testing.T) {
	t.Parallel()

	elmA, elmB := newElem(t), newElem(t)
	invite, _ := newInvite(t)
	res200B := newInviteRes(t, invite, sip.ResponseStatusOK, "fork-b")

	old, err := dialog.NewUAC(elmA, invite, res200B)
	if err != nil {
		t.Fatalf("NewUAC(old) error = %v, want nil", err)
	}
	var mng dialog.Manager
	if err := mng.RegisterDialog(old); err != nil {
		t.Fatalf("Manager.RegisterDialog(old) error = %v, want nil", err)
	}

	// An explicit detach detaches once; a repeated call on the same
	// object reports nothing detached.
	if !mng.UnregisterDialog(old) {
		t.Fatal("Manager.UnregisterDialog(old) = false, want true")
	}
	if mng.UnregisterDialog(old) {
		t.Fatal("Manager.UnregisterDialog(old) again = true, want false")
	}
	if got, ok := mng.LookupDialog(old.ID()); ok || got != nil {
		t.Fatalf("Manager.LookupDialog() after detach = (%v, %v), want (nil, false)", got, ok)
	}

	// A distinct replacement under the same ID cannot be detached by
	// the old object, and detaching never terminates either dialog.
	repl, err := dialog.NewUAC(elmB, invite, res200B)
	if err != nil {
		t.Fatalf("NewUAC(replacement) error = %v, want nil", err)
	}
	if err := mng.RegisterDialog(repl); err != nil {
		t.Fatalf("Manager.RegisterDialog(replacement) error = %v, want nil", err)
	}
	if mng.UnregisterDialog(old) {
		t.Fatal("Manager.UnregisterDialog(stale old) = true, want false")
	}
	if got, ok := mng.LookupDialog(repl.ID()); !ok || got != repl {
		t.Fatalf("Manager.LookupDialog() after stale detach = (%v, %v), want (%v, true)", got, ok, repl)
	}
	for name, dlg := range map[string]*dialog.Dialog{"old": old, "replacement": repl} {
		if got := dlg.Snapshot().State; got != dialog.StateConfirmed {
			t.Errorf("%s Dialog.Snapshot().State after detach = %v, want %v (detach never terminates)", name, got, dialog.StateConfirmed)
		}
	}

	// Explicit detach and re-registration of the same live pointer
	// restores its route; the dialog itself is untouched.
	before := repl.Snapshot()
	if !mng.UnregisterDialog(repl) {
		t.Fatal("Manager.UnregisterDialog(replacement) = false, want true")
	}
	if err := mng.RegisterDialog(repl); err != nil {
		t.Fatalf("Manager.RegisterDialog(replacement) re-register error = %v, want nil", err)
	}
	if got, ok := mng.LookupDialog(repl.ID()); !ok || got != repl {
		t.Fatalf("Manager.LookupDialog() after re-register = (%v, %v), want (%v, true)", got, ok, repl)
	}
	assertSameSnap(t, before, repl.Snapshot())

	if mng.UnregisterDialog(nil) {
		t.Error("Manager.UnregisterDialog(nil) = true, want false")
	}
}
