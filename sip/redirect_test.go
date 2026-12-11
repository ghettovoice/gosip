package sip_test

import (
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

func redirectTestURI(tb testing.TB, raw string) *sip.URI {
	tb.Helper()

	u, err := sip.ParseURI(raw)
	if err != nil {
		tb.Fatalf("sip.ParseURI(%q) error = %v, want nil", raw, err)
	}
	return u
}

func redirectContact(target sip.AnyURI, params sip.Values) header.ContactAddr {
	return header.ContactAddr{URI: target, Params: params}
}

func TestRedirectTargets(t *testing.T) {
	t.Parallel()

	low := redirectTestURI(t, "sip:low.example.test;transport=udp;method=REGISTER?X-Test=1")
	high := redirectTestURI(t, "sip:high.example.test")
	tie1 := redirectTestURI(t, "sip:tie1.example.test")
	tie2 := redirectTestURI(t, "sip:tie2.example.test")
	secure := redirectTestURI(t, "sips:secure.example.test")
	expired := redirectTestURI(t, "sip:expired.example.test")
	tel, err := sip.ParseAnyURI("tel:+15551212")
	if err != nil {
		t.Fatalf("sip.ParseAnyURI() error = %v, want nil", err)
	}

	contact := header.Contact{
		redirectContact(low, make(sip.Values).Set("q", "0.5")),
		redirectContact(high, nil),
		redirectContact(tie1, make(sip.Values).Set("q", "0.5")),
		redirectContact(tie2, make(sip.Values).Set("q", "0.5")),
		redirectContact(secure, nil),
		redirectContact(expired, make(sip.Values).Set("expires", "0")),
		redirectContact(expired, make(sip.Values).Set("expires", "-1")),
		redirectContact(tel, nil),
		redirectContact(&sip.URI{}, nil),
		redirectContact(nil, nil),
		redirectContact(redirectTestURI(t, "sip:bad-q.example.test"), make(sip.Values).Set("q", "bad")),
		redirectContact(redirectTestURI(t, "sip:nan-q.example.test"), make(sip.Values).Set("q", "NaN")),
		redirectContact(redirectTestURI(t, "sip:inf-q.example.test"), make(sip.Values).Set("q", "+Inf")),
		redirectContact(redirectTestURI(t, "sip:high-q.example.test"), make(sip.Values).Set("q", "1.1")),
		redirectContact(redirectTestURI(t, "sip:negative-q.example.test"), make(sip.Values).Set("q", "-0.1")),
	}
	hdrs := make(sip.Headers).Set(contact)
	// A wildcard Contact header carries no usable address and contributes no target.
	hdrs.Append(header.Contact{})

	got := sip.RedirectTargets(hdrs, false)
	want := []*sip.URI{
		redirectTestURI(t, "sip:high.example.test"),
		redirectTestURI(t, "sips:secure.example.test"),
		redirectTestURI(t, "sip:low.example.test;transport=udp"),
		redirectTestURI(t, "sip:tie1.example.test"),
		redirectTestURI(t, "sip:tie2.example.test"),
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("RedirectTargets() mismatch (-want +got):\n%s", diff)
	}
	for i, target := range want {
		if !target.Equal(got[i]) {
			t.Errorf("RedirectTargets()[%d] = %v, want SIP identity %v", i, got[i], target)
		}
	}

	if got[2].Params.Has("method") {
		t.Error("RedirectTargets()[2] retains method parameter, want cleaned URI")
	}
	if len(got[2].Headers) != 0 {
		t.Errorf("RedirectTargets()[2] headers = %v, want none", got[2].Headers)
	}
	got[2].Params.Set("transport", "tcp")
	original := contact[0].URI.(*sip.URI)
	if transport, _ := original.Params.Last("transport"); transport != "udp" {
		t.Errorf("original Contact transport = %q after returned target mutation, want %q", transport, "udp")
	}

	secureOnly := sip.RedirectTargets(hdrs, true)
	wantSecure := []*sip.URI{redirectTestURI(t, "sips:secure.example.test")}
	if diff := cmp.Diff(wantSecure, secureOnly); diff != "" {
		t.Fatalf("RedirectTargets(requireSIPS) mismatch (-want +got):\n%s", diff)
	}
	if got := sip.RedirectTargets(nil, false); len(got) != 0 {
		t.Errorf("RedirectTargets(nil) len = %d, want 0", len(got))
	}
	if got := sip.RedirectTargets(make(sip.Headers), false); len(got) != 0 {
		t.Errorf("RedirectTargets(empty) len = %d, want 0", len(got))
	}
}
