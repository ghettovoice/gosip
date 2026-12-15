package dialogcore

import (
	"context"
	"iter"
	"testing"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

// reInviteTestOffer is a minimal valid offer body with its MIME type.
func reInviteTestOffer() ([]byte, *header.ContentType) {
	return []byte("v=0\r\no=alice 1 1 IN IP4 127.0.0.1\r\ns=-\r\n"), &header.ContentType{Type: "application", Subtype: "sdp"}
}

// starterFails returns a re-INVITE starter that fails the test when
// invoked: a rejected start must never reach it.
func starterFails(tb testing.TB) func(context.Context, iter.Seq[*sip.RequestAttempt], sip.TimingConfig) (sip.ClientTransaction, error) {
	tb.Helper()
	return func(context.Context, iter.Seq[*sip.RequestAttempt], sip.TimingConfig) (sip.ClientTransaction, error) {
		tb.Error("re-INVITE starter invoked on a rejected start")
		return nil, nil
	}
}

func TestManagedReInvite_RejectedStart(t *testing.T) {
	t.Parallel()

	body, ctype := reInviteTestOffer()
	validOpts := RequestOptions{Body: body, ContentType: ctype}

	tests := []struct {
		name     string
		canceled bool
		opts     RequestOptions
		contact  *sip.URI
		wantErr  error
	}{
		{"missing offer", false, RequestOptions{ContentType: ctype}, newReInviteTarget(), ErrInvalidMessage},
		{"nil contact", false, validOpts, nil, ErrInvalidMessage},
		{"invalid contact", false, validOpts, &sip.URI{}, ErrInvalidMessage},
		{"canceled context", true, validOpts, newReInviteTarget(), context.Canceled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dlg := newReInviteUAC(t)
			ctx := t.Context()
			if tt.canceled {
				cctx, cancel := context.WithCancel(ctx)
				cancel()
				ctx = cctx
			}

			before := dlg.Snapshot().LocalCSeq
			_, tx, err := StartReInvite(ctx, dlg, tt.opts, tt.contact, starterFails(t))
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("dialogcore.StartReInvite() error = %v, want %v", err, tt.wantErr)
			}
			if tx != nil {
				t.Errorf("dialogcore.StartReInvite() tx = %v, want nil", tx)
			}
			if got := dlg.Snapshot().LocalCSeq; got != before {
				t.Errorf("snap.LocalCSeq after rejected start = %d, want unchanged %d", got, before)
			}
		})
	}
}

// errorAttemptProducer is a request attempt producer whose production
// always fails with its sentinel error.
type errorAttemptProducer struct {
	err error
}

func (p errorAttemptProducer) ProduceRequestAttempts(context.Context, *sip.RequestEnvelope, ...sip.LookupMessageAddrsOptions) (iter.Seq[*sip.RequestAttempt], error) {
	return nil, p.err
}

func TestManagedReInvite_AttemptProductionError(t *testing.T) {
	t.Parallel()

	sentinel := errors.Error("production failed")
	dlg := newReInviteUAC(t)
	dlg.attempts = errorAttemptProducer{err: sentinel}

	body, ctype := reInviteTestOffer()
	before := dlg.Snapshot().LocalCSeq
	_, tx, err := StartReInvite(t.Context(), dlg, RequestOptions{Body: body, ContentType: ctype}, newReInviteTarget(), starterFails(t))
	if !errors.Is(err, sentinel) {
		t.Fatalf("dialogcore.StartReInvite() error = %v, want %v", err, sentinel)
	}
	if tx != nil {
		t.Errorf("dialogcore.StartReInvite() tx = %v, want nil", tx)
	}
	if got := dlg.Snapshot().LocalCSeq; got != before+1 {
		t.Errorf("snap.LocalCSeq after failed production = %d, want %d (allocated, not rolled back)", got, before+1)
	}
}

