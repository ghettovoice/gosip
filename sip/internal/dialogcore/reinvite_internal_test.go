package dialogcore

import (
	"context"
	"iter"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

func TestManagedAckCopy_TargetRefresh(t *testing.T) {
	t.Parallel()

	dlg := newReInviteUAC(t)
	if _, err := ManagedAckCopy(dlg); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("ManagedAckCopy() before preparation error = %v, want ErrInvalidState", err)
	}
	body, ctype := reInviteTestOffer()
	opts := RequestOptions{Body: body, Headers: make(sip.Headers).Set(ctype)}
	if err := PrepareManagedAck(dlg, opts); err != nil {
		t.Fatalf("PrepareManagedAck() error = %v, want nil", err)
	}
	first, err := ManagedAckCopy(dlg)
	if err != nil {
		t.Fatalf("ManagedAckCopy() error = %v, want nil", err)
	}
	want := first.Message()
	first.WithMessage(func(req *sip.Request) { req.Method = sip.RequestMethodBye })
	if _, err := dlg.Snapshot(); !errors.Is(err, ErrSnapshotUnstable) {
		t.Fatalf("Dialog.Snapshot() before handoff error = %v, want ErrSnapshotUnstable", err)
	}
	SetUACAckPending(dlg)
	MarkUACAckSent(dlg)
	if changed, err := RefreshReInviteTarget(t.Context(), dlg, newReInviteTarget()); !changed || err != nil {
		t.Fatalf("RefreshReInviteTarget() = (%v, %v), want (true, nil)", changed, err)
	}
	before := snapAtRev(t, dlg, 2)
	replay, err := ManagedAckCopy(dlg)
	if err != nil || !want.Equal(replay.Message()) || before.RemoteTarget.Equal(replay.URI()) {
		t.Fatalf("ManagedAckCopy() error = %v, want original request and target, nil", err)
	}
	if err := dlg.SendAck(t.Context()); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("Dialog.SendAck() on managed cache error = %v, want ErrInvalidState", err)
	}
	after := snapAtRev(t, dlg, 2)
	if after.Revision != before.Revision || !after.Time.Equal(before.Time) || after.State != before.State {
		t.Error("ACK replay changed the dialog commit")
	}
}

func testSnapshotValidation(t *testing.T) {
	dlg := newReInviteUAC(t)
	MarkUACAckSent(dlg)
	go func() {
		for range 32 {
			if _, err := dlg.Snapshot(); err != nil && !errors.Is(err, ErrSnapshotUnstable) {
				t.Errorf("Dialog.Snapshot() racing admission error = %v, want nil or ErrSnapshotUnstable", err)
			}
		}
	}()
	release := BeginExchange(dlg)
	synctest.Wait()
	if got, err := dlg.Snapshot(); got != nil || !errors.Is(err, ErrSnapshotUnstable) {
		t.Fatalf("Dialog.Snapshot() during overlap = (%+v, %v), want (nil, ErrSnapshotUnstable)", got, err)
	}
	if err := dlg.ValidateRequest(inboundReInvite43(t)); err != nil {
		t.Fatalf("Dialog.ValidateRequest() during overlap error = %v, want nil", err)
	}
	release()
	release()
	dlg.mu.Lock()
	busy := dlg.busy
	dlg.mu.Unlock()
	if busy != 0 {
		t.Fatalf("dialog busy count after repeated release = %d, want 0", busy)
	}
}

func inboundReInvite43(t *testing.T) *sip.Request {
	t.Helper()

	rmtURI := &sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("bob.example.test")}
	locURI := &sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("alice.example.test")}
	invite43, err := sip.NewRequest(sip.RequestMethodInvite, locURI, rmtURI, locURI, sip.RequestOptions{
		CallID: "reinvite@example.test", LocalTag: "bob", RemoteTag: "alice", SeqNum: 43,
	})
	if err != nil {
		t.Fatalf("sip.NewRequest(inbound re-INVITE) error = %v, want nil", err)
	}
	return invite43
}

