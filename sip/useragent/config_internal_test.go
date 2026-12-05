package useragent

import (
	"context"
	"net/netip"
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

	ua, err := New(Options{
		AOR:            aor,
		Contact:        contact,
		RedirectPolicy: policy,
	})
	if err != nil {
		t.Fatalf("useragent.New() error = %v, want nil", err)
	}
	p := ua.opts.RedirectPolicy
	if p == nil || p.MaxDepth != 5 || p.MaxAttempts != 10 || p.Timeout != 32*time.Second {
		t.Fatalf("policy defaults = %+v, want depth 5, attempts 10, timeout 32s", p)
	}
	if ua.opts.MaxAuthAttempts != 3 {
		t.Fatalf("ua.opts.MaxAuthAttempts = %d, want 3", ua.opts.MaxAuthAttempts)
	}
	if ua.opts.AOR == aor || ua.opts.Contact == contact || ua.opts.RedirectPolicy == policy {
		t.Fatal("useragent.New kept a caller-owned pointer")
	}

	// Later caller mutation leaves the stored copies unchanged.
	aor.User = sip.MakeUserInfo("eve")
	contact.Addr = sip.MakeHostAddr("attacker.example.com")
	policy.MaxDepth = 1

	if got := ua.opts.AOR.User.Username(); got != "alice" {
		t.Fatalf("ua.opts.AOR.User.Username() = %q, want %q", got, "alice")
	}
	if got := ua.opts.Contact.Addr.Host(); got != "192.0.2.1" {
		t.Fatalf("ua.opts.Contact.Addr.Host() = %q, want %q", got, "192.0.2.1")
	}
	if ua.opts.RedirectPolicy.MaxDepth != 5 {
		t.Fatalf("ua.opts.RedirectPolicy.MaxDepth = %d, want 5", ua.opts.RedirectPolicy.MaxDepth)
	}
}

type recordingTransport struct {
	sip.StdMsgInterceptChain

	meta   sip.TransportMetadata
	binds  int
	serves int
	closes int
}

func (tp *recordingTransport) SendRequest(context.Context, *sip.RequestEnvelope, ...sip.SendRequestOptions) error {
	return nil
}

func (tp *recordingTransport) SendResponse(context.Context, *sip.ResponseEnvelope, ...sip.SendResponseOptions) error {
	return nil
}

func (tp *recordingTransport) Respond(context.Context, *sip.RequestEnvelope, sip.ResponseStatus, ...sip.RespondOptions) error {
	return nil
}

func (tp *recordingTransport) Metadata() sip.TransportMetadata { return tp.meta }

func (tp *recordingTransport) Close() error {
	tp.closes++
	return nil
}

func (tp *recordingTransport) Listen(context.Context, string) (sip.TransportListener, error) {
	tp.binds++
	return &recordingListener{tp: tp}, nil
}

func (tp *recordingTransport) MatchSentBy(sip.Addr) bool { return false }

type recordingListener struct {
	tp *recordingTransport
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
	tpA := &recordingTransport{meta: sip.UDPMetadata()}
	tpB := &recordingTransport{meta: sip.UDPMetadata()}
	compA := &recordingComponent{}
	compB := &recordingComponent{}
	listenersA := []ListenerOptions{{Protocol: "UDP", Address: "127.0.0.1:0"}}
	transportsA := []sip.Transport{tpA}
	componentsA := []sip.ElementComponent{compA}

	a, err := New(Options{
		AOR:        aor,
		Contact:    contact,
		Listeners:  listenersA,
		Transports: transportsA,
		Components: componentsA,
	})
	if err != nil {
		t.Fatalf("useragent.New() error = %v, want nil", err)
	}
	b, err := New(Options{
		AOR:        mustEndpointURI(t, "sip:bob@example.com"),
		Listeners:  []ListenerOptions{{Protocol: "UDP", Address: "127.0.0.1:0"}},
		Transports: []sip.Transport{tpB},
		Components: []sip.ElementComponent{compB},
	})
	if err != nil {
		t.Fatalf("useragent.New() error = %v, want nil", err)
	}
	if a.elm == nil || a.elm == b.elm {
		t.Fatal("endpoints must have distinct Elements")
	}
	for name, tp := range map[string]*recordingTransport{"first": tpA, "second": tpB} {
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
	transportsA[0] = &recordingTransport{meta: sip.UDPMetadata()}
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
	if got := a.opts.AOR.User.Username(); got != "alice" {
		t.Fatalf("ua.opts.AOR.User.Username() = %q, want %q", got, "alice")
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
	validTP := &recordingTransport{meta: sip.UDPMetadata()}
	lowerMeta := sip.UDPMetadata()
	lowerMeta.Proto = "udp"
	lowerTP := &recordingTransport{meta: lowerMeta}
	invalidMeta := sip.UDPMetadata()
	invalidMeta.Proto = "bad proto"
	invalidTP := &recordingTransport{meta: invalidMeta}
	var nilTP *recordingTransport
	var nilComp *recordingComponent

	tests := []struct {
		name   string
		opts   Options
		probes []*recordingTransport
	}{
		{
			name: "typed nil transport",
			opts: Options{
				AOR:            aor,
				RedirectPolicy: policy,
				Transports:     []sip.Transport{nilTP},
			},
		},
		{
			name: "typed nil component",
			opts: Options{
				AOR:        aor,
				Components: []sip.ElementComponent{nilComp},
			},
		},
		{
			name: "duplicate canonical transport protocol",
			opts: Options{
				AOR:            aor,
				RedirectPolicy: policy,
				Transports:     []sip.Transport{validTP, lowerTP},
			},
			probes: []*recordingTransport{validTP, lowerTP},
		},
		{
			name: "invalid transport protocol",
			opts: Options{
				AOR:            aor,
				RedirectPolicy: policy,
				Transports:     []sip.Transport{invalidTP},
			},
			probes: []*recordingTransport{invalidTP},
		},
		{
			name: "empty bind address",
			opts: Options{
				AOR:            aor,
				RedirectPolicy: policy,
				Transports:     []sip.Transport{validTP},
				Listeners:      []ListenerOptions{{Protocol: "UDP"}},
			},
			probes: []*recordingTransport{validTP},
		},
		{
			name: "tcp listener with only default udp transport",
			opts: Options{
				AOR:            aor,
				RedirectPolicy: policy,
				Listeners:      []ListenerOptions{{Protocol: "TCP", Address: "127.0.0.1:5060"}},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ua, err := New(tt.opts)
			if err == nil {
				t.Fatal("useragent.New() error = nil, want error")
			}
			if !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("useragent.New() error = %v, want %v", err, ErrInvalidConfig)
			}
			if ua != nil {
				t.Fatalf("useragent.New() = %v, want nil user agent on error", ua)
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
		t.Fatalf("child.Start() error = %v, want nil", err)
	}
	t.Cleanup(func() { _ = child.Close() })

	parent, err := New(Options{
		AOR:        mustEndpointURI(t, "sip:parent@example.com"),
		Components: []sip.ElementComponent{child},
	})
	if !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("useragent.New() error = %v, want %v", err, ErrInvalidConfig)
	}
	if parent != nil {
		t.Fatalf("useragent.New() = %v, want nil user agent on error", parent)
	}
	if err := child.admitEndpoint(); err != nil {
		t.Fatalf("child.admitEndpoint() error = %v, want nil", err)
	}
}
