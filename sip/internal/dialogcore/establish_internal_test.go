package dialogcore

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

// newStagedUAS builds a minimal early UAS dialog for staging tests: the
// lifecycle channels and the send gate exist so promotion, delivery, and
// the terminal commit behave like a constructor-built dialog.
func newStagedUAS() *Dialog {
	uri := &sip.URI{Addr: sip.MakeHostAddr("example.test")}
	return &Dialog{
		id:       ID{CallID: "staged@example.test", LocalTag: "l1", RemoteTag: "r1"},
		role:     RoleUAS,
		loc:      header.NameAddr{URI: uri},
		rmt:      header.NameAddr{URI: uri},
		trgt:     uri,
		cseqNum:  1,
		state:    StateEarly,
		rmtCSeq:  1,
		done:     make(chan struct{}),
		ackedCh:  make(chan struct{}),
		gateCh:   make(chan struct{}),
		sendGate: make(chan struct{}, 1),
	}
}

func TestDialog_LogValueRedactsPassword(t *testing.T) {
	t.Parallel()

	d := newStagedUAS()
	d.loc.URI = &sip.URI{User: sip.MakeUserPasswordInfo("alice", "local-secret"), Addr: sip.MakeHostAddr("example.test")}
	d.rmt.URI = &sip.URI{User: sip.MakeUserPasswordInfo("bob", "remote-secret"), Addr: sip.MakeHostAddr("example.test")}

	var sink bytes.Buffer
	slog.New(slog.NewJSONHandler(&sink, nil)).InfoContext(t.Context(), "dialog", slog.Any("dialog", d))
	got := sink.String()
	for _, want := range []string{"sip:alice:***@example.test", "sip:bob:***@example.test"} {
		if !strings.Contains(got, want) {
			t.Errorf("dialog log missing masked URI %s", want)
		}
	}
	for _, secret := range []string{"local-secret", "remote-secret"} {
		if strings.Contains(got, secret) {
			t.Errorf("dialog log contains password %s", secret)
		}
	}
}

// TestConfirmUAS_PromotesEarly pins the promotion contract: the callback
// runs outside the dialog lock on the confirmed snapshot, notifications
// committed during the staged scope stay buffered even across a nested
// setup scope, and the successful release drains them in commit order.
func TestConfirmUAS_PromotesEarly(t *testing.T) {
	t.Parallel()

	uas := newStagedUAS()
	confirmed := make(chan Snapshot, 1)
	acked := make(chan *sip.RequestEnvelope, 1)
	uas.BindEventHandler(EventHandlerFunc(func(ev Event) {
		switch ev := ev.(type) {
		case ConfirmedEvent:
			confirmed <- ev.Snapshot
		case AcknowledgedEvent:
			acked <- ev.Ack
		}
	}))

	var sawState State
	err := ConfirmUAS(
		&sip.Request{Method: sip.RequestMethodInvite},
		&sip.Response{Status: sip.ResponseStatusOK},
		uas,
		func(got *Dialog) error {
			if got != uas {
				t.Errorf("exposeAndSend dialog = %v, want the early dialog", got)
			}
			uas.mu.Lock()
			sawState = uas.state
			// A matching ACK recorded while the send is in flight is
			// committed but its delivery stays inside the hold.
			uas.recordAckLocked(sip.NewRequestEnvelope(&sip.Request{
				Method:  sip.RequestMethodAck,
				Headers: make(sip.Headers),
			}))
			uas.mu.Unlock()

			// A nested setup scope must not release the outer hold's queue.
			if err := WithBranchSetup(uas, func() error { return nil }); err != nil {
				t.Errorf("WithBranchSetup() error = %v, want nil", err)
			}
			select {
			case v := <-confirmed:
				t.Errorf("confirmed delivery %v during staged scope, want buffered", v)
			default:
			}
			return nil
		},
	)
	if err != nil {
		t.Fatalf("ConfirmUAS() error = %v, want nil", err)
	}
	if sawState != StateConfirmed {
		t.Fatalf("dialog state inside exposeAndSend = %v, want %v", sawState, StateConfirmed)
	}
	if v := uas.Snapshot(); v.State != StateConfirmed {
		t.Fatalf("uas Dialog.Snapshot().State = %v, want %v", v.State, StateConfirmed)
	}
	if v := testutil.WaitResult(t, confirmed, "confirmed delivery"); v.State != StateConfirmed {
		t.Fatalf("confirmed delivery state = %v, want %v", v.State, StateConfirmed)
	}
	testutil.WaitResult(t, acked, "acknowledged delivery")
}

