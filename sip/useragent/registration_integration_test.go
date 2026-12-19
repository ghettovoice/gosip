package useragent_test

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/auth"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/registration"
	"github.com/ghettovoice/gosip/sip/useragent"
)

const regWireTimeout = 15 * time.Second

func requireRegContact(tb testing.TB, req *sip.RequestEnvelope, want *sip.URI, wantTTL time.Duration) {
	tb.Helper()

	count := 0
	for addr := range req.Headers().Contacts() {
		count++
		if count > 1 {
			continue
		}
		got, ok := addr.URI.(*sip.URI)
		if !ok || got == nil {
			tb.Fatalf("REGISTER Contact URI = %T, want *sip.URI", addr.URI)
		}
		if !got.Equal(want) {
			tb.Fatalf("REGISTER Contact URI = %v, want %v", got, want)
		}
		expires, ok := addr.Expires()
		if !ok || expires != wantTTL {
			tb.Fatalf("REGISTER Contact expires = %v, %v, want %v", expires, ok, wantTTL)
		}
	}
	if count != 1 {
		tb.Fatalf("REGISTER Contact count = %d, want 1", count)
	}
}

func requireRegScope(tb testing.TB, req *sip.RequestEnvelope, registrar, aor *sip.URI) {
	tb.Helper()

	if mtd := req.Method(); !mtd.Equal(sip.RequestMethodRegister) {
		tb.Fatalf("method = %v, want %v", mtd, sip.RequestMethodRegister)
	}
	if !req.URI().Equal(registrar) {
		tb.Fatalf("REGISTER Request-URI = %v, want %v", req.URI(), registrar)
	}
	from, ok := req.Headers().From()
	if !ok || from == nil {
		tb.Fatal("REGISTER has no From header")
	}
	if !from.URI.Equal(aor) {
		tb.Fatalf("REGISTER From URI = %v, want %v", from.URI, aor)
	}
	to, ok := req.Headers().To()
	if !ok || to == nil {
		tb.Fatal("REGISTER has no To header")
	}
	if !to.URI.Equal(aor) {
		tb.Fatalf("REGISTER To URI = %v, want %v", to.URI, aor)
	}
}

func nextRegEvt(tb testing.TB, events <-chan registration.Event, want registration.EventKind) registration.Event {
	tb.Helper()

	ctx, cancel := context.WithTimeout(tb.Context(), regWireTimeout)
	defer cancel()
	for {
		select {
		case event := <-events:
			if event.Kind == registration.EventKindReplay {
				continue
			}
			if event.Kind != want {
				tb.Fatalf("registration event kind = %v, want %v", event.Kind, want)
			}
			return event
		case <-ctx.Done():
			tb.Fatalf("timed out waiting for registration event %v: %v", want, ctx.Err())
		}
	}
}

