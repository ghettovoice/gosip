package useragent

import (
	"context"
	"io"
	"iter"
	"log/slog"
	"net/netip"
	"slices"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/internal/elementcore"
	"github.com/ghettovoice/gosip/sip/internal/registercore"
	"github.com/ghettovoice/gosip/sip/registration"
	"github.com/ghettovoice/gosip/sip/transport"
)

// endpointAdapter is the private component seam between the owned element
// and the user agent. It intentionally exposes neither the agent's nor the
// element's lifecycle operations.
type endpointAdapter struct{ ua *UserAgent }

func (a endpointAdapter) InterceptInboundRequest(ctx context.Context, next sip.RequestReceiver, req *sip.RequestEnvelope) error {
	return errors.Wrap(a.ua.interceptInboundRequest(ctx, next, req))
}

func (a endpointAdapter) HandleClientTransaction(ctx context.Context, tx sip.ClientTransaction) {
	a.ua.handleClnTx(ctx, tx)
}

func (a endpointAdapter) Capabilities() sip.ElementCapabilities { return a.ua.capabils() }

// ListenAddrs returns the endpoint's bound local listener addresses for proto.
// Before successful [UserAgent.Start] and after shutdown begins it yields no
// addresses. The addresses are local bindings, not advertised SIP addresses.
func (ua *UserAgent) ListenAddrs(proto sip.TransportProto) iter.Seq[netip.AddrPort] {
	return func(yield func(netip.AddrPort) bool) {
		ua.mu.Lock()
		elm := ua.elm
		started := ua.started && !ua.closed
		ua.mu.Unlock()
		if started {
			elm.ListenAddrs(proto)(yield)
		}
	}
}

func (ua *UserAgent) takeStagedRegs() map[*registration.Registration]registercore.Start {
	ua.stagedMu.Lock()
	staged := ua.stagedRegs
	ua.stagedRegs = nil
	ua.stagedMu.Unlock()
	return staged
}

// Start prepares and starts the endpoint's owned network stack. Startup binds
// configured listeners, resolves the effective Contact, prepares configured
// registrations, and only then starts network work. Startup is one-shot: a
// successful endpoint belongs to the user agent until Close or Shutdown,
// while a failure after resource acquisition seals the instance.
func (ua *UserAgent) Start(ctx context.Context) error {
	ua.mu.Lock()
	if ua.closed || ua.elm == nil {
		ua.mu.Unlock()
		return errors.Wrap(NewClosedError())
	}
	if ua.startupDone != nil {
		ua.mu.Unlock()
		return errors.Wrap(NewStartedError())
	}

	if err := ctx.Err(); err != nil {
		// No resources acquired: retire only staged handles so Start can retry.
		staged := ua.takeStagedRegs()
		for reg := range staged {
			reg.Stop()
		}
		ua.mu.Unlock()
		return errors.Wrap(err)
	}

	startupCtx, cancelStartup := context.WithCancel(ctx)
	startupDone := make(chan struct{})
	ua.startupDone = startupDone
	ua.cancelStartup = cancelStartup
	elm := ua.elm
	ua.mu.Unlock()

	activation := make(chan struct{})
	tracked, attached, startErr := ua.prepareEndpoint(startupCtx)
	var derivedContact *sip.URI
	var regs []registercore.Start
	if startErr == nil {
		contact := ua.opts.Contact
		if contact == nil {
			derivedContact = ua.deriveContact()
			contact = derivedContact
		}
		regs, startErr = ua.prepareConfiguredRegs(contact)
	}

	if startErr == nil {
		startErr = elm.Start(elementcore.WithActivation(startupCtx, activation))
	}

	ua.mu.Lock()
	if startErr == nil {
		switch {
		case ua.closed || ua.elm == nil:
			startErr = NewClosedError()
		case startupCtx.Err() != nil:
			startErr = startupCtx.Err()
		default:
			ua.derivedContact.Store(derivedContact)
			ua.started = true
			ua.restoreReady.Open()
			ua.cancelStartup = nil
			ua.startStagedRegsLocked(context.WithoutCancel(ctx), ua.takeStagedRegs())
			configuredRegistrations := len(regs)
			//nolint:contextcheck // configured maintenance belongs to the registration lifecycle, not the startup caller
			ua.startConfiguredRegsLocked(regs)
			ua.mu.Unlock()
			close(activation)
			cancelStartup()
			close(startupDone)
			ua.opts.Logger.InfoContext(ctx, "user agent started",
				slog.Int("listeners", len(ua.opts.Listeners)),
				slog.Int("configured_registrations", configuredRegistrations),
			)
			return nil
		}
	}

	ua.regSealed.Store(true)
	ua.closed = true
	staged := ua.takeStagedRegs()
	ua.cancelStartup = nil
	ua.mu.Unlock()

	cancelStartup()
	for reg := range staged {
		reg.Stop()
	}

	var regErr error
	if ua.regMng != nil {
		regErr = ua.regMng.Close()
	}
	ua.forceUA()            //nolint:contextcheck // startup rollback must retire preloaded dialogs even after cancellation
	closeErr := elm.Close() //nolint:contextcheck // rollback Close is lifecycle cleanup and cannot wait on the startup ctx
	cleanupErr := ua.closeUnattached(tracked, attached)
	close(startupDone)
	ua.opts.Logger.DebugContext(ctx, "user agent startup rolled back", slog.Any("error", startErr))
	return errors.JoinPrefixWrap("startup user agent:", startErr, regErr, closeErr, cleanupErr)
}

