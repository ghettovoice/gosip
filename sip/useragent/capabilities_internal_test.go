package useragent

import (
	"context"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/ghettovoice/gosip/sip"
)

func noopCapabilitiesReqHandler(context.Context, *IncomingMessage) error { return nil }

func TestUserAgent_Capabilities(t *testing.T) {
	t.Parallel()

	aor := sessAOR(t)
	tests := []struct {
		name string
		opts Options
		want []sip.RequestMethod
	}{
		{
			name: "default options",
			opts: Options{AOR: aor},
			want: []sip.RequestMethod{sip.RequestMethodOptions, sip.RequestMethodBye},
		},
		{
			name: "message handler",
			opts: Options{AOR: aor, OnMessage: noopCapabilitiesReqHandler},
			want: []sip.RequestMethod{sip.RequestMethodMessage, sip.RequestMethodOptions, sip.RequestMethodBye},
		},
		{
			name: "message handler without options auto answer",
			opts: Options{
				AOR:                      aor,
				OnMessage:                noopCapabilitiesReqHandler,
				DisableOptionsAutoAnswer: true,
			},
			want: []sip.RequestMethod{sip.RequestMethodMessage, sip.RequestMethodBye},
		},
		{
			name: "options auto answer disabled",
			opts: Options{AOR: aor, DisableOptionsAutoAnswer: true},
			want: []sip.RequestMethod{sip.RequestMethodBye},
		},
		{
			name: "options handler without auto answer",
			opts: Options{
				AOR:                      aor,
				OnOptions:                noopCapabilitiesReqHandler,
				DisableOptionsAutoAnswer: true,
			},
			want: []sip.RequestMethod{sip.RequestMethodOptions, sip.RequestMethodBye},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ua, err := New(tt.opts)
			if err != nil {
				t.Fatalf("New() error = %v, want nil", err)
			}
			caps := ua.capabils()
			if diff := cmp.Diff(tt.want, caps.Methods); diff != "" {
				t.Fatalf("UserAgent.capabils().Methods mismatch (-want +got):\n%s", diff)
			}
		})
	}

	ua, err := New(Options{AOR: aor, OnMessage: noopCapabilitiesReqHandler})
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}
	caps := ua.capabils()
	caps.Methods[0] = sip.RequestMethodInvite
	if diff := cmp.Diff(
		[]sip.RequestMethod{sip.RequestMethodMessage, sip.RequestMethodOptions, sip.RequestMethodBye},
		ua.capabils().Methods,
	); diff != "" {
		t.Fatalf("UserAgent.capabils().Methods after mutation mismatch (-want +got):\n%s", diff)
	}

	var zero UserAgent
	if got := zero.capabils().Methods; len(got) != 0 {
		t.Fatalf("zero UserAgent.capabils().Methods = %v, want empty", got)
	}
}

func TestUserAgent_Capabilities_ElementAggregation(t *testing.T) {
	t.Parallel()

	ua, err := New(Options{
		AOR:        sessAOR(t),
		OnMessage:  noopCapabilitiesReqHandler,
		Components: []sip.ElementComponent{stubCapsProvider{methods: []sip.RequestMethod{sip.RequestMethodInvite}}},
	})
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}
	if err := ua.Start(t.Context()); err != nil {
		t.Fatalf("UserAgent.Start() error = %v, want nil", err)
	}
	t.Cleanup(func() { _ = ua.Close() })

	elm := ua.elm
	caps := elm.Capabilities()
	for _, method := range []sip.RequestMethod{
		sip.RequestMethodMessage,
		sip.RequestMethodOptions,
		sip.RequestMethodInvite,
	} {
		if !caps.SupportsMethod(method) {
			t.Errorf("sip.Element.Capabilities() does not support %s, want supported", method)
		}
	}

	if diff := cmp.Diff(
		[]sip.RequestMethod{sip.RequestMethodMessage, sip.RequestMethodOptions, sip.RequestMethodBye},
		ua.capabils().Methods,
	); diff != "" {
		t.Fatalf("UserAgent.capabils().Methods mismatch (-want +got):\n%s", diff)
	}
}
