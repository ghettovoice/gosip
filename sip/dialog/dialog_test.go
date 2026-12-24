package dialog_test

import (
	"encoding/json"
	"maps"
	"slices"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/header"
)

func TestDialog_Accessors(t *testing.T) {
	t.Parallel()

	invite, _ := newInvite(t)
	res180B := newInviteRes(t, invite, sip.ResponseStatusRinging, "fork-b")
	res200B := newInviteRes(t, invite, sip.ResponseStatusOK, "fork-b")
	res180B.Headers.Set(header.RecordRoute{{URI: looseRouteURI()}})
	res200B.Headers.Set(header.RecordRoute{{URI: looseRouteURI()}})
	early, err := dialog.NewUAC(newElem(t), invite, res180B)
	if err != nil {
		t.Fatalf("NewUAC(180) error = %v, want nil", err)
	}
	if got := early.State(); got != dialog.StateEarly {
		t.Fatalf("Dialog.State() before confirmation = %v, want %v", got, dialog.StateEarly)
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 32 {
				_ = early.State()
				loc, rmt := early.Local(), early.Remote()
				loc.Params.Set("tag", "tampered")
				rmt.Params.Set("tag", "tampered")
				if routes := early.RouteSet(); len(routes) != 0 {
					if hop, ok := routes[0].URI.(*sip.URI); ok {
						hop.Addr = sip.MakeHostAddr("evil.example.test")
					}
				}
				if trgt := early.RemoteTarget(); trgt != nil {
					trgt.Addr = sip.MakeHostAddr("evil.example.test")
				}
			}
		})
	}
	wg.Go(func() {
		if _, err := early.Confirm(res200B); err != nil {
			t.Errorf("Dialog.Confirm() error = %v, want nil", err)
		}
	})
	wg.Wait()

	if got := early.State(); got != dialog.StateConfirmed {
		t.Fatalf("Dialog.State() = %v, want %v", got, dialog.StateConfirmed)
	}
	if got := early.Role(); got != dialog.RoleUAC {
		t.Fatalf("Dialog.Role() = %v, want %v", got, dialog.RoleUAC)
	}
	if got := early.LocalCSeq(); got != testInviteSeq {
		t.Fatalf("Dialog.LocalCSeq() = %d, want %d", got, testInviteSeq)
	}
	if got := early.RemoteCSeq(); got != 0 {
		t.Fatalf("Dialog.RemoteCSeq() = %d, want 0", got)
	}
	if tag, _ := early.Local().Tag(); tag != "alice" {
		t.Fatalf("Dialog.Local() tag after mutation = %q, want alice", tag)
	}
	if tag, _ := early.Remote().Tag(); tag != "fork-b" {
		t.Fatalf("Dialog.Remote() tag after mutation = %q, want fork-b", tag)
	}
	routes := early.RouteSet()
	if len(routes) != 1 {
		t.Fatalf("len(Dialog.RouteSet()) = %d, want 1", len(routes))
	}
	if hop, ok := routes[0].URI.(*sip.URI); !ok || hop.Addr.Host() != "192.0.2.20" {
		t.Fatalf("Dialog.RouteSet()[0] after mutation = %v, want 192.0.2.20", routes[0].URI)
	}
	if got := early.RemoteTarget(); got == nil || got.Addr.Host() != "bob.example.test" {
		t.Fatalf("Dialog.RemoteTarget() after mutation = %v, want bob.example.test", got)
	}
	if err := early.Terminate(t.Context(), nil); err != nil {
		t.Fatalf("Dialog.Terminate() error = %v, want nil", err)
	}
	if got := early.State(); got != dialog.StateTerminated {
		t.Fatalf("Dialog.State() after termination = %v, want %v", got, dialog.StateTerminated)
	}
}

