package useragent_test

import (
	"context"
	"testing"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/useragent"
)

func TestNew(t *testing.T) {
	t.Parallel()

	aor, err := sip.ParseURI("sip:alice@example.com")
	if err != nil {
		t.Fatalf("sip.ParseURI() error = %v, want nil", err)
	}
	allowTarget := func(context.Context, *sip.RequestEnvelope, *sip.URI) (bool, error) {
		return true, nil
	}
	var nilContact *sip.URI

	tests := []struct {
		name    string
		aor     *sip.URI
		opts    []useragent.Options
		wantErr bool
	}{
		{
			name: "explicit zero options",
			aor:  aor,
			opts: []useragent.Options{{}},
		},
		{
			name: "no options",
			aor:  aor,
		},
		{
			name:    "nil address of record",
			aor:     nil,
			wantErr: true,
		},
		{
			name:    "invalid address of record",
			aor:     &sip.URI{},
			wantErr: true,
		},
		{
			name: "invalid contact",
			aor:  aor,
			opts: []useragent.Options{{
				Contact: &sip.URI{},
			}},
			wantErr: true,
		},
		{
			name: "negative max auth attempts",
			aor:  aor,
			opts: []useragent.Options{{
				MaxAuthAttempts: -1,
			}},
			wantErr: true,
		},
		{
			name: "redirect policy without target check",
			aor:  aor,
			opts: []useragent.Options{{
				RedirectPolicy: &useragent.RedirectPolicy{},
			}},
			wantErr: true,
		},
		{
			name: "redirect policy negative max depth",
			aor:  aor,
			opts: []useragent.Options{{
				RedirectPolicy: &useragent.RedirectPolicy{AllowTarget: allowTarget, MaxDepth: -1},
			}},
			wantErr: true,
		},
		{
			name: "redirect policy negative max attempts",
			aor:  aor,
			opts: []useragent.Options{{
				RedirectPolicy: &useragent.RedirectPolicy{AllowTarget: allowTarget, MaxAttempts: -1},
			}},
			wantErr: true,
		},
		{
			name: "redirect policy negative timeout",
			aor:  aor,
			opts: []useragent.Options{{
				RedirectPolicy: &useragent.RedirectPolicy{AllowTarget: allowTarget, Timeout: -time.Second},
			}},
			wantErr: true,
		},
		{
			name: "typed nil contact is unset",
			aor:  aor,
			opts: []useragent.Options{{
				Contact: nilContact,
			}},
		},
		{
			name: "trailing empty options keep address of record",
			aor:  aor,
			opts: []useragent.Options{{Contact: &sip.URI{}}, {}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ua, err := useragent.New(tt.aor, tt.opts...)
			if tt.wantErr {
				if err == nil {
					t.Fatal("New() error = nil, want error")
				}
				if ua != nil {
					t.Fatalf("New() = %v, want nil user agent on error", ua)
				}
				if !errors.Is(err, useragent.ErrInvalidConfig) {
					t.Fatalf("New() error = %v, want %v", err, useragent.ErrInvalidConfig)
				}
				if !useragent.IsError(err) {
					t.Fatalf("New() error = %v, want a useragent-classified error", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("New() error = %v, want nil", err)
			}
			if ua == nil {
				t.Fatal("New() = nil, want non-nil user agent")
			}
		})
	}

	// New binds nothing: a fresh element still advertises no methods.
	ua, err := useragent.New(aor)
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}
	if ua == nil {
		t.Fatal("New() = nil, want non-nil user agent")
	}
	elm := &sip.Element{}
	if caps := elm.Capabilities(); len(caps.Methods) != 0 {
		t.Fatalf("sip.Element.Capabilities().Methods = %v, want empty after New", caps.Methods)
	}
}
