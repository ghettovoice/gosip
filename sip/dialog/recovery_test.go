package dialog_test

import (
	"context"
	"encoding/json"
	"iter"
	"math"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
	"github.com/ghettovoice/gosip/uri"
)

type cloneSpyURI struct {
	uri.URI
	t *testing.T
}

func (u cloneSpyURI) Clone() uri.URI {
	u.t.Error("dialog.RestoreDialog() cloned party before validating all routes")
	return u.URI.Clone()
}

type restoreProducer struct {
	calls atomic.Int32
}

func (p *restoreProducer) ProduceRequestAttempts(context.Context, *sip.RequestEnvelope, ...sip.LookupMessageAddrsOptions) (iter.Seq[*sip.RequestAttempt], error) {
	p.calls.Add(1)
	return nil, nil
}

func TestRestoreDialog(t *testing.T) {
	t.Parallel()

	invite, _ := newInvite(t)
	invite.Headers.Set(header.RecordRoute{{URI: strictRouteURI()}, {URI: looseRouteURI()}})
	source, err := dialog.NewUAS(newElem(t), invite, newInviteRes(t, invite, sip.ResponseStatusOK, "bob"))
	if err != nil {
		t.Fatalf("dialog.NewUAS() error = %v, want nil", err)
	}
	ack := sip.NewRequestEnvelope(newDiagReq(t, source.ID(), sip.RequestMethodAck, testInviteSeq))
	if !dialogcore.DispatchDialogAck(source, ack) {
		t.Fatal("dialogcore.DispatchDialogAck() on source = false, want true")
	}
	want := mustSnapshot(t, source)
	data, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("json.Marshal(dialog.Snapshot) error = %v, want nil", err)
	}
	decode := func(t *testing.T) *dialog.Snapshot {
		t.Helper()

		var snap dialog.Snapshot
		if err := json.Unmarshal(data, &snap); err != nil {
			t.Fatalf("json.Unmarshal(dialog.Snapshot) error = %v, want nil", err)
		}
		return &snap
	}
	attempts := new(restoreProducer)
	t.Cleanup(func() {
		if got := attempts.calls.Load(); got != 0 {
			t.Errorf("restoreProducer.ProduceRequestAttempts() calls = %d, want 0", got)
		}
	})
	t.Run("stable UAS", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			snap := decode(t)
			prod := &ackProducer{err: errors.Error("stop before transport")}
			restored, err := dialog.RestoreDialog(prod, snap)
			if err != nil {
				t.Fatalf("dialog.RestoreDialog() error = %v, want nil", err)
			}
			if restored == source || restored.Done() == source.Done() || restored.Acknowledged() == source.Acknowledged() {
				t.Fatal("dialog.RestoreDialog() reused source dialog or lifecycle channels")
			}
			snap.RemoteTarget.Addr = sip.MakeHostAddr("changed.example.test")
			snap.RouteSet[0].URI = nil
			snap.Local.Params.Delete("tag")
			assertSameSnap(t, observedState(source), observedState(restored))
			assertSameSnap(t, *want, *mustSnapshot(t, restored))
			select {
			case <-restored.Acknowledged():
			default:
				t.Fatal("restored dialog.Dialog.Acknowledged() is open, want closed")
			}
			unbind := restored.BindEventHandler(dialog.EventHandlerFunc(func(evt dialog.Event) {
				t.Errorf("restored dialog.Dialog.BindEventHandler() replayed %T, want no events", evt)
			}))
			defer unbind()
			if !dialogcore.DispatchDialogAck(restored, ack) {
				t.Fatal("dialogcore.DispatchDialogAck() on duplicate = false, want true")
			}
			synctest.Wait()
			if restored.ReceivedAck() != nil {
				t.Fatal("restored dialog.Dialog.ReceivedAck() is non-nil, want nil")
			}
			if prod.calls != 0 {
				t.Fatal("RestoreDialog() attempted a send")
			}
			registerRequestDialog(t, restored)
			captureInfo(t, restored, prod)
			if got := mustSnapshot(t, restored); got.LocalCSeq != 1 || got.Revision != want.Revision+1 {
				t.Fatalf("restored dialog.Dialog.Snapshot() CSeq/revision = %d/%d, want 1/%d", got.LocalCSeq, got.Revision, want.Revision+1)
			}
		})
	})
	t.Run("UAC exhausted", func(t *testing.T) {
		t.Parallel()

		snap := decode(t)
		snap.Role = dialog.RoleUAC
		snap.LocalCSeq, snap.RemoteCSeq = math.MaxUint32, 0
		restored, err := dialog.RestoreDialog(attempts, snap)
		if err != nil {
			t.Fatalf("dialog.RestoreDialog() error = %v, want nil", err)
		}
		registerRequestDialog(t, restored)
		if _, err := restored.DoRequest(t.Context(), sip.RequestMethodOptions); !errors.Is(err, dialog.ErrCSeqExhausted) {
			t.Fatalf("restored Dialog.DoRequest(OPTIONS) error = %v, want dialog.ErrCSeqExhausted", err)
		}
		assertSameSnap(t, *snap, *mustSnapshot(t, restored))
	})
	t.Run("revision headroom follows remaining CSeq", func(t *testing.T) {
		t.Parallel()

		snap := decode(t)
		snap.Revision = math.MaxUint64 - (2*math.MaxUint32 + 1)
		prod := &ackProducer{err: errors.Error("stop before transport")}
		restored, err := dialog.RestoreDialog(prod, snap)
		if err != nil {
			t.Fatalf("dialog.RestoreDialog() error = %v, want nil", err)
		}
		if prod.calls != 0 {
			t.Fatal("RestoreDialog() attempted a send")
		}
		registerRequestDialog(t, restored)
		captureInfo(t, restored, prod)
		next := mustSnapshot(t, restored)
		if next.Revision != snap.Revision+1 {
			t.Fatalf("restored dialog.Dialog.Snapshot() revision = %d, want %d", next.Revision, snap.Revision+1)
		}
		if got, err := dialog.RestoreDialog(attempts, next); got == nil || err != nil {
			t.Fatalf("dialog.RestoreDialog() after one CSeq commit = (%p, %v), want restored dialog, nil", got, err)
		}
	})
	t.Run("revision beyond dynamic headroom", func(t *testing.T) {
		t.Parallel()

		snap := decode(t)
		remaining := (math.MaxUint32 - uint64(snap.LocalCSeq)) + (math.MaxUint32 - uint64(snap.RemoteCSeq))
		snap.Revision = math.MaxUint64 - remaining
		if got, err := dialog.RestoreDialog(attempts, snap); got != nil || !errors.Is(err, dialog.ErrInvalidSnapshot) {
			t.Fatalf("dialog.RestoreDialog() = (%p, %v), want (nil, dialog.ErrInvalidSnapshot)", got, err)
		}
	})
	t.Run("validate before clone", func(t *testing.T) {
		t.Parallel()

		snap := decode(t)
		snap.Local.URI = cloneSpyURI{URI: snap.Local.URI, t: t}
		snap.RouteSet[1].URI = nil
		if got, err := dialog.RestoreDialog(attempts, snap); got != nil || !errors.Is(err, dialog.ErrInvalidSnapshot) {
			t.Fatalf("dialog.RestoreDialog() = (%p, %v), want (nil, dialog.ErrInvalidSnapshot)", got, err)
		}
	})
	for _, tc := range []struct {
		name     string
		producer dialog.RequestAttemptProducer
		mutate   func(*dialog.Snapshot)
	}{
		{"nil producer", nil, func(*dialog.Snapshot) {}},
		{"typed nil producer", (*restoreProducer)(nil), func(*dialog.Snapshot) {}},
		{"nil snapshot", attempts, nil},
		{"version", attempts, func(s *dialog.Snapshot) { s.Version++ }},
		{"revision", attempts, func(s *dialog.Snapshot) { s.Revision = 0 }},
		{"revision max", attempts, func(s *dialog.Snapshot) { s.Revision = math.MaxUint64 }},
		{"revision max minus one", attempts, func(s *dialog.Snapshot) { s.Revision = math.MaxUint64 - 1 }},
		{"time", attempts, func(s *dialog.Snapshot) { s.Time = time.Time{} }},
		{"call ID", attempts, func(s *dialog.Snapshot) { s.ID.CallID = "bad id" }},
		{"missing local tag", attempts, func(s *dialog.Snapshot) { s.Local.Params.Delete("tag") }},
		{"duplicate remote tag", attempts, func(s *dialog.Snapshot) { s.Remote.Params["tag"] = []string{"a", "b"} }},
		{"invalid tag", attempts, func(s *dialog.Snapshot) { s.ID.LocalTag = "bad tag"; s.Local.Params.Set("tag", s.ID.LocalTag) }},
		{"orientation", attempts, func(s *dialog.Snapshot) { s.Local, s.Remote = s.Remote, s.Local }},
		{"typed nil party", attempts, func(s *dialog.Snapshot) { s.Remote.URI = (*sip.URI)(nil) }},
		{"missing party", attempts, func(s *dialog.Snapshot) { s.Local.URI = nil }},
		{"typed nil route", attempts, func(s *dialog.Snapshot) { s.RouteSet[1].URI = (*sip.URI)(nil) }},
		{"invalid route", attempts, func(s *dialog.Snapshot) { s.RouteSet[0].URI = &sip.URI{} }},
		{"invalid target", attempts, func(s *dialog.Snapshot) { s.RemoteTarget = &sip.URI{} }},
		{"no target", attempts, func(s *dialog.Snapshot) { s.RemoteTarget = nil }},
		{"unknown role", attempts, func(s *dialog.Snapshot) { s.Role = 0 }},
		{"zero UAC local", attempts, func(s *dialog.Snapshot) { s.Role = dialog.RoleUAC }},
		{"zero UAS remote", attempts, func(s *dialog.Snapshot) { s.RemoteCSeq = 0 }},
		{"remote regression", attempts, func(s *dialog.Snapshot) { s.RemoteCSeq-- }},
		{"zero initial", attempts, func(s *dialog.Snapshot) { s.InitialInviteCSeq = 0 }},
		{"initial overflow", attempts, func(s *dialog.Snapshot) { s.InitialInviteCSeq = math.MaxInt32 + 1; s.RemoteCSeq = math.MaxUint32 }},
		{"local overflow", attempts, func(s *dialog.Snapshot) {
			s.Role = dialog.RoleUAC
			s.LocalCSeq = math.MaxUint32
			s.LocalCSeq++
		}},
		{"remote overflow", attempts, func(s *dialog.Snapshot) { s.RemoteCSeq = math.MaxUint32; s.RemoteCSeq++ }},
		{"UAS missing ACK", attempts, func(s *dialog.Snapshot) { s.Acknowledged = false }},
		{"UAC missing ACK", attempts, func(s *dialog.Snapshot) { s.Role = dialog.RoleUAC; s.LocalCSeq = testInviteSeq; s.Acknowledged = false }},
		{"early", attempts, func(s *dialog.Snapshot) { s.State = dialog.StateEarly }},
		{"terminal", attempts, func(s *dialog.Snapshot) { s.State = dialog.StateTerminated }},
		{"terminal reason", attempts, func(s *dialog.Snapshot) { s.TerminationReason = dialog.TerminationReasonTimeout }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var snap *dialog.Snapshot
			if tc.mutate != nil {
				snap = decode(t)
				tc.mutate(snap)
			}
			got, err := dialog.RestoreDialog(tc.producer, snap)
			if got != nil || !errors.Is(err, dialog.ErrInvalidSnapshot) || !dialog.IsError(err) {
				t.Fatalf("dialog.RestoreDialog() = (%p, %v), want (nil, classified dialog.ErrInvalidSnapshot)", got, err)
			}
		})
	}
}