func TestDialog_Lifecycle(t *testing.T) {
	t.Parallel()

	invite, callerURI := newInvite(t)
	res180B := newInviteRes(t, invite, sip.ResponseStatusRinging, "fork-b")
	res200B := newInviteRes(t, invite, sip.ResponseStatusOK, "fork-b")
	res200C := newInviteRes(t, invite, sip.ResponseStatusOK, "fork-c")

	wantUAC := dialog.ID{CallID: testCallID, LocalTag: "alice", RemoteTag: "fork-b"}
	wantUAS := dialog.ID{CallID: testCallID, LocalTag: "fork-b", RemoteTag: "alice"}
	wantSeq := uint(testInviteSeq)

	// A direct tagged 2xx establishes a confirmed UAC dialog.
	uac, err := dialog.NewUAC(newElem(t), invite, res200B)
	if err != nil {
		t.Fatalf("NewUAC() error = %v, want nil", err)
	}
	if got := uac.ID(); got != wantUAC {
		t.Fatalf("Dialog.ID() on uac = %+v, want %+v", got, wantUAC)
	}
	uacSnap := observedState(uac)
	if uacSnap.State != dialog.StateConfirmed {
		t.Fatalf("uac Dialog.State() = %v, want %v", uacSnap.State, dialog.StateConfirmed)
	}
	if uacSnap.Role != dialog.RoleUAC {
		t.Fatalf("uac Dialog.Role() = %v, want %v", uacSnap.Role, dialog.RoleUAC)
	}
	if uacSnap.LocalCSeq != wantSeq {
		t.Fatalf("uac Dialog.LocalCSeq() = %d, want %d", uacSnap.LocalCSeq, wantSeq)
	}
	if uacSnap.RemoteCSeq != 0 {
		t.Fatalf("uac Dialog.RemoteCSeq() = %d, want 0 (unset)", uacSnap.RemoteCSeq)
	}
	if tag, _ := uacSnap.Local.Tag(); tag != "alice" {
		t.Fatalf("uac Dialog.Local() tag = %q, want %q", tag, "alice")
	}
	if tag, _ := uacSnap.Remote.Tag(); tag != "fork-b" {
		t.Fatalf("uac Dialog.Remote() tag = %q, want %q", tag, "fork-b")
	}

	// The same exchange establishes the reversed UAS identity, confirmed.
	uas, err := dialog.NewUAS(newElem(t), invite, res200B)
	if err != nil {
		t.Fatalf("NewUAS() error = %v, want nil", err)
	}
	if got := uas.ID(); got != wantUAS {
		t.Fatalf("Dialog.ID() on uas = %+v, want %+v", got, wantUAS)
	}
	uasSnap := observedState(uas)
	if uasSnap.State != dialog.StateConfirmed || uasSnap.Role != dialog.RoleUAS {
		t.Fatalf("dialog state on uas = %+v, want state %v and role %v", uasSnap, dialog.StateConfirmed, dialog.RoleUAS)
	}
	if uasSnap.RemoteCSeq != wantSeq {
		t.Fatalf("uas Dialog.RemoteCSeq() = %d, want %d", uasSnap.RemoteCSeq, wantSeq)
	}
	if uasSnap.LocalCSeq != 0 {
		t.Fatalf("uas Dialog.LocalCSeq() = %d, want 0 (unset)", uasSnap.LocalCSeq)
	}
	if tag, _ := uasSnap.Local.Tag(); tag != "fork-b" {
		t.Fatalf("uas Dialog.Local() tag = %q, want %q", tag, "fork-b")
	}

	// A tagged provisional on the same leg establishes an early dialog.
	early, err := dialog.NewUAC(newElem(t), invite, res180B)
	if err != nil {
		t.Fatalf("NewUAC(180) error = %v, want nil", err)
	}
	if got := early.State(); got != dialog.StateEarly {
		t.Fatalf("early Dialog.State() = %v, want %v", got, dialog.StateEarly)
	}
	if got := early.ID(); got != wantUAC {
		t.Fatalf("Dialog.ID() on early = %+v, want %+v", got, wantUAC)
	}

	// The matching 2xx confirms the early dialog exactly once; a repeated
	// 2xx and a late same-leg provisional are no-ops.
	if changed, err := early.Confirm(res200B); err != nil || !changed {
		t.Fatalf("Dialog.Confirm(2xx) on early = %v, %v, want true, nil", changed, err)
	}
	confirmedSnap := observedState(early)
	if confirmedSnap.State != dialog.StateConfirmed {
		t.Fatalf("early Dialog.State() after Confirm = %v, want %v", confirmedSnap.State, dialog.StateConfirmed)
	}
	if changed, err := early.Confirm(res200B); err != nil || changed {
		t.Fatalf("Dialog.Confirm(duplicate 2xx) on early = %v, %v, want false, nil", changed, err)
	}
	if changed, err := early.Confirm(res180B); err != nil || changed {
		t.Fatalf("Dialog.Confirm(late provisional) on early = %v, %v, want false, nil", changed, err)
	}
	assertSameSnap(t, confirmedSnap, observedState(early))

	// A well-formed response from another fork does not match this dialog
	// and commits nothing.
	if _, err := early.Confirm(res200C); !errors.Is(err, dialog.ErrMismatch) {
		t.Fatalf("Dialog.Confirm(fork-c 2xx) on early error = %v, want dialog.ErrMismatch", err)
	}
	assertSameSnap(t, confirmedSnap, observedState(early))

	// The other fork is an independent confirmed dialog.
	forkC, err := dialog.NewUAC(newElem(t), invite, res200C)
	if err != nil {
		t.Fatalf("NewUAC(fork-c 2xx) error = %v, want nil", err)
	}
	wantForkC := dialog.ID{CallID: testCallID, LocalTag: "alice", RemoteTag: "fork-c"}
	if got := forkC.ID(); got != wantForkC {
		t.Fatalf("Dialog.ID() on forkC = %+v, want %+v", got, wantForkC)
	}
	if got := forkC.State(); got != dialog.StateConfirmed {
		t.Fatalf("forkC Dialog.State() = %v, want %v", got, dialog.StateConfirmed)
	}

	// Termination is idempotent, sends nothing, and is local to the object.
	if err := early.Terminate(t.Context(), nil); err != nil {
		t.Fatalf("Dialog.Terminate() on early error = %v, want nil", err)
	}
	if err := early.Terminate(t.Context(), nil); err != nil {
		t.Fatalf("Dialog.Terminate() on early again error = %v, want nil (idempotent)", err)
	}
	if got := early.State(); got != dialog.StateTerminated {
		t.Fatalf("early Dialog.State() = %v, want %v", got, dialog.StateTerminated)
	}
	if got := early.ID(); got != wantUAC {
		t.Fatalf("Dialog.ID() on early after Terminate = %+v, want %+v", got, wantUAC)
	}
	if _, err := early.Confirm(res200B); !errors.Is(err, dialog.ErrTerminated) {
		t.Fatalf("Dialog.Confirm(after terminate) on early error = %v, want dialog.ErrTerminated", err)
	}
	if got := forkC.State(); got != dialog.StateConfirmed {
		t.Fatalf("forkC Dialog.State() = %v, want %v (sibling unaffected)", got, dialog.StateConfirmed)
	}
	if err := forkC.Terminate(t.Context(), nil); err != nil {
		t.Fatalf("Dialog.Terminate() on forkC error = %v, want nil (sibling unaffected)", err)
	}

	// In-dialog requests and the establishing response map back to the
	// role-relative dialog identity.
	bye := newInboundReq(t, "fork-b", sip.RequestMethodBye, 7)
	if got, err := dialog.IDFromRequest(bye); err != nil {
		t.Fatalf("IDFromRequest() error = %v, want nil", err)
	} else if got != wantUAC {
		t.Fatalf("IDFromRequest() = %+v, want %+v", got, wantUAC)
	}
	if got, err := dialog.IDFromResponse(res200B); err != nil {
		t.Fatalf("IDFromResponse() error = %v, want nil", err)
	} else if got != wantUAC {
		t.Fatalf("IDFromResponse() = %+v, want %+v", got, wantUAC)
	}

	// Tags compare byte for byte: a case-only change is another dialog.
	cased, err := dialog.IDFromRequest(newInboundReq(t, "Fork-B", sip.RequestMethodBye, 7))
	if err != nil {
		t.Fatalf("IDFromRequest(case changed) error = %v, want nil", err)
	}
	if cased == wantUAC {
		t.Fatalf("IDFromRequest(case changed) = %+v, want an ID different from %+v", cased, wantUAC)
	}

	// Mutating the input identity URI after construction cannot leak into
	// the dialog: parties were snapshotted at creation time.
	before := observedState(uac)
	callerURI.User = sip.MakeUserInfo("mallory")
	after := observedState(uac)
	if got := after.Local.URI; got == callerURI {
		t.Fatal("uac Dialog.Local().URI aliases the mutated input URI")
	}
	if !after.Local.Equal(before.Local) {
		t.Fatalf("uac Dialog.Local() after input URI mutation = %+v, want %+v", after.Local, before.Local)
	}

	// Mutating a returned snapshot cannot leak back into the dialog either.
	out := observedState(uac)
	out.Local.Params.Set("tag", "tampered")
	remoteURI, ok := out.Remote.URI.(*sip.URI)
	if !ok {
		t.Fatalf("uac Dialog.Remote().URI type = %T, want *sip.URI", out.Remote.URI)
	}
	remoteURI.Addr = sip.MakeHostAddr("evil.example.test")
	fresh := observedState(uac)
	if !fresh.Local.Equal(before.Local) || !fresh.Remote.Equal(before.Remote) {
		t.Fatalf("dialog state on uac after mutating a returned snapshot = %+v, want %+v", fresh, before)
	}
	if tag, _ := fresh.Local.Tag(); tag != "alice" {
		t.Fatalf("uac Dialog.Local() tag after mutation = %q, want %q", tag, "alice")
	}
}