func TestManagedReInvite_Admission(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		mutate  func(dlg *Dialog) // state adjustment applied under d.mu
		wantErr error             // nil means the dialog is re-INVITE ready
	}{
		{"confirmed UAC is ready", nil, nil},
		{"early dialog rejects", func(dlg *Dialog) { dlg.state = StateEarly }, ErrInvalidState},
		{"detached dialog rejects", func(dlg *Dialog) { dlg.reg = nil }, ErrInvalidState},
		{"closing dialog rejects", func(dlg *Dialog) { dlg.reg.claimed = true }, ErrInvalidState},
		{"UAC awaiting initial ACK rejects", func(dlg *Dialog) { dlg.ackPending = true }, ErrInvalidState},
		{"UAS awaiting initial ACK rejects", func(dlg *Dialog) { dlg.role = RoleUAS }, ErrInvalidState},
		{"acknowledged UAS is ready", func(dlg *Dialog) {
			dlg.role = RoleUAS
			dlg.recvAck = sip.NewRequestEnvelope(&sip.Request{Method: sip.RequestMethodAck})
		}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dlg := newReInviteUAC(t)
			if tt.mutate != nil {
				dlg.mu.Lock()
				tt.mutate(dlg)
				dlg.mu.Unlock()
			}

			if err := CheckReInviteReady(dlg); !errors.Is(err, tt.wantErr) {
				t.Fatalf("dialogcore.CheckReInviteReady() error = %v, want %v", err, tt.wantErr)
			}
			if tt.wantErr == nil {
				return
			}

			// The managed start rejects before any CSeq is consumed.
			before := dlg.Snapshot().LocalCSeq
			_, tx, err := StartReInvite(t.Context(), dlg, RequestOptions{}, newReInviteTarget(), starterFails(t))
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("dialogcore.StartReInvite() error = %v, want %v", err, tt.wantErr)
			}
			if tx != nil {
				t.Errorf("dialogcore.StartReInvite() tx = %v, want nil", tx)
			}
			if got := dlg.Snapshot().LocalCSeq; got != before {
				t.Errorf("snap.LocalCSeq after rejected start = %d, want unchanged %d", got, before)
			}
		})
	}

	t.Run("terminated dialog rejects", func(t *testing.T) {
		t.Parallel()

		dlg := newReInviteUAC(t)
		Finish(dlg, TerminationReasonExplicit, nil, nil)

		if err := CheckReInviteReady(dlg); !errors.Is(err, ErrTerminated) {
			t.Fatalf("dialogcore.CheckReInviteReady() error = %v, want %v", err, ErrTerminated)
		}
		before := dlg.Snapshot().LocalCSeq
		if _, tx, err := StartReInvite(t.Context(), dlg, RequestOptions{}, newReInviteTarget(), starterFails(t)); !errors.Is(err, ErrTerminated) {
			t.Fatalf("dialogcore.StartReInvite() error = %v, want %v", err, ErrTerminated)
		} else if tx != nil {
			t.Errorf("dialogcore.StartReInvite() tx = %v, want nil", tx)
		}
		if got := dlg.Snapshot().LocalCSeq; got != before {
			t.Errorf("snap.LocalCSeq after rejected start = %d, want unchanged %d", got, before)
		}
	})

	t.Run("ordinary send still reserves session methods", func(t *testing.T) {
		t.Parallel()

		dlg := newReInviteUAC(t)
		for _, mtd := range []sip.RequestMethod{sip.RequestMethodInvite, sip.RequestMethodUpdate} {
			before := dlg.Snapshot().LocalCSeq
			if _, err := dlg.NewRequest(mtd); !errors.Is(err, ErrUnsupportedMethod) {
				t.Errorf("dlg.NewRequest(%v) error = %v, want %v", mtd, err, ErrUnsupportedMethod)
			}
			if _, err := dlg.Request(t.Context(), mtd); !errors.Is(err, ErrUnsupportedMethod) {
				t.Errorf("dlg.Request(%v) error = %v, want %v", mtd, err, ErrUnsupportedMethod)
			}
			if got := dlg.Snapshot().LocalCSeq; got != before {
				t.Errorf("snap.LocalCSeq after reserved %v = %d, want unchanged %d", mtd, got, before)
			}
		}
	})
}

// TestManagedReInvite_StarterResult covers the synchronous starter seam:
// after admission and CSeq allocation the dialog invokes the starter
// exactly once with the produced attempts — here an empty but non-nil
// sequence — and the starter's own error and nil transaction are
// returned without touching DNS.
func TestManagedReInvite_StarterResult(t *testing.T) {
	t.Parallel()

	dlg := newReInviteUAC(t)
	dlg.attempts = emptyAttemptProducer{}
	body, ctype := reInviteTestOffer()
	sentinel := errors.New("starter sentinel")

	calls := 0
	starter := func(_ context.Context, attempts iter.Seq[*sip.RequestAttempt], _ sip.TimingConfig) (sip.ClientTransaction, error) {
		calls++
		if attempts == nil {
			t.Fatal("starter received a nil request attempt sequence")
		}
		for range attempts {
			t.Fatal("starter received a request attempt, want none")
		}
		return nil, sentinel
	}

	before := dlg.Snapshot().LocalCSeq
	_, tx, err := StartReInvite(t.Context(), dlg, RequestOptions{Body: body, ContentType: ctype}, newReInviteTarget(), starter)
	if !errors.Is(err, sentinel) {
		t.Fatalf("StartReInvite() error = %v, want %v", err, sentinel)
	}
	if tx != nil {
		t.Errorf("StartReInvite() tx = %v, want nil", tx)
	}
	if calls != 1 {
		t.Errorf("starter calls = %d, want 1", calls)
	}
	if got := dlg.Snapshot().LocalCSeq; got != before+1 {
		t.Errorf("snap.LocalCSeq after starter error = %d, want exactly one advance to %d", got, before+1)
	}
}

