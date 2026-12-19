package dialog

import (
	"context"
	"testing"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

// newTestUAC builds a confirmed caller-side dialog from a minimal
// constructed tagged INVITE and 200, bound to a zero element:
// registration and drain paths never route traffic through it, so no
// sockets are involved.
func newTestUAC(tb testing.TB) *Dialog {
	tb.Helper()

	callerURI := &sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("alice.example.test")}
	calleeURI := &sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("example.test")}
	inv, err := sip.NewRequest(sip.RequestMethodInvite, calleeURI, callerURI, calleeURI, sip.RequestOptions{
		CallID:   "drain@example.test",
		LocalTag: "alice",
		SeqNum:   1,
	})
	if err != nil {
		tb.Fatalf("sip.NewRequest() error = %v, want nil", err)
	}
	inv.Headers.Set(header.Contact{{URI: callerURI}})

	res, err := inv.NewResponse(sip.ResponseStatusOK, sip.ResponseOptions{
		LocalTag: "bob",
		Headers:  make(sip.Headers).Set(header.Contact{{URI: calleeURI}}),
	})
	if err != nil {
		tb.Fatalf("sip.Request.NewResponse() error = %v, want nil", err)
	}

	dlg, err := NewUAC(&sip.Element{}, inv, res)
	if err != nil {
		tb.Fatalf("NewUAC() error = %v, want nil", err)
	}
	return dlg
}

// TestManager_DrainSkipsDetachedRegistration pins that a delayed drain
// acts only on the registration it observed: an entry detached between
// the snapshot and the worker start is neither terminated nor waited on.
func TestManager_DrainSkipsDetachedRegistration(t *testing.T) {
	t.Parallel()

	var old Manager
	dlg := newTestUAC(t)
	if err := old.RegisterDialog(dlg); err != nil {
		t.Fatalf("Manager.RegisterDialog() error = %v, want nil", err)
	}
	entry := old.regs[dlg.ID()]
	if !old.UnregisterDialog(dlg) {
		t.Fatal("Manager.UnregisterDialog() = false, want true")
	}

	old.drained = make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	t.Cleanup(cancel)
	old.drain(ctx, []regEntry{entry})

	if got := dlg.Snapshot().State; got != StateConfirmed {
		t.Fatalf("Dialog.Snapshot().State = %v, want %v (a detached entry must not be finished)", got, StateConfirmed)
	}
	select {
	case <-dlg.Done():
		t.Fatal("Dialog.Done() closed, want open for a detached entry")
	default:
	}
}

// TestManager_ShutdownAlreadyCanceled pins that a drain started on an
// already canceled caller context still settles its dialogs: the first
// caller reports its own context error while the drain force-finishes,
// so the next caller observes committed terminations and empty routes.
func TestManager_ShutdownAlreadyCanceled(t *testing.T) {
	t.Parallel()

	var mng Manager
	dlg := newTestUAC(t)
	if err := mng.RegisterDialog(dlg); err != nil {
		t.Fatalf("Manager.RegisterDialog() error = %v, want nil", err)
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := mng.Shutdown(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Manager.Shutdown(canceled ctx) error = %v, want %v", err, context.Canceled)
	}

	live, cancelLive := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancelLive)
	if err := mng.Shutdown(live); err != nil {
		t.Fatalf("Manager.Shutdown(live ctx) error = %v, want nil", err)
	}

	select {
	case <-dlg.Done():
	default:
		t.Fatal("Dialog.Done() open after the drain settled, want closed")
	}
	if _, ok := mng.LookupDialog(dlg.ID()); ok {
		t.Fatal("Manager.LookupDialog() hit after the drain settled, want miss")
	}
}
