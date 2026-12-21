package useragent_test

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/proxy"
	"github.com/ghettovoice/gosip/sip/useragent"
)

func TestUserAgent_EndpointUDP_Integration(t *testing.T) {
	t.Parallel()

	tp, contact, err := exampleUDP()
	if err != nil {
		t.Fatalf("exampleUDP() error = %v, want nil", err)
	}

	var localCalls atomic.Int32
	receiver, err := useragent.New(testAOR(t), useragent.Options{
		Contact:    contact,
		Transports: []sip.Transport{tp},
		Listeners:  []useragent.ListenerConfig{{Protocol: "UDP", Address: "127.0.0.1:0"}},
		OnMessage: func(ctx context.Context, in *useragent.IncomingMessage) error {
			localCalls.Add(1)
			return in.Respond(ctx, sip.ResponseStatusOK)
		},
	})
	if err != nil {
		_ = tp.Close()
		t.Fatalf("New(receiver) error = %v, want nil", err)
	}
	t.Cleanup(func() { _ = receiver.Close() })
	if got := slices.Collect(receiver.ListenAddrs("UDP")); len(got) != 0 {
		t.Fatalf("UserAgent.ListenAddrs() before Start = %v, want empty", got)
	}
	if err := receiver.Start(t.Context()); err != nil {
		t.Fatalf("UserAgent.Start() on receiver error = %v, want nil", err)
	}
	port, ok := contact.Addr.Port()
	if !ok {
		t.Fatalf("contact address %v has no port, want explicit port", contact.Addr)
	}
	wantAddr := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), port)
	addrs := slices.Collect(receiver.ListenAddrs("udp"))
	if len(addrs) != 1 || addrs[0] != wantAddr {
		t.Fatalf("UserAgent.ListenAddrs() = %v, want [%v]", addrs, wantAddr)
	}
	boundAddr := addrs[0]
	if got := slices.Collect(receiver.ListenAddrs("TCP")); len(got) != 0 {
		t.Fatalf("UserAgent.ListenAddrs(TCP) = %v, want empty", got)
	}

	senderAOR, err := sip.ParseURI("sip:sender@example.com")
	if err != nil {
		t.Fatalf("sip.ParseURI(sender) error = %v, want nil", err)
	}
	sender, err := useragent.New(senderAOR)
	if err != nil {
		t.Fatalf("New(sender) error = %v, want nil", err)
	}
	t.Cleanup(func() { _ = sender.Close() })

	op, err := sender.Message(t.Context(), sip.CleanRequestURI(contact))
	if !errors.Is(err, useragent.ErrNotStarted) {
		t.Fatalf("UserAgent.Message() on sender before Start error = %v, want %v", err, useragent.ErrNotStarted)
	}
	if op != nil {
		t.Fatalf("UserAgent.Message() on sender before Start op = %v, want nil", op)
	}
	if err := sender.Start(t.Context()); err != nil {
		t.Fatalf("UserAgent.Start() on sender error = %v, want nil", err)
	}

	op, err = sender.Message(t.Context(), sip.CleanRequestURI(contact))
	if err != nil {
		t.Fatalf("UserAgent.Message() on sender error = %v, want nil", err)
	}
	res, err := op.Wait(t.Context())
	if err != nil {
		t.Fatalf("MessageOperation.Wait() error = %v, want nil", err)
	}
	if got := res.Status(); got != sip.ResponseStatusOK {
		t.Fatalf("MessageOperation.Wait() status = %v, want %v", got, sip.ResponseStatusOK)
	}
	if got := localCalls.Load(); got != 1 {
		t.Fatalf("local MESSAGE handler calls = %d, want 1", got)
	}

	shutdownCtx, stop := context.WithTimeout(t.Context(), 2*time.Second)
	err = receiver.Shutdown(shutdownCtx)
	stop()
	if err != nil {
		t.Fatalf("UserAgent.Shutdown() on receiver error = %v, want nil", err)
	}
	if got := slices.Collect(receiver.ListenAddrs("UDP")); len(got) != 0 {
		t.Fatalf("UserAgent.ListenAddrs() after Shutdown = %v, want empty", got)
	}
	probe, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(boundAddr))
	if err != nil {
		t.Fatalf("net.ListenUDP(%v) after Shutdown error = %v, want nil", boundAddr, err)
	}
	_ = probe.Close()
}