func TestUserAgent_Registration_Integration(t *testing.T) {
	t.Parallel()

	peer := newRawPeer(t)
	seen := make(map[sip.ClientTransactionKey]uint)
	readNext := func(peer *net.UDPConn) (*sip.RequestEnvelope, netip.AddrPort) {
		t.Helper()

		if err := peer.SetReadDeadline(time.Now().Add(regWireTimeout)); err != nil {
			t.Fatalf("set read deadline: %v", err)
		}
		buf := make([]byte, 64*1024)
		for {
			n, src, err := peer.ReadFromUDPAddrPort(buf)
			if err != nil {
				t.Fatalf("read request: %v", err)
			}
			msg, err := sip.ParseMessage(buf[:n])
			if err != nil {
				t.Fatalf("sip.ParseMessage() error = %v, want nil", err)
			}
			req, ok := msg.(*sip.Request)
			if !ok {
				t.Fatalf("received %T, want *sip.Request", msg)
			}
			via, ok := req.Headers.FirstVia()
			if !ok {
				t.Fatal("request has no Via header")
			}
			branch, ok := via.Branch()
			if !ok || !sip.IsRFC3261Branch(branch) {
				t.Fatalf("Via branch = %q, want RFC 3261 branch", branch)
			}
			cseq, ok := req.Headers.CSeq()
			if !ok || cseq == nil {
				t.Fatal("request has no CSeq")
			}
			key := sip.ClientTransactionKey{Branch: branch, Method: string(req.Method)}
			// A UDP retransmission can already be queued when the test replies.
			if previous, ok := seen[key]; ok {
				if cseq.SeqNum != previous {
					t.Fatalf("retransmission CSeq = %d, want %d", cseq.SeqNum, previous)
				}
				continue
			}
			seen[key] = cseq.SeqNum
			return sip.NewRequestEnvelope(req), src
		}
	}
	registrar := uriFor(msgPeerAddr(t, peer))
	registrar.User = sip.UserInfo{} // registration registrar Request-URIs reject userinfo
	aor := msgAOR(t)
	endpoint := newWireUAWithLocContact(t, useragent.Options{
		AOR:           aor,
		Authenticator: newDigestClient(t, "secret"),
		Registrations: []useragent.RegistrationConfig{{Registrar: registrar}},
	})
	contact := uriFor(endpoint.addr)

	reg, ok := endpoint.ua.LookupRegistration(registrar)
	if !ok || reg == nil {
		t.Fatalf("UserAgent.LookupRegistration() = (%v, %v), want configured handle and true", reg, ok)
	}
	events := make(chan registration.Event, 8)
	unbind := reg.BindEventHandler(registration.EventHandlerFunc(func(event registration.Event) {
		events <- event
	}))
	t.Cleanup(unbind)

	srv, err := auth.NewDigestServer(auth.DigestServerOptions[string]{
		Realm: "ua.test",
		LookupHA1: func(_ context.Context, username, _, algorithm string) (string, string, error) {
			if username != "alice" {
				return "", "", sip.ErrInvalidCredentials
			}
			ha1, err := auth.DigestHA1("alice", "ua.test", "secret", algorithm)
			return ha1, "alice", err
		},
	})
	if err != nil {
		t.Fatalf("auth.NewDigestServer() error = %v, want nil", err)
	}

	initial, initialSrc := readNext(peer)
	requireRegScope(t, initial, registrar, aor)
	requireRegContact(t, initial, contact, 600*time.Second)
	for range initial.Headers().AuthorizationCredentials() {
		t.Fatal("initial REGISTER carries Authorization credentials, want none")
	}
	for range initial.Headers().ProxyAuthorizationCredentials() {
		t.Fatal("initial REGISTER carries Proxy-Authorization credentials, want none")
	}

	authCtx, cancelAuth := context.WithTimeout(t.Context(), regWireTimeout)
	_, authErr := srv.AuthenticateRequest(authCtx, initial)
	cancelAuth()
	if authErr == nil {
		t.Fatal("auth.DigestServer.AuthenticateRequest(initial) error = nil, want digest challenge")
	}
	rej, ok := errors.AsType[*sip.RequestRejectedError](authErr)
	if !ok {
		t.Fatalf("auth.DigestServer.AuthenticateRequest(initial) error = %T, want *sip.RequestRejectedError", authErr)
	}
	if got := rej.ResponseStatus(); got != sip.ResponseStatusUnauthorized {
		t.Fatalf("challenge status = %v, want %v", got, sip.ResponseStatusUnauthorized)
	}
	challenge, err := initial.NewResponse(rej.ResponseStatus(), rej.RespondOptions().ResponseOptions)
	if err != nil {
		t.Fatalf("sip.RequestEnvelope.NewResponse(challenge) on initial error = %v, want nil", err)
	}
	sendPeerRes(t, peer, initialSrc, challenge)

	retry, retrySrc := readNext(peer)
	requireRegScope(t, retry, registrar, aor)
	requireRegContact(t, retry, contact, 600*time.Second)
	initialCSeq, ok := initial.Headers().CSeq()
	if !ok || initialCSeq == nil {
		t.Fatal("initial REGISTER has no CSeq")
	}
	retryCSeq, ok := retry.Headers().CSeq()
	if !ok || retryCSeq == nil {
		t.Fatal("retry REGISTER has no CSeq")
	}
	if retryCSeq.SeqNum <= initialCSeq.SeqNum {
		t.Fatalf("retry CSeq = %d, want greater than initial %d", retryCSeq.SeqNum, initialCSeq.SeqNum)
	}

	authCtx, cancelAuth = context.WithTimeout(t.Context(), regWireTimeout)
	principal, err := srv.AuthenticateRequest(authCtx, retry)
	cancelAuth()
	if err != nil {
		t.Fatalf("auth.DigestServer.AuthenticateRequest(retry) error = %v, want nil", err)
	}
	if principal != "alice" {
		t.Fatalf("auth.DigestServer.AuthenticateRequest(retry) principal = %q, want alice", principal)
	}

	grant, err := retry.NewResponse(sip.ResponseStatusOK, sip.ResponseOptions{
		Headers: make(sip.Headers).Set(header.Contact{{
			URI:    contact,
			Params: make(sip.Values).Set("expires", "120"),
		}}),
	})
	if err != nil {
		t.Fatalf("sip.RequestEnvelope.NewResponse(grant) on retry error = %v, want nil", err)
	}
	sendPeerRes(t, peer, retrySrc, grant)

	confirmed := nextRegEvt(t, events, registration.EventKindConfirmed)
	if !confirmed.Snapshot.Active {
		t.Fatal("confirmed snapshot Active = false, want true")
	}
	if got := confirmed.Snapshot.ExpiresAt.Sub(confirmed.Snapshot.ConfirmedAt); got != 120*time.Second {
		t.Fatalf("confirmed expiry duration = %v, want %v", got, 120*time.Second)
	}
	if confirmed.Snapshot.Contact == nil || !confirmed.Snapshot.Contact.Equal(contact) {
		t.Fatalf("confirmed Contact = %v, want %v", confirmed.Snapshot.Contact, contact)
	}

	optionsPeer := newRawPeer(t)
	optionsCtx, cancelOptions := context.WithTimeout(t.Context(), regWireTimeout)
	t.Cleanup(cancelOptions)
	optionsOp, err := endpoint.ua.Options(optionsCtx, uriFor(msgPeerAddr(t, optionsPeer)))
	if err != nil {
		cancelOptions()
		t.Fatalf("UserAgent.Options() error = %v, want nil", err)
	}
	optionsReq, optionsSrc := readNext(optionsPeer)
	if mtd := optionsReq.Method(); !mtd.Equal(sip.RequestMethodOptions) {
		t.Fatalf("options method = %v, want %v", mtd, sip.RequestMethodOptions)
	}
	replyPeerRes(t, optionsPeer, optionsReq, optionsSrc, sip.ResponseStatusOK)
	optionsRes, err := optionsOp.Wait(optionsCtx)
	cancelOptions()
	if err != nil {
		t.Fatalf("OptionsOperation.Wait() error = %v, want nil", err)
	}
	if optionsRes == nil || optionsRes.Status() != sip.ResponseStatusOK {
		t.Fatalf("OptionsOperation.Wait() response = %+v, want 200 OK", optionsRes)
	}

	binding := confirmed.Binding
	if binding == nil {
		t.Fatal("confirmed event Binding = nil, want handle")
	}
	type unregisterOutcome struct {
		res *sip.ResponseEnvelope
		err error
	}
	unregisterDone := make(chan unregisterOutcome, 1)
	unregisterCtx, cancelUnregister := context.WithTimeout(t.Context(), regWireTimeout)
	t.Cleanup(cancelUnregister)
	go func() {
		res, err := binding.Unregister(unregisterCtx)
		unregisterDone <- unregisterOutcome{res: res, err: err}
	}()

	unregisterReq, unregisterSrc := readNext(peer)
	requireRegScope(t, unregisterReq, registrar, aor)
	requireRegContact(t, unregisterReq, contact, 0)
	removedRes, err := unregisterReq.NewResponse(sip.ResponseStatusOK)
	if err != nil {
		cancelUnregister()
		t.Fatalf("sip.RequestEnvelope.NewResponse() error = %v, want nil", err)
	}
	sendPeerRes(t, peer, unregisterSrc, removedRes)

	var outcome unregisterOutcome
	select {
	case outcome = <-unregisterDone:
	case <-unregisterCtx.Done():
		t.Fatalf("timed out waiting for Unregister: %v", unregisterCtx.Err())
	}
	cancelUnregister()
	if outcome.err != nil {
		t.Fatalf("registration.Binding.Unregister() error = %v, want nil", outcome.err)
	}
	if outcome.res == nil || outcome.res.Status() != sip.ResponseStatusOK {
		t.Fatalf("registration.Binding.Unregister() response = %+v, want 200 OK", outcome.res)
	}

	removed := nextRegEvt(t, events, registration.EventKindRemoved)
	if removed.Snapshot.Active {
		t.Fatal("removed snapshot Active = true, want false")
	}
	if got := reg.Bindings(); len(got) != 0 {
		t.Fatalf("registration.Registration.Bindings() length after removal = %d, want 0", len(got))
	}
}
