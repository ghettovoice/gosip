package dialogcore

import (
	"testing"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
)

func snapAtRev(t *testing.T, dlg *Dialog, want uint64) *Snapshot {
	t.Helper()

	got, err := dlg.Snapshot()
	if err != nil {
		t.Fatalf("Dialog.Snapshot() error = %v, want nil", err)
	}
	if got.Revision != want || got.Time.IsZero() || got.Time.Location() != time.UTC {
		t.Fatalf("Dialog.Snapshot() revision/time = %d/%v, want %d and UTC commit time", got.Revision, got.Time, want)
	}
	return got
}

func TestSnapshot_Revision(t *testing.T) {
	t.Parallel()
	t.Run("accepted target", func(t *testing.T) {
		t.Parallel()
		testTargetRev(t)
	})
	t.Run("rejected re-INVITE", func(t *testing.T) {
		t.Parallel()
		testRejectedReInviteRevision(t)
	})
	t.Run("failed branch setup", func(t *testing.T) {
		t.Parallel()

		dlg := newReInviteUAC(t)
		setupErr := errors.New("setup failed")
		err := WithBranchSetup(dlg, func() error {
			if err := PrepareManagedAck(dlg, RequestOptions{}); err != nil {
				t.Fatalf("PrepareManagedAck() error = %v, want nil", err)
			}
			MarkUACAckSent(dlg)
			return setupErr
		})
		if !errors.Is(err, setupErr) {
			t.Fatalf("WithBranchSetup() error = %v, want %v", err, setupErr)
		}
		if _, err := dlg.Snapshot(); !errors.Is(err, ErrSnapshotUnstable) {
			t.Fatalf("Dialog.Snapshot() after rollback error = %v, want ErrSnapshotUnstable", err)
		}
		Finish(dlg, TerminationReasonExplicit, nil, nil)
		snapAtRev(t, dlg, 1)
	})
	t.Run("UAS ACK retransmission", func(t *testing.T) {
		t.Parallel()

		dlg := newStagedUAS()
		dlg.mu.Lock()
		dlg.confirmLocked()
		dlg.mu.Unlock()
		ack := sip.NewRequestEnvelope(&sip.Request{Method: sip.RequestMethodAck})
		for range 2 {
			dlg.mu.Lock()
			dlg.recordAckLocked(ack)
			dlg.mu.Unlock()
			snapAtRev(t, dlg, 1)
		}
	})
	t.Run("remote CSeq and replay", func(t *testing.T) {
		t.Parallel()

		dlg := newReInviteUAC(t)
		MarkUACAckSent(dlg)
		first := snapAtRev(t, dlg, 1)
		req := inboundReInvite43(t)
		release := BeginExchange(dlg)
		if err := dlg.ValidateRequest(req); err != nil {
			t.Fatalf("Dialog.ValidateRequest() error = %v, want nil", err)
		}
		if _, err := dlg.Snapshot(); !errors.Is(err, ErrSnapshotUnstable) {
			t.Fatalf("Dialog.Snapshot() while busy error = %v, want ErrSnapshotUnstable", err)
		}
		release()
		second := snapAtRev(t, dlg, 2)
		if second.Time.Before(first.Time) || second.RemoteCSeq != 43 {
			t.Fatalf("Dialog.Snapshot() = %+v, want CSeq 43 at or after %v", second, first.Time)
		}
		MarkUACAckSent(dlg)
		if err := dlg.ValidateRequest(req); err != nil {
			t.Fatalf("Dialog.ValidateRequest() equal CSeq error = %v, want nil", err)
		}
		if again := snapAtRev(t, dlg, 2); !again.Time.Equal(second.Time) {
			t.Fatalf("Dialog.Snapshot() replay time = %v, want %v", again.Time, second.Time)
		}
	})
	t.Run("local CSeq and last release", func(t *testing.T) {
		t.Parallel()

		dlg := newReInviteUAC(t)
		build := func() {
			t.Helper()
			if _, err := dlg.newReq("OPTIONS"); err != nil {
				t.Fatalf("Dialog.newReq() error = %v, want nil", err)
			}
		}
		build()
		MarkUACAckSent(dlg)
		snapAtRev(t, dlg, 1)
		build()
		second := snapAtRev(t, dlg, 2)
		release, last := BeginExchange(dlg), BeginExchange(dlg)
		build()
		build()
		target := newReInviteTarget()
		if _, err := RefreshReInviteTarget(t.Context(), dlg, target); err != nil {
			t.Fatalf("RefreshReInviteTarget() error = %v, want nil", err)
		}
		release()
		if _, err := dlg.Snapshot(); !errors.Is(err, ErrSnapshotUnstable) {
			t.Fatalf("Dialog.Snapshot() before last release error = %v, want ErrSnapshotUnstable", err)
		}
		last()
		got := snapAtRev(t, dlg, 3)
		if got.LocalCSeq != second.LocalCSeq+2 || got.RemoteTarget.String() != target.String() {
			t.Fatalf("Dialog.Snapshot() = %+v, want CSeq %d and target %s", got, second.LocalCSeq+2, target)
		}
	})
	t.Run("rollback staged UAS acknowledgment", func(t *testing.T) {
		t.Parallel()

		dlg := newStagedUAS()
		sendErr := errors.New("send failed")
		err := ConfirmUAS(&sip.Request{Method: sip.RequestMethodInvite}, &sip.Response{Status: sip.ResponseStatusOK},
			dlg, func(d *Dialog) error {
				d.mu.Lock()
				d.recordAckLocked(sip.NewRequestEnvelope(&sip.Request{Method: sip.RequestMethodAck}))
				d.mu.Unlock()
				if _, err := d.newReq("OPTIONS"); err != nil {
					t.Fatalf("Dialog.newReq() error = %v, want nil", err)
				}
				return sendErr
			})
		if !errors.Is(err, sendErr) {
			t.Fatalf("ConfirmUAS() error = %v, want %v", err, sendErr)
		}
		if got := snapAtRev(t, dlg, 1); got.Acknowledged || got.State != StateTerminated {
			t.Fatalf("Dialog.Snapshot() = %+v, want only unacknowledged terminal commit", got)
		}
	})
	t.Run("terminal wins once", func(t *testing.T) {
		t.Parallel()

		dlg := newReInviteUAC(t)
		MarkUACAckSent(dlg)
		release := BeginExchange(dlg)
		if err := dlg.ValidateRequest(inboundReInvite43(t)); err != nil {
			t.Fatalf("Dialog.ValidateRequest() error = %v, want nil", err)
		}
		Finish(dlg, TerminationReasonRemoteBye, nil, nil)
		got := snapAtRev(t, dlg, 2)
		if got.Restorable() || got.TerminationReason != TerminationReasonRemoteBye || got.RemoteCSeq != 43 {
			t.Fatalf("Dialog.Snapshot() = %+v, want final remote BYE with remote CSeq 43", got)
		}
		release()
		Finish(dlg, TerminationReasonExplicit, nil, nil)
		if again := snapAtRev(t, dlg, 2); again.TerminationReason != got.TerminationReason || !again.Time.Equal(got.Time) {
			t.Fatalf("Dialog.Snapshot() = %+v, want unchanged terminal commit", again)
		}
	})
}