func TestUserAgent_AutoContact_Integration(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		listeners []useragent.ListenerConfig
		explicit  bool
	}{
		{name: "derived", listeners: []useragent.ListenerConfig{{Protocol: "UDP", Address: "127.0.0.1:0"}}},
		{name: "explicit", listeners: []useragent.ListenerConfig{{Protocol: "UDP", Address: "127.0.0.1:0"}}, explicit: true},
		{name: "wildcard", listeners: []useragent.ListenerConfig{{Protocol: "UDP", Address: "0.0.0.0:0"}}},
		{
			name: "multiple_listeners",
			listeners: []useragent.ListenerConfig{
				{Protocol: "UDP", Address: "127.0.0.1:0"},
				{Protocol: "UDP", Address: "127.0.0.1:0"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			aor := msgAOR(t)
			opts := useragent.Options{
				Listeners: tt.listeners,
				OnMessage: func(ctx context.Context, in *useragent.IncomingMessage) error {
					return in.Respond(ctx, sip.ResponseStatusOK)
				},
			}
			if tt.explicit {
				contact, err := sip.ParseURI("sip:explicit@192.0.2.1:5090")
				if err != nil {
					t.Fatalf("sip.ParseURI(explicit contact) error = %v, want nil", err)
				}
				opts.Contact = contact
			}
			ua, err := useragent.New(aor, opts)
			if err != nil {
				t.Fatalf("New() error = %v, want nil", err)
			}
			t.Cleanup(func() { _ = ua.Close() })
			if err := ua.Start(t.Context()); err != nil {
				t.Fatalf("UserAgent.Start() error = %v, want nil", err)
			}

			addrs := slices.Collect(ua.ListenAddrs("UDP"))
			want := aor
			var boundAddr netip.AddrPort
			switch {
			case tt.explicit:
				want = opts.Contact
			case tt.name == "derived":
				if len(addrs) != 1 {
					t.Fatalf("UserAgent.ListenAddrs(UDP) = %v, want one address", addrs)
				}
				boundAddr = addrs[0]
				want = &sip.URI{
					User: sip.MakeUserInfo("alice"),
					Addr: sip.MakeHostPortAddr(boundAddr.Addr().String(), boundAddr.Port()),
				}
			}

			requireContact := func(req *sip.RequestEnvelope) {
				t.Helper()
				contacts := slices.Collect(req.Headers().Contacts())
				if len(contacts) != 1 {
					t.Fatalf("request Contact count = %d, want 1", len(contacts))
				}
				if !contacts[0].URI.Equal(want) {
					t.Fatalf("request Contact URI = %v, want %v", contacts[0].URI, want)
				}
			}

			peer := newRawPeer(t)
			op, err := ua.Invite(t.Context(), uriFor(msgPeerAddr(t, peer)))
			if err != nil {
				t.Fatalf("UserAgent.Invite() error = %v, want nil", err)
			}
			req, src := readReq(t, peer)
			requireContact(req)
			respondUDP(t, peer, req.Message(), src, sip.ResponseStatusBusyHere)
			waitCtx, stopWait := context.WithTimeout(t.Context(), 2*time.Second)
			res, _ := op.Wait(waitCtx)
			stopWait()
			if res == nil {
				t.Fatal("InviteOperation.Wait() response = nil, want final response")
			}
			if got := res.Status(); got != sip.ResponseStatusBusyHere {
				t.Fatalf("InviteOperation.Wait() status = %v, want %v", got, sip.ResponseStatusBusyHere)
			}

			if tt.name != "derived" {
				return
			}

			inboundPeer := newRawPeer(t)
			sendReq(t, inboundPeer, boundAddr, newMessageReq(t, want))
			inboundRes := readNonTrying(t, inboundPeer)
			if got := inboundRes.Message().Status; got != sip.ResponseStatusOK {
				t.Fatalf("inbound Contact-alias MESSAGE status = %v, want %v", got, sip.ResponseStatusOK)
			}
		})
	}
}

