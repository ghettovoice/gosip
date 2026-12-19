package useragent_test

import (
	"context"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/transport"
	"github.com/ghettovoice/gosip/sip/useragent"
)

// exampleUDPTransport releases the prebound socket if construction or
// startup fails before the socket transfers to a managed listener.
type exampleUDPTransport struct {
	sip.Transport
	pc   net.PacketConn
	used *atomic.Bool

	closeOnce sync.Once
	closeErr  error
}

func (tp *exampleUDPTransport) Close() error {
	tp.closeOnce.Do(func() {
		err := tp.Transport.Close()
		if !tp.used.Load() {
			err = errors.Join(err, tp.pc.Close())
		}
		tp.closeErr = err
	})
	return errors.Wrap(tp.closeErr)
}

// exampleUDP prebinds one loopback UDP socket so the example can configure
// a Contact with a concrete port before startup. Prebinding is test-only;
// production endpoints normally configure a fixed listen port and matching
// reachable Contact. The returned transport owns
// the socket after a successful transfer; callers close the transport on
// construction or startup failure.
func exampleUDP() (sip.Transport, *sip.URI, error) {
	pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, nil, errors.Wrap(err)
	}
	cfg := &fixedPacketListenConfig{pc: pc}
	base, err := transport.NewConnLessTransport(sip.UDPMetadata(), transport.TransportOptions{
		PublicAddr:   sip.MakeHostPortAddr("127.0.0.1", 0),
		ListenConfig: cfg,
	})
	if err != nil {
		return nil, nil, errors.JoinWrap(err, pc.Close())
	}

	addr := pc.LocalAddr().(*net.UDPAddr).AddrPort()
	contact := &sip.URI{Addr: sip.MakeHostPortAddr(addr.Addr().String(), addr.Port())}
	return &exampleUDPTransport{Transport: base, pc: pc, used: &cfg.used}, contact, nil
}

// exampleEndpoint configures one public user-agent endpoint on explicit UDP
// transport and listener resources, then starts it. New performs no network
// work; Start transfers the configured resources to the endpoint.
func exampleEndpoint(aor *sip.URI, opts useragent.Options) (*useragent.UserAgent, *sip.URI, error) {
	tp, contact, err := exampleUDP()
	if err != nil {
		return nil, nil, errors.Wrap(err)
	}
	if opts.Contact == nil {
		if aor != nil {
			contact.User = aor.User
		}
		opts.Contact = contact
	}
	opts.Transports = []sip.Transport{tp}
	opts.Listeners = []useragent.ListenerConfig{{Protocol: "UDP", Address: "127.0.0.1:0"}}

	ua, err := useragent.New(aor, opts)
	if err != nil {
		return nil, nil, errors.JoinWrap(err, tp.Close())
	}
	startCtx, stop := context.WithTimeout(context.Background(), 2*time.Second)
	err = ua.Start(startCtx)
	stop()
	if err != nil {
		return nil, nil, errors.JoinWrap(err, ua.Close())
	}
	return ua, contact, nil
}

func shutdownExample(ua *useragent.UserAgent, timeout time.Duration) error {
	ctx, stop := context.WithTimeout(context.Background(), timeout)
	defer stop()
	if err := ua.Shutdown(ctx); err != nil {
		return errors.JoinWrap(err, ua.Close())
	}
	return nil
}

// ExampleUserAgent_Message_integration runs a MESSAGE operation end to end
// over loopback UDP between two independent public endpoints.
func ExampleUserAgent_Message_integration() {
	bobAOR, err := sip.ParseURI("sip:bob@example.net")
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	uaBob, bobContact, err := exampleEndpoint(bobAOR, useragent.Options{
		OnMessage: func(ctx context.Context, in *useragent.IncomingMessage) error {
			return in.Respond(ctx, sip.ResponseStatusOK)
		},
	})
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	defer func() {
		if err := shutdownExample(uaBob, time.Second); err != nil {
			fmt.Println("error:", err)
		}
	}()

	aliceAOR, err := sip.ParseURI("sip:alice@example.com")
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	uaAlice, _, err := exampleEndpoint(aliceAOR, useragent.Options{})
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	defer func() {
		if err := shutdownExample(uaAlice, time.Second); err != nil {
			fmt.Println("error:", err)
		}
	}()

	opCtx, stop := context.WithTimeout(context.Background(), 2*time.Second)
	defer stop()

	// The Request-URI is Bob's explicit Contact. Operations use ordinary
	// contexts: endpoint ownership is established by New and Start.
	op, err := uaAlice.Message(opCtx, sip.CleanRequestURI(bobContact), useragent.MessageOperationOptions{
		Body: []byte("ping"),
	})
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

// ExampleUserAgent_Invite_integration runs one INVITE between two public
// endpoints, waits for the first published session, and terminates it.
func ExampleUserAgent_Invite_integration() {
	bobAOR, err := sip.ParseURI("sip:bob@example.net")
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	uaBob, bobContact, err := exampleEndpoint(bobAOR, useragent.Options{
		OnInvite: func(ctx context.Context, in *useragent.IncomingInvite) {
			if _, err := in.Accept(ctx); err != nil {
				fmt.Println("error:", err)
			}
		},
	})
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	defer func() {
		if err := shutdownExample(uaBob, time.Second); err != nil {
			fmt.Println("error:", err)
		}
	}()

	aliceAOR, err := sip.ParseURI("sip:alice@example.com")
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	uaAlice, _, err := exampleEndpoint(aliceAOR, useragent.Options{})
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	// Leave room for Timer F on BYE and Timer M during shutdown.
	const timeout = 5 * time.Second
	defer func() {
		if err := shutdownExample(uaAlice, timeout); err != nil {
			fmt.Println("error:", err)
		}
	}()

	opCtx, stop := context.WithTimeout(context.Background(), timeout)
	defer stop()
	op, err := uaAlice.Invite(opCtx, sip.CleanRequestURI(bobContact), useragent.InviteOptions{
		Timing: sip.TimingConfig{
			T1:    50 * time.Millisecond,
			T4:    100 * time.Millisecond,
			TimeD: 200 * time.Millisecond,
		},
	})
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	session, err := op.First(opCtx)
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Println("established:", session != nil)

	termCtx, stopTerm := context.WithTimeout(context.Background(), timeout)
	defer stopTerm()
	fmt.Println("terminated:", session.Terminate(termCtx, nil))

	// Output:
	// established: true
	// terminated: <nil>
}

// ExampleRegistrationConfig constructs a user agent with one managed
// registration. No listener is opened, so lookup remains closed until Start
// commits endpoint startup.
func ExampleRegistrationConfig() {
	aor, err := sip.ParseURI("sip:alice@example.test")
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	contact, err := sip.ParseURI("sip:alice@192.0.2.10:5060")
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	registrar, err := sip.ParseURI("sip:example.test")
	if err != nil {
		fmt.Println("error:", err)
		return
	}

	ua, err := useragent.New(aor, useragent.Options{
		Contact: contact,
		Registrations: []useragent.RegistrationConfig{{
			Registrar: registrar,
		}},
	})
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	defer func() { _ = ua.Close() }()

	_, ok := ua.LookupRegistration(registrar)
	fmt.Println(ok)

	// Output:
	// false
}
