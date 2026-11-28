package useragent_test

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/shared"
	"github.com/ghettovoice/gosip/internal/testutil/dnstest"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/transport"
	"github.com/ghettovoice/gosip/sip/useragent"
)

// newExampleElement creates an element serving a tracked connectionless
// UDP transport on a loopback socket; the stub resolver answers every
// lookup with loopback, so targets need no real DNS. The listener binds
// on a kernel-assigned port and serves detached on ctx until its Close.
//
// The returned cleanup tears the element down in reverse order: it
// closes the listener, joins the Serve goroutine, then shuts the element
// down under a fresh bounded context — the caller's ctx may already be
// done by then. A construction failure cleans up whatever was already
// set up before reporting the error.
//
//nolint:revive // the element wiring needs four returns: element, listen addr, cleanup, error
func newExampleElement(ctx context.Context) (*sip.Element, netip.AddrPort, func() error, error) {
	elm := &sip.Element{
		DNSResolver: &dnstest.StubResolver{
			LookupIPFunc: func(context.Context, string, string) ([]net.IP, error) {
				return []net.IP{net.ParseIP("127.0.0.1")}, nil
			},
		},
	}

	tp, err := transport.NewConnLessTransport(sip.UDPMetadata(),
		transport.TransportOptions{PublicAddr: sip.MakeHostAddr("127.0.0.1")})
	if err != nil {
		return nil, netip.AddrPort{}, nil, errors.Wrap(err)
	}

	if err := elm.TrackTransport(tp); err != nil {
		return nil, netip.AddrPort{}, nil, errors.JoinWrap(err, tp.Close())
	}

	lis, err := elm.Listen(ctx, "UDP", "127.0.0.1:0")
	if err != nil {
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		shutErr := elm.Shutdown(shutCtx)
		cancel()
		return nil, netip.AddrPort{}, nil, errors.JoinWrap(err, shutErr)
	}

	serveDone := make(chan error, 1)
	go func() { serveDone <- lis.Serve(ctx) }()

	cleanup := func() error {
		var errs []error
		if err := lis.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, errors.Wrap(err))
		}
		select {
		case err := <-serveDone:
			// Closing the listener ends Serve; that shutdown error is
			// expected and filtered with the transport closed sentinels.
			if err != nil &&
				!errors.Is(err, net.ErrClosed) &&
				!errors.Is(err, context.Canceled) &&
				!errors.Is(err, transport.ErrTransportClosed) &&
				!errors.Is(err, transport.ErrNetworkClosed) {
				errs = append(errs, errors.Wrap(err))
			}
		case <-time.After(10 * time.Second):
			errs = append(errs, errors.ErrorWrap("listener serve did not stop within 10s"))
		}
		// The passed-in context may be done already, so the shutdown
		// runs under a fresh bounded one.
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := elm.Shutdown(shutCtx); err != nil {
			errs = append(errs, errors.Wrap(err))
		}
		return errors.JoinWrap(errs...)
	}

	return elm, lis.LocalAddr(), cleanup, nil
}

// ExampleUserAgent_Message runs a MESSAGE operation end to end over
// loopback UDP: two real elements each bound to a user agent, where the
// peer's OnMessage handler answers the ping with 200 OK.
//
// The element wiring — track one UDP transport, listen on a
// kernel-assigned port, serve detached, register the component — is the
// same shape a production application uses. Examples carry no test
// context, so the operation context below is an explicit bounded
// context.Background derivative; the repository test guide documents
// that exception.
func ExampleUserAgent_Message() {
	elmAlice, _, cleanupAlice, err := newExampleElement(context.Background())
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	defer func() {
		if err := cleanupAlice(); err != nil {
			fmt.Println("error:", err)
		}
	}()

	elmBob, addrBob, cleanupBob, err := newExampleElement(context.Background())
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	defer func() {
		if err := cleanupBob(); err != nil {
			fmt.Println("error:", err)
		}
	}()

	bob, err := sip.ParseURI("sip:bob@example.net")
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	uaBob, err := useragent.New(useragent.Options{
		AOR: bob,
		OnMessage: func(ctx context.Context, in *useragent.IncomingMessage) error {
			return in.Respond(ctx, sip.ResponseStatusOK)
		},
	})
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	// UseComponent returns the registration unbind, not an error: hold
	// it and detach after sealing the component.
	unbindBob := elmBob.UseComponent(uaBob)
	defer func() {
		if err := uaBob.Close(); err != nil {
			fmt.Println("error:", err)
		}
		unbindBob()
	}()

	alice, err := sip.ParseURI("sip:alice@example.com")
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	uaAlice, err := useragent.New(useragent.Options{AOR: alice})
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	unbindAlice := elmAlice.UseComponent(uaAlice)
	defer func() {
		if err := uaAlice.Close(); err != nil {
			fmt.Println("error:", err)
		}
		unbindAlice()
	}()

	// The operation context carries the sending element and bounds the
	// whole exchange.
	opCtx, stop := context.WithTimeout(context.Background(), 2*time.Second)
	defer stop()

	target := &sip.URI{
		User: sip.MakeUserInfo("bob"),
		Addr: sip.MakeHostPortAddr(addrBob.Addr().String(), addrBob.Port()),
	}
	op, err := uaAlice.Message(sip.ContextWithElement(opCtx, elmAlice), target,
		useragent.MessageOperationOptions{Body: []byte("ping")})
	if err != nil {
		fmt.Println("error:", err)
		return
	}

	res, err := op.Wait(opCtx)
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Println(int(res.Status()))

	// Output:
	// 200
}