func TestSnapshot_JSON(t *testing.T) {
	t.Parallel()

	dlg, _ := diagWithRoutes(t, header.RecordRoute{{URI: looseRouteURI()}})
	if err := dlg.Terminate(t.Context(), nil); err != nil {
		t.Fatalf("dialog.Dialog.Terminate() error = %v, want nil", err)
	}
	want, err := dlg.Snapshot()
	if err != nil {
		t.Fatalf("dialog.Dialog.Snapshot() on terminal error = %v, want nil", err)
	}
	if want.Version != 1 || want.Revision != 1 || want.Time.IsZero() {
		t.Fatalf("terminal snapshot version/revision/time = %d/%d/%v, want stamped v1", want.Version, want.Revision, want.Time)
	}
	if want.InitialInviteCSeq != testInviteSeq || want.TerminationReason != dialog.TerminationReasonExplicit {
		t.Fatalf("terminal snapshot invite/reason = %d/%v, want %d/%v",
			want.InitialInviteCSeq, want.TerminationReason, testInviteSeq, dialog.TerminationReasonExplicit)
	}
	if want.Restorable() {
		t.Fatal("terminal dialog.Snapshot.Restorable() = true, want false")
	}
	data, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("json.Marshal(dialog.Snapshot) error = %v, want nil", err)
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(data, &wire); err != nil {
		t.Fatalf("json.Unmarshal(snapshot object) error = %v, want nil", err)
	}
	wantKeys := []string{
		"acknowledged", "id", "initial_invite_cseq", "local", "local_cseq", "remote", "remote_cseq",
		"remote_target", "revision", "role", "route_set", "state", "termination_reason", "time", "version",
	}
	if diff := cmp.Diff(wantKeys, slices.Sorted(maps.Keys(wire))); diff != "" {
		t.Fatalf("snapshot JSON keys mismatch (-want +got):\n%s", diff)
	}
	var id map[string]string
	if err := json.Unmarshal(wire["id"], &id); err != nil {
		t.Fatalf("json.Unmarshal(snapshot ID) error = %v, want nil", err)
	}
	wantID := map[string]string{"call_id": testCallID, "local_tag": "alice", "remote_tag": "fork-b"}
	if diff := cmp.Diff(wantID, id); diff != "" {
		t.Errorf("snapshot JSON ID mismatch (-want +got):\n%s", diff)
	}
	var got dialog.Snapshot
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("json.Unmarshal(dialog.Snapshot) error = %v, want nil", err)
	}
	assertSameSnap(t, *want, got)
	want.Local.URI = nil
	want.Remote.URI = nil
	want.RemoteTarget.Addr = sip.MakeHostAddr("changed.example.test")
	want.RouteSet[0].URI = nil
	assertSameSnap(t, got, *mustSnapshot(t, dlg))
}