func TestSnapshot_JSONRequiredFields(t *testing.T) {
	t.Parallel()

	invite, _ := newInvite(t)
	source, err := dialog.NewUAS(newElem(t), invite, newInviteRes(t, invite, sip.ResponseStatusOK, "bob"))
	if err != nil {
		t.Fatalf("NewUAS() error = %v, want nil", err)
	}
	ack := sip.NewRequestEnvelope(newDiagReq(t, source.ID(), sip.RequestMethodAck, testInviteSeq))
	if !dialogcore.DispatchDialogAck(source, ack) {
		t.Fatal("dialogcore.DispatchDialogAck() = false, want true")
	}
	data, err := json.Marshal(mustSnapshot(t, source))
	if err != nil {
		t.Fatalf("json.Marshal(dialog.Snapshot) error = %v, want nil", err)
	}
	unmarshalMutated := func(tb testing.TB, mutate func(map[string]json.RawMessage)) (*dialog.Snapshot, error) {
		tb.Helper()
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(data, &fields); err != nil {
			tb.Fatalf("json.Unmarshal(snapshot fields) error = %v, want nil", err)
		}
		mutate(fields)
		mutated, err := json.Marshal(fields)
		if err != nil {
			tb.Fatalf("json.Marshal(snapshot fields) error = %v, want nil", err)
		}
		var snap dialog.Snapshot
		if err := json.Unmarshal(mutated, &snap); err != nil {
			return nil, err
		}
		return &snap, nil
	}
	for _, tc := range []struct {
		name   string
		key    string
		delete bool
	}{
		{"missing local CSeq", "local_cseq", true},
		{"missing remote CSeq", "remote_cseq", true},
		{"missing route set", "route_set", true},
		{"null local CSeq", "local_cseq", false},
		{"null remote CSeq", "remote_cseq", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := unmarshalMutated(t, func(fields map[string]json.RawMessage) {
				if tc.delete {
					delete(fields, tc.key)
				} else {
					fields[tc.key] = json.RawMessage("null")
				}
			})
			if !errors.Is(err, dialog.ErrInvalidSnapshot) {
				t.Fatalf("json.Unmarshal(dialog.Snapshot) error = %v, want dialog.ErrInvalidSnapshot", err)
			}
		})
	}
	t.Run("malformed time input not echoed", func(t *testing.T) {
		t.Parallel()
		const badTime = "bad-time-untrusted"
		_, err := unmarshalMutated(t, func(fields map[string]json.RawMessage) {
			raw, err := json.Marshal(badTime)
			if err != nil {
				t.Fatalf("json.Marshal(bad time) error = %v, want nil", err)
			}
			fields["time"] = raw
		})
		if !errors.Is(err, dialog.ErrInvalidSnapshot) {
			t.Fatalf("json.Unmarshal(dialog.Snapshot) error = %v, want dialog.ErrInvalidSnapshot", err)
		}
		if strings.Contains(err.Error(), badTime) {
			t.Fatalf("json.Unmarshal(dialog.Snapshot) error = %q, want no untrusted time input", err)
		}
	})
	t.Run("explicit zero counters", func(t *testing.T) {
		t.Parallel()
		snap, err := unmarshalMutated(t, func(fields map[string]json.RawMessage) {
			fields["local_cseq"] = json.RawMessage("0")
			fields["remote_cseq"] = json.RawMessage("0")
		})
		if err != nil {
			t.Fatalf("json.Unmarshal(dialog.Snapshot) error = %v, want nil", err)
		}
		if snap.LocalCSeq != 0 || snap.RemoteCSeq != 0 {
			t.Fatalf("decoded dialog.Snapshot counters = %d/%d, want 0/0", snap.LocalCSeq, snap.RemoteCSeq)
		}
	})
	t.Run("nil route set", func(t *testing.T) {
		t.Parallel()
		snap, err := unmarshalMutated(t, func(fields map[string]json.RawMessage) {
			fields["route_set"] = json.RawMessage("null")
		})
		if err != nil {
			t.Fatalf("json.Unmarshal(dialog.Snapshot) error = %v, want nil", err)
		}
		if snap.RouteSet != nil {
			t.Fatalf("decoded dialog.Snapshot route set = %v, want nil", snap.RouteSet)
		}
	})
}