// ExampleUserAgent_Invite runs an outgoing INVITE whose downstream forks
// into two usable sessions. A raw loopback responder stands in for the
// forking proxy's downstream: it answers the request with two 200 OKs
// carrying distinct To tags — exactly what a proxy produces when one
// target rings on two registered contacts — then answers each BYE.
//
// The operation keeps every usable fork: First resolves to the earliest
// publication, OnSession reports each branch the operation acknowledged,
// and Sessions exposes the full set. Dialog lifecycle events are
// observed through BindDialogHandler, and each published session closes
// independently — the first one explicitly.
func ExampleUserAgent_Invite() {
	elmAlice, _, cleanupAlice, err := newExampleElement(context.Background())
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	defer func() {
		if err := cleanupAlice(); err != nil {
			fmt.Println("error:", err)
		}
	}()

	alice, err := sip.ParseURI("sip:alice@example.com")
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	uaAlice, err := useragent.New(useragent.Options{AOR: alice})
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	unbindAlice := elmAlice.UseComponent(uaAlice)
	defer func() {
		if err := uaAlice.Close(); err != nil {
			fmt.Println("error:", err)
		}
		unbindAlice()
	}()

	// Dialog events are subscribed on the agent itself: every staged
	// fork — early or directly confirmed — reports here once.
	unbindDialogs := uaAlice.BindDialogHandler(func(context.Context, *dialog.Dialog) {})
	defer unbindDialogs()

	// The responder reads one INVITE and replies with two forked finals,
	// then keeps reading: ACKs are ignored and each BYE is answered.
	pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	defer pc.Close()
	peerAddr := pc.LocalAddr().(*net.UDPAddr).AddrPort()
	go func() {
		// Re-answer every INVITE retransmission like a real proxy's
		// downstream, ignore ACKs, and exit once a BYE is answered; the
		// socket close in cleanup ends the loop otherwise.
		for {
			buf := make([]byte, 64*1024)
			num, src, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			msg, err := sip.ParseMessage(buf[:num])
			if err != nil {
				return
			}
			req, ok := msg.(*sip.Request)
			if !ok {
				continue
			}
			addr, ok := src.(*net.UDPAddr)
			if !ok {
				return
			}
			switch req.Method {
			case sip.RequestMethodInvite:
				for _, tag := range []string{"fork-a", "fork-b"} {
					res, err := req.NewResponse(sip.ResponseStatusOK, sip.ResponseOptions{
						LocalTag: tag,
						Headers: make(sip.Headers).Set(header.Contact{{
							URI: &sip.URI{
								User: sip.MakeUserInfo("bob"),
								Addr: sip.MakeHostPortAddr(peerAddr.Addr().String(), peerAddr.Port()),
							},
						}}),
					})
					if err != nil {
						return
					}
					if _, err := pc.WriteTo([]byte(shared.Render(res)), addr); err != nil {
						return
					}
					// A small spacing keeps the two forks in a stable order.
					time.Sleep(10 * time.Millisecond)
				}
			case sip.RequestMethodBye:
				res, err := req.NewResponse(sip.ResponseStatusOK, sip.ResponseOptions{})
				if err != nil {
					return
				}
				if _, err := pc.WriteTo([]byte(shared.Render(res)), addr); err != nil {
					return
				}
				return
			default:
				// ACKs and any other in-dialog requests need no answer.
			}
		}
	}()

	opCtx, stop := context.WithTimeout(context.Background(), 4*time.Second)
	defer stop()

	published := make(chan struct{}, 4)
	op, err := uaAlice.Invite(sip.ContextWithElement(opCtx, elmAlice), &sip.URI{
		User: sip.MakeUserInfo("bob"),
		Addr: sip.MakeHostPortAddr(peerAddr.Addr().String(), peerAddr.Port()),
	}, useragent.InviteOptions{
		Timing:    sip.TimingConfig{T1: 50 * time.Millisecond},
		OnSession: func(context.Context, *useragent.Session) { published <- struct{}{} },
	})
	if err != nil {
		fmt.Println("error:", err)
		return
	}

	first, err := op.First(opCtx)
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Println("first session:", first != nil)

	wait := time.NewTimer(2 * time.Second)
	defer wait.Stop()
	for len(op.Sessions()) < 2 {
		select {
		case <-published:
		case <-wait.C:
			goto report
		}
	}
report:
	fmt.Println("forked sessions:", len(op.Sessions()))

	// Each kept fork is an independent session: closing the first one
	// sends its own BYE and leaves the sibling alive.
	fmt.Println("closed first fork:", first.Terminate(opCtx, nil) == nil)

	// Output:
	// first session: true
	// forked sessions: 2
	// closed first fork: true
}
