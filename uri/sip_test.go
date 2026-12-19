package uri_test

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/ghettovoice/gosip/internal/grammar"
	"github.com/ghettovoice/gosip/uri"
)

func TestParseSIP(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		src  string
		want *uri.SIP
		err  error
	}{
		{"nil", "", nil, grammar.ErrEmptyInput},
		{"zero", "sip:", nil, grammar.ErrMalformedInput},
		{"non-sip", "notsip:qwerty.com", nil, grammar.ErrMalformedInput},
		{"filled", "sip:example.com:5060", &uri.SIP{Addr: uri.MakeHostPortAddr("example.com", 5060)}, nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := uri.ParseSIP(tt.src)
			if diff := cmp.Diff(err, tt.err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("ParseSIP() error diff (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(got, tt.want, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("ParseSIP() diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSIP_Render(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		uri  *uri.SIP
		want string
	}{
		{"nil", (*uri.SIP)(nil), ""},
		{"zero", &uri.SIP{}, "sip:"},
		{"host and port", &uri.SIP{Addr: uri.MakeHostPortAddr("example.com", 5060)}, "sip:example.com:5060"},
		{"secured", &uri.SIP{Secured: true, Addr: uri.MakeHostPortAddr("example.com", 5060)}, "sips:example.com:5060"},
		{
			"user with empty password",
			&uri.SIP{Addr: uri.MakeHostAddr("example.com"), User: uri.MakeUserPasswordInfo("root", "")},
			"sip:root:@example.com",
		},
		{
			"user with params encoded and password",
			&uri.SIP{
				Addr: uri.MakeHostAddr("example.com"),
				User: uri.MakeUserPasswordInfo("root@;field=123", "p@sswd;qwe"),
			},
			"sip:root%40;field=123:p%40sswd%3Bqwe@example.com",
		},
		{
			"uri params and headers",
			&uri.SIP{
				User: uri.MakeUserPasswordInfo("root", ""),
				Addr: uri.MakeHostAddr("example.com"),
				Params: make(uri.Values).
					Append("transport", "UDP").
					Append("lr", ""),
				Headers: make(uri.Values).
					Append("Subject", "Hello world!").
					Append("priority", "emergency").
					Append("x-hE@DER", "").
					Append("priority", "URGENT"),
			},
			"sip:root:@example.com;lr;transport=UDP?priority=emergency&priority=URGENT&subject=Hello%20world!&x-he%40der=",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.uri.Render(); got != tt.want {
				t.Errorf("SIP.Render() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSIP_RenderTo(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		uri     *uri.SIP
		wantRes string
		wantErr error
	}{
		{"nil", (*uri.SIP)(nil), "", nil},
		{"zero", &uri.SIP{}, "sip:", nil},
		{"filled", &uri.SIP{Addr: uri.MakeHostPortAddr("example.com", 5060)}, "sip:example.com:5060", nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var sb strings.Builder
			_, err := tt.uri.RenderTo(&sb)
			if diff := cmp.Diff(err, tt.wantErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("SIP.RenderTo(&sb) error = %v, want %v\ndiff (-got +want):\n%v", err, tt.wantErr, diff)
			}
			if got := sb.String(); got != tt.wantRes {
				t.Errorf("strings.Builder.String() = %q, want %q", got, tt.wantRes)
			}
		})
	}
}

func TestSIP_String(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		uri  *uri.SIP
		want string
	}{
		{"nil", (*uri.SIP)(nil), ""},
		{"zero", &uri.SIP{}, "sip:"},
		{"filled", &uri.SIP{Addr: uri.MakeHostPortAddr("example.com", 5060)}, "sip:example.com:5060"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.uri.String(); got != tt.want {
				t.Errorf("SIP.String() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSIP_Equal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		uri  *uri.SIP
		val  any
		want bool
	}{
		{"nil ptr to nil", (*uri.SIP)(nil), nil, false},
		{"nil ptr to nil ptr", (*uri.SIP)(nil), (*uri.SIP)(nil), true},
		{"zero ptr to nil ptr", &uri.SIP{}, (*uri.SIP)(nil), false},
		{"nil ptr to zero ptr", (*uri.SIP)(nil), &uri.SIP{}, false},
		{"zero ptr to zero ptr", &uri.SIP{}, &uri.SIP{}, true},
		{"zero ptr to zero val", &uri.SIP{}, uri.SIP{}, true},
		{
			"type mismatch",
			&uri.SIP{Addr: uri.MakeHostPortAddr("example.com", 5060)},
			"sip:example.com:5060",
			false,
		},
		{
			"secured to non-secured",
			&uri.SIP{Addr: uri.MakeHostAddr("example.com")},
			&uri.SIP{Secured: true, Addr: uri.MakeHostAddr("example.com")},
			false,
		},
		{
			"secured to secured",
			&uri.SIP{Secured: true, Addr: uri.MakeHostAddr("example.com")},
			&uri.SIP{Secured: true, Addr: uri.MakeHostAddr("example.com")},
			true,
		},
		{
			"addr match",
			&uri.SIP{Addr: uri.MakeHostPortAddr("example.com", 5060)},
			&uri.SIP{Addr: uri.MakeHostPortAddr("EXAMPLE.com", 5060)},
			true,
		},
		{
			"addr not match 1",
			&uri.SIP{Addr: uri.MakeHostPortAddr("example.com", 5060)},
			&uri.SIP{Addr: uri.MakeHostPortAddr("example.com", 5061)},
			false,
		},
		{
			"addr not match 2",
			&uri.SIP{Addr: uri.MakeHostPortAddr("example.com", 5060)},
			&uri.SIP{Addr: uri.MakeHostAddr("example.com")},
			false,
		},
		{
			"user match",
			&uri.SIP{Addr: uri.MakeHostAddr("example.com"), User: uri.MakeUserPasswordInfo("root", "qwe")},
			&uri.SIP{Addr: uri.MakeHostAddr("example.com"), User: uri.MakeUserPasswordInfo("root", "qwe")},
			true,
		},
		{
			"user not match 1",
			&uri.SIP{Addr: uri.MakeHostAddr("example.com"), User: uri.MakeUserPasswordInfo("root", "")},
			&uri.SIP{Addr: uri.MakeHostAddr("example.com"), User: uri.MakeUserInfo("root")},
			false,
		},
		{
			"user not match 2",
			&uri.SIP{Addr: uri.MakeHostAddr("example.com"), User: uri.MakeUserInfo("root")},
			&uri.SIP{Addr: uri.MakeHostAddr("example.com")},
			false,
		},
		{
			"user not match 3",
			&uri.SIP{Addr: uri.MakeHostAddr("example.com"), User: uri.MakeUserInfo("root")},
			&uri.SIP{Addr: uri.MakeHostAddr("example.com"), User: uri.MakeUserInfo("ROOT")},
			false,
		},
		{
			"params match 1",
			&uri.SIP{
				User: uri.MakeUserInfo("root"),
				Addr: uri.MakeHostAddr("example.com"),
				Params: make(uri.Values).
					Set("FIELD1", "qwe").
					Set("FIELD2", "").
					Set("transport", "UDP").
					Set("lr", "").
					Set("FIELD3", "123"),
			},
			&uri.SIP{
				User: uri.MakeUserInfo("root"),
				Addr: uri.MakeHostAddr("example.com"),
				Params: make(uri.Values).
					Set("LR", "").
					Set("Transport", "udp").
					Set("field1", "QWE").
					Set("Field2", "").
					Set("field4", "abc"),
			},
			true,
		},
		{
			"params match 2",
			&uri.SIP{
				User: uri.MakeUserInfo("root"),
				Addr: uri.MakeHostAddr("example.com"),
				Params: make(uri.Values).
					Set("FIELD1", "qwe").
					Set("FIELD2", "").
					Set("FIELD3", "123"),
			},
			&uri.SIP{
				User: uri.MakeUserInfo("root"),
				Addr: uri.MakeHostAddr("example.com"),
			},
			true,
		},
		{
			"params match 3",
			&uri.SIP{
				User: uri.MakeUserInfo("root"),
				Addr: uri.MakeHostAddr("example.com"),
			},
			&uri.SIP{
				User: uri.MakeUserInfo("root"),
				Addr: uri.MakeHostAddr("example.com"),
				Params: make(uri.Values).
					Set("FIELD1", "qwe").
					Set("FIELD2", "").
					Set("FIELD3", "123"),
			},
			true,
		},
		{
			"params not match 1",
			&uri.SIP{
				User:   uri.MakeUserInfo("root"),
				Addr:   uri.MakeHostAddr("example.com"),
				Params: make(uri.Values).Set("field1", "qwe"),
			},
			&uri.SIP{
				User:   uri.MakeUserInfo("root"),
				Addr:   uri.MakeHostAddr("example.com"),
				Params: make(uri.Values).Set("field1", "xyz"),
			},
			false,
		},
		{
			"params not match 2",
			&uri.SIP{
				User: uri.MakeUserInfo("root"),
				Addr: uri.MakeHostAddr("example.com"),
				Params: make(uri.Values).
					Set("transport", "tcp").
					Set("lr", ""),
			},
			&uri.SIP{
				User: uri.MakeUserInfo("root"),
				Addr: uri.MakeHostAddr("example.com"),
				Params: make(uri.Values).
					Set("Transport", "udp").
					Set("method", "REGISTER"),
			},
			false,
		},
		{
			"params not match 3",
			&uri.SIP{
				User: uri.MakeUserInfo("root"),
				Addr: uri.MakeHostAddr("example.com"),
				Params: make(uri.Values).
					Set("transport", "tcp").
					Set("lr", ""),
			},
			&uri.SIP{
				User:   uri.MakeUserInfo("root"),
				Addr:   uri.MakeHostAddr("example.com"),
				Params: make(uri.Values).Set("transport", "tcp"),
			},
			false,
		},
		{
			"params not match 4",
			&uri.SIP{
				User:   uri.MakeUserInfo("root"),
				Addr:   uri.MakeHostAddr("example.com"),
				Params: make(uri.Values).Set("transport", "tcp"),
			},
			&uri.SIP{
				User: uri.MakeUserInfo("root"),
				Addr: uri.MakeHostAddr("example.com"),
				Params: make(uri.Values).
					Set("transport", "tcp").
					Set("lr", ""),
			},
			false,
		},
		{
			"headers match",
			&uri.SIP{
				User: uri.MakeUserInfo("root"),
				Addr: uri.MakeHostAddr("example.com"),
				Headers: make(uri.Values).
					Set("priority", "urgent").
					Set("subject", "Hello World!").
					Set("body", ""),
			},
			&uri.SIP{
				User: uri.MakeUserInfo("root"),
				Addr: uri.MakeHostAddr("example.com"),
				Headers: make(uri.Values).
					Set("Priority", "URGENT").
					Set("subject", "hello world!").
					Set("body", ""),
			},
			true,
		},
		{
			"headers not match 1",
			&uri.SIP{
				User: uri.MakeUserInfo("root"),
				Addr: uri.MakeHostAddr("example.com"),
				Headers: make(uri.Values).
					Set("to", "sip:root@example.com").
					Set("priority", "urgent").
					Set("body", "qqq"),
			},
			&uri.SIP{
				User: uri.MakeUserInfo("root"),
				Addr: uri.MakeHostAddr("example.com"),
				Headers: make(uri.Values).
					Set("priority", "urgent").
					Set("subject", "hello world!").
					Set("body", "qqq"),
			},
			false,
		},
		{
			"headers not match 2",
			&uri.SIP{
				User: uri.MakeUserInfo("root"),
				Addr: uri.MakeHostAddr("example.com"),
				Headers: make(uri.Values).
					Set("priority", "urgent").
					Set("to", "sip:root@example.com"),
			},
			&uri.SIP{
				User: uri.MakeUserInfo("root"),
				Addr: uri.MakeHostAddr("example.com"),
				Headers: make(uri.Values).
					Set("priority", "emergency").
					Set("subject", "hello world!"),
			},
			false,
		},
		{
			"headers not match 3",
			&uri.SIP{
				User: uri.MakeUserInfo("root"),
				Addr: uri.MakeHostAddr("example.com"),
				Headers: make(uri.Values).
					Set("priority", "urgent").
					Set("subject", "hello world!"),
			},
			&uri.SIP{
				User:    uri.MakeUserInfo("root"),
				Addr:    uri.MakeHostAddr("example.com"),
				Headers: make(uri.Values).Set("priority", "emergency"),
			},
			false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.uri.Equal(tt.val); got != tt.want {
				t.Errorf("SIP.Equal(val) = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSIP_IsValid(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		uri  *uri.SIP
		want bool
	}{
		{"nil", (*uri.SIP)(nil), false},
		{"zero", &uri.SIP{}, false},
		{"invalid addr", &uri.SIP{Addr: uri.MakeHostAddr("")}, false},
		{"valid", &uri.SIP{User: uri.MakeUserPasswordInfo("root", "qwe"), Addr: uri.MakeHostPortAddr("example.com", 5060)}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.uri.IsValid(); got != tt.want {
				t.Errorf("SIP.IsValid() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSIP_Clone(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		uri  *uri.SIP
	}{
		{"nil", (*uri.SIP)(nil)},
		{"zero", &uri.SIP{}},
		{
			"full",
			&uri.SIP{
				User:    uri.MakeUserInfo("root"),
				Addr:    uri.MakeHostPortAddr("example.com", 5060),
				Params:  make(uri.Values).Set("transport", "udp"),
				Headers: make(uri.Values).Set("priority", "urgent"),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := tt.uri.Clone()
			if tt.uri == nil {
				if got != nil {
					t.Errorf("SIP.Clone() = %+v, want nil", got)
				}
				return
			}
			if diff := cmp.Diff(got, tt.uri, cmp.AllowUnexported(uri.SIP{})); diff != "" {
				t.Errorf("SIP.Clone() = %+v, want %+v\ndiff (-got +want):\n%v", got, tt.uri, diff)
			}
		})
	}
}

func TestSIP_RoundTripText(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		uri     *uri.SIP
		want    *uri.SIP
		wantErr bool
	}{
		{"nil", (*uri.SIP)(nil), &uri.SIP{}, false},
		{"zero", &uri.SIP{}, &uri.SIP{}, false},
		{
			"secured",
			&uri.SIP{
				Secured: true,
				Addr:    uri.MakeHostAddr("example.com"),
				Params:  make(uri.Values).Set("transport", "tcp"),
			},
			&uri.SIP{
				Secured: true,
				Addr:    uri.MakeHostAddr("example.com"),
				Params:  make(uri.Values).Set("transport", "tcp"),
			},
			false,
		},
		{
			"full",
			&uri.SIP{
				User: uri.MakeUserPasswordInfo("root", "secret"),
				Addr: uri.MakeHostPortAddr("example.com", 5060),
				Params: make(uri.Values).
					Set("transport", "udp").
					Set("lr", ""),
				Headers: make(uri.Values).
					Append("Subject", "Hello").
					Append("Priority", "urgent"),
			},
			&uri.SIP{
				User: uri.MakeUserPasswordInfo("root", "secret"),
				Addr: uri.MakeHostPortAddr("example.com", 5060),
				Params: make(uri.Values).
					Set("transport", "udp").
					Set("lr", ""),
				Headers: make(uri.Values).
					Append("Subject", "Hello").
					Append("Priority", "urgent"),
			},
			false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			text, err := tt.uri.MarshalText()
			if err != nil {
				t.Fatalf("SIP.MarshalText() error = %v, want nil", err)
			}

			var got uri.SIP
			err = got.UnmarshalText(text)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("SIP.UnmarshalText(text) error = nil, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("SIP.UnmarshalText(text) error = %v, want nil", err)
			}

			if diff := cmp.Diff(&got, tt.want); diff != "" {
				t.Fatalf("round-trip mismatch: got = %+v, want %+v\ndiff (-got +want):\n%s", &got, tt.want, diff)
			}
		})
	}
}

func TestMakeUserInfo(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		user string
	}{
		{"empty", ""},
		{"username", "RooT;field1=1@23"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ui := uri.MakeUserInfo(tt.user)
			if got, want := ui.Username(), tt.user; got != want {
				t.Errorf("UserInfo.Username() = %q, want %q", got, want)
			}
			if got, ok := ui.Password(); ok || got != "" {
				t.Errorf("UserInfo.Password() = (%q, %v), want (\"\", false)", got, ok)
			}
		})
	}
}

func TestMakeUserPasswordInfo(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		user, passwd string
	}{
		{"empty", "", ""},
		{"empty password", "root", ""},
		{"username and password", "RooT;field1=1@23", "Qwerty!"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ui := uri.MakeUserPasswordInfo(tt.user, tt.passwd)
			if got := ui.Username(); got != tt.user {
				t.Errorf("UserInfo.Username() = %q, want %q", got, tt.user)
			}
			if got, ok := ui.Password(); !ok || got != tt.passwd {
				t.Errorf("UserInfo.Password() = (%q, %v), want (%q, true)", got, ok, tt.passwd)
			}
		})
	}
}

func TestUserInfo_String(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		ui   uri.UserInfo
		want string
	}{
		{"empty", uri.UserInfo{}, ""},
		{"username", uri.MakeUserInfo("root@;field1=1@23"), "root%40;field1=1%4023"},
		{"username with empty password", uri.MakeUserPasswordInfo("root", ""), "root:"},
		{"empty username with password", uri.MakeUserPasswordInfo("", "qwerty"), ":qwerty"},
		{"username and password", uri.MakeUserPasswordInfo("root@;field1=1@23", "qwe@ "), "root%40;field1=1%4023:qwe%40%20"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.ui.String(); got != tt.want {
				t.Errorf("UserInfo.String() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestUserInfo_Equal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		ui   uri.UserInfo
		val  any
		want bool
	}{
		{"zero to nil", uri.UserInfo{}, nil, false},
		{"zero to nil pointer", uri.UserInfo{}, (*uri.UserInfo)(nil), false},
		{"zero to zero", uri.UserInfo{}, uri.UserInfo{}, true},
		{"zero to zero pointer", uri.UserInfo{}, &uri.UserInfo{}, true},
		{"zero to non-zero", uri.UserInfo{}, uri.MakeUserInfo("root"), false},
		{
			"user and password match",
			uri.MakeUserPasswordInfo("root", "qwerty"),
			uri.MakeUserPasswordInfo("root", "qwerty"),
			true,
		},
		{
			"user and password not match 1",
			uri.MakeUserPasswordInfo("root", "qwerty"),
			uri.MakeUserPasswordInfo("ROOT", "qwerty"),
			false,
		},
		{
			"user and password not match 2",
			uri.MakeUserPasswordInfo("root", "qwerty"),
			uri.MakeUserPasswordInfo("root", "QWERTY"),
			false,
		},
		{
			"user and password not match 3",
			uri.MakeUserInfo("root"),
			uri.MakeUserPasswordInfo("root", "qwerty"),
			false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.ui.Equal(tt.val); got != tt.want {
				t.Errorf("UserInfo.Equal(val) = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestUserInfo_IsValid(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		ui   uri.UserInfo
		want bool
	}{
		{"zero", uri.UserInfo{}, false},
		{"user", uri.MakeUserInfo("root"), true},
		{"user with password", uri.MakeUserPasswordInfo("root", "qwerty"), true},
		{"user with empty password", uri.MakeUserPasswordInfo("root", ""), true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.ui.IsValid(); got != tt.want {
				t.Errorf("UserInfo.IsValid() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestUserInfo_IsZero(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		ui   uri.UserInfo
		want bool
	}{
		{"zero", uri.UserInfo{}, true},
		{"user", uri.MakeUserInfo("root"), false},
		{"password", uri.MakeUserPasswordInfo("", "qwerty"), false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.ui.IsZero(); got != tt.want {
				t.Errorf("UserInfo.IsZero() = %v, want %v", got, tt.want)
			}
		})
	}
}
