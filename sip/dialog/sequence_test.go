package dialog_test

import (
	"testing"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/header"
)

func TestDialog_ValidateRequest(t *testing.T) {
	t.Parallel()

	invite, _ := newInvite(t)
	res200B := newInviteRes(t, invite, sip.ResponseStatusOK, "fork-b")
	uas, err := dialog.NewUAS(newElem(t), invite, res200B)
	if err != nil {
		t.Fatalf("NewUAS() error = %v, want nil", err)
	}

	// The remote baseline seeds from the INVITE; a greater number
	// advances it, an equal retransmission changes nothing, and a lower
	// number is stale and leaves state untouched.
	stale49 := newDiagReq(t, uas.ID(), sip.RequestMethodBye, 49)
	bye50 := newDiagReq(t, uas.ID(), sip.RequestMethodBye, 50)
	if err := uas.ValidateRequest(bye50); err != nil {
		t.Fatalf("Dialog.ValidateRequest(seq 50) on uas error = %v, want nil", err)
	}
	if got, want := uas.RemoteCSeq(), uint(50); got != want {
		t.Fatalf("uas Dialog.RemoteCSeq() = %d, want %d", got, want)
	}
	if err := uas.ValidateRequest(bye50); err != nil {
		t.Fatalf("Dialog.ValidateRequest(equal 50) on uas error = %v, want nil", err)
	}
	if err := uas.ValidateRequest(stale49); !errors.Is(err, dialog.ErrCSeqOutOfOrder) {
		t.Errorf("Dialog.ValidateRequest(stale 49) on uas error = %v, want %v", err, dialog.ErrCSeqOutOfOrder)
	}
	if got, want := uas.RemoteCSeq(), uint(50); got != want {
		t.Errorf("uas Dialog.RemoteCSeq() = %d, want %d", got, want)
	}

	// On a UAC dialog the remote baseline starts unset.
	uac, err := dialog.NewUAC(newElem(t), invite, res200B)
	if err != nil {
		t.Fatalf("NewUAC() error = %v, want nil", err)
	}
	// A CSeq method that does not exactly match the request line is
	// malformed, not a sequence event.
	badMethod := newDiagReq(t, uac.ID(), sip.RequestMethodBye, 900)
	badMethod.Headers.Set(&header.CSeq{SeqNum: 900, Method: sip.RequestMethodInfo})
	if err := uac.ValidateRequest(badMethod); !errors.Is(err, dialog.ErrInvalidMessage) {
		t.Errorf("Dialog.ValidateRequest(mismatched CSeq method) on uac error = %v, want %v", err, dialog.ErrInvalidMessage)
	}
	// A well-formed request from another fork is not ours.
	if err := uac.ValidateRequest(newDiagReq(t, dialog.ID{
		CallID:    testCallID,
		LocalTag:  "alice",
		RemoteTag: "fork-x",
	}, sip.RequestMethodBye, 900)); !errors.Is(err, dialog.ErrMismatch) {
		t.Errorf("Dialog.ValidateRequest(foreign tag) on uac error = %v, want %v", err, dialog.ErrMismatch)
	}
	// The first valid matched number initializes the baseline.
	if err := uac.ValidateRequest(newDiagReq(t, uac.ID(), sip.RequestMethodBye, 5)); err != nil {
		t.Fatalf("Dialog.ValidateRequest(seq 5) on uac error = %v, want nil", err)
	}
	if got, want := uac.RemoteCSeq(), uint(5); got != want {
		t.Fatalf("uac Dialog.RemoteCSeq() = %d, want %d", got, want)
	}

	malformed := map[string]*sip.Request{
		"nil request": nil,
		"duplicate CSeq": func() *sip.Request {
			req := newDiagReq(t, uac.ID(), sip.RequestMethodBye, 6)
			req.Headers.Append(&header.CSeq{SeqNum: 6, Method: sip.RequestMethodBye})
			return req
		}(),
		"missing CSeq": func() *sip.Request {
			req := newDiagReq(t, uac.ID(), sip.RequestMethodBye, 6)
			req.Headers.Delete("CSeq")
			return req
		}(),
		"zero CSeq": func() *sip.Request {
			req := newDiagReq(t, uac.ID(), sip.RequestMethodBye, 6)
			req.Headers.Set(&header.CSeq{SeqNum: 0, Method: sip.RequestMethodBye})
			return req
		}(),
		"untyped CSeq": func() *sip.Request {
			req := newDiagReq(t, uac.ID(), sip.RequestMethodBye, 6)
			req.Headers[sip.CanonicHeaderName("CSeq")] = []sip.Header{header.MaxForwards(70)}
			return req
		}(),
	}
	for name, req := range malformed {
		if err := uac.ValidateRequest(req); !errors.Is(err, dialog.ErrInvalidMessage) {
			t.Errorf("Dialog.ValidateRequest(%s) on uac error = %v, want %v", name, err, dialog.ErrInvalidMessage)
		}
	}

	// ACK and CANCEL carry their own sequence semantics and never enter
	// remote CSeq accounting.
	for _, mtd := range []sip.RequestMethod{sip.RequestMethodAck, "ack", sip.RequestMethodCancel, "Cancel"} {
		req := newDiagReq(t, uac.ID(), mtd, 6)
		if err := uac.ValidateRequest(req); !errors.Is(err, dialog.ErrUnsupportedMethod) {
			t.Errorf("Dialog.ValidateRequest(%v) on uac error = %v, want %v", mtd, err, dialog.ErrUnsupportedMethod)
		}
	}
	if got := uac.RemoteCSeq(); got != 5 {
		t.Errorf("uac Dialog.RemoteCSeq() = %d, want 5 (ACK/CANCEL and malformed requests consume nothing)", got)
	}

	// A valid matched request after termination is refused.
	if err := uac.Terminate(t.Context(), nil); err != nil {
		t.Fatalf("Dialog.Terminate() on uac error = %v, want nil", err)
	}
	if err := uac.ValidateRequest(newDiagReq(t, uac.ID(), sip.RequestMethodBye, 6)); !errors.Is(err, dialog.ErrTerminated) {
		t.Errorf("Dialog.ValidateRequest() on terminated dialog error = %v, want %v", err, dialog.ErrTerminated)
	}
}
