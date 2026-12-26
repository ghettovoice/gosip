package registration

import (
	"context"
	"iter"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/transport"
)

const wireAttemptTimeout = 4 * time.Second

var (
	wireLocalAddr = netip.MustParseAddrPort("127.0.0.1:5060")
	wirePeerAddr  = netip.MustParseAddrPort("127.0.0.1:5061")
)

type wireRequest struct {
	env *sip.RequestEnvelope
	tx  sip.ClientTransaction
}

type memoryTransport struct {
	sip.Transport
	metadata sip.TransportMetadata
	send     func(context.Context, *sip.RequestEnvelope) error
}

func (tp *memoryTransport) Metadata() sip.TransportMetadata {
	if tp.metadata.IsValid() {
		return tp.metadata
	}
	return tp.Transport.Metadata()
}

func (tp *memoryTransport) SendRequest(
	ctx context.Context,
	req *sip.RequestEnvelope,
	_ ...sip.SendRequestOptions,
) error {
	return tp.send(ctx, req)
}

type staticLocator struct{}

func (staticLocator) LookupRequestAddrs(
	_ context.Context,
	_ *sip.URI,
	_ ...sip.LookupMessageAddrsOptions,
) iter.Seq[sip.ResolvedAddr] {
	return func(yield func(sip.ResolvedAddr) bool) {
		yield(sip.ResolvedAddr{Transport: sip.UDPMetadata().Proto, Addr: wirePeerAddr})
	}
}

type blockingLocator struct {
	entered chan struct{}
	once    sync.Once
}

func (l *blockingLocator) LookupRequestAddrs(
	ctx context.Context,
	_ *sip.URI,
	_ ...sip.LookupMessageAddrsOptions,
) iter.Seq[sip.ResolvedAddr] {
	return func(func(sip.ResolvedAddr) bool) {
		l.once.Do(func() { close(l.entered) })
		timer := time.NewTimer(wireAttemptTimeout)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
	}
}

type wireFixture struct {
	elm *sip.Element
	tp  *memoryTransport
	out chan wireRequest
}

func newWireFixture(tb testing.TB, locator sip.RemoteServerLocator) *wireFixture {
	tb.Helper()
	return newWireFixtureWithMetadata(tb, locator, sip.UDPMetadata())
}

func newWireFixtureWithMetadata(
	tb testing.TB,
	locator sip.RemoteServerLocator,
	metas ...sip.TransportMetadata,
) *wireFixture {
	tb.Helper()

	fx := &wireFixture{out: make(chan wireRequest, 16)}
	for _, meta := range metas {
		base, err := transport.NewConnLessTransport(meta, transport.TransportOptions{
			PublicAddr: sip.MakeHostPortAddr(wireLocalAddr.Addr().String(), wireLocalAddr.Port()),
		})
		if err != nil {
			tb.Fatalf("transport.NewConnLessTransport() error = %v, want nil", err)
		}
		tp := &memoryTransport{Transport: base, metadata: meta}
		tp.send = fx.captureSend
		if fx.tp == nil {
			fx.tp = tp
		}
		if locator == nil {
			locator = staticLocator{}
		}
		if fx.elm == nil {
			fx.elm = &sip.Element{ServerLocator: locator}
		}
		if err := fx.elm.TrackTransport(tp); err != nil {
			tb.Fatalf("sip.Element.TrackTransport() error = %v, want nil", err)
		}
	}
	tb.Cleanup(func() { _ = fx.elm.Close() })
	return fx
}

func (fx *wireFixture) captureSend(ctx context.Context, req *sip.RequestEnvelope) error {
	tx, _ := sip.ClientTransactionFromContext(ctx)
	select {
	case fx.out <- wireRequest{env: req.Clone().(*sip.RequestEnvelope), tx: tx}:
		return nil
	default:
		return errors.New("test transport capture queue full")
	}
}

func (fx *wireFixture) next(tb testing.TB) wireRequest {
	tb.Helper()

	select {
	case got := <-fx.out:
		return got
	case <-time.After(wireAttemptTimeout):
		tb.Fatal("no REGISTER captured")
		return wireRequest{}
	}
}

func (fx *wireFixture) quiet(tb testing.TB, what string) {
	tb.Helper()

	select {
	case got := <-fx.out:
		tb.Fatalf("%s: unexpected wire request %v", what, got.env.Message().Method)
	default:
	}
}

func testURIs() (aor, contact, registrar *sip.URI) {
	return &sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("example.test")},
		&sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostPortAddr("127.0.0.1", 5060)},
		&sip.URI{Addr: sip.MakeHostAddr("registrar.example.test")}
}

// regTestConfig carries the constructor identity URIs next to the options
// so table entries can vary either one.
type regTestConfig struct {
	AOR       *sip.URI
	Contact   *sip.URI
	Registrar *sip.URI
	Options
}

func validOpts() regTestConfig {
	aor, contact, registrar := testURIs()
	return regTestConfig{AOR: aor, Contact: contact, Registrar: registrar}
}

func newTestReg(tb testing.TB, fx *wireFixture, cfg regTestConfig) *Registration {
	tb.Helper()

	reg, err := New(fx.elm, cfg.AOR, cfg.Contact, cfg.Registrar, cfg.Options)
	if err != nil {
		tb.Fatalf("New() error = %v, want nil", err)
	}
	if reg == nil {
		tb.Fatal("New() = nil registration, want non-nil")
	}
	return reg
}