// TestConfirmUAS_FailureDiscards pins the rollback: a failed expose-and-send
// discards the staged confirmation and acknowledgment notifications and
// commits the terminal result locally, never a graceful close.
func TestConfirmUAS_FailureDiscards(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		uas := newStagedUAS()
		var events []Event
		uas.BindEventHandler(EventHandlerFunc(func(ev Event) { events = append(events, ev) }))

		sendErr := errors.New("send failed")
		err := ConfirmUAS(
			&sip.Request{Method: sip.RequestMethodInvite},
			&sip.Response{Status: sip.ResponseStatusOK},
			uas,
			func(*Dialog) error {
				uas.mu.Lock()
				uas.recordAckLocked(sip.NewRequestEnvelope(&sip.Request{
					Method:  sip.RequestMethodAck,
					Headers: make(sip.Headers),
				}))
				uas.mu.Unlock()
				return sendErr
			},
		)
		if !errors.Is(err, sendErr) {
			t.Fatalf("ConfirmUAS() error = %v, want %v", err, sendErr)
		}
		testutil.WaitClosed(t, uas.Done(), "uas.Done()")
		term, ok := TerminalResult(uas)
		if !ok {
			t.Fatal("TerminalResult() = not committed, want committed")
		}
		if term.Reason != TerminationReasonExplicit {
			t.Fatalf("termination reason = %v, want %v", term.Reason, TerminationReasonExplicit)
		}
		if !errors.Is(term.Error, sendErr) {
			t.Fatalf("termination outcome = %v, want %v", term.Error, sendErr)
		}

		synctest.Wait()
		checkOnlyTerminalEvt(t, events, sendErr)

		events = nil
		uas.BindEventHandler(EventHandlerFunc(func(ev Event) { events = append(events, ev) }))
		synctest.Wait()
		checkOnlyTerminalEvt(t, events, sendErr)
	})
}

func checkOnlyTerminalEvt(t *testing.T, events []Event, wantErr error) {
	t.Helper()

	if len(events) != 1 {
		t.Fatalf("events = %v, want exactly one terminal event", events)
	}
	ev, ok := events[0].(TerminatedEvent)
	if !ok {
		t.Fatalf("event = %#v, want TerminatedEvent", events[0])
	}
	if !errors.Is(ev.Termination.Error, wantErr) {
		t.Fatalf("termination outcome = %v, want %v", ev.Termination.Error, wantErr)
	}
}

// TestConfirmUAS_FailurePreservesTermination pins that a terminal result
// committed inside exposeAndSend survives the failed scope's discard:
// the queued termination delivery must still reach subscribers bound
// before the commit.
func TestConfirmUAS_FailurePreservesTermination(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dlg := newStagedUAS()
		termCh := make(chan Termination, 1)
		dlg.BindEventHandler(EventHandlerFunc(func(ev Event) {
			if ev, ok := ev.(TerminatedEvent); ok {
				termCh <- ev.Termination
			}
		}))

		sendErr := errors.New("send failed")
		err := ConfirmUAS(
			&sip.Request{Method: sip.RequestMethodInvite},
			&sip.Response{Status: sip.ResponseStatusOK},
			dlg,
			func(*Dialog) error {
				Finish(dlg, TerminationReasonManagerClosed, nil, nil)
				return sendErr
			},
		)
		if !errors.Is(err, sendErr) {
			t.Fatalf("ConfirmUAS() error = %v, want %v", err, sendErr)
		}

		synctest.Wait()
		select {
		case term := <-termCh:
			if term.Reason != TerminationReasonManagerClosed {
				t.Fatalf("termination reason = %v, want %v", term.Reason, TerminationReasonManagerClosed)
			}
		default:
			t.Fatal("existing subscriber did not receive committed termination")
		}
	})
}