func TestManagedReInviteDispatch_Binding(t *testing.T) {
	t.Parallel()

	noopRecv := func(context.Context, *sip.RequestEnvelope, sip.ServerTransaction, uint) error { return nil }
	timingA := sip.TimingConfig{T1: time.Second}
	timingB := sip.TimingConfig{T1: 2 * time.Second}

	t.Run("binding replacement and terminal clearing", func(t *testing.T) {
		t.Parallel()

		dlg := newReInviteUAC(t)
		unbindA := BindReInvite(dlg, timingA, noopRecv)
		unbindB := BindReInvite(dlg, timingB, noopRecv)

		// The stale unbind cannot clear its replacement; the exact one
		// can.
		unbindA()
		if got := ReInviteServerTiming(dlg); got != timingB {
			t.Errorf("dialogcore.ReInviteServerTiming() after stale unbind = %+v, want %+v", got, timingB)
		}
		unbindB()
		if got := ReInviteServerTiming(dlg); got != (sip.TimingConfig{}) {
			t.Errorf("dialogcore.ReInviteServerTiming() after unbind = %+v, want zero", got)
		}

		// The terminal commit clears the binding, and nothing installs
		// or tracks past it.
		BindReInvite(dlg, timingA, noopRecv)
		Finish(dlg, TerminationReasonExplicit, nil, nil)
		if got := ReInviteServerTiming(dlg); got != (sip.TimingConfig{}) {
			t.Errorf("dialogcore.ReInviteServerTiming() after terminal commit = %+v, want zero", got)
		}
		BindReInvite(dlg, timingA, noopRecv)
		if got := ReInviteServerTiming(dlg); got != (sip.TimingConfig{}) {
			t.Errorf("dialogcore.ReInviteServerTiming() on terminated dialog = %+v, want zero", got)
		}
		acked, release := TrackReInviteAck(dlg, 100)
		select {
		case <-acked:
			t.Error("post-terminal tracker channel closed, want open")
		default:
		}
		release()
	})

	t.Run("tracker release survives its stale copy", func(t *testing.T) {
		t.Parallel()

		dlg := newReInviteUAC(t)
		first, release := TrackReInviteAck(dlg, 100)

		// A duplicate registration shares the channel and its noop
		// release drops nothing.
		dup, dupRelease := TrackReInviteAck(dlg, 100)
		if dup != first {
			t.Errorf("duplicate dialogcore.TrackReInviteAck() channel = %v, want the current one", dup)
		}
		dupRelease()

		// After release and re-registration the stale release cannot
		// remove the replacement: the map still holds the fresh channel.
		release()
		second, _ := TrackReInviteAck(dlg, 100)
		if second == first {
			t.Error("re-tracked channel = the released one, want a fresh channel")
		}
		release()
		dlg.mu.Lock()
		cur, ok := dlg.reInviteAcks[100]
		dlg.mu.Unlock()
		if !ok || cur != second {
			t.Error("tracker missing after the stale release, want the replacement still installed")
		}
	})

	t.Run("direct ingress without transaction adopts nothing", func(t *testing.T) {
		t.Parallel()

		dlg := newReInviteUAC(t)
		calls := 0
		BindReInvite(dlg, sip.TimingConfig{}, func(context.Context, *sip.RequestEnvelope, sip.ServerTransaction, uint) error {
			calls++
			return nil
		})

		inv, err := sip.NewRequest(sip.RequestMethodInvite,
			&sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("alice.example.test")},
			&sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("bob.example.test")},
			&sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("alice.example.test")},
			sip.RequestOptions{CallID: "reinvite@example.test", LocalTag: "bob", RemoteTag: "alice", SeqNum: 7},
		)
		if err != nil {
			t.Fatalf("sip.NewRequest(INVITE) error = %v, want nil", err)
		}

		before := dlg.Snapshot()
		if err := dlg.RecvRequest(t.Context(), sip.NewRequestEnvelope(inv)); err == nil {
			t.Fatal("dlg.RecvRequest() without transaction error = nil, want the transaction inspection error")
		}
		if calls != 0 {
			t.Errorf("re-INVITE hook calls = %d, want 0", calls)
		}
		if after := dlg.Snapshot(); after.RemoteCSeq != before.RemoteCSeq {
			t.Errorf("snap.RemoteCSeq after tx-less ingress = %d, want unchanged %d", after.RemoteCSeq, before.RemoteCSeq)
		}
	})
}
