package header_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/ghettovoice/gosip/sip/header"
)

func TestAuthenticationInfo_Render(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  *header.AuthenticationInfo
		want string
	}{
		{"nil", (*header.AuthenticationInfo)(nil), ""},
		{"zero", &header.AuthenticationInfo{}, "Authentication-Info: "},
		{
			"full",
			&header.AuthenticationInfo{
				NextNonce:  "qwerty",
				QOP:        "auth-int",
				RspAuth:    "abcdef",
				CNonce:     "1q2w3e",
				NonceCount: 5,
			},
			`Authentication-Info: cnonce="1q2w3e", nc=00000005, nextnonce="qwerty", qop=auth-int, rspauth="abcdef"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.hdr.Render(); got != tt.want {
				t.Errorf("AuthenticationInfo.Render() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestAuthenticationInfo_RenderTo(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		hdr     *header.AuthenticationInfo
		wantRes string
		wantErr error
	}{
		{"nil", (*header.AuthenticationInfo)(nil), "", nil},
		{"zero", &header.AuthenticationInfo{}, "Authentication-Info: ", nil},
		{
			"full",
			&header.AuthenticationInfo{
				NextNonce:  "qwerty",
				QOP:        "auth-int",
				RspAuth:    "abcdef",
				CNonce:     "1q2w3e",
				NonceCount: 5,
			},
			`Authentication-Info: cnonce="1q2w3e", nc=00000005, nextnonce="qwerty", qop=auth-int, rspauth="abcdef"`,
			nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var sb strings.Builder
			_, err := tt.hdr.RenderTo(&sb)
			if diff := cmp.Diff(err, tt.wantErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("AuthenticationInfo.RenderTo(&sb) error = %v, want %v\ndiff (-got +want):\n%v", err, tt.wantErr, diff)
			}
			if got := sb.String(); got != tt.wantRes {
				t.Errorf("strings.Builder.String() = %q, want %q", got, tt.wantRes)
			}
		})
	}
}

func TestAuthenticationInfo_String(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  *header.AuthenticationInfo
		want string
	}{
		{"nil", (*header.AuthenticationInfo)(nil), ""},
		{"zero", &header.AuthenticationInfo{}, ""},
		{
			"full",
			&header.AuthenticationInfo{
				NextNonce:  "qwerty",
				QOP:        "auth-int",
				RspAuth:    "abcdef",
				CNonce:     "1q2w3e",
				NonceCount: 5,
			},
			`cnonce="1q2w3e", nc=00000005, nextnonce="qwerty", qop=auth-int, rspauth="abcdef"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.hdr.String(); got != tt.want {
				t.Errorf("AuthenticationInfo.String() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestAuthenticationInfo_Equal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  *header.AuthenticationInfo
		val  any
		want bool
	}{
		{"nil ptr to nil", (*header.AuthenticationInfo)(nil), nil, false},
		{"nil ptr to nil ptr", (*header.AuthenticationInfo)(nil), (*header.AuthenticationInfo)(nil), true},
		{"zero ptr to nil ptr", &header.AuthenticationInfo{}, (*header.AuthenticationInfo)(nil), false},
		{"zero to zero", &header.AuthenticationInfo{}, header.AuthenticationInfo{}, true},
		{
			"not match 1",
			&header.AuthenticationInfo{
				NextNonce:  "qwerty",
				QOP:        "auth",
				RspAuth:    "abcdef",
				CNonce:     "1q2w3e",
				NonceCount: 5,
			},
			&header.AuthenticationInfo{
				NextNonce:  "QWERTY",
				QOP:        "auth",
				RspAuth:    "abcdef",
				CNonce:     "1q2w3e",
				NonceCount: 5,
			},
			false,
		},
		{
			"not match 2",
			&header.AuthenticationInfo{
				NextNonce:  "qwerty",
				QOP:        "auth",
				RspAuth:    "abcdef",
				CNonce:     "1q2w3e",
				NonceCount: 5,
			},
			&header.AuthenticationInfo{
				NextNonce:  "qwerty",
				QOP:        "auth",
				RspAuth:    "abcdef",
				CNonce:     "1q2w3e",
				NonceCount: 10,
			},
			false,
		},
		{
			"match",
			&header.AuthenticationInfo{
				NextNonce:  "qwerty",
				QOP:        "auth",
				RspAuth:    "abcdef",
				CNonce:     "1q2w3e",
				NonceCount: 5,
			},
			header.AuthenticationInfo{
				NextNonce:  "qwerty",
				QOP:        "AUTH",
				RspAuth:    "abcdef",
				CNonce:     "1q2w3e",
				NonceCount: 5,
			},
			true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.hdr.Equal(tt.val); got != tt.want {
				t.Errorf("AuthenticationInfo.Equal(val) = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestAuthenticationInfo_IsValid(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  *header.AuthenticationInfo
		want bool
	}{
		{"nil", (*header.AuthenticationInfo)(nil), false},
		{"zero", &header.AuthenticationInfo{}, false},
		{"invalid 1", &header.AuthenticationInfo{QOP: "a b c"}, false},
		{"invalid 2", &header.AuthenticationInfo{QOP: "auth"}, false},
		{"valid 1", &header.AuthenticationInfo{NextNonce: "qwerty"}, true},
		{"valid 2", &header.AuthenticationInfo{NextNonce: "qwerty", QOP: "auth"}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.hdr.IsValid(); got != tt.want {
				t.Errorf("AuthenticationInfo.IsValid() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestAuthenticationInfo_Clone(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  *header.AuthenticationInfo
	}{
		{"nil", nil},
		{"zero", &header.AuthenticationInfo{}},
		{
			"full",
			&header.AuthenticationInfo{
				NextNonce:  "qwerty",
				QOP:        "auth",
				RspAuth:    "abcdef",
				CNonce:     "1q2w3e",
				NonceCount: 5,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := tt.hdr.Clone()
			if tt.hdr == nil {
				if got != nil {
					t.Errorf("AuthenticationInfo.Clone() = %+v, want nil", got)
				}
				return
			}
			if diff := cmp.Diff(got, tt.hdr); diff != "" {
				t.Errorf("AuthenticationInfo.Clone() = %+v, want %+v\ndiff (-got +want):\n%v", got, tt.hdr, diff)
			}
		})
	}
}

func TestAuthenticationInfo_MarshalJSON(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  *header.AuthenticationInfo
		want string
	}{
		{"nil", nil, "null"},
		{"zero", &header.AuthenticationInfo{}, `{"name":"Authentication-Info","value":""}`},
		{
			"full",
			&header.AuthenticationInfo{
				NextNonce:  "qwerty",
				QOP:        "auth-int",
				RspAuth:    "abcdef",
				CNonce:     "1q2w3e",
				NonceCount: 5,
			},
			`{"name":"Authentication-Info","value":"cnonce=\"1q2w3e\", nc=00000005, nextnonce=\"qwerty\", qop=auth-int, rspauth=\"abcdef\""}`,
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
				t.Fatalf("json.Marshal() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestAuthenticationInfo_UnmarshalJSON(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		data    string
		want    *header.AuthenticationInfo
		wantErr bool
	}{
		{"null", "null", nil, false},
		{"empty object", `{}`, nil, true},
		{"empty name", `{"value":"cnonce=\"1q2w3e\", nc=00000005, nextnonce=\"qwerty\", qop=auth-int, rspauth=\"abcdef\""}`, nil, true},
		{"empty value", `{"name":"Authentication-Info","value":""}`, &header.AuthenticationInfo{}, false},
		{"wrong header", `{"name":"From","value":"<sip:alice@example.com>"}`, nil, true},
		{"invalid json", `{"name":"Authentication-Info","value":`, nil, true},
		{
			"full",
			`{"name":"Authentication-Info","value":"cnonce=\"1q2w3e\", nc=00000005, nextnonce=\"qwerty\", qop=auth-int, rspauth=\"abcdef\""}`,
			&header.AuthenticationInfo{
				NextNonce:  "qwerty",
				QOP:        "auth-int",
				RspAuth:    "abcdef",
				CNonce:     "1q2w3e",
				NonceCount: 5,
			},
			false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var got *header.AuthenticationInfo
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

func TestAuthenticationInfo_RoundTripJSON(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  *header.AuthenticationInfo
	}{
		{"nil", nil},
		{"zero", &header.AuthenticationInfo{}},
		{
			"full",
			&header.AuthenticationInfo{
				NextNonce:  "qwerty",
				QOP:        "auth-int",
				RspAuth:    "abcdef",
				CNonce:     "1q2w3e",
				NonceCount: 5,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			data, err := json.Marshal(tt.hdr)
			if err != nil {
				t.Fatalf("json.Marshal() error = %v, want nil", err)
			}

			var got *header.AuthenticationInfo
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatalf("json.Unmarshal() error = %v, want nil", err)
			}
			if diff := cmp.Diff(got, tt.hdr); diff != "" {
				t.Fatalf("round-trip mismatch: got = %+v, want %+v\ndiff (-got +want):\n%v", got, tt.hdr, diff)
			}
		})
	}
}