func testRejectedReInviteRevision(t *testing.T) {
	t.Helper()

	dlg := newReInviteUAC(t)
	MarkUACAckSent(dlg)
	first := snapAtRev(t, dlg, 1)
	binding := &reInviteBinding{}
	dlg.reInvite = binding
	req := inboundReInvite43(t)
	release := BeginExchange(dlg)
	if _, err := dlg.validateReq(req, binding); err != nil {
		t.Fatalf("Dialog.validateReq() error = %v, want nil", err)
	}
	// Rejection completes the exchange without accepting the peer target.
	release()
	second := snapAtRev(t, dlg, 2)
	if second.RemoteCSeq != 43 || second.RemoteTarget.String() != first.RemoteTarget.String() {
		t.Fatalf("Dialog.Snapshot() after rejection = %+v, want remote CSeq 43 and unchanged target", second)
	}
	if _, err := dlg.validateReq(req, binding); !errors.Is(err, ErrCSeqOutOfOrder) {
		t.Fatalf("Dialog.validateReq() replay error = %v, want ErrCSeqOutOfOrder", err)
	}
	snapAtRev(t, dlg, 2)
}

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
	validOpts := RequestOptions{Body: body, Headers: make(sip.Headers).Set(ctype)}

	tests := []struct {
		name     string
		canceled bool
		opts     RequestOptions
		contact  *sip.URI
		wantErr  error
	}{
		{"missing offer", false, RequestOptions{Headers: make(sip.Headers).Set(ctype)}, newReInviteTarget(), ErrInvalidMessage},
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

			before := dlg.LocalCSeq()
			_, tx, err := StartReInvite(ctx, dlg, tt.opts, tt.contact, starterFails(t))
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("StartReInvite() error = %v, want %v", err, tt.wantErr)
			}
			if tx != nil {
				t.Errorf("StartReInvite() tx = %v, want nil", tx)
			}
			if got := dlg.LocalCSeq(); got != before {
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
	dlg.attProd = errorAttemptProducer{err: sentinel}

	body, ctype := reInviteTestOffer()
	before := dlg.LocalCSeq()
	_, tx, err := StartReInvite(t.Context(), dlg, RequestOptions{Body: body, Headers: make(sip.Headers).Set(ctype)}, newReInviteTarget(), starterFails(t))
	if !errors.Is(err, sentinel) {
		t.Fatalf("StartReInvite() error = %v, want %v", err, sentinel)
	}
	if tx != nil {
		t.Errorf("StartReInvite() tx = %v, want nil", tx)
	}
	if got := dlg.LocalCSeq(); got != before+1 {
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
				t.Fatalf("CheckReInviteReady() error = %v, want %v", err, tt.wantErr)
			}
			if tt.wantErr == nil {
				return
			}

			// The managed start rejects before any CSeq is consumed.
			before := dlg.LocalCSeq()
			_, tx, err := StartReInvite(t.Context(), dlg, RequestOptions{}, newReInviteTarget(), starterFails(t))
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("StartReInvite() error = %v, want %v", err, tt.wantErr)
			}
			if tx != nil {
				t.Errorf("StartReInvite() tx = %v, want nil", tx)
			}
			if got := dlg.LocalCSeq(); got != before {
				t.Errorf("snap.LocalCSeq after rejected start = %d, want unchanged %d", got, before)
			}
		})
	}

	t.Run("terminated dialog rejects", func(t *testing.T) {
		t.Parallel()

		dlg := newReInviteUAC(t)
		Finish(dlg, TerminationReasonExplicit, nil, nil)

		if err := CheckReInviteReady(dlg); !errors.Is(err, ErrTerminated) {
			t.Fatalf("CheckReInviteReady() error = %v, want %v", err, ErrTerminated)
		}
		before := dlg.LocalCSeq()
		if _, tx, err := StartReInvite(t.Context(), dlg, RequestOptions{}, newReInviteTarget(), starterFails(t)); !errors.Is(err, ErrTerminated) {
			t.Fatalf("StartReInvite() error = %v, want %v", err, ErrTerminated)
		} else if tx != nil {
			t.Errorf("StartReInvite() tx = %v, want nil", tx)
		}
		if got := dlg.LocalCSeq(); got != before {
			t.Errorf("snap.LocalCSeq after rejected start = %d, want unchanged %d", got, before)
		}
	})

	t.Run("ordinary send still reserves session methods", func(t *testing.T) {
		t.Parallel()

		dlg := newReInviteUAC(t)
		for _, mtd := range []sip.RequestMethod{sip.RequestMethodInvite, sip.RequestMethodUpdate} {
			before := dlg.LocalCSeq()
			if _, err := dlg.newReq(mtd); !errors.Is(err, ErrUnsupportedMethod) {
				t.Errorf("Dialog.newReq(%v) error = %v, want %v", mtd, err, ErrUnsupportedMethod)
			}
			if _, err := dlg.DoRequest(t.Context(), mtd); !errors.Is(err, ErrUnsupportedMethod) {
				t.Errorf("Dialog.DoRequest(%v) error = %v, want %v", mtd, err, ErrUnsupportedMethod)
			}
			if got := dlg.LocalCSeq(); got != before {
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
	dlg.attProd = emptyAttemptProducer{}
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

	before := dlg.LocalCSeq()
	_, tx, err := StartReInvite(t.Context(), dlg, RequestOptions{Body: body, Headers: make(sip.Headers).Set(ctype)}, newReInviteTarget(), starter)
	if !errors.Is(err, sentinel) {
		t.Fatalf("StartReInvite() error = %v, want %v", err, sentinel)
	}
	if tx != nil {
		t.Errorf("StartReInvite() tx = %v, want nil", tx)
	}
	if calls != 1 {
		t.Errorf("starter calls = %d, want 1", calls)
	}
	if got := dlg.LocalCSeq(); got != before+1 {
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
			t.Errorf("ReInviteServerTiming() after stale unbind = %+v, want %+v", got, timingB)
		}
		unbindB()
		if got := ReInviteServerTiming(dlg); got != (sip.TimingConfig{}) {
			t.Errorf("ReInviteServerTiming() after unbind = %+v, want zero", got)
		}

		// The terminal commit clears the binding, and nothing installs
		// or tracks past it.
		BindReInvite(dlg, timingA, noopRecv)
		Finish(dlg, TerminationReasonExplicit, nil, nil)
		if got := ReInviteServerTiming(dlg); got != (sip.TimingConfig{}) {
			t.Errorf("ReInviteServerTiming() after terminal commit = %+v, want zero", got)
		}
		BindReInvite(dlg, timingA, noopRecv)
		if got := ReInviteServerTiming(dlg); got != (sip.TimingConfig{}) {
			t.Errorf("ReInviteServerTiming() on terminated dialog = %+v, want zero", got)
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
			t.Errorf("duplicate TrackReInviteAck() channel = %v, want the current one", dup)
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

		before := dlg.RemoteCSeq()
		if err := dlg.RecvRequest(t.Context(), sip.NewRequestEnvelope(inv)); err == nil {
			t.Fatal("Dialog.RecvRequest() without transaction error = nil, want the transaction inspection error")
		}
		if calls != 0 {
			t.Errorf("re-INVITE hook calls = %d, want 0", calls)
		}
		if after := dlg.RemoteCSeq(); after != before {
			t.Errorf("Dialog.RemoteCSeq() after tx-less ingress = %d, want unchanged %d", after, before)
		}
	})
}
