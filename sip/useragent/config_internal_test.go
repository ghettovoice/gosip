package useragent

import (
	"bytes"
	"context"
	"fmt"
	"iter"
	"log/slog"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
)

func TestNewCopiesAndNormalizes(t *testing.T) {
	t.Parallel()

	aor, err := sip.ParseURI("sip:alice@example.com")
	if err != nil {
		t.Fatalf("sip.ParseURI() error = %v, want nil", err)
	}
	contact, err := sip.ParseURI("sip:alice@192.0.2.1")
	if err != nil {
		t.Fatalf("sip.ParseURI() error = %v, want nil", err)
	}
	allow := func(context.Context, *sip.RequestEnvelope, *sip.URI) (bool, error) {
		return true, nil
	}
	policy := &RedirectPolicy{AllowTarget: allow}

	ua, err := New(aor, Options{
		Contact:        contact,
		RedirectPolicy: policy,
	})
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}
	p := ua.opts.RedirectPolicy
	if p == nil || p.MaxDepth != 5 || p.MaxAttempts != 10 || p.Timeout != 32*time.Second {
		t.Fatalf("policy defaults = %+v, want depth 5, attempts 10, timeout 32s", p)
	}
	if ua.opts.MaxAuthAttempts != 3 {
		t.Fatalf("ua.opts.MaxAuthAttempts = %d, want 3", ua.opts.MaxAuthAttempts)
	}
	if ua.aor == aor || ua.opts.Contact == contact || ua.opts.RedirectPolicy == policy {
		t.Fatal("useragent.New kept a caller-owned pointer")
	}

	// Later caller mutation leaves the stored copies unchanged.
	aor.User = sip.MakeUserInfo("eve")
	contact.Addr = sip.MakeHostAddr("attacker.example.com")
	policy.MaxDepth = 1

	if got := ua.aor.User.Username(); got != "alice" {
		t.Fatalf("uri.UserInfo.Username() = %q, want %q", got, "alice")
	}
	if got := ua.opts.Contact.Addr.Host(); got != "192.0.2.1" {
		t.Fatalf("uri.Addr.Host() = %q, want %q", got, "192.0.2.1")
	}
	if ua.opts.RedirectPolicy.MaxDepth != 5 {
		t.Fatalf("ua.opts.RedirectPolicy.MaxDepth = %d, want 5", ua.opts.RedirectPolicy.MaxDepth)
	}
}

func TestNew_ElementOptions(t *testing.T) {
	t.Parallel()

	aor, err := sip.ParseURI("sip:alice@example.com")
	if err != nil {
		t.Fatalf("sip.ParseURI() error = %v, want nil", err)
	}

	id := sip.NextElementID()
	methods := []sip.RequestMethod{sip.RequestMethodRegister}
	ua, err := New(aor, Options{
		InstanceID: id,
		Capabilities: sip.ElementCapabilities{
			Methods: methods,
		},
	})
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}
	t.Cleanup(func() { _ = ua.Close() })

	methods[0] = sip.RequestMethodInvite

	if got := ua.elm.ID(); got != id {
		t.Errorf("owned element ID = %v, want %v", got, id)
	}
	caps := ua.elm.Capabilities()
	if len(caps.Methods) != 1 || caps.Methods[0] != sip.RequestMethodRegister {
		t.Errorf("owned element capability methods = %v, want [%v]", caps.Methods, sip.RequestMethodRegister)
	}
}

