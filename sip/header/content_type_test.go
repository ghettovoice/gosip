package header_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/ghettovoice/gosip/sip/header"
)

func TestContentType_Render(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  *header.ContentType
		opts []header.RenderOptions
		want string
	}{
		{"nil", (*header.ContentType)(nil), nil, ""},
		{"zero", &header.ContentType{}, nil, "Content-Type: /"},
		{
			"full",
			&header.ContentType{
				Type:    "application",
				Subtype: "sdp",
				Params:  make(header.Values).Set("charset", "UTF-8"),
			},
			nil,
			"Content-Type: application/sdp;charset=UTF-8",
		},
		{
			"compact",
			&header.ContentType{
				Type:    "application",
				Subtype: "sdp",
				Params:  make(header.Values).Set("charset", "UTF-8"),
			},
			[]header.RenderOptions{{Compact: true}},
			"c: application/sdp;charset=UTF-8",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.hdr.Render(tt.opts...); got != tt.want {
				t.Errorf("ContentType.Render(opts...) = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestContentType_RenderTo(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		hdr     *header.ContentType
		wantRes string
		wantErr error
	}{
		{"nil", (*header.ContentType)(nil), "", nil},
		{"zero", &header.ContentType{}, "Content-Type: /", nil},
		{
			"full",
			&header.ContentType{
				Type:    "application",
				Subtype: "sdp",
				Params:  make(header.Values).Set("charset", "UTF-8"),
			},
			"Content-Type: application/sdp;charset=UTF-8",
			nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var sb strings.Builder
			_, err := tt.hdr.RenderTo(&sb)
			if diff := cmp.Diff(err, tt.wantErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("ContentType.RenderTo(&sb) error = %v, want %v\ndiff (-got +want):\n%v", err, tt.wantErr, diff)
			}
			if got := sb.String(); got != tt.wantRes {
				t.Errorf("strings.Builder.String() = %q, want %q", got, tt.wantRes)
			}
		})
	}
}

func TestContentType_String(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  *header.ContentType
		want string
	}{
		{"nil", (*header.ContentType)(nil), ""},
		{"zero", &header.ContentType{}, "/"},
		{
			"full",
			&header.ContentType{
				Type:    "application",
				Subtype: "sdp",
				Params:  make(header.Values).Set("charset", "UTF-8"),
			},
			"application/sdp;charset=UTF-8",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.hdr.String(); got != tt.want {
				t.Errorf("ContentType.String() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestContentType_Equal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  *header.ContentType
		val  any
		want bool
	}{
		{"nil ptr to nil", (*header.ContentType)(nil), nil, false},
		{"nil ptr to nil ptr", (*header.ContentType)(nil), (*header.ContentType)(nil), true},
		{"zero ptr to nil ptr", &header.ContentType{}, (*header.ContentType)(nil), false},
		{"zero ptr to zero val", &header.ContentType{}, header.ContentType{}, true},
		{
			"not match 1",
			&header.ContentType{},
			&header.ContentType{Type: "application", Subtype: "sdp"},
			false,
		},
		{
			"not match 2",
			&header.ContentType{Type: "application", Subtype: "*"},
			&header.ContentType{Type: "application", Subtype: "sdp"},
			false,
		},
		{
			"not match 3",
			&header.ContentType{Type: "application", Subtype: "sdp"},
			&header.ContentType{
				Type:    "application",
				Subtype: "sdp",
				Params:  make(header.Values).Set("charset", "UTF-8"),
			},
			false,
		},
		{
			"match",
			&header.ContentType{
				Type:    "application",
				Subtype: "sdp",
				Params:  make(header.Values).Set("charset", "UTF-8"),
			},
			header.ContentType{
				Type:    "application",
				Subtype: "sdp",
				Params:  make(header.Values).Set("charset", "UTF-8"),
			},
			true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.hdr.Equal(tt.val); got != tt.want {
				t.Errorf("ContentType.Equal(val) = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestContentType_IsValid(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  *header.ContentType
		want bool
	}{
		{"nil", (*header.ContentType)(nil), false},
		{"zero", &header.ContentType{}, false},
		{"invalid 1", &header.ContentType{Type: "text"}, false},
		{"invalid 2", &header.ContentType{Subtype: "plain"}, false},
		{"invalid 3", &header.ContentType{Type: "t e x t", Subtype: "plain"}, false},
		{"valid", &header.ContentType{Type: "*", Subtype: "*"}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.hdr.IsValid(); got != tt.want {
				t.Errorf("ContentType.IsValid() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestContentType_Clone(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  *header.ContentType
	}{
		{"nil", nil},
		{"zero", &header.ContentType{}},
		{
			"full",
			&header.ContentType{
				Type:    "text",
				Subtype: "plain",
				Params:  make(header.Values).Set("charset", "UTF-8"),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := tt.hdr.Clone()
			if tt.hdr == nil {
				if got != nil {
					t.Errorf("ContentType.Clone() = %+v, want nil", got)
				}
				return
			}

			if diff := cmp.Diff(got, tt.hdr); diff != "" {
				t.Errorf("ContentType.Clone() = %+v, want %+v\ndiff (-got +want):\n%v", got, tt.hdr, diff)
			}
		})
	}
}

func TestContentType_MarshalJSON(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  *header.ContentType
		want string
	}{
		{"nil", nil, "null"},
		{"zero", &header.ContentType{}, `{"name":"Content-Type","value":"/"}`},
		{
			"full",
			&header.ContentType{
				Type:    "application",
				Subtype: "sdp",
				Params:  make(header.Values).Set("charset", "UTF-8"),
			},
			`{"name":"Content-Type","value":"application/sdp;charset=UTF-8"}`,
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

func TestContentType_UnmarshalJSON(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		data    string
		want    *header.ContentType
		wantErr bool
	}{
		{"null", "null", nil, false},
		{"empty object", `{}`, nil, true},
		{"empty name", `{"value":"text/plain"}`, nil, true},
		{"empty value", `{"name":"Content-Type","value":""}`, &header.ContentType{}, false},
		{"wrong header", `{"name":"From","value":"<sip:alice@example.com>"}`, nil, true},
		{"invalid json", `{"name":"Content-Type","value":`, nil, true},
		{"invalid value", `{"name":"Content-Type","value":"application"}`, nil, true},
		{"zero", `{"name":"Content-Type","value":"/"}`, &header.ContentType{}, false},
		{
			"full",
			`{"name":"Content-Type","value":"application/sdp;charset=UTF-8"}`,
			&header.ContentType{
				Type:    "application",
				Subtype: "sdp",
				Params:  make(header.Values).Set("charset", "UTF-8"),
			},
			false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var got *header.ContentType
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

func TestContentType_RoundTripJSON(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  *header.ContentType
	}{
		{"nil", nil},
		{"zero", &header.ContentType{}},
		{
			"full",
			&header.ContentType{
				Type:    "application",
				Subtype: "sdp",
				Params:  make(header.Values).Set("charset", "UTF-8"),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			data, err := json.Marshal(tt.hdr)
			if err != nil {
				t.Fatalf("json.Marshal(hdr) error = %v, want nil", err)
			}

			var got *header.ContentType
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatalf("json.Unmarshal(data, got) error = %v, want nil", err)
			}
			if diff := cmp.Diff(got, tt.hdr); diff != "" {
				t.Fatalf("round-trip mismatch: got = %+v, want %+v\ndiff (-got +want):\n%v", got, tt.hdr, diff)
			}
		})
	}
}
