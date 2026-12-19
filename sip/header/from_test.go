package header_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/uri"
)

func TestFrom_Render(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  *header.From
		opts []header.RenderOptions
		want string
	}{
		{"nil", (*header.From)(nil), nil, ""},
		{"zero", &header.From{}, nil, "From: <>"},
		{
			"full",
			&header.From{
				DisplayName: "A. G. Bell",
				URI: &uri.SIP{
					User:   uri.MakeUserInfo("agb"),
					Addr:   uri.MakeHostAddr("bell-telephone.com"),
					Params: make(header.Values).Set("transport", "udp"),
				},
				Params: make(header.Values).Set("tag", "a48s"),
			},
			[]header.RenderOptions{{Compact: true}},
			"f: \"A. G. Bell\" <sip:agb@bell-telephone.com;transport=udp>;tag=a48s",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.hdr.Render(tt.opts...); got != tt.want {
				t.Errorf("From.Render(opts...) = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFrom_RenderTo(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		hdr     *header.From
		wantRes string
		wantErr error
	}{
		{"nil", (*header.From)(nil), "", nil},
		{"zero", &header.From{}, "From: <>", nil},
		{
			"full",
			&header.From{
				DisplayName: "A. G. Bell",
				URI: &uri.SIP{
					User:   uri.MakeUserInfo("agb"),
					Addr:   uri.MakeHostAddr("bell-telephone.com"),
					Params: make(header.Values).Set("transport", "udp"),
				},
				Params: make(header.Values).Set("tag", "a48s"),
			},
			"From: \"A. G. Bell\" <sip:agb@bell-telephone.com;transport=udp>;tag=a48s",
			nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var sb strings.Builder
			_, err := tt.hdr.RenderTo(&sb)
			if diff := cmp.Diff(err, tt.wantErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("From.RenderTo(&sb) error = %v, want %v\ndiff (-got +want):\n%v", err, tt.wantErr, diff)
			}
			if got := sb.String(); got != tt.wantRes {
				t.Errorf("strings.Builder.String() = %q, want %q", got, tt.wantRes)
			}
		})
	}
}

func TestFrom_String(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  *header.From
		want string
	}{
		{"nil", (*header.From)(nil), ""},
		{"zero", &header.From{}, "<>"},
		{
			"full",
			&header.From{
				DisplayName: "A. G. Bell",
				URI: &uri.SIP{
					User:   uri.MakeUserInfo("agb"),
					Addr:   uri.MakeHostAddr("bell-telephone.com"),
					Params: make(header.Values).Set("transport", "udp"),
				},
				Params: make(header.Values).Set("tag", "a48s"),
			},
			"\"A. G. Bell\" <sip:agb@bell-telephone.com;transport=udp>;tag=a48s",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.hdr.String(); got != tt.want {
				t.Errorf("From.String() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFrom_Equal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  *header.From
		val  any
		want bool
	}{
		{"nil ptr to nil", (*header.From)(nil), nil, false},
		{"nil ptr to nil ptr", (*header.From)(nil), (*header.From)(nil), true},
		{"zero ptr to nil ptr", &header.From{}, (*header.From)(nil), false},
		{"zero ptr to zero val", &header.From{}, header.From{}, true},
		{
			"not match 1",
			&header.From{},
			header.From{
				URI: &uri.SIP{
					User:   uri.MakeUserInfo("agb"),
					Addr:   uri.MakeHostAddr("bell-telephone.com"),
					Params: make(header.Values).Set("transport", "udp"),
				},
			},
			false,
		},
		{
			"not match 2",
			&header.From{
				DisplayName: "A. G. Bell",
				URI: &uri.SIP{
					User:   uri.MakeUserInfo("agb"),
					Addr:   uri.MakeHostAddr("bell-telephone.com"),
					Params: make(header.Values).Set("transport", "udp"),
				},
				Params: make(header.Values).Set("tag", "a48s"),
			},
			&header.From{
				DisplayName: "A. G. Bell",
				URI: &uri.SIP{
					User: uri.MakeUserInfo("AGB"),
					Addr: uri.MakeHostAddr("bell-telephone.com"),
				},
				Params: make(header.Values).Set("tag", "qwerty"),
			},
			false,
		},
		{
			"not match 3",
			&header.From{
				DisplayName: "A. G. Bell",
				URI: &uri.SIP{
					User:   uri.MakeUserInfo("agb"),
					Addr:   uri.MakeHostAddr("bell-telephone.com"),
					Params: make(header.Values).Set("transport", "udp"),
				},
				Params: make(header.Values).Set("tag", "a48s").Set("x", "def"),
			},
			&header.From{
				URI: &uri.SIP{
					User:   uri.MakeUserInfo("agb"),
					Addr:   uri.MakeHostAddr("bell-telephone.com"),
					Params: make(header.Values).Set("transport", "udp"),
				},
				Params: make(header.Values).Set("tag", "a48s").Set("x", "abc"),
			},
			false,
		},
		{
			"match",
			&header.From{
				DisplayName: "A. G. Bell",
				URI: &uri.SIP{
					User:   uri.MakeUserInfo("agb"),
					Addr:   uri.MakeHostAddr("bell-telephone.com"),
					Params: make(header.Values).Set("transport", "udp"),
				},
				Params: make(header.Values).Set("tag", "a48s"),
			},
			header.From{
				URI: &uri.SIP{
					User:   uri.MakeUserInfo("agb"),
					Addr:   uri.MakeHostAddr("bell-telephone.com"),
					Params: make(header.Values).Set("transport", "udp"),
				},
				Params: make(header.Values).Set("tag", "a48s").Set("x", "abc"),
			},
			true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.hdr.Equal(tt.val); got != tt.want {
				t.Errorf("From.Equal(val) = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestFrom_IsValid(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  *header.From
		want bool
	}{
		{"nil", (*header.From)(nil), false},
		{"zero", &header.From{}, false},
		{"invalid", &header.From{URI: (*uri.SIP)(nil)}, false},
		{
			"valid",
			&header.From{
				URI: &uri.SIP{Addr: uri.MakeHostAddr("bell-telephone.com")},
			},
			true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.hdr.IsValid(); got != tt.want {
				t.Errorf("From.IsValid() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestFrom_Clone(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  *header.From
	}{
		{"nil", nil},
		{"zero", &header.From{}},
		{
			"full",
			&header.From{
				DisplayName: "A. G. Bell",
				URI: &uri.SIP{
					User:   uri.MakeUserInfo("agb"),
					Addr:   uri.MakeHostAddr("bell-telephone.com"),
					Params: make(header.Values).Set("transport", "udp"),
				},
				Params: make(header.Values).Set("tag", "a48s").Set("x", "def"),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := tt.hdr.Clone()
			if tt.hdr == nil {
				if got != nil {
					t.Errorf("From.Clone() = %+v, want nil", got)
				}
				return
			}

			if diff := cmp.Diff(got, tt.hdr); diff != "" {
				t.Errorf("From.Clone() = %+v, want %+v\ndiff (-got +want):\n%v", got, tt.hdr, diff)
			}
		})
	}
}

func TestFrom_MarshalJSON(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  *header.From
		want string
	}{
		{"nil", nil, "null"},
		{"zero", &header.From{}, `{"name":"From","value":"\u003c\u003e"}`},
		{
			"simple",
			&header.From{
				URI: &uri.SIP{
					User: uri.MakeUserInfo("alice"),
					Addr: uri.MakeHostAddr("example.com"),
				},
			},
			`{"name":"From","value":"\u003csip:alice@example.com\u003e"}`,
		},
		{
			"full",
			&header.From{
				DisplayName: "A. G. Bell",
				URI: &uri.SIP{
					User:   uri.MakeUserInfo("agb"),
					Addr:   uri.MakeHostAddr("bell-telephone.com"),
					Params: make(header.Values).Set("transport", "udp"),
				},
				Params: make(header.Values).Set("tag", "a48s"),
			},
			`{"name":"From","value":"\"A. G. Bell\" \u003csip:agb@bell-telephone.com;transport=udp\u003e;tag=a48s"}`,
		},
		{
			"with multiple params",
			&header.From{
				DisplayName: "Alice",
				URI: &uri.SIP{
					User: uri.MakeUserInfo("alice"),
					Addr: uri.MakeHostAddr("example.com"),
				},
				Params: make(header.Values).Set("tag", "xyz123").Set("expires", "3600"),
			},
			`{"name":"From","value":"\"Alice\" \u003csip:alice@example.com\u003e;expires=3600;tag=xyz123"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := json.Marshal(tt.hdr)
			if err != nil {
				t.Fatalf("json.Marshal(hdr) error = %v, want nil", err)
			}
			if got := string(got); got != tt.want {
				t.Fatalf("json.Marshal(hdr) = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFrom_UnmarshalJSON(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		data    string
		want    *header.From
		wantErr bool
	}{
		{"null", "null", nil, false},
		{"empty object", `{}`, nil, true},
		{"empty name", `{"value":"<sip:alice@example.com>"}`, nil, true},
		{"empty value", `{"name":"From","value":""}`, &header.From{}, false},
		{"invalid json", `{"name":"From","value":`, nil, true},
		{"wrong header type", `{"name":"To","value":"<sip:alice@example.com>"}`, nil, true},
		{"zero", `{"name":"From","value":"<>"}`, &header.From{}, false},
		{
			"simple",
			`{"name":"From","value":"<sip:alice@example.com>"}`,
			&header.From{
				URI: &uri.SIP{
					User: uri.MakeUserInfo("alice"),
					Addr: uri.MakeHostAddr("example.com"),
				},
			},
			false,
		},
		{
			"full",
			`{"name":"From","value":"\"A. G. Bell\" <sip:agb@bell-telephone.com;transport=udp>;tag=a48s"}`,
			&header.From{
				DisplayName: "A. G. Bell",
				URI: &uri.SIP{
					User:   uri.MakeUserInfo("agb"),
					Addr:   uri.MakeHostAddr("bell-telephone.com"),
					Params: make(header.Values).Set("transport", "udp"),
				},
				Params: make(header.Values).Set("tag", "a48s"),
			},
			false,
		},
		{
			"with multiple params",
			`{"name":"From","value":"\"Alice\" <sip:alice@example.com>;tag=xyz123;expires=3600"}`,
			&header.From{
				DisplayName: "Alice",
				URI: &uri.SIP{
					User: uri.MakeUserInfo("alice"),
					Addr: uri.MakeHostAddr("example.com"),
				},
				Params: make(header.Values).Set("tag", "xyz123").Set("expires", "3600"),
			},
			false,
		},
		{
			"compact form",
			`{"name":"f","value":"<sip:bob@biloxi.com>;tag=1234"}`,
			&header.From{
				URI: &uri.SIP{
					User: uri.MakeUserInfo("bob"),
					Addr: uri.MakeHostAddr("biloxi.com"),
				},
				Params: make(header.Values).Set("tag", "1234"),
			},
			false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var got *header.From
			if err := json.Unmarshal([]byte(tt.data), &got); err != nil {
				if !tt.wantErr {
					t.Fatalf("json.Unmarshal(data, got) error = %v, want nil", err)
				}
				return
			}

			if tt.wantErr {
				t.Fatal("json.Unmarshal(data, got) error = nil, want error")
			}

			if diff := cmp.Diff(got, tt.want); diff != "" {
				t.Fatalf("unmarshal mismatch: got = %+v, want %+v\ndiff (-got +want):\n%v", got, tt.want, diff)
			}
		})
	}
}

func TestFrom_RoundTripJSON(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  *header.From
	}{
		{"nil", nil},
		{"zero", &header.From{}},
		{
			"simple",
			&header.From{
				URI: &uri.SIP{
					User: uri.MakeUserInfo("alice"),
					Addr: uri.MakeHostAddr("example.com"),
				},
			},
		},
		{
			"with display name",
			&header.From{
				DisplayName: "Alice Smith",
				URI: &uri.SIP{
					User: uri.MakeUserInfo("alice"),
					Addr: uri.MakeHostAddr("example.com"),
				},
				Params: make(header.Values).Set("tag", "abc123"),
			},
		},
		{
			"full",
			&header.From{
				DisplayName: "A. G. Bell",
				URI: &uri.SIP{
					User:   uri.MakeUserInfo("agb"),
					Addr:   uri.MakeHostAddr("bell-telephone.com"),
					Params: make(header.Values).Set("transport", "udp").Set("user", "phone"),
				},
				Params: make(header.Values).Set("tag", "a48s").Set("expires", "3600"),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// Marshal
			data, err := json.Marshal(tt.hdr)
			if err != nil {
				t.Fatalf("json.Marshal(hdr) error = %v, want nil", err)
			}

			// Unmarshal
			var got *header.From
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatalf("json.Unmarshal(data, got) error = %v, want nil", err)
			}
			if diff := cmp.Diff(got, tt.hdr); diff != "" {
				t.Fatalf("round-trip mismatch: got = %+v, want %+v\ndiff (-got +want):\n%v", got, tt.hdr, diff)
			}
		})
	}
}
