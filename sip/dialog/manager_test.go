package dialog_test

import (
	"testing"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
)

func TestDialog_RequiresElement(t *testing.T) {
	t.Parallel()

	invite, _ := newInvite(t)
	res180B := newInviteRes(t, invite, sip.ResponseStatusRinging, "fork-b")
	res200B := newInviteRes(t, invite, sip.ResponseStatusOK, "fork-b")

	// A nil outbound element is rejected before a dialog exists, for
	// both roles and both establishment phases.
	for name, res := range map[string]*sip.Response{"provisional": res180B, "final": res200B} {
		if dlg, err := dialog.NewUAC(nil, invite, res); dlg != nil || !errors.Is(err, dialog.ErrMissingElement) {
			t.Errorf("dialog.NewUAC(nil, %s res) = (%v, %v), want (nil, %v)", name, dlg, err, dialog.ErrMissingElement)
		}
		if dlg, err := dialog.NewUAS(nil, invite, res); dlg != nil || !errors.Is(err, dialog.ErrMissingElement) {
			t.Errorf("dialog.NewUAS(nil, %s res) = (%v, %v), want (nil, %v)", name, dlg, err, dialog.ErrMissingElement)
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
		t.Fatalf("dialog.NewUAC(elm A) error = %v, want nil", err)
	}
	dlgB, err := dialog.NewUAC(elmB, invite, res200B)
	if err != nil {
		t.Fatalf("dialog.NewUAC(elm B) error = %v, want nil", err)
	}

	var mng dialog.Manager
	if err := mng.RegisterDialog(dlgA); err != nil {
		t.Fatalf("mng.RegisterDialog(dlg A) error = %v, want nil", err)
	}
	if got, ok := mng.LookupDialog(dlgA.ID()); !ok || got != dlgA {
		t.Fatalf("mng.LookupDialog() = (%v, %v), want (%v, true)", got, ok, dlgA)
	}

	// A second dialog under the same ID is refused and the original
	// entry is left intact.
	if err := mng.RegisterDialog(dlgB); !errors.Is(err, dialog.ErrDuplicateRegistration) {
		t.Fatalf("mng.RegisterDialog(duplicate ID) error = %v, want %v", err, dialog.ErrDuplicateRegistration)
	}
	if got, ok := mng.LookupDialog(dlgA.ID()); !ok || got != dlgA {
		t.Fatalf("mng.LookupDialog() after duplicate = (%v, %v), want (%v, true)", got, ok, dlgA)
	}

	// A separate manager accepts the same dialog identity.
	var other dialog.Manager
	if err := other.RegisterDialog(dlgB); err != nil {
		t.Fatalf("other.RegisterDialog(dlg B) error = %v, want nil", err)
	}
	if got, ok := other.LookupDialog(dlgB.ID()); !ok || got != dlgB {
		t.Fatalf("other.LookupDialog() = (%v, %v), want (%v, true)", got, ok, dlgB)
	}

	// The same live instance cannot belong to two managers at once: a
	// third manager refuses it while the first registration stands, and
	// after an explicit detach a fresh registration succeeds.
	var lease dialog.Manager
	if err := lease.RegisterDialog(dlgA); !errors.Is(err, dialog.ErrDuplicateRegistration) {
		t.Fatalf("lease.RegisterDialog(owned dlg A) error = %v, want %v", err, dialog.ErrDuplicateRegistration)
	}
	if got, ok := mng.LookupDialog(dlgA.ID()); !ok || got != dlgA {
		t.Fatalf("mng.LookupDialog() after owned re-register = (%v, %v), want (%v, true)", got, ok, dlgA)
	}
	if !mng.UnregisterDialog(dlgA) {
		t.Fatal("mng.UnregisterDialog(dlg A) = false, want true")
	}
	if err := lease.RegisterDialog(dlgA); err != nil {
		t.Fatalf("lease.RegisterDialog(detached dlg A) error = %v, want nil", err)
	}
	if got, ok := lease.LookupDialog(dlgA.ID()); !ok || got != dlgA {
		t.Fatalf("lease.LookupDialog() after re-register = (%v, %v), want (%v, true)", got, ok, dlgA)
	}

	// Nil, uninitialized, and terminated dialogs are refused without an
	// entry.
	if err := mng.RegisterDialog(nil); !errors.Is(err, dialog.ErrInvalidRegistration) {
		t.Errorf("mng.RegisterDialog(nil) error = %v, want %v", err, dialog.ErrInvalidRegistration)
	}
	if err := mng.RegisterDialog(&dialog.Dialog{}); !errors.Is(err, dialog.ErrInvalidRegistration) {
		t.Errorf("mng.RegisterDialog(uninitialized) error = %v, want %v", err, dialog.ErrInvalidRegistration)
	}
	term, err := dialog.NewUAC(elmA, invite, res200C)
	if err != nil {
		t.Fatalf("dialog.NewUAC(fork-c) error = %v, want nil", err)
	}
	if err := term.Terminate(t.Context(), nil); err != nil {
		t.Fatalf("term.Terminate() error = %v, want nil", err)
	}
	if err := mng.RegisterDialog(term); !errors.Is(err, dialog.ErrInvalidRegistration) {
		t.Errorf("mng.RegisterDialog(terminated) error = %v, want %v", err, dialog.ErrInvalidRegistration)
	}
	if got, ok := mng.LookupDialog(term.ID()); ok || got != nil {
		t.Errorf("mng.LookupDialog(terminated ID) = (%v, %v), want (nil, false)", got, ok)
	}
}

func TestManager_StaleRegistration(t *testing.T) {
	t.Parallel()

	elmA, elmB := newElem(t), newElem(t)
	invite, _ := newInvite(t)
	res200B := newInviteRes(t, invite, sip.ResponseStatusOK, "fork-b")

	old, err := dialog.NewUAC(elmA, invite, res200B)
	if err != nil {
		t.Fatalf("dialog.NewUAC(old) error = %v, want nil", err)
	}
	var mng dialog.Manager
	if err := mng.RegisterDialog(old); err != nil {
		t.Fatalf("mng.RegisterDialog(old) error = %v, want nil", err)
	}

	// An explicit detach detaches once; a repeated call on the same
	// object reports nothing detached.
	if !mng.UnregisterDialog(old) {
		t.Fatal("mng.UnregisterDialog(old) = false, want true")
	}
	if mng.UnregisterDialog(old) {
		t.Fatal("mng.UnregisterDialog(old) again = true, want false")
	}
	if got, ok := mng.LookupDialog(old.ID()); ok || got != nil {
		t.Fatalf("mng.LookupDialog() after detach = (%v, %v), want (nil, false)", got, ok)
	}

	// A distinct replacement under the same ID cannot be detached by
	// the old object, and detaching never terminates either dialog.
	repl, err := dialog.NewUAC(elmB, invite, res200B)
	if err != nil {
		t.Fatalf("dialog.NewUAC(replacement) error = %v, want nil", err)
	}
	if err := mng.RegisterDialog(repl); err != nil {
		t.Fatalf("mng.RegisterDialog(replacement) error = %v, want nil", err)
	}
	if mng.UnregisterDialog(old) {
		t.Fatal("mng.UnregisterDialog(stale old) = true, want false")
	}
	if got, ok := mng.LookupDialog(repl.ID()); !ok || got != repl {
		t.Fatalf("mng.LookupDialog() after stale detach = (%v, %v), want (%v, true)", got, ok, repl)
	}
	for name, dlg := range map[string]*dialog.Dialog{"old": old, "replacement": repl} {
		if got := dlg.Snapshot().State; got != dialog.StateConfirmed {
			t.Errorf("%s.Snapshot().State after detach = %v, want %v (detach never terminates)", name, got, dialog.StateConfirmed)
		}
	}

	// Explicit detach and re-registration of the same live pointer
	// restores its route; the dialog itself is untouched.
	before := repl.Snapshot()
	if !mng.UnregisterDialog(repl) {
		t.Fatal("mng.UnregisterDialog(replacement) = false, want true")
	}
	if err := mng.RegisterDialog(repl); err != nil {
		t.Fatalf("mng.RegisterDialog(replacement) re-register error = %v, want nil", err)
	}
	if got, ok := mng.LookupDialog(repl.ID()); !ok || got != repl {
		t.Fatalf("mng.LookupDialog() after re-register = (%v, %v), want (%v, true)", got, ok, repl)
	}
	assertSameSnap(t, before, repl.Snapshot())

	if mng.UnregisterDialog(nil) {
		t.Error("mng.UnregisterDialog(nil) = true, want false")
	}
}
