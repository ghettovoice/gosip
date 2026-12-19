package header_test

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/uri"
)

func TestReplyTo_Render(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  *header.ReplyTo
		want string
	}{
		{"nil", nil, ""},
		{"zero", &header.ReplyTo{}, "Reply-To: <>"},
		{
			"full",
			&header.ReplyTo{
				DisplayName: "A. G. Bell",
				URI: &uri.SIP{
					User:   uri.MakeUserInfo("agb"),
					Addr:   uri.MakeHostAddr("bell-telephone.com"),
					Params: make(header.Values).Set("transport", "udp"),
				},
				Params: make(header.Values).Set("tag", "a48s"),
			},
			"Reply-To: \"A. G. Bell\" <sip:agb@bell-telephone.com;transport=udp>;tag=a48s",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.hdr.Render(); got != tt.want {
				t.Errorf("ReplyTo.Render() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestReplyTo_RenderTo(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		hdr     *header.ReplyTo
		wantRes string
		wantErr error
	}{
		{"nil", nil, "", nil},
		{"zero", &header.ReplyTo{}, "Reply-To: <>", nil},
		{
			"full",
			&header.ReplyTo{
				DisplayName: "A. G. Bell",
				URI: &uri.SIP{
					User:   uri.MakeUserInfo("agb"),
					Addr:   uri.MakeHostAddr("bell-telephone.com"),
					Params: make(header.Values).Set("transport", "udp"),
				},
				Params: make(header.Values).Set("tag", "a48s"),
			},
			"Reply-To: \"A. G. Bell\" <sip:agb@bell-telephone.com;transport=udp>;tag=a48s",
			nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var sb strings.Builder
			_, err := tt.hdr.RenderTo(&sb)
			if diff := cmp.Diff(err, tt.wantErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("ReplyTo.RenderTo(&sb) error = %v, want %v\ndiff (-got +want):\n%v", err, tt.wantErr, diff)
			}
			if got := sb.String(); got != tt.wantRes {
				t.Errorf("strings.Builder.String() = %q, want %q", got, tt.wantRes)
			}
		})
	}
}

func TestReplyTo_String(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  *header.ReplyTo
		want string
	}{
		{"nil", nil, ""},
		{"zero", &header.ReplyTo{}, "<>"},
		{
			"full",
			&header.ReplyTo{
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
				t.Errorf("ReplyTo.String() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestReplyTo_Equal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  *header.ReplyTo
		val  any
		want bool
	}{
		{"nil ptr to nil", nil, nil, false},
		{"nil ptr to nil ptr", nil, (*header.ReplyTo)(nil), true},
		{"zero ptr to nil ptr", &header.ReplyTo{}, (*header.ReplyTo)(nil), false},
		{"zero ptr to zero val", &header.ReplyTo{}, header.ReplyTo{}, true},
		{
			"not match 1",
			&header.ReplyTo{},
			header.ReplyTo{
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
			&header.ReplyTo{
				DisplayName: "A. G. Bell",
				URI: &uri.SIP{
					User:   uri.MakeUserInfo("agb"),
					Addr:   uri.MakeHostAddr("bell-telephone.com"),
					Params: make(header.Values).Set("transport", "udp"),
				},
				Params: make(header.Values).Set("tag", "a48s"),
			},
			&header.ReplyTo{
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
			&header.ReplyTo{
				DisplayName: "A. G. Bell",
				URI: &uri.SIP{
					User:   uri.MakeUserInfo("agb"),
					Addr:   uri.MakeHostAddr("bell-telephone.com"),
					Params: make(header.Values).Set("transport", "udp"),
				},
				Params: make(header.Values).Set("tag", "a48s").Set("x", "def"),
			},
			&header.ReplyTo{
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
			&header.ReplyTo{
				DisplayName: "A. G. Bell",
				URI: &uri.SIP{
					User:   uri.MakeUserInfo("agb"),
					Addr:   uri.MakeHostAddr("bell-telephone.com"),
					Params: make(header.Values).Set("transport", "udp"),
				},
				Params: make(header.Values).Set("tag", "a48s"),
			},
			header.ReplyTo{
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
				t.Errorf("ReplyTo.Equal(val) = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestReplyTo_IsValid(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  *header.ReplyTo
		want bool
	}{
		{"nil", nil, false},
		{"zero", &header.ReplyTo{}, false},
		{"invalid", &header.ReplyTo{URI: (*uri.SIP)(nil)}, false},
		{
			"valid",
			&header.ReplyTo{
				URI: &uri.SIP{Addr: uri.MakeHostAddr("bell-telephone.com")},
			},
			true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.hdr.IsValid(); got != tt.want {
				t.Errorf("ReplyTo.IsValid() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestReplyTo_Clone(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  *header.ReplyTo
	}{
		{"nil", nil},
		{"zero", &header.ReplyTo{}},
		{
			"full",
			&header.ReplyTo{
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
					t.Errorf("ReplyTo.Clone() = %+v, want nil", got)
				}
				return
			}

			if diff := cmp.Diff(got, tt.hdr); diff != "" {
				t.Errorf("ReplyTo.Clone() = %+v, want %+v\ndiff (-got +want):\n%v", got, tt.hdr, diff)
			}
		})
	}
}
