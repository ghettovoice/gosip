package useragent_test

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/useragent"
)

// startExampleEndpoint constructs and starts one public user-agent
// endpoint. New performs no network work; Start binds the configured
// listeners, resolves the effective Contact, and starts the runtime.
func startExampleEndpoint(aor *sip.URI, opts useragent.Options) (*useragent.UserAgent, error) {
	ua, err := useragent.New(aor, opts)
	if err != nil {
		return nil, errors.Wrap(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := ua.Start(ctx); err != nil {
		return nil, errors.JoinWrap(err, ua.Close())
	}
	return ua, nil
}

func shutdownExample(ua *useragent.UserAgent, timeout time.Duration) error {
	ctx, stop := context.WithTimeout(context.Background(), timeout)
	defer stop()
	if err := ua.Shutdown(ctx); err != nil {
		return errors.JoinWrap(err, ua.Close())
	}
	return nil
}

// ExampleUserAgent_DoMessage_integration runs a MESSAGE operation end to end
// over loopback UDP between two independent public endpoints.
func ExampleUserAgent_DoMessage_integration() {
	bobAOR, err := sip.ParseURI("sip:bob@example.net")
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	uaBob, err := startExampleEndpoint(bobAOR, useragent.Options{
		Listeners: []useragent.ListenerConfig{{Protocol: "UDP", Address: "127.0.0.1:0"}},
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

	// Discover Bob's bound address after Start. Bob advertises his Contact
	// automatically, so neither endpoint needs to know the port in advance.
	addrs := slices.Collect(uaBob.ListenAddrs("UDP"))
	if len(addrs) != 1 {
		fmt.Println("error: expected one UDP listener, got", addrs)
		return
	}
	addr := addrs[0]
	target := &sip.URI{
		User: sip.MakeUserInfo(bobAOR.User.Username()),
		Addr: sip.MakeHostPortAddr(addr.Addr().String(), addr.Port()),
	}

	aliceAOR, err := sip.ParseURI("sip:alice@example.com")
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	// A MESSAGE-only sender does not need a listener.
	uaAlice, err := startExampleEndpoint(aliceAOR, useragent.Options{})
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

	// The Request-URI is Bob's bound listener address. Operations use
	// ordinary contexts: endpoint ownership is established by New and Start.
	op, err := uaAlice.DoMessage(opCtx, target, useragent.MessageOperationOptions{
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

// ExampleUserAgent_DoInvite_integration runs one INVITE between two public
// endpoints, waits for the first published session, and terminates it.
// Both endpoints listen so their automatically derived Contacts can route
// in-dialog requests.
func ExampleUserAgent_DoInvite_integration() {
	bobAOR, err := sip.ParseURI("sip:bob@example.net")
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	uaBob, err := startExampleEndpoint(bobAOR, useragent.Options{
		Listeners: []useragent.ListenerConfig{{Protocol: "UDP", Address: "127.0.0.1:0"}},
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

	// Discover Bob's bound address after Start. Bob advertises his Contact
	// automatically, so neither endpoint needs to know the port in advance.
	addrs := slices.Collect(uaBob.ListenAddrs("UDP"))
	if len(addrs) != 1 {
		fmt.Println("error: expected one UDP listener, got", addrs)
		return
	}
	addr := addrs[0]
	target := &sip.URI{
		User: sip.MakeUserInfo(bobAOR.User.Username()),
		Addr: sip.MakeHostPortAddr(addr.Addr().String(), addr.Port()),
	}

	aliceAOR, err := sip.ParseURI("sip:alice@example.com")
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	uaAlice, err := startExampleEndpoint(aliceAOR, useragent.Options{
		Listeners: []useragent.ListenerConfig{{Protocol: "UDP", Address: "127.0.0.1:0"}},
	})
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
	op, err := uaAlice.DoInvite(opCtx, target, useragent.InviteOptions{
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

// ExampleRegistrationConfig configures a managed registration. Start binds
// the listener and derives its Contact. The example does not call Start,
// so it sends no REGISTER and lookup returns a miss.
func ExampleRegistrationConfig() {
	aor, err := sip.ParseURI("sip:alice@example.test")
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
		Listeners: []useragent.ListenerConfig{{Protocol: "UDP", Address: "127.0.0.1:0"}},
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
