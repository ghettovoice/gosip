package registration_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/registration"
)

func TestBindingSnapshot_JSON(t *testing.T) {
	t.Parallel()

	confirmedAt := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	want := registration.BindingSnapshot{
		Contact:     &sip.URI{Addr: sip.MakeHostAddr("alice.example.test")},
		ConfirmedAt: confirmedAt,
		ExpiresAt:   confirmedAt.Add(time.Hour),
		Active:      true,
		Error:       registration.ErrUnconfirmed,
	}
	data, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("json.Marshal(registration.BindingSnapshot) error = %v, want nil", err)
	}
	var wire map[string]any
	if err := json.Unmarshal(data, &wire); err != nil {
		t.Fatalf("json.Unmarshal(binding snapshot object) error = %v, want nil", err)
	}
	wantWire := map[string]any{
		"contact":      "sip:alice.example.test",
		"confirmed_at": "2026-01-01T00:00:00Z",
		"expires_at":   "2026-01-01T01:00:00Z",
		"active":       true,
		"response":     nil,
	}
	if diff := cmp.Diff(wantWire, wire); diff != "" {
		t.Fatalf("binding snapshot JSON mismatch (-want +got):\n%s", diff)
	}
	var got registration.BindingSnapshot
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("json.Unmarshal(registration.BindingSnapshot) error = %v, want nil", err)
	}
	want.Error = nil
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("binding snapshot round trip mismatch (-want +got):\n%s", diff)
	}
}