func TestUserAgent_EndpointProxyAndLocal_Integration(t *testing.T) {
	t.Parallel()

	upstream := newRawPeer(t)
	downstream := newRawPeer(t)
	downstreamAddr := msgPeerAddr(t, downstream)
	transit := &sip.URI{User: sip.MakeUserInfo("transit"), Addr: sip.MakeHostAddr("127.0.0.1")}

	var resolverCalls atomic.Int32
	prx, err := proxy.New([]proxy.Route{{
		Name: "transit",
		MatchRequest: func(_ context.Context, req *sip.RequestEnvelope) bool {
			return transit.Equal(req.URI())
		},
		ResolveRequestTargets: func(context.Context, *sip.RequestEnvelope) (proxy.TargetPlan, error) {
			resolverCalls.Add(1)
			return proxy.TargetPlan{Groups: [][]proxy.Target{{{URI: uriFor(downstreamAddr)}}}}, nil
		},
		ClientTransactionOptions: sip.ClientTransactionOptions{Timing: noRetransmitTiming},
	}}, proxy.Options{ServedDomains: []string{"127.0.0.1"}})
	if err != nil {
		t.Fatalf("proxy.New() error = %v, want nil", err)
	}

	localCalls := make(chan *sip.RequestEnvelope, 4)
	fallbackReasons := make(chan useragent.UnhandledReason, 4)
	endpoint := newWireUAWithLocContact(t, nil, useragent.Options{
		Components: []sip.ElementComponent{prx},
		OnMessage: func(ctx context.Context, in *useragent.IncomingMessage) error {
			localCalls <- in.Request()
			return in.Respond(ctx, sip.ResponseStatusOK)
		},
		OnUnhandledRequest: func(ctx context.Context, unhandled *useragent.UnhandledRequest) (bool, error) {
			fallbackReasons <- unhandled.Reason()
			if err := unhandled.Respond(ctx, sip.ResponseStatusNotFound); err != nil {
				return false, err
			}
			return true, nil
		},
	})
	localTarget := uriFor(endpoint.addr)

	// Transit traffic is claimed by the configured proxy before the private
	// user-agent adapter and is forwarded to the resolver's downstream target.
	transitReq := newMessageReq(t, transit)
	sendReq(t, upstream, endpoint.addr, transitReq)
	forwarded, forwardedSrc := readReq(t, downstream)
	if mtd := forwarded.Method(); !mtd.Equal(sip.RequestMethodMessage) {
		t.Fatalf("forwarded method = %v, want %v", mtd, sip.RequestMethodMessage)
	}
	replyPeerRes(t, downstream, forwarded, forwardedSrc, sip.ResponseStatusOK)
	res := readRes(t, upstream)
	if got := res.Message().Status; got != sip.ResponseStatusOK {
		t.Fatalf("transit response status = %v, want %v", got, sip.ResponseStatusOK)
	}
	select {
	case req := <-localCalls:
		t.Fatalf("local handler received transit request %v, want none", req.URI())
	default:
	}
	select {
	case reason := <-fallbackReasons:
		t.Fatalf("fallback received transit request reason %v, want none", reason)
	default:
	}
	if got := resolverCalls.Load(); got != 1 {
		t.Fatalf("proxy resolver calls after transit = %d, want 1", got)
	}

	// A Request-URI exactly equal to the endpoint Contact bypasses the
	// transit-only route and is answered by the local user agent.
	sendReq(t, upstream, endpoint.addr, newMessageReq(t, localTarget))
	res = readRes(t, upstream)
	if got := res.Message().Status; got != sip.ResponseStatusOK {
		t.Fatalf("local response status = %v, want %v", got, sip.ResponseStatusOK)
	}
	localReq := testutil.WaitResult(t, localCalls, "local MESSAGE handler call")
	if !localReq.URI().Equal(localTarget) {
		t.Fatalf("local handler URI = %v, want %v", localReq.URI(), localTarget)
	}
	if got := resolverCalls.Load(); got != 1 {
		t.Fatalf("proxy resolver calls after local request = %d, want 1", got)
	}
	select {
	case reason := <-fallbackReasons:
		t.Fatalf("fallback received local request reason %v, want none", reason)
	default:
	}

	// A foreign Request-URI is neither proxy transit nor endpoint-local. It
	// reaches the synchronous fallback, which answers through a real server
	// transaction.
	foreign, err := sip.ParseURI("sip:foreign@example.net")
	if err != nil {
		t.Fatalf("sip.ParseURI(foreign) error = %v, want nil", err)
	}
	sendReq(t, upstream, endpoint.addr, newMessageReq(t, foreign))
	res = readRes(t, upstream)
	if got := res.Message().Status; got != sip.ResponseStatusNotFound {
		t.Fatalf("foreign response status = %v, want %v", got, sip.ResponseStatusNotFound)
	}
	if reason := testutil.WaitResult(t, fallbackReasons, "foreign fallback reason"); reason != useragent.UnhandledReasonNotLocal {
		t.Fatalf("foreign fallback reason = %v, want %v", reason, useragent.UnhandledReasonNotLocal)
	}
	if got := resolverCalls.Load(); got != 1 {
		t.Fatalf("proxy resolver calls after foreign request = %d, want 1", got)
	}
	select {
	case req := <-localCalls:
		t.Fatalf("local handler received extra request %v, want none", req.URI())
	default:
	}
	select {
	case reason := <-fallbackReasons:
		t.Fatalf("fallback received extra request reason %v, want none", reason)
	default:
	}
}

