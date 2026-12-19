package header_test

import (
	"net/url"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/uri"
)

func TestInfoAddr_String(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		addr header.InfoAddr
		want string
	}{
		{"zero", header.InfoAddr{}, "<>"},
		{
			"full 1",
			header.InfoAddr{
				URI: &uri.SIP{
					Secured: true,
					User:    uri.MakeUserInfo("user"),
					Addr:    uri.MakeHostAddr("example.com"),
					Params:  make(uri.Values).Set("foo", "bar"),
				},
				Params: make(header.Values).Set("foo", "bar").Set("baz", ""),
			},
			"<sips:user@example.com;foo=bar>;baz;foo=bar",
		},
		{
			"full 2",
			header.InfoAddr{
				URI: &uri.Any{
					URL: url.URL{
						Scheme:   "https",
						Host:     "example.com",
						Path:     "/a/b/c",
						RawQuery: "foo=bar",
					},
				},
				Params: make(header.Values).Set("foo", "bar").Set("baz", ""),
			},
			"<https://example.com/a/b/c?foo=bar>;baz;foo=bar",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.addr.String(); got != tt.want {
				t.Errorf("InfoAddr.String() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestInfoAddr_Equal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		addr header.InfoAddr
		val  any
		want bool
	}{
		{"zero to nil", header.InfoAddr{}, nil, false},
		{"zero to zero", header.InfoAddr{}, header.InfoAddr{}, true},
		{"zero to zero ptr", header.InfoAddr{}, &header.InfoAddr{}, true},
		{"zero to nil ptr", header.InfoAddr{}, (*header.InfoAddr)(nil), false},
		{"not match 1", header.InfoAddr{}, header.InfoAddr{URI: &uri.SIP{User: uri.MakeUserInfo("user")}}, false},
		{
			"not match 2",
			header.InfoAddr{
				URI: &uri.Any{
					URL: url.URL{
						Scheme: "https",
						Host:   "example.com",
					},
				},
			},
			header.InfoAddr{
				URI: &uri.Any{
					URL: url.URL{
						Scheme:   "https",
						Host:     "example.com",
						Path:     "/a/b/c",
						RawQuery: "foo=bar",
					},
				},
			},
			false,
		},
		{
			"not match 3",
			header.InfoAddr{
				URI: &uri.Any{
					URL: url.URL{
						Scheme:   "https",
						Host:     "example.com",
						Path:     "/a/b/c",
						RawQuery: "foo=bar",
					},
				},
			},
			header.InfoAddr{
				URI: &uri.Any{
					URL: url.URL{
						Scheme:   "https",
						Host:     "example.com",
						Path:     "/a/b/c",
						RawQuery: "foo=bar",
					},
				},
				Params: make(header.Values).Set("purpose", "qwe"),
			},
			false,
		},
		{
			"not match 4",
			header.InfoAddr{
				URI: &uri.Any{
					URL: url.URL{
						Scheme:   "https",
						Host:     "example.com",
						Path:     "/a/b/c",
						RawQuery: "foo=bar",
					},
				},
				Params: make(header.Values).Set("purpose", "asd"),
			},
			header.InfoAddr{
				URI: &uri.Any{
					URL: url.URL{
						Scheme:   "https",
						Host:     "example.com",
						Path:     "/a/b/c",
						RawQuery: "foo=bar",
					},
				},
				Params: make(header.Values).Set("purpose", "qwe"),
			},
			false,
		},
		{
			"match",
			header.InfoAddr{
				URI: &uri.Any{
					URL: url.URL{
						Scheme:   "https",
						Host:     "example.com",
						Path:     "/a/b/c",
						RawQuery: "foo=bar",
					},
				},
				Params: make(header.Values).Set("purpose", "qwe"),
			},
			header.InfoAddr{
				URI: &uri.Any{
					URL: url.URL{
						Scheme:   "https",
						Host:     "example.com",
						Path:     "/a/b/c",
						RawQuery: "foo=bar",
					},
				},
				Params: make(header.Values).Set("purpose", "qwe").Set("foo", "bar"),
			},
			true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.addr.Equal(tt.val); got != tt.want {
				t.Errorf("InfoAddr.Equal(val) = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestInfoAddr_IsValid(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		addr header.InfoAddr
		want bool
	}{
		{"zero", header.InfoAddr{}, false},
		{"valid", header.InfoAddr{URI: &uri.Any{URL: url.URL{Scheme: "https", Host: "example.com", Path: "/a/b/c"}}}, true},
		{"invalid 1", header.InfoAddr{URI: (*uri.Any)(nil)}, false},
		{
			"invalid 2",
			header.InfoAddr{
				URI:    &uri.Any{URL: url.URL{Scheme: "https", Host: "example.com", Path: "/a/b/c"}},
				Params: header.Values{"f i e l d": {"123"}},
			},
			false,
		},
		{
			"invalid 3",
			header.InfoAddr{
				URI:    &uri.Any{URL: url.URL{Scheme: "https", Host: "example.com", Path: "/a/b/c"}},
				Params: header.Values{"field": {" a b c "}},
			},
			false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.addr.IsValid(); got != tt.want {
				t.Errorf("InfoAddr.IsValid() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestInfoAddr_IsZero(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		addr header.InfoAddr
		want bool
	}{
		{"zero", header.InfoAddr{}, true},
		{"not zero 1", header.InfoAddr{URI: (*uri.Any)(nil)}, false},
		{"not zero 2", header.InfoAddr{URI: &uri.Any{URL: url.URL{Scheme: "https", Host: "example.com", Path: "/a/b/c"}}}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.addr.IsZero(); got != tt.want {
				t.Errorf("InfoAddr.IsZero() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestInfoAddr_Clone(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		addr header.InfoAddr
	}{
		{"zero", header.InfoAddr{}},
		{
			"full",
			header.InfoAddr{
				URI:    &uri.Any{URL: url.URL{Scheme: "https", Host: "example.com", Path: "/a/b/c"}},
				Params: header.Values{"purpose": {"qwe"}, "foo": {"bar"}},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := tt.addr.Clone()
			if diff := cmp.Diff(got, tt.addr); diff != "" {
				t.Errorf("InfoAddr.Clone() = %+v, want %+v\ndiff (-got +want):\n%v", got, tt.addr, diff)
			}
		})
	}
}

func TestInfoAddr_MarshalText(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		addr header.InfoAddr
		want string
	}{
		{"zero", header.InfoAddr{}, "<>"},
		{
			"full",
			header.InfoAddr{
				URI:    &uri.Any{URL: url.URL{Scheme: "https", Host: "example.com", Path: "/tones/main"}},
				Params: make(header.Values).Set("purpose", "ring").Set("foo", "bar"),
			},
			"<https://example.com/tones/main>;foo=bar;purpose=ring",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := tt.addr.MarshalText()
			if err != nil {
				t.Fatalf("InfoAddr.MarshalText() error = %v, want nil", err)
			}
			if string(got) != tt.want {
				t.Fatalf("InfoAddr.MarshalText() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestInfoAddr_UnmarshalText(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		data    string
		want    header.InfoAddr
		wantErr bool
	}{
		{"empty", "", header.InfoAddr{}, false},
		{"brackets", "<>", header.InfoAddr{}, false},
		{"invalid", "<bad uri", header.InfoAddr{}, true},
		{
			"full",
			"<https://example.com/tones/main>;purpose=ring",
			header.InfoAddr{
				URI:    &uri.Any{URL: url.URL{Scheme: "https", Host: "example.com", Path: "/tones/main"}},
				Params: make(header.Values).Set("purpose", "ring"),
			},
			false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var addr header.InfoAddr
			if err := addr.UnmarshalText([]byte(tt.data)); err != nil {
				if !tt.wantErr {
					t.Fatalf("InfoAddr.UnmarshalText() error = %v, want nil", err)
				}
				return
			}

			if tt.wantErr {
				t.Fatal("InfoAddr.UnmarshalText() error = nil, want error")
			}

			if diff := cmp.Diff(addr, tt.want); diff != "" {
				t.Fatalf("unmarshal mismatch: got = %+v, want %+v\ndiff (-got +want):\n%v", addr, tt.want, diff)
			}
		})
	}
}

func TestInfoAddr_RoundTripText(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		addr header.InfoAddr
	}{
		{"zero", header.InfoAddr{}},
		{
			"full",
			header.InfoAddr{
				URI:    &uri.Any{URL: url.URL{Scheme: "https", Host: "example.com", Path: "/tones/main"}},
				Params: make(header.Values).Set("purpose", "ring").Set("foo", "bar"),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			data, err := tt.addr.MarshalText()
			if err != nil {
				t.Fatalf("InfoAddr.MarshalText() error = %v, want nil", err)
			}

			var got header.InfoAddr
			if err := got.UnmarshalText(data); err != nil {
				t.Fatalf("InfoAddr.UnmarshalText(data) error = %v, want nil", err)
			}
			if diff := cmp.Diff(got, tt.addr); diff != "" {
				t.Fatalf("round-trip mismatch: got = %+v, want %+v\ndiff (-got +want):\n%v", got, tt.addr, diff)
			}
		})
	}
}
