package useragent_test

import (
	"context"
	"io"
	"testing"

	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/useragent"
)

var _ io.Closer = (*useragent.UserAgent)(nil)

// noopReqHandler is the shared inbound handler stub: it is never
// invoked by the wiring tests.
func noopReqHandler(context.Context, *useragent.IncomingMessage) error { return nil }

// testAOR parses the shared address of record used across the tests.
func testAOR(tb testing.TB) *sip.URI {
	tb.Helper()

	aor, err := sip.ParseURI("sip:alice@example.com")
	if err != nil {
		tb.Fatalf("sip.ParseURI() error = %v, want nil", err)
	}
	return aor
}

func TestUserAgent_Lifecycle(t *testing.T) {
	t.Parallel()

	ua, err := useragent.New(useragent.Options{AOR: testAOR(t)})
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}

	if err := ua.Shutdown(t.Context()); err != nil {
		t.Fatalf("UserAgent.Shutdown() error = %v, want nil", err)
	}
	if err := ua.Close(); err != nil {
		t.Fatalf("UserAgent.Close() error = %v, want nil", err)
	}
	if err := ua.Close(); err != nil {
		t.Fatalf("second UserAgent.Close() error = %v, want nil", err)
	}
}
