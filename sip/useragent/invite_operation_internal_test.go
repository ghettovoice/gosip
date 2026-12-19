package useragent

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
)

// offerSpy is a negotiator double that records MakeOffer invocations and
// can suspend inside the call until the operation context ends or the
// test releases it. With observeCancel the suspended call reports the
// context error; otherwise it still returns a complete offer. MakeAnswer
// returns the configured answer pair, and onAnswer hooks the validation
// callback when set.
type offerSpy struct {
	calls         atomic.Int32
	err           error
	answer        Body
	answerErr     error
	onAnswer      func(context.Context, dialog.ID, Body) error
	entered       chan struct{}
	release       chan struct{}
	observeCancel bool
}

func (s *offerSpy) MakeOffer(ctx context.Context) (Body, error) {
	s.calls.Add(1)
	if s.entered != nil {
		close(s.entered)
		select {
		case <-ctx.Done():
			if s.observeCancel {
				return Body{}, ctx.Err()
			}
		case <-s.release:
		}
	}
	if s.err != nil {
		return Body{}, s.err
	}
	return Body{Data: []byte("v=0 spy"), ContentType: "application/sdp"}, nil
}

func (s *offerSpy) MakeAnswer(context.Context, dialog.ID, Body) (Body, error) {
	return s.answer, s.answerErr
}

func (s *offerSpy) OnAnswer(ctx context.Context, id dialog.ID, b Body) error {
	if s.onAnswer != nil {
		return s.onAnswer(ctx, id, b)
	}
	return nil
}

// TestUserAgent_InviteRejectsBeforeMakeOffer covers operation admission
// preceding every negotiator callback: a sealed or never-initialized
// agent rejects the invite before MakeOffer runs.
func TestUserAgent_InviteRejectsBeforeMakeOffer(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		ua   func(tb testing.TB) *UserAgent
	}{
		{
			"closed agent",
			func(tb testing.TB) *UserAgent {
				tb.Helper()

				ua, err := New(Options{AOR: sessAOR(tb)})
				if err != nil {
					tb.Fatalf("New() error = %v, want nil", err)
				}
				if err := ua.Close(); err != nil {
					tb.Fatalf("UserAgent.Close() error = %v, want nil", err)
				}
				return ua
			},
		},
		{
			"zero agent",
			func(testing.TB) *UserAgent { return &UserAgent{} },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ua := tc.ua(t)
			spy := &offerSpy{}
			ctx := sip.ContextWithElement(t.Context(), &sip.Element{})
			op, err := ua.Invite(ctx, testInviteTarget(t), InviteOptions{Negotiator: spy})
			if !errors.Is(err, ErrClosed) {
				t.Fatalf("UserAgent.Invite() error = %v, want %v", err, ErrClosed)
			}
			if op != nil {
				t.Fatalf("UserAgent.Invite() op = %v, want nil", op)
			}
			if got := spy.calls.Load(); got != 0 {
				t.Fatalf("spy.MakeOffer calls = %d, want 0", got)
			}
		})
	}
}

// TestUserAgent_InviteShutdownCancelsMakeOffer covers a lifecycle seal
// landing while the synchronous offer preparation is in flight: the seal
// cancels the operation context, Invite reports the classified
// cancellation, returns no operation, and the admitted worker is
// released so the shutdown drain can finish.
func TestUserAgent_InviteShutdownCancelsMakeOffer(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		// observeCancel makes MakeOffer report the context error;
		// without it the spy still returns a complete offer after the
		// seal, and the canceled operation must not publish either way.
		observeCancel bool
	}{
		{name: "canceled offer", observeCancel: true},
		{name: "offer returned after seal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			spy := &offerSpy{
				entered:       make(chan struct{}),
				release:       make(chan struct{}),
				observeCancel: tc.observeCancel,
			}
			t.Cleanup(func() { close(spy.release) })

			ua, err := New(Options{AOR: sessAOR(t), Negotiator: spy})
			if err != nil {
				t.Fatalf("New() error = %v, want nil", err)
			}
			if err := ua.Start(t.Context()); err != nil {
				t.Fatalf("UserAgent.Start() error = %v, want nil", err)
			}
			t.Cleanup(func() { _ = ua.Close() })
			t.Cleanup(func() { _ = ua.Close() })

			type inviteResult struct {
				op  *InviteOperation
				err error
			}
			res := make(chan inviteResult, 1)
			ctx := sip.ContextWithElement(t.Context(), &sip.Element{})
			go func() {
				op, err := ua.Invite(ctx, testInviteTarget(t))
				res <- inviteResult{op: op, err: err}
			}()

			testutil.WaitClosed(t, spy.entered, "MakeOffer entrance")
			shutCtx, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			if err := ua.Shutdown(shutCtx); err != nil {
				t.Fatalf("UserAgent.Shutdown() error = %v, want nil", err)
			}
			got := testutil.WaitResult(t, res, "Invite result")
			if !errors.Is(got.err, ErrCanceled) {
				t.Fatalf("UserAgent.Invite() error = %v, want %v", got.err, ErrCanceled)
			}
			if got.op != nil {
				t.Fatalf("UserAgent.Invite() op = %v, want nil", got.op)
			}
		})
	}
}

// TestUserAgent_InviteFailedPreparationReleasesWorker covers an
// admitted operation whose synchronous offer preparation fails: the
// error propagates, no operation is returned, and the admitted worker
// is released so the drain observes a clean agent.
func TestUserAgent_InviteFailedPreparationReleasesWorker(t *testing.T) {
	t.Parallel()

	ua, err := New(Options{
		AOR:        sessAOR(t),
		Negotiator: &offerSpy{err: errors.Error("offer refused")},
	})
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}
	if err := ua.Start(t.Context()); err != nil {
		t.Fatalf("UserAgent.Start() error = %v, want nil", err)
	}
	t.Cleanup(func() { _ = ua.Close() })
	ctx := sip.ContextWithElement(t.Context(), &sip.Element{})
	op, err := ua.Invite(ctx, testInviteTarget(t))
	if err == nil {
		t.Fatal("UserAgent.Invite() error = nil, want the preparation failure")
	}
	if op != nil {
		t.Fatalf("UserAgent.Invite() op = %v, want nil", op)
	}
	if err := ua.Shutdown(t.Context()); err != nil {
		t.Fatalf("UserAgent.Shutdown() error = %v, want nil", err)
	}
}

// testInviteTarget returns a URI usable as the INVITE target.
func testInviteTarget(tb testing.TB) *sip.URI {
	tb.Helper()
	u := &sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("bob.example.test")}
	return u
}
