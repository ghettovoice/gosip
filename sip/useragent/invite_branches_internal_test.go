package useragent

import (
	"testing"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
)

// TestInviteOperation_PrepareAckFinishesBranch covers a usable branch
// whose confirmation cannot produce a matching ACK: prepareAck fails the
// branch and finishes its dialog locally so no registration or live
// state survives the failed build.
func TestInviteOperation_PrepareAckFinishesBranch(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		register bool
	}{
		{name: "unregistered branch"},
		{name: "registered branch"},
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
				elm:    elm,
				sb:     newSessBranch(uac, elm),
				usable: true,
			}

			// A confirmation carrying another endpoint's tag can never
			// produce a matching ACK: the real builder rejects it.
			bad, err := inv.NewResponse(sip.ResponseStatusOK, sip.ResponseOptions{
				LocalTag: "carol",
				Headers: make(sip.Headers).Set(header.Contact{
					{URI: &sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("bob.example.test")}},
				}),
			})
			if err != nil {
				t.Fatalf("sip.Request.NewResponse(200) error = %v, want nil", err)
			}
			ev := inviteAttemptEvent{req: sip.NewRequestEnvelope(inv)}

			op := &InviteOperation{}
			if ok := op.prepareAck(branch, ev, bad); ok {
				t.Fatal("InviteOperation.prepareAck() = true, want false for a mismatched confirmation")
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
			if !errors.Is(term.Error, dialog.ErrMismatch) {
				t.Fatalf("terminal outcome = %v, want %v", term.Error, dialog.ErrMismatch)
			}
			if tc.register {
				if got, ok := mng.LookupDialog(uac.ID()); ok {
					t.Fatalf("dialog.Manager.LookupDialog() = %v, true, want the route retired", got)
				}
			}
		})
	}
}