func TestUserAgent_EndpointDialogIsolation_Integration(t *testing.T) {
	t.Parallel()

	invites := make(chan *useragent.IncomingInvite, 1)
	endpointA := newWireFixture(t, useragent.Options{
		OnInvite: func(_ context.Context, in *useragent.IncomingInvite) {
			invites <- in
		},
	})
	endpointB := newWireUAWithLocContact(t, nil, useragent.Options{
		OnUnhandledRequest: func(ctx context.Context, unhandled *useragent.UnhandledRequest) (bool, error) {
			if !unhandled.Request().Method().Equal(sip.RequestMethodBye) {
				return false, nil
			}
			if err := unhandled.Respond(ctx, sip.ResponseStatusCallTransactionDoesNotExist); err != nil {
				return false, err
			}
			return true, nil
		},
	})

	peer := endpointA.peer
	invite := newInviteReq(t, uriFor(endpointA.addr), uriFor(peerAddr(peer)))
	seq := inviteSeq(t, invite)
	sendReq(t, peer, endpointA.addr, invite)
	in := waitIncoming(t, invites)

	acceptCh := make(chan acceptResult, 1)
	go func() {
		sess, err := in.Accept(t.Context())
		acceptCh <- acceptResult{sess: sess, err: err}
	}()
	res := readNonTrying(t, peer)
	if got := res.Message().Status; got != sip.ResponseStatusOK {
		t.Fatalf("initial INVITE final status = %v, want %v", got, sip.ResponseStatusOK)
	}
	accepted := testutil.WaitResult(t, acceptCh, "Accept result")
	if accepted.err != nil {
		t.Fatalf("Accept() error = %v, want nil", accepted.err)
	}
	sess := accepted.sess
	if sess == nil || sess.Dialog() == nil {
		t.Fatal("Accept() session = nil, want a routable session")
	}
	dlg := sess.Dialog()
	sendReq(t, peer, endpointA.addr, newDiagReq(t, uriFor(endpointA.addr), dlg.ID(), sip.RequestMethodAck, seq))
	waitChan(t, dlg.Acknowledged(), "dlg.Acknowledged()")

	foreignBye := newInDiagBye(t, uriFor(endpointB.addr), dlg.ID(), seq+1)
	sendReq(t, peer, endpointB.addr, foreignBye)
	readResMatching(t, peer, "481 for foreign-dialog BYE", func(res *sip.Response) bool {
		return resCSeqIsBye(res) && res.Status.Equal(sip.ResponseStatusCallTransactionDoesNotExist)
	})
	select {
	case <-sess.Done():
		t.Fatal("session Done() closed by foreign-dialog BYE, want open")
	default:
	}

	localBye := newInDiagBye(t, uriFor(endpointA.addr), dlg.ID(), seq+1)
	sendReq(t, peer, endpointA.addr, localBye)
	readResMatching(t, peer, "200 for owned-dialog BYE", func(res *sip.Response) bool {
		return resCSeqIsBye(res) && res.Status.Equal(sip.ResponseStatusOK)
	})
	waitChan(t, sess.Done(), "sess.Done()")
}
