package useragent

import (
	"testing"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
)

// A handler may already have confirmed an early dialog before the UA sees
// the first 2xx. Correlation still precedes ACK preparation on that leg.
func TestInviteOperation_PrepareAckFinishesBranch(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		register bool
		mismatch bool
		wantErr  error
	}{
		{name: "unregistered invalid answer", wantErr: dialog.ErrInvalidMessage},
		{name: "registered invalid answer", register: true, wantErr: dialog.ErrInvalidMessage},
		{name: "already confirmed mismatch", register: true, mismatch: true, wantErr: dialog.ErrMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			elm := &sip.Element{}
			inv := sessInvite(t, "prepare-ack@example.test")
			resOK := sessInviteRes(t, inv, sip.ResponseStatusOK)
			uac, err := dialog.NewUAC(elm, inv, resOK)
			if err != nil {
				t.Fatalf("dialog.NewUAC() error = %v, want nil", err)
			}

			var mng dialog.Manager
			if tc.register {
				if err := mng.RegisterDialog(uac); err != nil {
					t.Fatalf("dialog.Manager.RegisterDialog() error = %v, want nil", err)
				}
			}

			branch := &inviteBranch{
				sb:     newSessBranch(uac),
				usable: true,
			}

			op := &InviteOperation{}
			if !tc.mismatch {
				branch.ackOpts = dialog.RequestOptions{Body: []byte("answer without Content-Type")}
				if op.prepareAck(branch) {
					t.Fatal("InviteOperation.prepareAck() = true, want false for invalid answer")
				}
			} else {
				bad, err := inv.NewResponse(sip.ResponseStatusOK, sip.ResponseOptions{
					LocalTag: "carol",
					Headers: make(sip.Headers).Set(header.Contact{
						{URI: &sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("bob.example.test")}},
					}),
				})
				if err != nil {
					t.Fatalf("sip.Request.NewResponse(200) error = %v, want nil", err)
				}
				if op.confirm(branch, bad) {
					t.Fatal("InviteOperation.confirm() = true, want false for a mismatched confirmation")
				}
			}
			if !branch.failed.Load() {
				t.Error("branch.failed = false, want true after a failed ACK build")
			}
			select {
			case <-uac.Done():
			default:
				t.Fatal("dialog still live after a failed ACK build, want finished")
			}
			term, ok := dialogcore.TerminalResult(uac)
			if !ok {
				t.Fatal("dialog has no committed terminal result, want finish")
			}
			if !errors.Is(term.Error, tc.wantErr) {
				t.Fatalf("terminal outcome = %v, want %v", term.Error, tc.wantErr)
			}
			if tc.register {
				if got, ok := mng.LookupDialog(uac.ID()); ok {
					t.Fatalf("dialog.Manager.LookupDialog() = %v, true, want the route retired", got)
				}
			}
		})
	}
}
