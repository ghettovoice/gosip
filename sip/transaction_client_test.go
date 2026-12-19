package sip_test

import (
	"context"
	"net/netip"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/internal/siptest"
)

type stubClnTransp struct {
	*siptest.RecordingClientTransport
}

func newStubClnTransp(reliable bool) *stubClnTransp {
	return &stubClnTransp{RecordingClientTransport: siptest.NewRecordingClientTransport(reliable)}
}

func (tp *stubClnTransp) waitSendReq(tb testing.TB) siptest.SendRequestCall {
	tb.Helper()
	return testutil.WaitResult(tb, tp.SentRequests(), "request send call")
}

func (tp *stubClnTransp) ensureNoSendReq(tb testing.TB) {
	tb.Helper()

	tmr := time.NewTimer(1 * time.Second)
	defer tmr.Stop()

	select {
	case call := <-tp.SentRequests():
		var mtd sip.RequestMethod
		if call.Request != nil {
			mtd = call.Request.Method()
		}

		tb.Fatalf("unexpected request send call with method %v", mtd)
	case <-tmr.C:
	}
}

func (tp *stubClnTransp) drainSendReqs() {
	for {
		select {
		case <-tp.SentRequests():
		default:
			return
		}
	}
}

func startClnTx(tb testing.TB, tx sip.ClientTransaction) {
	tb.Helper()

	if err := tx.Start(tb.Context()); err != nil {
		tb.Fatalf("ClientTransaction.Start() error = %v, want nil", err)
	}
}

func assertResStatus(tb testing.TB, resCh <-chan *sip.ResponseEnvelope, want sip.ResponseStatus) {
	tb.Helper()

	select {
	case res := <-resCh:
		if res.Status() != want {
			tb.Fatalf("res.Status = %v, want %v", res.Status(), want)
		}
	case <-time.After(100 * time.Millisecond):
		tb.Fatalf("response wait timeout, want %v", want)
	}
}

func TestClientTransaction_Start_TerminateInCallbackSuppressesSend(t *testing.T) {
	t.Parallel()

	laddr := netip.MustParseAddrPort("11.11.11.11:5070")
	raddr := netip.MustParseAddrPort("55.55.55.55:5060")
	tests := []struct {
		name string
		new  func(t *testing.T) (*stubClnTransp, startableTransact)
	}{
		{
			"invite",
			func(t *testing.T) (*stubClnTransp, startableTransact) {
				t.Helper()

				tp := newStubClnTransp(false)
				tx, err := sip.NewInviteClientTransaction(
					newOutInviteReq(t, "UDP", sip.MagicCookie+".lc-term-inv", laddr, raddr), tp,
				)
				if err != nil {
					t.Fatalf("NewInviteClientTransaction() error = %v, want nil", err)
				}
				return tp, tx
			},
		},
		{
			"non-invite",
			func(t *testing.T) (*stubClnTransp, startableTransact) {
				t.Helper()

				tp := newStubClnTransp(false)
				tx, err := sip.NewNonInviteClientTransaction(
					newOutNonInviteReq(t, "UDP", sip.MagicCookie+".lc-term-non", laddr, raddr), tp,
				)
				if err != nil {
					t.Fatalf("NewNonInviteClientTransaction() error = %v, want nil", err)
				}
				return tp, tx
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				tp, tx := tt.new(t)
				tx.BindStartHandler(sip.TransactionStartHandlerFunc(
					func(hdlrCtx context.Context) {
						if err := tx.Terminate(hdlrCtx, errors.ErrorWrap("from callback")); err != nil {
							t.Errorf("startableTransact.Terminate() in start callback error = %v", err)
						}
					},
				))

				if err := tx.Start(ctx); !errors.Is(err, sip.ErrTransactionActionNotAllowed) {
					t.Fatalf("startableTransact.Start() error = %v, want %v", err, sip.ErrTransactionActionNotAllowed)
				}
				if !tx.Started() {
					t.Fatal("startableTransact.Started() = false, want true")
				}
				if got := tx.State(); got != sip.TransactionStateTerminated {
					t.Fatalf("startableTransact.State() = %v, want %v", got, sip.TransactionStateTerminated)
				}
				tp.ensureNoSendReq(t)

				var snap *sip.ClientTransactionSnapshot
				switch tx := tx.(type) {
				case *sip.InviteClientTransaction:
					snap = mustClnTxSnap(t, tx)
				case *sip.NonInviteClientTransaction:
					snap = mustClnTxSnap(t, tx)
				default:
					t.Fatalf("unexpected tx type %T", tx)
				}
				if snap.TimerA != nil || snap.TimerB != nil || snap.TimerE != nil || snap.TimerF != nil {
					t.Fatalf("timers armed after terminate-in-start callback: %+v", snap)
				}
			})
		})
	}
}

