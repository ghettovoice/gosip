package useragent_test

import (
	"testing"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/useragent"
)

type externalStandaloneEndpoint struct {
	sip.StandaloneEndpoint
	closed bool
}

func (ep *externalStandaloneEndpoint) Close() error {
	ep.closed = true
	return nil
}

func TestStandaloneEndpoint_RejectsElementMount(t *testing.T) {
	t.Parallel()

	ep := &externalStandaloneEndpoint{}
	elm := &sip.Element{}
	unbind := elm.UseComponent(ep)
	if unbind == nil {
		t.Fatal("elm.UseComponent() unbind = nil, want non-nil")
	}
	t.Cleanup(unbind)
	if err := elm.Close(); err != nil {
		t.Fatalf("elm.Close() error = %v, want nil", err)
	}
	if ep.closed {
		t.Fatal("external endpoint was closed by the Element, want it left open")
	}
}

func TestStandaloneEndpoint_RejectsUserAgentComponent(t *testing.T) {
	t.Parallel()

	aor, err := sip.ParseURI("sip:alice@example.test")
	if err != nil {
		t.Fatalf("sip.ParseURI() error = %v, want nil", err)
	}
	ua, err := useragent.New(useragent.Options{
		AOR:        aor,
		Components: []sip.ElementComponent{&externalStandaloneEndpoint{}},
	})
	if ua != nil {
		t.Cleanup(func() { _ = ua.Close() })
		t.Error("useragent.New() returned an endpoint, want nil")
	}
	if !errors.Is(err, useragent.ErrInvalidConfig) {
		t.Fatalf("useragent.New() error = %v, want %v", err, useragent.ErrInvalidConfig)
	}
}