func TestNew_LoggerIdentity(t *testing.T) {
	t.Parallel()

	aor, err := sip.ParseURI("sip:alice:log-secret@example.com")
	if err != nil {
		t.Fatalf("sip.ParseURI() error = %v, want nil", err)
	}
	assertLog := func(tb testing.TB, got, msg string) {
		tb.Helper()
		if !strings.Contains(got, msg) {
			tb.Errorf("log output = %q, want message %q", got, msg)
		}
		if !strings.Contains(got, "user_agent.ptr=") {
			tb.Errorf("log output = %q, want user-agent instance identity", got)
		}
	}

	t.Run("element base logger and exchange override", func(t *testing.T) {
		t.Parallel()

		var elemSink, exchangeSink, appSink bytes.Buffer
		elemLogger := slog.New(slog.NewTextHandler(&elemSink, nil))
		exchangeLogger := slog.New(slog.NewTextHandler(&exchangeSink, nil))
		ua, err := New(aor, Options{
			ElementOptions: sip.ElementOptions{
				Logger: elemLogger,
			},
			Logger: exchangeLogger,
		})
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		t.Cleanup(func() { _ = ua.Close() })
		if ua.opts.Logger == nil {
			t.Fatal("ua.opts.Logger = nil, want the exchange override")
		}

		ua.elm.Logger().Info("element log")
		ua.opts.Logger.Info("exchange log")
		ua.opts.Logger.Info("user-agent log")
		slog.New(slog.NewTextHandler(&appSink, nil)).Info("application log", slog.Any("user_agent", ua))

		if got, want := appSink.String(), fmt.Sprintf("user_agent.ptr=%p", ua); !strings.Contains(got, want) {
			t.Errorf("application log output = %q, want containing %q", got, want)
		}
		if got := appSink.String(); !strings.Contains(got, "sip:alice:***@example.com") || strings.Contains(got, "log-secret") {
			t.Errorf("application log output = %q, want masked AoR password", got)
		}

		elementOut := elemSink.String()
		assertLog(t, elementOut, "element log")
		if strings.Contains(elementOut, "exchange log") {
			t.Errorf("element log output = %q, want no exchange message", elementOut)
		}
		exchangeOut := exchangeSink.String()
		assertLog(t, exchangeOut, "exchange log")
		assertLog(t, exchangeOut, "user-agent log")
		if strings.Contains(exchangeOut, "element log") {
			t.Errorf("exchange log output = %q, want no element message", exchangeOut)
		}
	})

	t.Run("element base logger without exchange override", func(t *testing.T) {
		t.Parallel()

		var elementSink bytes.Buffer
		elementLogger := slog.New(slog.NewTextHandler(&elementSink, nil))
		ua, err := New(aor, Options{Logger: elementLogger})
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		t.Cleanup(func() { _ = ua.Close() })

		ua.elm.Logger().Info("element log")
		assertLog(t, elementSink.String(), "element log")
	})

	t.Run("default logger", func(t *testing.T) {
		t.Parallel()

		ua, err := New(aor)
		if err != nil {
			t.Fatalf("New() error = %v, want nil", err)
		}
		t.Cleanup(func() { _ = ua.Close() })
		if ua.opts.Logger == nil {
			t.Fatal("ua.log = nil, want the default own logger")
		}
	})
}

type recordingTransp struct {
	sip.StdMessageInterceptorChain

	meta   sip.TransportMetadata
	binds  int
	serves int
	closes int
}

func (tp *recordingTransp) SendRequest(context.Context, *sip.RequestEnvelope, ...sip.SendRequestOptions) error {
	return nil
}

func (tp *recordingTransp) SendResponse(context.Context, *sip.ResponseEnvelope, ...sip.SendResponseOptions) error {
	return nil
}

func (tp *recordingTransp) Respond(context.Context, *sip.RequestEnvelope, sip.ResponseStatus, ...sip.RespondOptions) error {
	return nil
}

func (tp *recordingTransp) Metadata() sip.TransportMetadata { return tp.meta }

func (tp *recordingTransp) Close() error {
	tp.closes++
	return nil
}

func (tp *recordingTransp) Listen(context.Context, string) (sip.TransportListener, error) {
	tp.binds++
	return &recordingListener{tp: tp}, nil
}

func (*recordingTransp) ListenAddrs() iter.Seq[netip.AddrPort] {
	return func(func(netip.AddrPort) bool) {}
}

func (tp *recordingTransp) MatchSentBy(sip.Addr) bool { return false }

type recordingListener struct {
	tp *recordingTransp
}

