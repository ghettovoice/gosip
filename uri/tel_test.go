package uri_test

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/ghettovoice/gosip/uri"
)

func TestTel_Render(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		uri  *uri.Tel
		want string
	}{
		{"nil", (*uri.Tel)(nil), ""},
		{"zero", &uri.Tel{}, "tel:"},
		{"params only", &uri.Tel{Params: uri.Values{"ext": []string{"123"}}}, "tel:;ext=123"},
		{"number only", &uri.Tel{Number: "+1(222)333-44-55"}, "tel:+1(222)333-44-55"},
		{"number with spaces", &uri.Tel{Number: "+1  (222)  333-44-55   "}, "tel:+1(222)333-44-55"},
		{
			"number and params",
			&uri.Tel{
				Number: "+1  (222)  333-44-55",
				Params: uri.Values{
					"isub":          []string{"abc"},
					"Foo-Bar":       []string{""},
					"ext":           []string{"111", "222"},
					"z":             []string{"2@;"},
					"phone-context": []string{"+333", "+1(23)"},
					"a":             []string{"1"},
				},
			},
			"tel:+1(222)333-44-55;ext=222;isub=abc;phone-context=+1(23);a=1;foo-bar;z=2%40%3B",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.uri.Render(); got != tt.want {
				t.Errorf("Tel.Render() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestTel_RenderTo(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		uri     *uri.Tel
		wantRes string
		wantErr error
	}{
		{"nil", (*uri.Tel)(nil), "", nil},
		{"zero", &uri.Tel{}, "tel:", nil},
		{"number only", &uri.Tel{Number: "+1(222)333-44-55"}, "tel:+1(222)333-44-55", nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var sb strings.Builder
			_, err := tt.uri.RenderTo(&sb)
			if diff := cmp.Diff(err, tt.wantErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Tel.RenderTo(&sb) error = %v, want %v\ndiff (-got +want):\n%v", err, tt.wantErr, diff)
			}
			if got := sb.String(); got != tt.wantRes {
				t.Errorf("strings.Builder.String() = %q, want %q", got, tt.wantRes)
			}
		})
	}
}

func TestTel_String(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		uri  *uri.Tel
		want string
	}{
		{"nil", (*uri.Tel)(nil), ""},
		{"zero", &uri.Tel{}, "tel:"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.uri.String(); got != tt.want {
				t.Errorf("Tel.String() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestTel_Equal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		uri  *uri.Tel
		val  any
		want bool
	}{
		{"nil ptr to nil", (*uri.Tel)(nil), nil, false},
		{"nil ptr to nil ptr", (*uri.Tel)(nil), (*uri.Tel)(nil), true},
		{"zero ptr to nil ptr", &uri.Tel{}, (*uri.Tel)(nil), false},
		{"nil ptr to zero ptr", (*uri.Tel)(nil), &uri.Tel{}, false},
		{"zero ptr to zero ptr", &uri.Tel{}, &uri.Tel{}, true},
		{"zero ptr to zero val", &uri.Tel{}, uri.Tel{}, true},
		{"type mismatch", &uri.Tel{Number: "+123"}, "tel:+123", false},
		{"phone match", &uri.Tel{Number: "+1(123)33-55"}, &uri.Tel{Number: "+1 123 33 - 55 "}, true},
		{"phone not match 1", &uri.Tel{Number: "+1(123)33-55"}, &uri.Tel{}, false},
		{"phone not match 2", &uri.Tel{Number: "+1(123)33-55"}, &uri.Tel{Number: "1(123)33-55"}, false},
		{
			"params match",
			&uri.Tel{
				Number: "+1(123)33-55",
				Params: make(uri.Values).
					Set("BAR", "QWE").
					Set("foo", "").
					Set("ext", "12344"),
			},
			&uri.Tel{
				Number: "+1(123)33-55",
				Params: make(uri.Values).
					Set("ext", "123-44").
					Set("bar", "qwe").
					Set("FOO", ""),
			},
			true,
		},
		{
			"params not match 1",
			&uri.Tel{
				Number: "+1(123)33-55",
				Params: make(uri.Values).
					Set("foo", "").
					Set("ext", "12344"),
			},
			&uri.Tel{
				Number: "+1(123)33-55",
				Params: make(uri.Values).
					Set("ext", "12344").
					Set("bar", "qwe").
					Set("foo", ""),
			},
			false,
		},
		{
			"params not match 2",
			&uri.Tel{
				Number: "+1(123)33-55",
				Params: make(uri.Values).
					Set("a", "qwe").
					Set("foo", "").
					Set("ext", "12344"),
			},
			&uri.Tel{
				Number: "+1(123)33-55",
				Params: make(uri.Values).
					Set("b", "qwe").
					Set("foo", "").
					Set("ext", "12344"),
			},
			false,
		},
		{
			"params not match 3",
			&uri.Tel{
				Number: "+1(123)33-55",
				Params: make(uri.Values).
					Set("a", "qwe").
					Set("foo", "").
					Set("ext", "12344"),
			},
			&uri.Tel{
				Number: "+1(123)33-55",
				Params: make(uri.Values).
					Set("a", "abc").
					Set("foo", "").
					Set("ext", "12344"),
			},
			false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.uri.Equal(tt.val); got != tt.want {
				t.Errorf("Tel.Equal(val) = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestTel_IsValid(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		uri  *uri.Tel
		want bool
	}{
		{"nil", (*uri.Tel)(nil), false},
		{"zero", &uri.Tel{}, false},
		{"valid glob phone", &uri.Tel{Number: "+123"}, true},
		{"invalid local phone", &uri.Tel{Number: "123"}, false},
		{
			"valid local phone with params",
			&uri.Tel{Number: "123", Params: make(uri.Values).Set("phone-context", "+11")},
			true,
		},
		{"invalid params", &uri.Tel{Number: "+123", Params: make(uri.Values).Set("a b c", "111")}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.uri.IsValid(); got != tt.want {
				t.Errorf("Tel.IsValid() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestTel_Clone(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		uri  *uri.Tel
	}{
		{"nil", nil},
		{"zero", &uri.Tel{}},
		{
			"full",
			&uri.Tel{Number: "+123", Params: make(uri.Values).Set("phone-context", "+11")},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := tt.uri.Clone()
			if tt.uri == nil {
				if got != nil {
					t.Errorf("Tel.Clone() = %+v, want nil", got)
				}
				return
			}
			if diff := cmp.Diff(got, tt.uri); diff != "" {
				t.Errorf("Tel.Clone() = %+v, want %+v\ndiff (-got +want):\n%v", got, tt.uri, diff)
			}
		})
	}
}

func TestTel_IsGlobal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		uri  *uri.Tel
		want bool
	}{
		{"nil", (*uri.Tel)(nil), false},
		{"zero", &uri.Tel{}, false},
		{"glob", &uri.Tel{Number: "+123"}, true},
		{"local", &uri.Tel{Number: "123"}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.uri.IsGlobal(); got != tt.want {
				t.Errorf("Tel.IsGlobal() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestTel_ToSIP(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		uri  *uri.Tel
		want *uri.SIP
	}{
		{"nil", (*uri.Tel)(nil), nil},
		{"zero", &uri.Tel{}, &uri.SIP{
			User:   uri.MakeUserInfo(""),
			Addr:   uri.MakeHostAddr(""),
			Params: make(uri.Values).Set("user", "phone"),
		}},
		{
			"local with phone context as number",
			&uri.Tel{
				Number: "123",
				Params: make(uri.Values).
					Append("FOO", "BAR").
					Append("ext", "5-5-5").
					Append("baz", "").
					Append("phone-context", "+11"),
			},
			&uri.SIP{
				User:   uri.MakeUserInfo("123;ext=555;phone-context=+11;baz;foo=bar"),
				Addr:   uri.MakeHostAddr(""),
				Params: make(uri.Values).Set("user", "phone"),
			},
		},
		{
			"local with phone context as host",
			&uri.Tel{
				Number: "123",
				Params: make(uri.Values).
					Append("FOO", "BAR").
					Append("ext", "5-5-5").
					Append("baz", "").
					Append("phone-context", "example.com"),
			},
			&uri.SIP{
				User:   uri.MakeUserInfo("123;ext=555;phone-context=example.com;baz;foo=bar"),
				Addr:   uri.MakeHostAddr("example.com"),
				Params: make(uri.Values).Set("user", "phone"),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := tt.uri.ToSIP()
			if diff := cmp.Diff(got, tt.want); diff != "" {
				t.Errorf("Tel.ToSIP() = %+v, want %+v\ndiff (-got +want):\n%v", got, tt.want, diff)
			}
		})
	}
}

func TestTel_RoundTripText(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		uri     *uri.Tel
		want    *uri.Tel
		wantErr bool
	}{
		{"nil", nil, &uri.Tel{}, false},
		{"zero", &uri.Tel{}, &uri.Tel{}, false},
		{"number", &uri.Tel{Number: "+123"}, &uri.Tel{Number: "+123"}, false},
		{
			"params",
			&uri.Tel{
				Number: "+123",
				Params: make(uri.Values).
					Set("ext", "55").
					Set("phone-context", "+1"),
			},
			&uri.Tel{
				Number: "+123",
				Params: make(uri.Values).
					Set("ext", "55").
					Set("phone-context", "+1"),
			},
			false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			text, err := tt.uri.MarshalText()
			if err != nil {
				t.Fatalf("Tel.MarshalText() error = %v, want nil", err)
			}

			var got uri.Tel
			err = got.UnmarshalText(text)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("Tel.UnmarshalText(text) error = nil, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("Tel.UnmarshalText(text) error = %v, want nil", err)
			}

			if diff := cmp.Diff(&got, tt.want); diff != "" {
				t.Fatalf("round-trip mismatch: got = %+v, want %+v\ndiff (-got +want):\n%s", &got, tt.want, diff)
			}
		})
	}
}