// startStagedRegsLocked arms restored timers without an initial exchange.
// With admission complete, only a concurrent local Stop can prevent startup.
func (ua *UserAgent) startStagedRegsLocked(ctx context.Context, staged map[*registration.Registration]registercore.Start) {
	for reg, start := range staged {
		if _, err := start(ctx); err != nil {
			reg.Stop()
		}
	}
}

// startConfiguredRegsLocked schedules configured initial REGISTER
// exchanges on the owned endpoint lifecycle. The caller holds ua.mu after a
// successful startup commit.
func (ua *UserAgent) startConfiguredRegsLocked(starts []registercore.Start) {
	for _, start := range starts {
		ua.workers.Go(func() {
			_, _ = start(context.Background())
		})
	}
}

const (
	protoUDP = sip.TransportProto("UDP")
	protoTCP = sip.TransportProto("TCP")
)

// prepareEndpoint transfers configured resources to the private element in
// startup order. tracked and attached count the prefix of the option slices
// whose ownership the element accepted, so rollback closes only the rest
// directly. Implicit transports are not part of either count.
func (ua *UserAgent) prepareEndpoint(ctx context.Context) (tracked, attached int, err error) {
	elm := ua.elm

	if len(ua.opts.Transports) == 0 {
		if err := ua.trackDefaultTransports(); err != nil {
			return tracked, attached, errors.Wrap(err)
		}
	} else {
		for _, tp := range ua.opts.Transports {
			if err := elm.TrackTransport(tp); err != nil {
				return tracked, attached, errors.Wrap(err)
			}
			tracked++
		}
	}

	for _, comp := range ua.opts.Components {
		elm.UseComponent(comp)
		attached++
	}
	elm.UseComponent(endpointAdapter{ua: ua})

	if ua.opts.OnRuntimeError != nil {
		elm.BindErrorHandler(sip.ErrorHandlerFunc(ua.opts.OnRuntimeError))
	}

	for _, lis := range ua.opts.Listeners {
		if err := elm.ListenManaged(ctx, lis.Protocol, lis.Address); err != nil {
			return tracked, attached, errors.Wrap(err)
		}
	}
	return tracked, attached, nil
}

// trackDefaultTransports creates and tracks one built-in transport for each
// configured UDP or TCP listener protocol, or a single UDP transport for an
// outbound-only endpoint. A nonempty [Options.Transports] list is always
// complete explicit configuration and never comes here.
func (ua *UserAgent) trackDefaultTransports() error {
	protos := make([]sip.TransportProto, 0, 2)
	for _, lis := range ua.opts.Listeners {
		proto := lis.Protocol.Canonic()
		if !slices.Contains(protos, proto) {
			protos = append(protos, proto)
		}
	}
	if len(protos) == 0 {
		protos = append(protos, protoUDP)
	}
	for _, proto := range protos {
		var tp sip.Transport
		var err error
		switch proto {
		case protoUDP:
			// Use the bound socket's port in Via so replies without rport
			// still reach the endpoint when it does not listen on the default port.
			tp, err = transport.NewConnLessTransport(sip.UDPMetadata(), transport.TransportOptions{
				PublicAddr: sip.MakeHostPortAddr("", 0),
			})
		case protoTCP:
			tp, err = transport.NewConnOrientedTransport(sip.TCPMetadata())
		default:
			return errors.Wrap(NewInvalidConfigError("listener protocol %q has no built-in transport", proto))
		}
		if err != nil {
			return errors.Wrap(err)
		}
		if err := ua.elm.TrackTransport(tp); err != nil {
			return errors.JoinPrefixWrap("track transport:", err, tp.Close())
		}
	}
	return nil
}

// closeUnattached closes the option resources whose ownership never reached
// the element. Elements already transferred are closed through the element.
func (ua *UserAgent) closeUnattached(tracked, attached int) error {
	var errs []error
	for _, tp := range ua.opts.Transports[tracked:] {
		if err := tp.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	for _, comp := range ua.opts.Components[attached:] {
		closer, ok := comp.(io.Closer)
		if !ok {
			continue
		}
		if err := closer.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.JoinPrefixWrap("close resources:", errs...)
}

// stopStartup cancels and waits for an in-progress startup outside the UA
// lock. A completed startup has already released its gate, so this is a
// no-op; after the UA seal no new startup can be admitted.
func (ua *UserAgent) stopStartup() {
	ua.mu.Lock()
	done := ua.startupDone
	cancel := ua.cancelStartup
	ua.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

// closePending releases configured resources only when Start was never
// admitted. During or after startup, Start rollback or the owned Element
// owns those resources instead.
func (ua *UserAgent) closePending() error {
	ua.mu.Lock()
	pending := ua.startupDone == nil
	ua.mu.Unlock()
	if !pending {
		return nil
	}
	ua.pendingCloseOnce.Do(func() {
		ua.pendingCloseErr = ua.closeUnattached(0, 0)
	})
	return errors.Wrap(ua.pendingCloseErr)
}

// admitEndpointLocked reports whether endpoint work may start under mu.
func (ua *UserAgent) admitEndpointLocked() error {
	if ua.closed || ua.elm == nil {
		return errors.Wrap(NewClosedError())
	}
	if !ua.started {
		return errors.Wrap(NewNotStartedError())
	}
	return nil
}

// admitEndpoint reports whether endpoint work may start.
func (ua *UserAgent) admitEndpoint() error {
	ua.mu.Lock()
	defer ua.mu.Unlock()
	return errors.Wrap(ua.admitEndpointLocked())
}