func (lis *recordingListener) Metadata() sip.TransportMetadata { return lis.tp.meta }

func (lis *recordingListener) LocalAddr() netip.AddrPort {
	return netip.MustParseAddrPort("127.0.0.1:5060")
}

func (lis *recordingListener) Serve(context.Context) error {
	lis.tp.serves++
	return nil
}

func (lis *recordingListener) Close() error {
	lis.tp.closes++
	return nil
}

type recordingComponent struct {
	shutdowns int
	closes    int
}

func (comp *recordingComponent) Shutdown(context.Context) error {
	comp.shutdowns++
	return nil
}

func (comp *recordingComponent) Close() error {
	comp.closes++
	return nil
}

func mustEndpointURI(tb testing.TB, raw string) *sip.URI {
	tb.Helper()

	u, err := sip.ParseURI(raw)
	if err != nil {
		tb.Fatalf("sip.ParseURI(%q) error = %v, want nil", raw, err)
	}
	return u
}

func TestNew_OwnsEndpoint(t *testing.T) {
	t.Parallel()

	aor := mustEndpointURI(t, "sip:alice@example.com")
	contact := mustEndpointURI(t, "sip:alice@192.0.2.1")
	tpA := &recordingTransp{meta: sip.UDPMetadata()}
	tpB := &recordingTransp{meta: sip.UDPMetadata()}
	compA := &recordingComponent{}
	compB := &recordingComponent{}
	listenersA := []ListenerConfig{{Protocol: "UDP", Address: "127.0.0.1:0"}}
	transportsA := []sip.Transport{tpA}
	componentsA := []sip.ElementComponent{compA}

	a, err := New(aor, Options{
		Contact:    contact,
		Listeners:  listenersA,
		Transports: transportsA,
		Components: componentsA,
	})
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}
	b, err := New(mustEndpointURI(t, "sip:bob@example.com"), Options{
		Listeners:  []ListenerConfig{{Protocol: "UDP", Address: "127.0.0.1:0"}},
		Transports: []sip.Transport{tpB},
		Components: []sip.ElementComponent{compB},
	})
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}
	if a.elm == nil || a.elm == b.elm {
		t.Fatal("endpoints must have distinct Elements")
	}
	for name, tp := range map[string]*recordingTransp{"first": tpA, "second": tpB} {
		if tp.binds != 0 || tp.serves != 0 || tp.closes != 0 {
			t.Fatalf("%s transport activity after New = binds %d, serves %d, closes %d, want zero", name, tp.binds, tp.serves, tp.closes)
		}
	}
	for name, comp := range map[string]*recordingComponent{"first": compA, "second": compB} {
		if comp.shutdowns != 0 || comp.closes != 0 {
			t.Fatalf("%s component lifecycle after New = shutdowns %d, closes %d, want zero", name, comp.shutdowns, comp.closes)
		}
	}

	listenersA[0].Address = "192.0.2.100:5060"
	transportsA[0] = &recordingTransp{meta: sip.UDPMetadata()}
	componentsA[0] = &recordingComponent{}
	aor.User = sip.MakeUserInfo("eve")
	contact.Addr = sip.MakeHostAddr("attacker.example.com")

	if got := a.opts.Listeners[0].Address; got != "127.0.0.1:0" {
		t.Fatalf("ua.opts.Listeners[0].Address = %q, want %q", got, "127.0.0.1:0")
	}
	if a.opts.Transports[0] != tpA {
		t.Fatal("ua.opts.Transports[0] changed after caller slice mutation")
	}
	if a.opts.Components[0] != compA {
		t.Fatal("ua.opts.Components[0] changed after caller slice mutation")
	}
	if got := a.aor.User.Username(); got != "alice" {
		t.Fatalf("ua.aor.User.Username() = %q, want %q", got, "alice")
	}
	if got := a.opts.Contact.Addr.Host(); got != "192.0.2.1" {
		t.Fatalf("ua.opts.Contact.Addr.Host() = %q, want %q", got, "192.0.2.1")
	}
}