func TestRestoreClientTransaction_Dispatch(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		typ     sip.TransactionType
		want    sip.ClientTransaction
		wantErr bool
	}{
		{name: "invite", typ: sip.TransactionTypeClientInvite, want: (*sip.InviteClientTransaction)(nil)},
		{name: "non-invite", typ: sip.TransactionTypeClientNonInvite, want: (*sip.NonInviteClientTransaction)(nil)},
		{name: "nil snapshot", wantErr: true},
		{name: "server invite", typ: sip.TransactionTypeServerInvite, wantErr: true},
		{name: "server non-invite", typ: sip.TransactionTypeServerNonInvite, wantErr: true},
		{name: "unknown type", typ: sip.TransactionType(255), wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				local := netip.MustParseAddrPort("11.11.11.11:5070")
				remote := netip.MustParseAddrPort("55.55.55.55:5060")
				var snap *sip.ClientTransactionSnapshot
				switch tt.typ {
				case sip.TransactionTypeClientInvite:
					req := newOutInviteReq(t, "UDP", sip.MagicCookie+".dispatch-inv", local, remote)
					tx, err := sip.NewInviteClientTransaction(req, newStubClnTransp(false))
					if err != nil {
						t.Fatalf("NewInviteClientTransaction() error = %v, want nil", err)
					}
					registerTxCleanup(t, tx)
					startClnTx(t, tx)
					snap = mustClnTxSnap(t, tx)
				case sip.TransactionTypeClientNonInvite:
					req := newOutNonInviteReq(t, "UDP", sip.MagicCookie+".dispatch-ni", local, remote)
					tx, err := sip.NewNonInviteClientTransaction(req, newStubClnTransp(false))
					if err != nil {
						t.Fatalf("NewNonInviteClientTransaction() error = %v, want nil", err)
					}
					registerTxCleanup(t, tx)
					startClnTx(t, tx)
					snap = mustClnTxSnap(t, tx)
				default:
					if tt.typ != 0 {
						snap = &sip.ClientTransactionSnapshot{Type: tt.typ}
					}
				}

				got, err := sip.RestoreClientTransaction(snap, newStubClnTransp(false))
				if tt.wantErr {
					if !errors.Is(err, sip.ErrInvalidTransactionSnapshot) {
						t.Fatalf("RestoreClientTransaction() error = %v, want %v", err, sip.ErrInvalidTransactionSnapshot)
					}
					if got != nil {
						t.Fatalf("RestoreClientTransaction() = %T, want nil", got)
					}
					return
				}
				if err != nil {
					t.Fatalf("RestoreClientTransaction() error = %v, want nil", err)
				}
				registerTxCleanup(t, got)
				if reflect.TypeOf(got) != reflect.TypeOf(tt.want) {
					t.Fatalf("RestoreClientTransaction() = %T, want %T", got, tt.want)
				}
			})
		})
	}
}

func TestClientTransactionKey_RoundTripBinary(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		key  sip.ClientTransactionKey
	}{
		{"standard", sip.ClientTransactionKey{Branch: "z9hG4bK-123", Method: "INVITE"}},
		{"lowercase method", sip.ClientTransactionKey{Branch: "z9hG4bK-abc", Method: "invite"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			original := tt.key
			data, err := original.MarshalBinary()
			if err != nil {
				t.Fatalf("ClientTransactionKey.MarshalBinary() error = %v", err)
			}

			if len(data) == 0 {
				t.Fatalf("ClientTransactionKey.MarshalBinary() = %v, want non-empty", data)
			}

			var restored sip.ClientTransactionKey
			if err := restored.UnmarshalBinary(data); err != nil {
				t.Fatalf("ClientTransactionKey.UnmarshalBinary(data) error = %v, want nil", err)
			}

			// Compare with canonical form (method uppercased)
			if !original.Canonic().Equal(&restored) {
				t.Fatalf("round-trip mismatch: got %+v, want %+v", restored, original.Canonic())
			}
		})
	}
}

func TestClientTransactionKey_UnmarshalBinary_Invalid(t *testing.T) {
	t.Parallel()

	var key sip.ClientTransactionKey
	if err := key.UnmarshalBinary([]byte{0x03}); err == nil {
		t.Fatalf("ClientTransactionKey.UnmarshalBinary([]byte{0x03}) = nil, want error")
	}
}
