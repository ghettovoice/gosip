package dialog_test

import (
	"testing"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/pkg/errclass"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
)

// TestErrorClasses verifies that errors produced by natural public
// operations keep their sentinel, the dialog domain class, and their
// element/message/common classes through wrapping and joining.
func TestErrorClasses(t *testing.T) {
	t.Parallel()

	invite, _ := newInvite(t)
	res200B := newInviteRes(t, invite, sip.ResponseStatusOK, "fork-b")

	dlg, err := dialog.NewUAC(newElem(t), invite, res200B)
	if err != nil {
		t.Fatalf("dialog.NewUAC() error = %v, want nil", err)
	}
	var mng dialog.Manager
	if err := mng.RegisterDialog(dlg); err != nil {
		t.Fatalf("mng.RegisterDialog() error = %v, want nil", err)
	}
	dup, err := dialog.NewUAC(newElem(t), invite, res200B)
	if err != nil {
		t.Fatalf("dialog.NewUAC() error = %v, want nil", err)
	}
	res404 := newInviteRes(t, invite, sip.ResponseStatusNotFound, "fork-b")

	tests := []struct {
		name     string
		sentinel error
		newErr   func(tb testing.TB) error
		classes  []error
		conflict bool
		closed   bool
	}{
		{
			name:     "missing element",
			sentinel: dialog.ErrMissingElement,
			newErr: func(tb testing.TB) error {
				tb.Helper()
				_, err := dialog.NewUAC(nil, invite, res200B)
				return err
			},
			classes: []error{sip.ErrClassElement},
		},
		{
			name:     "invalid message",
			sentinel: dialog.ErrInvalidMessage,
			newErr: func(tb testing.TB) error {
				tb.Helper()
				_, err := dialog.NewUAC(newElem(tb), nil, res200B)
				return err
			},
			classes: []error{sip.ErrClassMessage},
		},
		{
			name:     "non-establishing response",
			sentinel: dialog.ErrNotEstablishing,
			newErr: func(tb testing.TB) error {
				tb.Helper()
				_, err := dialog.NewUAC(newElem(tb), invite, res404)
				return err
			},
			classes: []error{sip.ErrClassMessage},
		},
		{
			name:     "mismatched confirmation",
			sentinel: dialog.ErrMismatch,
			newErr: func(tb testing.TB) error {
				tb.Helper()
				other := newInviteRes(tb, invite, sip.ResponseStatusOK, "carol")
				_, err := dlg.NewAck(invite, other)
				return err
			},
			classes: []error{sip.ErrClassMessage},
		},
		{
			name:     "unsupported method",
			sentinel: dialog.ErrUnsupportedMethod,
			newErr: func(tb testing.TB) error {
				tb.Helper()
				_, err := dlg.Request(tb.Context(), sip.RequestMethodBye)
				return err
			},
			classes: []error{sip.ErrClassMessage},
		},
		{
			name:     "cseq out of order",
			sentinel: dialog.ErrCSeqOutOfOrder,
			newErr: func(tb testing.TB) error {
				tb.Helper()

				uas, err := dialog.NewUAS(newElem(tb), invite, res200B)
				if err != nil {
					tb.Fatalf("dialog.NewUAS() error = %v, want nil", err)
				}

				callerURI := &sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("alice.example.test")}
				calleeURI := &sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("example.test")}
				req, err := sip.NewRequest(sip.RequestMethodInfo, calleeURI, callerURI, calleeURI, sip.RequestOptions{
					CallID:    testCallID,
					LocalTag:  "alice",
					RemoteTag: "fork-b",
					SeqNum:    41,
				})
				if err != nil {
					tb.Fatalf("sip.NewRequest() error = %v, want nil", err)
				}
				return uas.RecvRequest(tb.Context(), sip.NewRequestEnvelope(req))
			},
			classes: []error{sip.ErrClassMessage},
		},
		{
			name:     "invalid state",
			sentinel: dialog.ErrInvalidState,
			newErr: func(tb testing.TB) error {
				tb.Helper()

				uas, err := dialog.NewUAS(newElem(tb), invite, res200B)
				if err != nil {
					tb.Fatalf("dialog.NewUAS() error = %v, want nil", err)
				}
				_, err = uas.NewAck(invite, res200B)
				return err
			},
		},
		{
			name:     "terminated dialog",
			sentinel: dialog.ErrTerminated,
			newErr: func(tb testing.TB) error {
				tb.Helper()

				dlg, err := dialog.NewUAC(newElem(tb), invite, res200B)
				if err != nil {
					tb.Fatalf("dialog.NewUAC() error = %v, want nil", err)
				}

				var mng2 dialog.Manager
				if err := mng2.RegisterDialog(dlg); err != nil {
					tb.Fatalf("mng2.RegisterDialog() error = %v, want nil", err)
				}

				env := sip.NewRequestEnvelope(newInboundReq(tb, "fork-b", sip.RequestMethodBye, 1))
				_ = dlg.RecvRequest(tb.Context(), env)
				_, err = dlg.Request(tb.Context(), sip.RequestMethodInfo)
				return err
			},
			closed: true,
		},
		{
			name:     "invalid registration",
			sentinel: dialog.ErrInvalidRegistration,
			newErr: func(tb testing.TB) error {
				tb.Helper()
				var mng2 dialog.Manager
				return mng2.RegisterDialog(nil)
			},
			classes: []error{sip.ErrClassElement},
		},
		{
			name:     "duplicate registration",
			sentinel: dialog.ErrDuplicateRegistration,
			newErr: func(tb testing.TB) error {
				tb.Helper()
				return mng.RegisterDialog(dup)
			},
			classes:  []error{sip.ErrClassElement},
			conflict: true,
		},
		{
			name:     "closed manager",
			sentinel: dialog.ErrManagerClosed,
			newErr: func(tb testing.TB) error {
				tb.Helper()

				var mng2 dialog.Manager
				if err := mng2.Close(); err != nil {
					tb.Fatalf("mng2.Close() error = %v, want nil", err)
				}

				dlg, err := dialog.NewUAC(newElem(tb), invite, res200B)
				if err != nil {
					tb.Fatalf("dialog.NewUAC() error = %v, want nil", err)
				}
				return mng2.RegisterDialog(dlg)
			},
			classes: []error{sip.ErrClassElement},
			closed:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := errors.Join(errors.Wrap(tt.newErr(t)), errors.New("unrelated"))
			if !errors.Is(err, tt.sentinel) {
				t.Fatalf("joined produced error = %v, want %v", err, tt.sentinel)
			}
			if !dialog.IsError(err) {
				t.Fatalf("joined produced error = %v, want a dialog-classified error", err)
			}

			for _, cls := range tt.classes {
				if !errors.Is(err, cls) {
					t.Fatalf("joined produced error = %v, want class %v", err, cls)
				}
			}

			if got := errclass.IsConflict(err); got != tt.conflict {
				t.Fatalf("errclass.IsConflict(joined error) = %v, want %v", got, tt.conflict)
			}
			if got := errclass.IsClosed(err); got != tt.closed {
				t.Fatalf("errclass.IsClosed(joined error) = %v, want %v", got, tt.closed)
			}
		})
	}
}