type startResult struct {
	res *sip.ResponseEnvelope
	err error
}

// Check admission while fake time is frozen, even if the sender cannot return.
func startAdmission(ctx context.Context, tb testing.TB, reg *Registration) error {
	tb.Helper()
	done := make(chan error, 1)
	go func() {
		err := reg.Start(ctx)
		done <- errors.Wrap(err)
	}()
	synctest.Wait()
	select {
	case err := <-done:
		return errors.Wrap(err)
	default:
		tb.Fatal("Registration.Start() blocked, want return before SIP settlement")
		return nil
	}
}

func admitRegistration(tb testing.TB, reg *Registration) {
	tb.Helper()
	if err := startAdmission(tb.Context(), tb, reg); err != nil {
		tb.Fatalf("Registration.Start() error = %v, want nil", err)
	}
}

func confirmGrant(tb testing.TB, wire wireRequest, contact *sip.URI) {
	tb.Helper()
	respondBindingContacts(tb, wire, header.Contact{bindingContactAddr(contact, new("120"))}, 0)
	synctest.Wait()
}

func startAsync(ctx context.Context, reg *Registration) <-chan startResult {
	done := make(chan startResult, 1)
	var unbind func()
	unbind = reg.BindEventHandler(EventHandlerFunc(func(evt Event) {
		if evt.Kind != EventKindConfirmed && evt.Kind != EventKindExchangeFailed {
			return
		}
		unbind()
		done <- startResult{res: evt.Snapshot.Response, err: evt.Snapshot.Error}
	}))
	if err := reg.Start(ctx); err != nil {
		unbind()
		done <- startResult{err: errors.Wrap(err)}
	}
	return done
}

// Managed startup returns evidence even when Stop discards pending events.
func startManagedAsync(ctx context.Context, reg *Registration) <-chan startResult {
	done := make(chan startResult, 1)
	go func() {
		res, err := reg.startManaged(ctx)
		done <- startResult{res: res, err: err}
	}()
	return done
}

func awaitStart(tb testing.TB, done <-chan startResult) startResult {
	tb.Helper()

	select {
	case got := <-done:
		return got
	case <-time.After(wireAttemptTimeout):
		tb.Fatal("registration startup outcome not received")
		return startResult{}
	}
}

func respond(tb testing.TB, wire wireRequest, status sip.ResponseStatus) {
	tb.Helper()

	res, err := wire.env.NewResponse(status)
	if err != nil {
		tb.Fatalf("sip.RequestEnvelope.NewResponse(%v) error = %v, want nil", status, err)
	}
	if wire.tx == nil {
		tb.Fatal("captured request carries no client transaction")
	}
	if err := wire.tx.RecvResponse(tb.Context(), res); err != nil {
		tb.Fatalf("sip.ClientTransaction.RecvResponse() error = %v, want nil", err)
	}
}

func assertInitialRegister(tb testing.TB, wire wireRequest, aor, contact, registrar *sip.URI) {
	tb.Helper()

	req := wire.env.Message()
	if req.Method != sip.RequestMethodRegister {
		tb.Errorf("wire request method = %v, want %v", req.Method, sip.RequestMethodRegister)
	}
	if !registrar.Equal(req.URI) {
		tb.Errorf("wire Request-URI = %v, want %v", req.URI, registrar)
	}

	from, ok := req.Headers.From()
	if !ok {
		tb.Fatal("wire request has no From header")
	}
	if !aor.Equal(from.URI) {
		tb.Errorf("wire From URI = %v, want %v", from.URI, aor)
	}
	to, ok := req.Headers.To()
	if !ok {
		tb.Fatal("wire request has no To header")
	}
	if !aor.Equal(to.URI) {
		tb.Errorf("wire To URI = %v, want %v", to.URI, aor)
	}
	if tag, _ := to.Tag(); tag != "" {
		tb.Errorf("wire To tag = %q, want empty", tag)
	}

	contacts := req.Headers.Get("Contact")
	if len(contacts) != 1 {
		tb.Fatalf("wire Contact header values = %d, want 1", len(contacts))
	}
	contactHdr, ok := contacts[0].(header.Contact)
	if !ok {
		tb.Fatalf("wire Contact header type = %T, want header.Contact", contacts[0])
	}
	if len(contactHdr) != 1 {
		tb.Fatalf("wire Contact addresses = %d, want 1", len(contactHdr))
	}
	if !contact.Equal(contactHdr[0].URI) {
		tb.Errorf("wire Contact URI = %v, want %v", contactHdr[0].URI, contact)
	}
	if expires, _ := contactHdr[0].Params.Last("expires"); expires != "600" {
		tb.Errorf("wire Contact expires = %q, want %q", expires, "600")
	}
	if contactHdr[0].Params.Has("+sip.instance") || contactHdr[0].Params.Has("reg-id") {
		tb.Error("wire Contact carries SIP Outbound identifying parameters")
	}
	if got := len(req.Headers.Get("Route")); got != 0 {
		tb.Errorf("wire Route headers = %d, want 0", got)
	}
	for _, name := range []sip.HeaderName{"Require", "Supported"} {
		for _, hdr := range req.Headers.Get(name) {
			for tag := range strings.SplitSeq(hdr.RenderValue(), ",") {
				if strings.EqualFold(strings.TrimSpace(tag), "outbound") {
					tb.Errorf("wire %s advertises SIP Outbound", name)
				}
			}
		}
	}
}