func TestDialog_EstablishmentValidation(t *testing.T) {
	t.Parallel()

	invite, _ := newInvite(t)
	res200B := newInviteRes(t, invite, sip.ResponseStatusOK, "fork-b")

	// An early dialog is the fixed endpoint for rejected confirmations:
	// every rejected Confirm must leave the dialog state untouched.
	early, err := dialog.NewUAC(newElem(t), invite, newInviteRes(t, invite, sip.ResponseStatusRinging, "fork-b"))
	if err != nil {
		t.Fatalf("NewUAC(180) error = %v, want nil", err)
	}

	t.Run("request", func(t *testing.T) {
		t.Parallel()

		tests := []struct {
			name  string
			build func(testing.TB) *sip.Request
			want  error
		}{
			{"nil request", func(testing.TB) *sip.Request { return nil }, dialog.ErrInvalidMessage},
			{
				"non-INVITE method",
				invCase(func(req *sip.Request) {
					req.Method = sip.RequestMethodBye
					setCSeqMethod(sip.RequestMethodBye)(req.Headers)
				}),
				dialog.ErrInvalidMessage,
			},
			{
				"lowercase method",
				invCase(func(req *sip.Request) {
					req.Method = "invite"
					setCSeqMethod("invite")(req.Headers)
				}),
				dialog.ErrInvalidMessage,
			},
			{"tagged initial To", invHdrs(setToTag("peer")), dialog.ErrInvalidMessage},
			{"missing Call-ID", invHdrs(delHdr("Call-ID")), dialog.ErrInvalidMessage},
			{"duplicate Call-ID", invHdrs(dupCallID), dialog.ErrInvalidMessage},
			{"whitespace Call-ID", invHdrs(setCallID(" ")), dialog.ErrInvalidMessage},
			{"missing From", invHdrs(delHdr("From")), dialog.ErrInvalidMessage},
			{"duplicate From", invHdrs(dupFromHdr), dialog.ErrInvalidMessage},
			{"missing From tag", invHdrs(dropFromTag), dialog.ErrInvalidMessage},
			{"empty From tag", invHdrs(setFromTag("")), dialog.ErrInvalidMessage},
			{"non-token From tag", invHdrs(setFromTag("bad tag")), dialog.ErrInvalidMessage},
			{"duplicate From tag", invHdrs(dupFromTag), dialog.ErrInvalidMessage},
			{"missing CSeq", invHdrs(delHdr("CSeq")), dialog.ErrInvalidMessage},
			{"duplicate CSeq", invHdrs(dupCSeq), dialog.ErrInvalidMessage},
			{"zero CSeq", invHdrs(setCSeqNum(0)), dialog.ErrInvalidMessage},
			{"overflow CSeq", invHdrs(setCSeqNum(1 << 31)), dialog.ErrInvalidMessage},
			{"non-INVITE CSeq", invHdrs(setCSeqMethod(sip.RequestMethodBye)), dialog.ErrInvalidMessage},
			{"wrong-typed CSeq", invHdrs(setAnyCSeq), dialog.ErrInvalidMessage},
			{"wrong-typed Via", invHdrs(setAnyVia), dialog.ErrInvalidMessage},
			{"empty Via", invHdrs(setEmptyVia), dialog.ErrInvalidMessage},
			{"missing Contact", invHdrs(delHdr("Contact")), dialog.ErrInvalidMessage},
			{"wildcard Contact", invHdrs(setContact(header.Contact{})), dialog.ErrInvalidMessage},
			{"wildcard plus valid Contact", invHdrs(appendContact(header.Contact{})), dialog.ErrInvalidMessage},
			{"non-SIP Contact", invHdrs(setContact(telContact)), dialog.ErrInvalidMessage},
			{"nil SIP URI Contact", invHdrs(setContact(nilURIContact)), dialog.ErrInvalidMessage},
			{"empty SIP URI Contact", invHdrs(setContact(emptyURIContact)), dialog.ErrInvalidMessage},
			{"two Contacts grouped", invHdrs(twoContacts), dialog.ErrInvalidMessage},
			{"two Contacts split", invHdrs(splitContacts), dialog.ErrInvalidMessage},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()

				req := tt.build(t)
				if _, err := dialog.NewUAC(newElem(t), req, res200B); !errors.Is(err, tt.want) {
					t.Errorf("NewUAC() error = %v, want %v", err, tt.want)
				}
				if _, err := dialog.NewUAS(newElem(t), req, res200B); !errors.Is(err, tt.want) {
					t.Errorf("NewUAS() error = %v, want %v", err, tt.want)
				}
			})
		}
	})

	t.Run("response", func(t *testing.T) {
		t.Parallel()

		tests := []struct {
			name  string
			build func(testing.TB, *sip.Request) *sip.Response
			want  error
		}{
			{"nil response", func(testing.TB, *sip.Request) *sip.Response { return nil }, dialog.ErrInvalidMessage},
			{"100 Trying", resCase(sip.ResponseStatusTrying, nil), dialog.ErrNotEstablishing},
			{"untagged provisional", resCase(183, dropToTag), dialog.ErrNotEstablishing},
			{"non-2xx final", resCase(486, nil), dialog.ErrNotEstablishing},
			{"missing To tag on 2xx", resCase(sip.ResponseStatusOK, dropToTag), dialog.ErrInvalidMessage},
			{"empty To tag", resCase(sip.ResponseStatusOK, setToTag("")), dialog.ErrInvalidMessage},
			{"non-token To tag", resCase(sip.ResponseStatusOK, setToTag("bad tag")), dialog.ErrInvalidMessage},
			{"duplicate To tag", resCase(sip.ResponseStatusOK, dupToTag), dialog.ErrInvalidMessage},
			{"missing From", resCase(sip.ResponseStatusOK, delHdr("From")), dialog.ErrInvalidMessage},
			{"duplicate From", resCase(sip.ResponseStatusOK, dupFromHdr), dialog.ErrInvalidMessage},
			{"missing Call-ID", resCase(sip.ResponseStatusOK, delHdr("Call-ID")), dialog.ErrInvalidMessage},
			{"duplicate Call-ID", resCase(sip.ResponseStatusOK, dupCallID), dialog.ErrInvalidMessage},
			{"whitespace Call-ID", resCase(sip.ResponseStatusOK, setCallID("call 1@x")), dialog.ErrInvalidMessage},
			{"wrong-typed Call-ID", resCase(sip.ResponseStatusOK, setAnyCallID), dialog.ErrInvalidMessage},
			{"missing CSeq", resCase(sip.ResponseStatusOK, delHdr("CSeq")), dialog.ErrInvalidMessage},
			{"duplicate CSeq", resCase(sip.ResponseStatusOK, dupCSeq), dialog.ErrInvalidMessage},
			{"zero CSeq", resCase(sip.ResponseStatusOK, setCSeqNum(0)), dialog.ErrInvalidMessage},
			{"overflow CSeq", resCase(sip.ResponseStatusOK, setCSeqNum(1<<31)), dialog.ErrInvalidMessage},
			{"non-INVITE CSeq", resCase(sip.ResponseStatusOK, setCSeqMethod(sip.RequestMethodBye)), dialog.ErrInvalidMessage},
			{"wrong-typed CSeq", resCase(sip.ResponseStatusOK, setAnyCSeq), dialog.ErrInvalidMessage},
			{"wrong-typed Via", resCase(sip.ResponseStatusOK, setAnyVia), dialog.ErrInvalidMessage},
			{"empty Via", resCase(sip.ResponseStatusOK, setEmptyVia), dialog.ErrInvalidMessage},
			{"missing Contact", resCase(sip.ResponseStatusOK, delHdr("Contact")), dialog.ErrInvalidMessage},
			{"wildcard Contact", resCase(sip.ResponseStatusOK, setContact(header.Contact{})), dialog.ErrInvalidMessage},
			{"wildcard plus valid Contact", resCase(sip.ResponseStatusOK, appendContact(header.Contact{})), dialog.ErrInvalidMessage},
			{"non-SIP Contact", resCase(sip.ResponseStatusOK, setContact(telContact)), dialog.ErrInvalidMessage},
			{"nil SIP URI Contact", resCase(sip.ResponseStatusOK, setContact(nilURIContact)), dialog.ErrInvalidMessage},
			{"empty SIP URI Contact", resCase(sip.ResponseStatusOK, setContact(emptyURIContact)), dialog.ErrInvalidMessage},
			{"two Contacts grouped", resCase(sip.ResponseStatusOK, twoContacts), dialog.ErrInvalidMessage},
			{"two Contacts split", resCase(sip.ResponseStatusOK, splitContacts), dialog.ErrInvalidMessage},
			{"changed Call-ID", resCase(sip.ResponseStatusOK, setCallID("call-2@example.test")), dialog.ErrMismatch},
			{"changed From tag", resCase(sip.ResponseStatusOK, setFromTag("mallory")), dialog.ErrMismatch},
			{"changed CSeq number", resCase(sip.ResponseStatusOK, setCSeqNum(testInviteSeq+1)), dialog.ErrMismatch},
			{"changed Via branch", resCase(sip.ResponseStatusOK, newBranch), dialog.ErrMismatch},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()

				res := tt.build(t, invite)
				if _, err := dialog.NewUAC(newElem(t), invite, res); !errors.Is(err, tt.want) {
					t.Errorf("NewUAC() error = %v, want %v", err, tt.want)
				}
				if _, err := dialog.NewUAS(newElem(t), invite, res); !errors.Is(err, tt.want) {
					t.Errorf("NewUAS() error = %v, want %v", err, tt.want)
				}

				before := observedState(early)
				if changed, err := early.Confirm(res); changed || !errors.Is(err, tt.want) {
					t.Fatalf("Dialog.Confirm() on early = (%v, %v), want (false, %v)", changed, err, tt.want)
				}
				if diff := cmp.Diff(before, observedState(early), snapCmpOpts); diff != "" {
					t.Errorf("dialog state on early mismatch (-want +got):\n%s", diff)
				}
			})
		}
	})
}
