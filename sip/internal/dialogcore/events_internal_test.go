package dialogcore

import (
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/ghettovoice/gosip/sip"
)

type eventRecorder struct {
	events []Event
}

func (r *eventRecorder) HandleEvent(ev Event) { r.events = append(r.events, ev) }

func TestDialog_BindEventHandler_ReplaysThenDeliversLive(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		dlg := newStagedUAS()
		var live eventRecorder
		var got []Event
		dlg.BindEventHandler(&live)
		dlg.BindEventHandler(EventHandlerFunc(nil))

		ack := sip.NewRequestEnvelope(&sip.Request{Method: sip.RequestMethodAck, Headers: make(sip.Headers)})
		if err := ConfirmUAS(&sip.Request{Method: sip.RequestMethodInvite}, &sip.Response{Status: sip.ResponseStatusOK}, dlg, func(*Dialog) error {
			dlg.BindEventHandler(EventHandlerFunc(func(ev Event) { got = append(got, ev) })) // confirmation still queued, so late bind must not receive it twice
			dlg.mu.Lock()
			dlg.recordAckLocked(ack)
			dlg.mu.Unlock()
			ack.WithMessage(func(req *sip.Request) { req.Method = sip.RequestMethodBye })
			return nil
		}); err != nil {
			t.Fatalf("ConfirmUAS() error = %v, want nil", err)
		}
		Finish(dlg, TerminationExplicit, nil, nil)
		synctest.Wait()

		checkLifecycleEvents(t, live.events)
		checkLifecycleEvents(t, got)
		if ev, ok := got[1].(AcknowledgedEvent); !ok || ev.Ack.Method() != sip.RequestMethodAck {
			t.Fatalf("delivered ACK = %#v, want detached ACK method %v", got[1], sip.RequestMethodAck)
		}
		if ack := dlg.ReceivedAck(); ack == nil || ack.Method() != sip.RequestMethodAck {
			t.Fatalf("ReceivedAck() = %v, want detached ACK method %v", ack, sip.RequestMethodAck)
		}

		got = nil
		dlg.BindEventHandler(EventHandlerFunc(func(ev Event) { got = append(got, ev) }))
		synctest.Wait()
		checkLifecycleEvents(t, got)
	})
}

func checkLifecycleEvents(t *testing.T, got []Event) {
	t.Helper()
	if len(got) != 3 {
		t.Fatalf("events = %v, want exactly 3 lifecycle events", got)
	}
	if ev, ok := got[0].(ConfirmedEvent); !ok || ev.Snapshot.State != StateConfirmed {
		t.Errorf("first event = %#v, want confirmed snapshot", got[0])
	}
	if ev, ok := got[1].(AcknowledgedEvent); !ok || ev.Ack.Message().Method != sip.RequestMethodAck {
		t.Errorf("second event = %#v, want matching ACK", got[1])
	}
	if ev, ok := got[2].(TerminatedEvent); !ok || ev.Termination.Reason != TerminationExplicit {
		t.Errorf("third event = %#v, want explicit termination", got[2])
	}
}

func TestDialog_BindEventHandler_UnbindStopsReplayAndLive(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		dlg := newStagedUAS()
		var got atomic.Int32
		err := WithBranchSetup(dlg, func() error {
			dlg.mu.Lock()
			dlg.confirmLocked()
			dlg.mu.Unlock()

			unbind := dlg.BindEventHandler(EventHandlerFunc(func(Event) { got.Add(1) }))
			unbind()
			unbind()
			Finish(dlg, TerminationExplicit, nil, nil)
			return nil
		})
		if err != nil {
			t.Fatalf("WithBranchSetup() error = %v, want nil", err)
		}

		synctest.Wait()
		if n := got.Load(); n != 0 {
			t.Fatalf("handler deliveries after unbind = %d, want 0", n)
		}
	})
}