func TestSnapshot_Unstable(t *testing.T) {
	t.Parallel()

	d := newStagedUAS()
	for _, state := range []State{StateEarly, StateConfirmed} {
		d.state = state
		got, err := d.Snapshot()
		if got != nil || !errors.Is(err, ErrSnapshotUnstable) || !errors.Is(err, ErrClass) {
			t.Fatalf("Dialog.Snapshot() on %v = (%+v, %v), want (nil, classified ErrSnapshotUnstable)", state, got, err)
		}
	}
	err := errors.Wrap(newInvalidSnapErr("unsupported version"))
	if !errors.Is(err, ErrInvalidSnapshot) || !errors.Is(err, ErrClass) {
		t.Fatalf("wrapped invalid snapshot error = %v, want classified ErrInvalidSnapshot", err)
	}
}

func TestSnapshot_Restorable(t *testing.T) {
	t.Parallel()

	d := newStagedUAS()
	d.mu.Lock()
	d.confirmLocked()
	ev, ok := d.evts[0].(ConfirmedEvent)
	d.mu.Unlock()
	if !ok || ev.Snapshot.Version != 0 || ev.Snapshot.Revision != 0 || !ev.Snapshot.Time.IsZero() {
		t.Fatalf("confirmation = %+v, want unversioned ConfirmedEvent", ev)
	}
	v := ev.Snapshot
	if v.Restorable() {
		t.Fatal("Snapshot.Restorable() on confirmation = true, want false")
	}
	v.Acknowledged = true
	v.InitialInviteCSeq = d.cseqNum
	v.Revision = 1
	v.Time = time.Now().UTC()
	if v.Restorable() {
		t.Fatal("Snapshot.Restorable() on unversioned state = true, want false")
	}
	v.Version = 1
	if !v.Restorable() {
		t.Fatal("Snapshot.Restorable() on acknowledged v1 commit = false, want true")
	}
}