func TestNew_RejectsEndpointConfig(t *testing.T) {
	t.Parallel()

	aor := mustEndpointURI(t, "sip:alice@example.com")
	policy := &RedirectPolicy{AllowTarget: func(context.Context, *sip.RequestEnvelope, *sip.URI) (bool, error) {
		return true, nil
	}}
	validTP := &recordingTransp{meta: sip.UDPMetadata()}
	lowerMeta := sip.UDPMetadata()
	lowerMeta.Proto = "udp"
	lowerTP := &recordingTransp{meta: lowerMeta}
	invalidMeta := sip.UDPMetadata()
	invalidMeta.Proto = "bad proto"
	invalidTP := &recordingTransp{meta: invalidMeta}
	var nilTP *recordingTransp
	var nilComp *recordingComponent

	tests := []struct {
		name   string
		opts   Options
		probes []*recordingTransp
	}{
		{
			name: "typed nil transport",
			opts: Options{
				RedirectPolicy: policy,
				Transports:     []sip.Transport{nilTP},
			},
		},
		{
			name: "typed nil component",
			opts: Options{
				Components: []sip.ElementComponent{nilComp},
			},
		},
		{
			name: "duplicate canonical transport protocol",
			opts: Options{
				RedirectPolicy: policy,
				Transports:     []sip.Transport{validTP, lowerTP},
			},
			probes: []*recordingTransp{validTP, lowerTP},
		},
		{
			name: "invalid transport protocol",
			opts: Options{
				RedirectPolicy: policy,
				Transports:     []sip.Transport{invalidTP},
			},
			probes: []*recordingTransp{invalidTP},
		},
		{
			name: "empty bind address",
			opts: Options{
				RedirectPolicy: policy,
				Transports:     []sip.Transport{validTP},
				Listeners:      []ListenerConfig{{Protocol: "UDP"}},
			},
			probes: []*recordingTransp{validTP},
		},
		{
			name: "unsupported listener without explicit transport",
			opts: Options{
				RedirectPolicy: policy,
				Listeners:      []ListenerConfig{{Protocol: "WSS", Address: "127.0.0.1:5060"}},
			},
		},
		{
			name: "explicit transports do not get implicit fallback",
			opts: Options{
				RedirectPolicy: policy,
				Transports:     []sip.Transport{validTP},
				Listeners:      []ListenerConfig{{Protocol: "TCP", Address: "127.0.0.1:5060"}},
			},
			probes: []*recordingTransp{validTP},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ua, err := New(aor, tt.opts)
			if err == nil {
				t.Fatal("New() error = nil, want error")
			}
			if !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("New() error = %v, want %v", err, ErrInvalidConfig)
			}
			if ua != nil {
				t.Fatalf("New() = %v, want nil user agent on error", ua)
			}
			for i, tp := range tt.probes {
				if tp.binds != 0 || tp.serves != 0 || tp.closes != 0 {
					t.Fatalf("transport %d activity after rejected New = binds %d, serves %d, closes %d, want zero", i, tp.binds, tp.serves, tp.closes)
				}
			}
		})
	}
}

func TestNew_RejectsEndpointAsComponent(t *testing.T) {
	t.Parallel()

	child := newEndpointTestUA(t, Options{})
	if err := child.Start(t.Context()); err != nil {
		t.Fatalf("UserAgent.Start() on child error = %v, want nil", err)
	}
	t.Cleanup(func() { _ = child.Close() })

	parent, err := New(mustEndpointURI(t, "sip:parent@example.com"), Options{
		Components: []sip.ElementComponent{child},
	})
	if !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("New() error = %v, want %v", err, ErrInvalidConfig)
	}
	if parent != nil {
		t.Fatalf("New() = %v, want nil user agent on error", parent)
	}
	if err := child.admitEndpoint(); err != nil {
		t.Fatalf("UserAgent.admitEndpoint() on child error = %v, want nil", err)
	}
}