// TestConfirmUAS_DetachesConfirmationDeliveries pins that each confirmed
// observer receives its own detached snapshot: a mutation inside one
// delivery must not leak into the snapshot replayed to a later bind.
func TestConfirmUAS_DetachesConfirmationDeliveries(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dlg := newStagedUAS()
		dlg.BindEventHandler(EventHandlerFunc(func(ev Event) {
			if ev, ok := ev.(ConfirmedEvent); ok {
				ev.Snapshot.RemoteTarget.Addr = sip.MakeHostAddr("changed.test")
			}
		}))

		if err := ConfirmUAS(
			&sip.Request{Method: sip.RequestMethodInvite},
			&sip.Response{Status: sip.ResponseStatusOK},
			dlg,
			func(*Dialog) error { return nil },
		); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()

		got := make(chan Snapshot, 1)
		dlg.BindEventHandler(EventHandlerFunc(func(ev Event) {
			if ev, ok := ev.(ConfirmedEvent); ok {
				got <- ev.Snapshot
			}
		}))
		synctest.Wait()
		select {
		case snap := <-got:
			if host := snap.RemoteTarget.Addr; host.String() != "example.test" {
				t.Fatalf("replayed target = %v, want example.test", host)
			}
		default:
			t.Fatal("late subscriber did not receive confirmation")
		}
	})
}

// TestConfirmUAS_FailureDiscardsQueuedReplay pins that a failed
// acceptance also drops confirmation replays queued before the scope's
// own hold: a post-commit bind during an outer setup scope must not be
// notified of a confirmation whose send never committed.
func TestConfirmUAS_FailureDiscardsQueuedReplay(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		dlg := newStagedUAS()
		invite := &sip.Request{Method: sip.RequestMethodInvite}
		res := &sip.Response{Status: sip.ResponseStatusOK}
		sendErr := errors.New("send failed")
		confirmed := make(chan Snapshot, 1)

		err := WithBranchSetup(dlg, func() error {
			// Queue a confirmation replay before the inner hold starts.
			dlg.mu.Lock()
			dlg.confirmLocked()
			dlg.mu.Unlock()
			dlg.BindEventHandler(EventHandlerFunc(func(ev Event) {
				if ev, ok := ev.(ConfirmedEvent); ok {
					confirmed <- ev.Snapshot
				}
			}))

			if err := ConfirmUAS(invite, res, dlg, func(*Dialog) error { return sendErr }); !errors.Is(err, sendErr) {
				t.Errorf("ConfirmUAS() error = %v, want %v", err, sendErr)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}

		synctest.Wait()
		select {
		case <-confirmed:
			t.Fatal("confirmation replayed after failed send")
		default:
		}
	})
}

// TestConfirmUAS_FailurePrefersSendError pins that Timer L evidence
// recorded inside exposeAndSend does not mask the send error that
// aborted the acceptance: the committed termination keeps the explicit
// reason and the send error as cause and outcome.
func TestConfirmUAS_FailurePrefersSendError(t *testing.T) {
	t.Parallel()

	dlg := newStagedUAS()
	sendErr := errors.New("send failed")
	err := ConfirmUAS(
		&sip.Request{Method: sip.RequestMethodInvite},
		&sip.Response{Status: sip.ResponseStatusOK},
		dlg,
		func(dlg *Dialog) error {
			dlg.recordGateTimeout()
			return sendErr
		},
	)
	if !errors.Is(err, sendErr) {
		t.Fatalf("ConfirmUAS() error = %v, want %v", err, sendErr)
	}
	term, ok := TerminalResult(dlg)
	if !ok || term.Reason != TerminationReasonExplicit || !errors.Is(term.Cause, sendErr) || !errors.Is(term.Error, sendErr) {
		t.Fatalf("TerminalResult() = (%+v, %v), want explicit termination with %v", term, ok, sendErr)
	}
}

// TestConfirmUAS_RequiresDialog pins the internal contract: the
// confirmation scope owns an already-constructed dialog, so a missing
// dialog is rejected instead of reaching the callback.
func TestConfirmUAS_RequiresDialog(t *testing.T) {
	t.Parallel()

	called := false
	err := ConfirmUAS(
		&sip.Request{Method: sip.RequestMethodInvite},
		&sip.Response{Status: sip.ResponseStatusOK},
		nil,
		func(*Dialog) error {
			called = true
			return nil
		},
	)
	if !errors.Is(err, ErrInvalidMessage) || called {
		t.Fatalf("ConfirmUAS(nil dialog) error = %v, callback called = %t; want ErrInvalidMessage and no callback", err, called)
	}
}
