package header_test

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/ghettovoice/gosip/sip/header"
)

func TestUnsupported_Render(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  header.Unsupported
		want string
	}{
		{"nil", header.Unsupported(nil), ""},
		{"empty", header.Unsupported{}, "Unsupported: "},
		{"empty elem", header.Unsupported{""}, "Unsupported: "},
		{"full", header.Unsupported{"100rel", "Foo", "Bar"}, "Unsupported: 100rel, Foo, Bar"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.hdr.Render(); got != tt.want {
				t.Errorf("Unsupported.Render() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestUnsupported_RenderTo(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		hdr     header.Unsupported
		wantRes string
		wantErr error
	}{
		{"nil", header.Unsupported(nil), "", nil},
		{"empty", header.Unsupported{}, "Unsupported: ", nil},
		{"full", header.Unsupported{"100rel", "Foo", "Bar"}, "Unsupported: 100rel, Foo, Bar", nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var sb strings.Builder
			_, err := tt.hdr.RenderTo(&sb)
			if diff := cmp.Diff(err, tt.wantErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Unsupported.RenderTo(&sb) error = %v, want %v\ndiff (-got +want):\n%v", err, tt.wantErr, diff)
			}
			if got := sb.String(); got != tt.wantRes {
				t.Errorf("Unsupported.RenderTo() wrote %q, want %q", got, tt.wantRes)
			}
		})
	}
}

func TestUnsupported_String(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  header.Unsupported
		want string
	}{
		{"nil", header.Unsupported(nil), ""},
		{"empty", header.Unsupported{}, ""},
		{"full", header.Unsupported{"100rel", "Foo", "Bar"}, "100rel, Foo, Bar"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.hdr.String(); got != tt.want {
				t.Errorf("Unsupported.String() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestUnsupported_Equal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  header.Unsupported
		val  any
		want bool
	}{
		{"nil ptr to nil", header.Unsupported(nil), nil, false},
		{"nil ptr to nil ptr", header.Unsupported(nil), header.Unsupported(nil), true},
		{"zero ptr to nil ptr", header.Unsupported{}, header.Unsupported(nil), true},
		{"zero to zero", header.Unsupported{}, header.Unsupported{}, true},
		{"zero to zero ptr", header.Unsupported{}, &header.Unsupported{}, true},
		{"zero to nil ptr", header.Unsupported{}, (*header.Unsupported)(nil), false},
		{"not match 1", header.Unsupported{"100rel"}, header.Unsupported{}, false},
		{"not match 2", header.Unsupported{"100rel", "foo"}, header.Unsupported{"foo", "100rel"}, false},
		{"match", header.Unsupported{"100rel", "FOO"}, header.Unsupported{"100rel", "foo"}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.hdr.Equal(tt.val); got != tt.want {
				t.Errorf("Unsupported.Equal(val) = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestUnsupported_IsValid(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  header.Unsupported
		want bool
	}{
		{"nil", header.Unsupported(nil), false},
		{"empty", header.Unsupported{}, false},
		{"valid", header.Unsupported{"100rel", "abc"}, true},
		{"invalid", header.Unsupported{"a b c"}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.hdr.IsValid(); got != tt.want {
				t.Errorf("Unsupported.IsValid() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestUnsupported_Clone(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hdr  header.Unsupported
	}{
		{"nil", header.Unsupported(nil)},
		{"empty", header.Unsupported{}},
		{"full", header.Unsupported{"100rel", "foo", "bar"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := tt.hdr.Clone()
			if diff := cmp.Diff(got, tt.hdr); diff != "" {
				t.Errorf("Unsupported.Clone() = %+v, want %+v\ndiff (-got +want):\n%v", got, tt.hdr, diff)
			}
		})
	}
}
