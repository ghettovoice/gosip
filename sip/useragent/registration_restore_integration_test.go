package useragent_test

import (
	"context"
	"encoding/json"
	"net/netip"
	"testing"
	"time"

	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/registration"
	"github.com/ghettovoice/gosip/sip/useragent"
)

func TestUserAgent_RestoreRegistration_Integration(t *testing.T) {
	t.Parallel()

	peer := newRawPeer(t)
	registrar := uriFor(msgPeerAddr(t, peer))
	registrar.User = sip.UserInfo{}
	aor := msgAOR(t)
	// The saved Contact must outlive the source endpoint.
	contact := uriFor(msgPeerAddr(t, newRawPeer(t)))
	grant := func(req *sip.RequestEnvelope, src netip.AddrPort, expires string) {
		t.Helper()

		res, err := req.NewResponse(sip.ResponseStatusOK, sip.ResponseOptions{
			Headers: make(sip.Headers).Set(header.Contact{{
				URI: contact, Params: make(sip.Values).Set("expires", expires),
			}}),
		})
		if err != nil {
			t.Fatalf("sip.RequestEnvelope.NewResponse() error = %v, want nil", err)
		}
		sendPeerRes(t, peer, src, res)
	}

	source := newWireUA(t, aor, useragent.Options{Contact: contact})
	op, err := source.ua.DoRegister(t.Context(), registrar)
	if err != nil {
		t.Fatalf("UserAgent.DoRegister() error = %v, want nil", err)
	}

	initial, src := readReq(t, peer)
	requireRegScope(t, initial, registrar, aor)
	requireRegContact(t, initial, contact, 10*time.Minute)
	seq, _ := reqCSeq(t, initial.Message())
	id := reqCallID(t, initial.Message())
	grant(initial, src, "120")
	ctx, cancel := context.WithTimeout(t.Context(), regWireTimeout)
	t.Cleanup(cancel)
	if res, err := op.Wait(ctx); err != nil || res == nil || res.Status() != sip.ResponseStatusOK {
		t.Fatalf("RegisterOperation.Wait() = (%p, %v), want 200 OK and nil", res, err)
	}

	snap, err := op.Registration().Snapshot()
	if err != nil {
		t.Fatalf("registration.Registration.Snapshot() error = %v, want nil", err)
	}

	data, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v, want nil", err)
	}
	if err := source.ua.Close(); err != nil {
		t.Fatalf("source UserAgent.Close() error = %v, want nil", err)
	}

	target := newWireUAWithLocContact(t, aor, useragent.Options{})
	if contact.Equal(uriFor(target.addr)) {
		t.Fatal("target Contact equals saved Contact, want different endpoint")
	}
	var saved registration.Snapshot
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatalf("json.Unmarshal() error = %v, want nil", err)
	}

	reg, err := target.ua.RestoreRegistration(saved, registration.RestoreOptions{
		Policy: registration.RestorePolicyRefreshImmediately,
	})
	if err != nil || reg == nil {
		t.Fatalf("UserAgent.RestoreRegistration() = (%p, %v), want handle and nil", reg, err)
	}
	if got, ok := target.ua.LookupRegistration(registrar); !ok || got != reg {
		t.Fatalf("UserAgent.LookupRegistration() = (%p, %t), want (%p, true)", got, ok, reg)
	}

	events := make(chan registration.Event, 4)
	t.Cleanup(reg.BindEventHandler(registration.EventHandlerFunc(func(evt registration.Event) { events <- evt })))
	refresh, dst := readReq(t, peer)
	// Ignore an already queued retransmission of the source transaction.
	for dst == src && refresh.Message().Method.Equal(sip.RequestMethodRegister) &&
		reqCallID(t, refresh.Message()) == id {
		if n, _ := reqCSeq(t, refresh.Message()); n != seq {
			break
		}
		refresh, dst = readReq(t, peer)
	}

	requireRegScope(t, refresh, registrar, aor)
	requireRegContact(t, refresh, contact, 10*time.Minute)
	if got := reqCallID(t, refresh.Message()); got != id {
		t.Fatalf("refresh Call-ID = %q, want %q", got, id)
	}
	if got, method := reqCSeq(t, refresh.Message()); got != seq+1 || !method.Equal(sip.RequestMethodRegister) {
		t.Fatalf("refresh CSeq = %d %v, want %d REGISTER", got, method, seq+1)
	}
	grant(refresh, dst, "180")
	confirmed := nextRegEvt(t, events, registration.EventKindConfirmed).Snapshot
	if !confirmed.Active || confirmed.Error != nil || confirmed.Response == nil || confirmed.Response.Status() != sip.ResponseStatusOK {
		t.Fatalf("refresh active/error/response = %t/%v/%p, want true/nil/200 OK",
			confirmed.Active, confirmed.Error, confirmed.Response)
	}

	if got := confirmed.ExpiresAt.Sub(confirmed.ConfirmedAt); got != 180*time.Second {
		t.Fatalf("restored grant = %v, want 180s", got)
	}
}
