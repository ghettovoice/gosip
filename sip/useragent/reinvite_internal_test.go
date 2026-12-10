package useragent

import (
	"testing"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
)

func TestReInviteAdmission(t *testing.T) {
	t.Parallel()

	t.Run("competing local reservations conflict", func(t *testing.T) {
		t.Parallel()

		var state reInviteState
		slot, err := state.beginLocal()
		if err != nil || slot == nil {
			t.Fatalf("state.beginLocal() = %v, %v, want admitted slot", slot, err)
		}
		if _, err := state.beginLocal(); !errors.Is(err, ErrReInvitePending) {
			t.Errorf("competing state.beginLocal() error = %v, want ErrReInvitePending", err)
		}

		// A live remote boundary hold blocks local admission too, even
		// with no pending slot.
		state.finish(slot)
		_, release := state.holdRemoteBoundary(10)
		if _, err := state.beginLocal(); !errors.Is(err, ErrReInvitePending) {
			t.Errorf("state.beginLocal() behind a remote hold error = %v, want ErrReInvitePending", err)
		}
		release()
		if _, err := state.beginLocal(); err != nil {
			t.Errorf("state.beginLocal() after hold release error = %v, want nil", err)
		}
	})

	t.Run("finish clears only its own slot", func(t *testing.T) {
		t.Parallel()

		var state reInviteState
		first, _ := state.beginLocal()
		state.finish(first)

		second, err := state.beginLocal()
		if err != nil || second == nil {
			t.Fatalf("state.beginLocal() after finish = %v, %v, want admitted slot", second, err)
		}
		state.finish(first)
		if _, err := state.beginLocal(); !errors.Is(err, ErrReInvitePending) {
			t.Errorf("state.beginLocal() after stale finish error = %v, want ErrReInvitePending", err)
		}
		state.finish(second)
		if _, err := state.beginLocal(); err != nil {
			t.Errorf("state.beginLocal() after exact finish error = %v, want nil", err)
		}
	})

	t.Run("remote conflict outcomes", func(t *testing.T) {
		t.Parallel()

		var state reInviteState
		local, _ := state.beginLocal()
		if slot, sts := state.beginRemote(6); sts != sip.ResponseStatusRequestPending || slot != nil {
			t.Errorf("state.beginRemote() against outbound slot = %v, %v, want nil, 491", slot, sts)
		}
		state.finish(local)

		remote, sts := state.beginRemote(7)
		if sts != 0 || remote == nil {
			t.Fatalf("state.beginRemote() = %v, %v, want admitted slot, 0", remote, sts)
		}
		if slot, sts := state.beginRemote(8); sts != sip.ResponseStatusServerInternalError || slot != nil {
			t.Errorf("state.beginRemote() against inbound slot = %v, %v, want nil, 500", slot, sts)
		}
		state.finish(remote)
	})

	t.Run("finished remote offer rejects an older seq", func(t *testing.T) {
		t.Parallel()

		var state reInviteState
		remote, sts := state.beginRemote(8)
		if sts != 0 || remote == nil {
			t.Fatalf("state.beginRemote() = %v, %v, want admitted slot, 0", remote, sts)
		}
		state.finish(remote)
		if slot, sts := state.beginRemote(7); sts != sip.ResponseStatusServerInternalError || slot != nil {
			t.Errorf("state.beginRemote() with older seq after finish = %v, %v, want nil, 500", slot, sts)
		}
	})

	t.Run("remote hold covers the answer ACK boundary", func(t *testing.T) {
		t.Parallel()

		var state reInviteState
		remote, sts := state.beginRemote(10)
		if sts != 0 {
			t.Fatalf("state.beginRemote() status = %v, want 0", sts)
		}

		// The boundary hold goes in before the slot finishes, so local
		// initiation cannot slip through while the exchange waits for
		// its ACK; a newer inbound offer still admits.
		_, release := state.holdRemoteBoundary(10)
		state.finish(remote)
		next, sts := state.beginRemote(11)
		if sts != 0 {
			t.Fatalf("state.beginRemote() after inbound final status = %v, want 0", sts)
		}
		state.finish(next)
		if _, err := state.beginLocal(); !errors.Is(err, ErrReInvitePending) {
			t.Errorf("state.beginLocal() behind the boundary hold error = %v, want ErrReInvitePending", err)
		}
		release()
	})

	t.Run("independent holds cannot release each other", func(t *testing.T) {
		t.Parallel()

		var state reInviteState
		_, release20 := state.holdRemoteBoundary(20)
		_, release21 := state.holdRemoteBoundary(21)
		release20()
		if _, err := state.beginLocal(); !errors.Is(err, ErrReInvitePending) {
			t.Errorf("state.beginLocal() with sibling hold error = %v, want ErrReInvitePending", err)
		}

		// A duplicate hold for the same number is a noop that cannot
		// drop the current owner.
		_, dupRelease := state.holdRemoteBoundary(21)
		dupRelease()
		if _, err := state.beginLocal(); !errors.Is(err, ErrReInvitePending) {
			t.Errorf("state.beginLocal() after duplicate release error = %v, want ErrReInvitePending", err)
		}
		release21()
		if _, err := state.beginLocal(); err != nil {
			t.Errorf("state.beginLocal() after exact release error = %v, want nil", err)
		}
	})

	t.Run("seal rejects every new offer", func(t *testing.T) {
		t.Parallel()

		var state reInviteState
		state.seal()
		if _, err := state.beginLocal(); !errors.Is(err, ErrClosed) {
			t.Errorf("sealed state.beginLocal() error = %v, want ErrClosed", err)
		}
		if slot, sts := state.beginRemote(7); sts != sip.ResponseStatusCallTransactionDoesNotExist || slot != nil {
			t.Errorf("sealed state.beginRemote() = %v, %v, want nil, 481", slot, sts)
		}
	})
}

func TestIncomingReInvite_DetachedOffer(t *testing.T) {
	t.Parallel()

	sess := &Session{}
	in := &IncomingReInvite{
		sess:  sess,
		offer: Body{Data: []byte("offer-v1"), ContentType: "application/sdp"},
	}

	if got := in.Session(); got != sess {
		t.Errorf("in.Session() = %v, want the owning session", got)
	}
	first := in.Offer()
	first.Data[0] = 'X'
	if got := in.Offer(); string(got.Data) != "offer-v1" {
		t.Errorf("in.Offer() after mutating the first read = %q, want %q", got.Data, "offer-v1")
	}
	if got := in.Offer(); got.ContentType != "application/sdp" {
		t.Errorf("in.Offer() ContentType = %q, want %q", got.ContentType, "application/sdp")
	}
}
