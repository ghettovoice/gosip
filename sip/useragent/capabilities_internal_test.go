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
			caps := ua.capabilities()
			if diff := cmp.Diff(tt.want, caps.Methods); diff != "" {
				t.Fatalf("ua.capabilities().Methods mismatch (-want +got):\n%s", diff)
			}
		})
	}

	ua, err := New(Options{AOR: aor, OnMessage: noopCapabilitiesReqHandler})
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}
	caps := ua.capabilities()
	caps.Methods[0] = sip.RequestMethodInvite
	if diff := cmp.Diff(
		[]sip.RequestMethod{sip.RequestMethodMessage, sip.RequestMethodOptions, sip.RequestMethodBye},
		ua.capabilities().Methods,
	); diff != "" {
		t.Fatalf("ua.capabilities().Methods after mutation mismatch (-want +got):\n%s", diff)
	}

	var zero UserAgent
	if got := zero.capabilities().Methods; len(got) != 0 {
		t.Fatalf("zero.capabilities().Methods = %v, want empty", got)
	}
}

func TestUserAgent_Capabilities_ElementAggregation(t *testing.T) {
	t.Parallel()

	ua, err := New(Options{
		AOR:       sessAOR(t),
		OnMessage: noopCapabilitiesReqHandler,
	})
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	elm := &sip.Element{}
	t.Cleanup(func() { _ = elm.Close() })
	elm.UseComponent(endpointAdapter{ua: ua})
	elm.UseComponent(stubCapsProvider{methods: []sip.RequestMethod{sip.RequestMethodInvite}})

	caps := elm.Capabilities()
	for _, method := range []sip.RequestMethod{
		sip.RequestMethodMessage,
		sip.RequestMethodOptions,
		sip.RequestMethodInvite,
	} {
		if !caps.SupportsMethod(method) {
			t.Errorf("elm.Capabilities() does not support %s, want supported", method)
		}
	}

	if diff := cmp.Diff(
		[]sip.RequestMethod{sip.RequestMethodMessage, sip.RequestMethodOptions, sip.RequestMethodBye},
		ua.capabilities().Methods,
	); diff != "" {
		t.Fatalf("ua.capabilities().Methods mismatch (-want +got):\n%s", diff)
	}
}
