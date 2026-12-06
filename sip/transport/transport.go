package transport

import (
	"context"
	"fmt"
	"iter"
	"log/slog"
	"net"
	"net/netip"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/netutil"
	"github.com/ghettovoice/gosip/internal/syncutil"
	"github.com/ghettovoice/gosip/internal/util"
	"github.com/ghettovoice/gosip/pkg/dns"
	"github.com/ghettovoice/gosip/pkg/errclass"
	"github.com/ghettovoice/gosip/pkg/log"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

type TransportOptions struct {
	// PublicAddr is a template used to build the Via header's "sent-by" field
	// for outgoing requests.
	//
	// The address is normalized when the transport is created and finalized at
	// send time using the actual connection local address. The rules are:
	//
	//  1. Domain addresses with no port or a non-zero port are used as-is
	//     (for example, "example.com" or "example.com:5060").
	//  2. IP addresses with no port or a non-zero port are used as-is
	//     (for example, "192.0.2.1" or "192.0.2.1:5060").
	//  3. An empty [Addr] or an unspecified IP address (0.0.0.0 or ::) is replaced
	//     with the host IP resolved by [netutil.HostIP]; any explicit port
	//     is preserved.
	//  4. A port of 0 is a placeholder that is replaced at send time with the
	//     actual local port.
	//  5. If [netutil.HostIP] fails, or the host is empty, the host is resolved
	//     at send time from the connection local address. If the exact local
	//     address is not tracked as a listener, the transport falls back to a
	//     listener of the same IP family.
	//
	// The final sent-by is always determined by the transport during message sending.
	PublicAddr sip.Addr
	// Parser is a parser used to parse inbound SIP messages. If nil,
	// [sip.DefaultParser] is used.
	Parser sip.Parser
	// ClientLocator is used to locate remote clients for response routing. If nil,
	// a new [sip.RemoteElementLocator] is created with
	// [TransportOptions.DNSResolver] and current transport metadata.
	ClientLocator sip.RemoteClientLocator
	// DNSResolver is used only when [TransportOptions.ClientLocator] is nil to
	// create new [sip.RemoteElementLocator]. If nil, [dns.DefaultResolver] is
	// used.
	DNSResolver sip.DNSResolver
	// Logger is a logger used to log transport events, warnings and errors. If
	// nil, [log.Default] is used.
	Logger *slog.Logger
	// ListenConfig is used to setup network listener: [net.PacketConn] or [net.Listener].
	// If nil, zero [NetListenConfig] is used.
	ListenConfig ListenConfig
	// ConnDialer is used to dial new [net.Conn] to a remote address.
	// If nil, zero [NetConnDialer] is used.
	ConnDialer ConnDialer
	// MaxMessageReadSize is the maximum buffer size for reading messages from the connection.
	// See [ConnOptions.MaxMessageReadSize].
	MaxMessageReadSize uint
	// MaxMessageWriteSize is the maximum size of the message to write to the connection.
	// See [ConnOptions.MaxMessageWriteSize].
	MaxMessageWriteSize uint
	// ConnReadTimeout is the timeout for reading from the connection.
	// See [ConnOptions.ReadTimeout].
	ConnReadTimeout time.Duration
	// ConnWriteTimeout is the timeout for writing to the connection.
	// See [ConnOptions.WriteTimeout].
	ConnWriteTimeout time.Duration
	// ConnIdleTimeout is the maximum duration a reliable connection may stay
	// idle before it is closed.
	// See [ConnOptions.IdleTimeout].
	ConnIdleTimeout time.Duration
	// HandleCustomMessage is called when a custom message is received.
	//
	// Custom message is the message that implements [sip.Message] interface but
	// not of [sip.Request] or [sip.Response] type. Callback will be called for
	// each such inbound message. The [sip.Message] passed to the callback actually
	// has value of type
	// sip.MessageEnvelope[sip.Message] with filled transport, local and remote
	// address data.
	HandleCustomMessage func(msg sip.Message)
}

func (o TransportOptions) pubAddr() sip.Addr {
	host := o.PublicAddr.Host()
	ip := o.PublicAddr.IP()

	if host != "" && ip == nil {
		// "domain[:port]" case
		return o.PublicAddr
	}

	// ip[:port] case
	if host == "" || ip.IsUnspecified() {
		// "0.0.0.0[:port]", ":port" case
		if v, err := netutil.HostIP(); err == nil {
			ip = v.To4()
		} else {
			// reset to use dynamically resolved based on source connection local addr
			host = ""
			ip = nil
		}
	}

	if port, ok := o.PublicAddr.Port(); ok {
		if ip == nil {
			return sip.MakeHostPortAddr(host, port)
		}
		return sip.MakeIPPortAddr(ip, port)
	}

	if ip == nil {
		return sip.MakeHostAddr(host)
	}
	return sip.MakeIPAddr(ip)
}

func (o TransportOptions) parser() sip.Parser {
	if o.Parser == nil {
		return sip.DefaultParser()
	}
	return o.Parser
}

func (o TransportOptions) dnsResolver() sip.DNSResolver {
	if o.DNSResolver == nil {
		return dns.DefaultResolver()
	}
	return o.DNSResolver
}

func (o TransportOptions) clnLocator(meta sip.TransportMetadata) sip.RemoteClientLocator {
	if o.ClientLocator != nil {
		return o.ClientLocator
	}
	return &sip.RemoteElementLocator{
		DNSResolver:      o.dnsResolver(),
		MetadataProvider: &singleTpMetaProvider{meta},
	}
}

func (o TransportOptions) log() *slog.Logger {
	if o.Logger == nil {
		return log.Default()
	}
	return o.Logger
}

func (o TransportOptions) lisCfg() ListenConfig {
	if o.ListenConfig == nil {
		return defNetLisCfg
	}
	return o.ListenConfig
}

func (o TransportOptions) connDialer() ConnDialer {
	if o.ConnDialer == nil {
		return defConnDlr
	}
	return o.ConnDialer
}

type ListenConfig interface {
	Listen(ctx context.Context, network, address string) (net.Listener, error)
	ListenPacket(ctx context.Context, network, address string) (net.PacketConn, error)
}

type NetListenConfig = net.ListenConfig

var defNetLisCfg = &NetListenConfig{}

type ConnDialer interface {
	Dial(ctx context.Context, network, address string) (net.Conn, error)
}

type NetConnDialer struct {
	net.Dialer
}

var defConnDlr = &NetConnDialer{}

func (d *NetConnDialer) Dial(ctx context.Context, network, address string) (net.Conn, error) {
	return errors.Wrap2(d.DialContext(ctx, network, address))
}

type transpBase[L any] struct {
	impl    transpImpl[L]
	meta    sip.TransportMetadata
	pubAddr sip.Addr
	clnLctr sip.RemoteClientLocator
	log     *slog.Logger

	lisCfg   ListenConfig
	connDlr  ConnDialer
	connOpts ConnOptions

	lcMu      sync.Mutex
	closeOnce sync.Once
	closeErr  error
	closing   chan struct{}
	// closed  atomic.Bool

	lisMap  listenerMap
	connMap connMap

	handleCustomMsg func(sip.Message)

	sip.StdMsgInterceptChain
}

type transpImpl[L any] interface {
	sip.Transport
	AcquireConn(
		ctx context.Context,
		raddr netip.AddrPort,
		opts ...AcquireConnOptions,
	) (sip.TransportConn, error)
	newListener(ctx context.Context, base L) (transpListener, error)
}

type transpListener interface {
	sip.TransportListener
	fmt.Stringer
	slog.LogValuer
	isClosed() bool
}

type trackedListener struct {
	transpListener
	// borrowed means the underlying listener was supplied by the caller through
	// ServeListener. Serve does not close it; Transport.Close does while it is tracked.
	borrowed bool
	// remove drops this exact tracked record from the owning transport's
	// listener registry; Close invokes it so a discarded listener can no
	// longer be resolved by address lookups.
	remove func()
}

// Close closes the underlying listener and drops this exact record from the
// transport's listener registry. A replacement already tracked under the
// same local address is never removed.
func (ls *trackedListener) Close() error {
	err := ls.transpListener.Close()
	if ls.remove != nil {
		ls.remove()
	}
	return errors.Wrap(err)
}

type trackedConn struct {
	*Conn
	// borrowed means the underlying connection was supplied by the caller through
	// ServeConn. Serve does not close it; Transport.Close does while it is tracked.
	borrowed bool
}

type (
	listenerMap = syncutil.RWMap[netip.AddrPort, *trackedListener]
	connBucket  = syncutil.RWMap[netip.AddrPort, *trackedConn]
	connMap     = syncutil.RWMap[netip.AddrPort, *connBucket]
)

func (tb *transpBase[L]) init(impl transpImpl[L], meta sip.TransportMetadata, opts TransportOptions) {
	tb.impl = impl
	tb.meta = meta.Canonic()
	tb.pubAddr = opts.pubAddr()
	tb.clnLctr = opts.clnLocator(tb.meta)
	tb.lisCfg = opts.lisCfg()
	tb.connDlr = opts.connDialer()
	tb.log = opts.log().With(slog.Any("transport", impl))
	tb.handleCustomMsg = opts.HandleCustomMessage
	tb.closing = make(chan struct{})

	tb.connOpts.Parser = opts.parser()
	tb.connOpts.Logger = tb.log
	tb.connOpts.MaxMessageReadSize = opts.MaxMessageReadSize
	tb.connOpts.MaxMessageWriteSize = opts.MaxMessageWriteSize
	tb.connOpts.ReadTimeout = opts.ConnReadTimeout
	tb.connOpts.WriteTimeout = opts.ConnWriteTimeout
	tb.connOpts.IdleTimeout = opts.ConnIdleTimeout
}

func (tb *transpBase[L]) Metadata() sip.TransportMetadata { return tb.meta }
func (tb *transpBase[L]) Logger() *slog.Logger            { return tb.log }

func (tb *transpBase[L]) isClosing() bool {
	select {
	case <-tb.closing:
		return true
	default:
		return false
	}
}

// Close closes the transport and all tracked listeners and connections.
//
// Borrowed resources supplied through ServeListener or ServeConn remain caller-owned
// when serving stops, but are closed here while they are still tracked.
func (tb *transpBase[L]) Close() error {
	tb.closeOnce.Do(func() {
		tb.lcMu.Lock()
		close(tb.closing)
		tb.lcMu.Unlock()

		tb.closeErr = tb.close()
		// tb.closed.Store(true)

		tb.log.Debug("transport closed")
	})
	return errors.Wrap(tb.closeErr)
}

func (tb *transpBase[L]) close() error {
	var (
		wg     sync.WaitGroup
		errsMu sync.Mutex
		errs   []error
	)

	collectErr := func(err error) {
		if err == nil {
			return
		}

		errsMu.Lock()
		errs = append(errs, err)
		errsMu.Unlock()
	}

	sem := make(chan struct{}, runtime.GOMAXPROCS(0))
	run := func(fn func()) {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			fn()
		})
	}

	for _, l := range tb.lisMap.All() {
		run(func() {
			if err := l.Close(); err != nil {
				collectErr(errors.Errorf("close listener %q: %w", l, err))
			}
		})
	}

	for _, conns := range tb.connMap.All() {
		for _, c := range conns.All() {
			run(func() {
				if err := c.Close(); err != nil {
					collectErr(errors.Errorf("close connection %q: %w", c, err))
				}
			})
		}
	}

	wg.Wait()

	return errors.JoinPrefixWrap("transport close errors:", errs...)
}

func (tb *transpBase[L]) buildSentBy(laddr netip.AddrPort) sip.Addr {
	// tb.pubAddr can be here:
	// 1. domain[:port]
	// 2. ip[:port]
	// 3. [:port]
	if tb.pubAddr.IsValid() {
		// sent-by predefined and valid, use as is
		return tb.pubAddr
	}

	if _, ok := tb.lisMap.Load(laddr); !ok {
		// find matching listener by IP family, if laddr isn't a listener address
		for a, l := range tb.lisMap.All() {
			la := l.LocalAddr()
			if !l.isClosed() &&
				(la.Addr().Is4() && laddr.Addr().Is4() ||
					la.Addr().Is6() && laddr.Addr().Is6()) {
				laddr = la
				break
			}

			if l.isClosed() {
				tb.lisMap.Delete(a)
			}
		}
	}

	host := tb.pubAddr.Host()
	if host == "" {
		host = laddr.Addr().String()
	}

	port, portSet := tb.pubAddr.Port()
	if portSet && port == 0 {
		port = laddr.Port()
	}

	if port > 0 {
		return sip.MakeHostPortAddr(host, port)
	}
	return sip.MakeHostAddr(host)
}

func (tb *transpBase[L]) MatchSentBy(sentBy sip.Addr) bool {
	if tb.pubAddr.IsValid() {
		// Predefined sent-by case.
		return sentBy.Equal(tb.pubAddr)
	}

	// Host or port of the sent-by need to be replaced with the actual listener address.
	// So we need to check if the via address matches any of the listeners or connections.

	for _, l := range tb.lisMap.All() {
		if sentBy.Equal(tb.buildSentBy(l.LocalAddr())) {
			return true
		}
	}

	for _, conns := range tb.connMap.All() {
		for _, c := range conns.All() {
			if sentBy.Equal(tb.buildSentBy(c.LocalAddr())) {
				return true
			}
		}
	}

	return false
}

func (tb *transpBase[L]) ListenAddrs() iter.Seq[netip.AddrPort] {
	return func(yield func(netip.AddrPort) bool) {
		for a, l := range tb.lisMap.All() {
			if l.isClosed() {
				tb.lisMap.Delete(a)
				continue
			}

			if !yield(l.LocalAddr()) {
				return
			}
		}
	}
}

func (tb *transpBase[L]) Listen(ctx context.Context, addr string) (ls sip.TransportListener, err error) {
	if tb.isClosing() {
		return nil, errors.Wrap(NewTransportClosedError())
	}

	var (
		netLis   any
		lisFound bool
	)
	switch {
	case strings.HasPrefix(tb.meta.Network, "udp") || strings.HasPrefix(tb.meta.Network, "ip"):
		var ls net.PacketConn
		ls, err = tb.lisCfg.ListenPacket(ctx, tb.meta.Network, addr)
		defer func() {
			if ls != nil && (err != nil || lisFound) {
				_ = ls.Close()
			}
		}()

		netLis = ls
	case strings.HasPrefix(tb.meta.Network, "tcp"):
		var ls net.Listener
		ls, err = tb.lisCfg.Listen(ctx, tb.meta.Network, addr)
		defer func() {
			if ls != nil && (err != nil || lisFound) {
				_ = ls.Close()
			}
		}()

		netLis = ls
	default:
		return nil, errors.Errorf("unsupported network: %s", tb.meta.Network)
	}
	if err != nil {
		return nil, errors.Wrap(err)
	}

	ls, lisFound, err = tb.trackLis(ctx, netLis.(L), false) //nolint:forcetypeassert // the concrete type is fixed by construction
	if err != nil {
		return nil, errors.Wrap(err)
	}
	return ls, nil
}

// ServeListener serves a listener supplied by the caller and tracks it while it
// is serving.
//
// It does not close the supplied listener when serving stops or when ctx is cancelled.
// The caller must close it to interrupt a connection-oriented Accept.
// Transport.Close closes the listener if it is still tracked.
func (tb *transpBase[L]) ServeListener(ctx context.Context, netLis L) error {
	if tb.isClosing() {
		return errors.Wrap(NewTransportClosedError())
	}
	if util.IsNil(netLis) {
		return errors.ErrorWrap("nil listener")
	}

	ls, found, err := tb.trackLis(ctx, netLis, true)
	if err != nil {
		return errors.Wrap(err)
	}
	if found {
		return errors.Wrap(NewListenerTrackedError())
	}
	defer tb.untrackLis(ctx, ls)

	err = ls.Serve(ctx)

	select {
	case <-ctx.Done():
		if err == nil {
			err = ctx.Err()
		} else if !errors.Is(err, ctx.Err()) {
			err = errors.Errorf("%w: %w", err, ctx.Err())
		}
		return errors.Wrap(err)
	default:
	}

	select {
	case <-tb.closing:
		if err == nil {
			err = NewTransportClosedError()
		} else if !errors.Is(err, ErrTransportClosed) {
			err = NewTransportClosedError(err)
		}
		return errors.Wrap(err)
	default:
	}

	return errors.Wrap(err)
}

func (tb *transpBase[L]) trackLis(
	ctx context.Context,
	netLis L,
	external bool,
) (ls *trackedListener, found bool, err error) {
	if util.IsNil(netLis) {
		return nil, false, errors.ErrorWrap("nil listener")
	}

	blAddr, ok := netutil.ListenAddr(netLis)
	if !ok {
		return nil, false, errors.ErrorfWrap("unexpected listener type %T", netLis)
	}

	if !netutil.IsNetworkCompatible(tb.meta.Network, blAddr.Network()) {
		return nil, false, errors.ErrorfWrap("incompatible listener network %q", blAddr.Network())
	}

	laddr := netutil.UnmapAddrPort(netip.MustParseAddrPort(blAddr.String()))

	tb.lcMu.Lock()
	defer tb.lcMu.Unlock()

	if tb.isClosing() {
		return nil, false, errors.Wrap(NewTransportClosedError())
	}

	if l, ok := tb.lisMap.Load(laddr); ok {
		if !l.isClosed() {
			return l, true, nil
		}

		tb.lisMap.Delete(laddr)
	}

	ls, found, err = tb.lisMap.LoadOrStoreFunc(laddr, func() (*trackedListener, error) {
		l, err := tb.impl.newListener(ctx, netLis)
		if err != nil {
			return nil, errors.Wrap(err)
		}

		trLs := &trackedListener{transpListener: l, borrowed: external}
		trLs.remove = func() {
			if tb.lisMap.CompareAndDelete(laddr, func(actual *trackedListener) bool {
				return actual == trLs
			}) {
				tb.log.DebugContext(ctx, "listener removed", slog.Any("listener", trLs))
			}
		}
		return trLs, nil
	})
	if err != nil {
		return ls, false, errors.Wrap(err)
	}

	if !found {
		tb.log.DebugContext(ctx, "listener tracked", slog.Any("listener", ls))
	}

	return ls, found, nil
}

func (tb *transpBase[L]) untrackLis(ctx context.Context, ls *trackedListener) {
	if !tb.lisMap.CompareAndDelete(ls.LocalAddr(), func(actual *trackedListener) bool {
		return actual == ls
	}) {
		return
	}

	tb.log.DebugContext(ctx, "listener untracked", slog.Any("listener", ls))

	if ls.borrowed {
		return
	}
	if err := ls.Close(); err != nil {
		tb.log.WarnContext(
			ctx, "failed to close listener",
			slog.Any("listener", ls),
			slog.Any("error", err),
		)
	}
}

// ServeConn starts the reading loop for a connection supplied by the caller and
// tracks it while it is serving.
//
// It does not close the supplied connection when serving stops or when ctx is cancelled;
// the caller owns that resource. Transport.Close closes the connection if it is
// still tracked.
//
// If serving is stopped by context cancellation, ServeConn returns ctx.Err().
// If serving is stopped by calling conn.Close(), it returns [ErrNetworkClosed].
// If serving is stopped by transport close, it returns [ErrTransportClosed].
// In case of any other breaking read error, it returns the last read error.
func (tb *transpBase[L]) ServeConn(ctx context.Context, netConn net.Conn) error {
	if tb.isClosing() {
		return errors.Wrap(NewTransportClosedError())
	}
	if netConn == nil {
		return errors.ErrorWrap("nil connection")
	}

	_, done, err := tb.serveConn(ctx, netConn, true)
	if err != nil {
		return errors.Wrap(err)
	}
	if done == nil {
		return errors.Wrap(NewConnTrackedError())
	}

	err = <-done

	select {
	case <-ctx.Done():
		if err == nil {
			err = ctx.Err()
		} else if !errors.Is(err, ctx.Err()) {
			err = errors.Errorf("%w: %w", err, ctx.Err())
		}
		return errors.Wrap(err)
	default:
	}

	select {
	case <-tb.closing:
		if err == nil {
			err = NewTransportClosedError()
		} else if !errors.Is(err, ErrTransportClosed) {
			err = NewTransportClosedError(err)
		}
		return errors.Wrap(err)
	default:
	}

	return errors.Wrap(err)
}

func (tb *transpBase[L]) serveConn(
	ctx context.Context,
	netConn net.Conn,
	external bool,
) (*trackedConn, <-chan error, error) {
	conn, found, err := tb.trackConn(ctx, netConn, external)
	if err != nil {
		return nil, nil, errors.Wrap(err)
	}
	if found {
		return conn, nil, nil
	}

	stop := context.AfterFunc(ctx, func() {
		if conn.borrowed {
			return
		}

		if err := conn.Close(); err != nil {
			tb.log.WarnContext(
				ctx, "failed to close connection",
				slog.Any("connection", conn),
				slog.Any("error", err),
			)
		}
	})

	ch := make(chan error, 1)
	go func() {
		defer func() {
			stop()
			tb.untrackConn(ctx, conn)
			close(ch)
		}()

		ch <- errors.Wrap(tb.readMsgs(ctx, conn.Messages(ctx), true))
	}()

	return conn, ch, nil
}

func (tb *transpBase[L]) trackConn(
	ctx context.Context,
	netConn net.Conn,
	external bool,
) (conn *trackedConn, found bool, err error) {
	if netConn == nil {
		return nil, false, errors.ErrorWrap("nil connection")
	}
	if !netutil.IsNetworkCompatible(tb.meta.Network, netConn.LocalAddr().Network()) {
		return nil, false, errors.ErrorfWrap("incompatible connection network %q", netConn.LocalAddr().Network())
	}

	laddr := netutil.UnmapAddrPort(netip.MustParseAddrPort(netConn.LocalAddr().String()))
	raddr := netutil.UnmapAddrPort(netip.MustParseAddrPort(netConn.RemoteAddr().String()))

	tb.lcMu.Lock()
	defer tb.lcMu.Unlock()

	if tb.isClosing() {
		return nil, false, errors.Wrap(NewTransportClosedError())
	}

	conns, _, _ := tb.connMap.LoadOrStoreFunc(raddr, func() (*connBucket, error) { return &connBucket{}, nil })
	if found, ok := conns.Load(laddr); ok {
		if !found.isClosed() {
			return found, true, nil
		}

		conns.Delete(laddr)
	}

	conn, found, err = conns.LoadOrStoreFunc(laddr, func() (*trackedConn, error) {
		c, err := NewConn(netConn, tb.meta, tb.connOpts)
		if err != nil {
			return nil, errors.Wrap(err)
		}
		return &trackedConn{c, external}, nil
	})
	if err != nil {
		tb.connMap.CompareAndDelete(raddr, func(v *connBucket) bool { return v.Len() == 0 })
		return nil, false, errors.Wrap(err)
	}

	if !found {
		tb.log.DebugContext(ctx, "connection tracked", slog.Any("connection", conn))
	}

	return conn, found, nil
}

func (tb *transpBase[L]) untrackConn(ctx context.Context, conn *trackedConn) {
	tb.lcMu.Lock()
	conns, ok := tb.connMap.Load(conn.raddr)
	if !ok {
		tb.lcMu.Unlock()
		return
	}
	if !conns.CompareAndDelete(conn.laddr, func(actual *trackedConn) bool { return actual == conn }) {
		tb.lcMu.Unlock()
		return
	}

	tb.connMap.CompareAndDelete(conn.raddr, func(v *connBucket) bool { return v.Len() == 0 })
	tb.lcMu.Unlock()

	tb.log.DebugContext(ctx, "connection untracked", slog.Any("connection", conn))

	if conn.borrowed {
		return
	}
	if err := conn.Close(); err != nil {
		tb.log.WarnContext(
			ctx, "failed to close connection",
			slog.Any("connection", conn),
			slog.Any("error", err),
		)
	}
}

func (tb *transpBase[L]) findConn(raddr, laddr netip.AddrPort, host string) (*trackedConn, bool) {
	conns, ok := tb.connMap.Load(raddr)
	if !ok {
		return nil, false
	}

	matched := func(c *trackedConn) bool {
		return !c.isClosed() && c.VerifyHost(host) == nil
	}

	if laddr.IsValid() {
		c, ok := conns.Load(laddr)
		if !ok {
			return nil, false
		}
		if matched(c) {
			return c, true
		}
		if c.isClosed() {
			conns.CompareAndDelete(laddr, func(actual *trackedConn) bool { return actual == c })
		}
		return nil, false
	}

	for a, c := range conns.All() {
		if matched(c) {
			return c, true
		}
		if c.isClosed() {
			conns.CompareAndDelete(a, func(actual *trackedConn) bool { return actual == c })
		}
	}
	return nil, false
}

func (tb *transpBase[L]) dialConn(
	ctx context.Context,
	raddr netip.AddrPort,
	opts AcquireConnOptions,
) (*trackedConn, error) {
	netConn, err := tb.connDlr.Dial(ctx, tb.meta.Network, raddr.String())
	if err != nil {
		return nil, errors.Wrap(err)
	}

	// The inbound serve context must not inherit dial ctx values
	// (operation marker, element), only opts.ServeContext may customize it.
	serveCtx := context.Background()
	if opts.ServeContext != nil {
		serveCtx = opts.ServeContext()
		if util.IsNil(serveCtx) {
			netConn.Close()
			return nil, errors.ErrorWrap("nil serve context")
		}
	}

	//nolint:contextcheck // intentional: inbound context is independent of the dial context
	conn, _, err := tb.serveConn(serveCtx, netConn, false)
	if err != nil {
		netConn.Close()
		return nil, errors.Wrap(err)
	}
	return conn, nil
}

func (tb *transpBase[L]) readMsgs(ctx context.Context, msgs iter.Seq2[sip.Message, error], stopOnPanic bool) error {
	for msg, err := range msgs {
		var perr *sip.ParseError
		if err != nil {
			var ok bool
			if perr, ok = errors.AsType[*sip.ParseError](err); !ok {
				// stop on:
				// - non-recoverable connection read error (net.Error, net.ErrClosed, etc...)
				// - context cancel
				return errors.Wrap(err)
			}

			// pass messages with parse errors, they will be discarded below
			msg = perr.Msg
		}

		if err := tb.dispatchMsg(ctx, msg, err); err != nil && stopOnPanic {
			// stop on panics only if not listener connection
			return errors.Wrap(err)
		}

		if perr != nil && tb.meta.Streamed() {
			// stop on broken stream
			return errors.Wrap(NewBrokenConnStreamError(err))
		}
	}

	return nil
}

func (tb *transpBase[L]) dispatchMsg(ctx context.Context, msg sip.Message, err error) error {
	if msg == nil {
		return nil
	}

	switch msg := msg.(type) {
	case *sip.RequestEnvelope:
		return tb.recvReqSafe(ctx, msg, errors.Wrap(err))
	case *sip.ResponseEnvelope:
		return tb.recvResSafe(ctx, msg, errors.Wrap(err))
	default:
		if tb.handleCustomMsg != nil {
			tb.handleCustomMsg(msg)
		} else {
			tb.log.WarnContext(ctx,
				"unsupported inbound message received",
				slog.Any("message", msg),
			)
		}
		return nil
	}
}

func (tb *transpBase[L]) recvReqSafe(ctx context.Context, req *sip.RequestEnvelope, err error) (finErr error) {
	// A serving context may carry a transaction, but each inbound message starts
	// without one until the manager matches or creates one.
	ctx = sip.ContextWithTransaction(ctx, nil)
	ctx = sip.ContextWithTransport(ctx, tb.impl)

	defer func() {
		if pe := recover(); pe != nil {
			tb.log.ErrorContext(
				ctx, "panic occurred while processing the inbound request",
				slog.Any("request", req),
				slog.Any("error", pe),
				slog.Any("stack", log.StringValue(debug.Stack())),
			)

			if v, ok := pe.(error); ok {
				finErr = errors.Wrap(v)
			} else {
				finErr = errors.ErrorfWrap("%v", pe)
			}

			func() {
				defer func() {
					if pe := recover(); pe != nil {
						tb.log.ErrorContext(
							ctx, "panic occurred while processing of the previous panic error",
							slog.Any("request", req),
							slog.Any("error", pe),
							slog.Any("stack", log.StringValue(debug.Stack())),
						)
					}
				}()

				tb.respondOrDiscard(ctx, req, sip.ResponseStatusServerInternalError)
			}()
		}
	}()

	if err := tb.recvReq(ctx, req, errors.Wrap(err)); err != nil {
		var resOpts sip.RespondOptions
		sts := sip.ResponseStatusServerInternalError
		lvl := slog.LevelDebug
		if e, ok := errors.AsType[RequestRejectedError](err); ok && e != nil {
			lvl = e.LogLevel()
			resOpts = e.RespondOptions()

			if e.ResponseStatus().IsValid() {
				sts = e.ResponseStatus()
			}
		}

		tb.log.LogAttrs(
			ctx, lvl, "rejecting the inbound request due to error",
			slog.Any("request", req),
			slog.Any("error", err),
		)

		tb.respondOrDiscard(ctx, req, sts, resOpts)
	}

	return nil
}

func (tb *transpBase[L]) recvReq(ctx context.Context, req *sip.RequestEnvelope, err error) error {
	req.WithMessage(func(r *sip.Request) {
		// try to setup Via params even first to allow correct response routing in case of any failure
		if via, ok := r.Headers.FirstVia(); ok && via != nil && via.IsValid() {
			raddr := req.RemoteAddr()
			// RFC 3261 Section 18.2.1.
			if via.Addr.IP() == nil || !via.Addr.IP().Equal(raddr.Addr().AsSlice()) {
				if via.Params == nil {
					via.Params = make(sip.Values)
				}
				via.Params.Set("received", raddr.Addr().String())
			}
			// RFC 3581 Section 4.
			if via.Params.Has("rport") {
				via.Params.Set("rport", strconv.Itoa(int(raddr.Port())))
			}
		}
	})

	if err != nil {
		// we faced some errors during parsing of the request,
		// but if the parsed request contains mandatory headers,
		// then we can respond to it with a proper error response.
		var sts sip.ResponseStatus
		switch {
		case errors.Is(err, sip.ErrMessageBodyTooLarge):
			sts = sip.ResponseStatusRequestEntityTooLarge
		case errors.Is(err, sip.ErrMessageTooLarge):
			sts = sip.ResponseStatusMessageTooLarge
		case sip.IsMessageError(err) || errclass.IsGrammar(err):
			sts = sip.ResponseStatusBadRequest
		default:
			sts = sip.ResponseStatusServerInternalError
		}

		return errors.Wrap(&reqRejectedError{
			cause:     err,
			resStatus: sts,
			logLevel:  slog.LevelDebug,
		})
	}

	if err := req.Validate(); err != nil {
		return errors.Wrap(&reqRejectedError{
			cause:     err,
			resStatus: sip.ResponseStatusBadRequest,
			logLevel:  slog.LevelDebug,
		})
	}

	receiver := sip.InterceptInboundRequest(
		slices.Collect(util.SeqFilter(
			tb.InboundRequestInterceptors.All(),
			func(i sip.InboundRequestInterceptor) bool { return i != nil },
		)),
		sip.RequestReceiverFunc(func(ctx context.Context, req *sip.RequestEnvelope) error {
			return errors.Wrap(&reqRejectedError{
				cause:     sip.NewUnhandledMessage(),
				resStatus: sip.ResponseStatusServiceUnavailable,
				logLevel:  slog.LevelWarn,
			})
		}),
	)
	return errors.Wrap(receiver.RecvRequest(ctx, req))
}

func (tb *transpBase[L]) respondOrDiscard(
	ctx context.Context,
	req *sip.RequestEnvelope,
	sts sip.ResponseStatus,
	opts ...sip.RespondOptions,
) {
	if err := tb.Respond(ctx, req, sts, opts...); err != nil {
		lvl := slog.LevelWarn
		if sip.IsMessageError(err) ||
			errclass.IsClosed(err) ||
			errclass.IsCanceled(err) {
			lvl = slog.LevelDebug
		}

		tb.log.LogAttrs(
			ctx, lvl, "silently discard the inbound request due to respond failure",
			slog.Any("request", req),
			slog.Any("error", err),
		)
	}
}

func (tb *transpBase[L]) recvResSafe(ctx context.Context, res *sip.ResponseEnvelope, err error) (finErr error) {
	// A serving context may carry a transaction, but each inbound message starts
	// without one until the manager matches or creates one.
	ctx = sip.ContextWithTransaction(ctx, nil)
	ctx = sip.ContextWithTransport(ctx, tb.impl)

	defer func() {
		if pe := recover(); pe != nil {
			tb.log.ErrorContext(
				ctx, "panic occurred while processing the inbound response",
				slog.Any("response", res),
				slog.Any("error", pe),
				slog.Any("stack", log.StringValue(debug.Stack())),
			)

			if v, ok := pe.(error); ok {
				finErr = errors.Wrap(v)
			} else {
				finErr = errors.ErrorfWrap("%v", pe)
			}
		}
	}()

	if err := tb.recvRes(ctx, res, errors.Wrap(err)); err != nil {
		lvl := slog.LevelDebug
		if e, ok := errors.AsType[ResponseRejectedError](err); ok && e != nil {
			lvl = e.LogLevel()
		}

		tb.log.LogAttrs(
			ctx, lvl, "silently discard the inbound response due to error",
			slog.Any("response", res),
			slog.Any("error", err),
		)
	}

	return nil
}

func (tb *transpBase[L]) recvRes(ctx context.Context, res *sip.ResponseEnvelope, err error) error {
	if err != nil {
		return errors.Wrap(&resRejectedError{
			cause:    err,
			logLevel: slog.LevelDebug,
		})
	}

	if err := res.Validate(); err != nil {
		return errors.Wrap(&resRejectedError{
			cause:    err,
			logLevel: slog.LevelDebug,
		})
	}

	// RFC 3261 Section 18.1.2.
	var via header.ViaHop
	res.WithMessage(func(r *sip.Response) {
		v, _ := r.Headers.FirstVia()
		via = v.Clone()
	})
	if !tb.MatchSentBy(via.Addr) {
		return errors.Wrap(&resRejectedError{
			cause:    errors.Errorf("Via sent-by address %q not matched", via.Addr),
			logLevel: slog.LevelDebug,
		})
	}

	receiver := sip.InterceptInboundResponse(
		slices.Collect(util.SeqFilter(
			tb.InboundResponseInterceptors.All(),
			func(i sip.InboundResponseInterceptor) bool { return i != nil },
		)),
		sip.ResponseReceiverFunc(func(ctx context.Context, res *sip.ResponseEnvelope) error {
			return errors.Wrap(&resRejectedError{
				cause:    sip.NewUnhandledMessage(),
				logLevel: slog.LevelWarn,
			})
		}),
	)
	return errors.Wrap(receiver.RecvResponse(ctx, res))
}

// SendRequest sends the request to the remote address specified in the req.
//
// Context can be used to cancel the request sending process through the deadline.
//
// The request must have the [header.Via] header with at least one
// [header.ViaHop] element, this element can have zero transport and address
// fields, they will be filled by the transport. In case of reliable transport,
// Content-Length header will be added automatically if it is missing.
//
// Options are optional, if nil is passed, default options are used (see [SendRequestOptions]).
func (tb *transpBase[L]) SendRequest(
	ctx context.Context,
	req *sip.RequestEnvelope,
	opts ...sip.SendRequestOptions,
) error {
	ctx = sip.ContextWithTransport(ctx, tb.impl)

	if tb.isClosing() {
		return errors.Wrap(NewTransportClosedError())
	}

	sender := sip.InterceptOutboundRequest(
		slices.Collect(util.SeqFilter(
			tb.OutboundRequestInterceptors.All(),
			func(i sip.OutboundRequestInterceptor) bool { return i != nil },
		)),
		sip.RequestSenderFunc(tb.sendReq),
	)
	return errors.Wrap(sender.SendRequest(ctx, req, opts...))
}

func (tb *transpBase[L]) sendReq(
	ctx context.Context,
	req *sip.RequestEnvelope,
	opts ...sip.SendRequestOptions,
) error {
	if tb.isClosing() {
		return errors.Wrap(NewTransportClosedError())
	}

	req.SetTransport(tb.meta)

	raddr := req.RemoteAddr()
	if raddr.Port() == 0 {
		raddr = netip.AddrPortFrom(raddr.Addr(), tb.meta.DefaultPort)
	}
	req.SetRemoteAddr(raddr)

	acqOpts := AcquireConnOptions{
		LocalAddr: req.LocalAddr(),
		Dial:      true,
	}
	if u, ok := req.URI().(*sip.URI); ok && u.Secured {
		acqOpts.Host = u.Addr.Host()
	}
	conn, err := tb.impl.AcquireConn(ctx, raddr, acqOpts)
	if err != nil {
		return errors.Wrap(err)
	}

	req.SetLocalAddr(conn.LocalAddr())
	req.PrepareVia(tb.meta.Proto, tb.buildSentBy(req.LocalAddr()))
	req.EnsureFromTag()
	forwarded := req.Forwarded()
	branch := req.ForwardedViaBranch()
	req.WithMessage(func(r *sip.Request) {
		via, ok := r.Headers.FirstVia()
		var topBranch string
		if ok {
			topBranch, _ = via.Branch()
		}
		if !forwarded || (branch != "" && topBranch == branch) {
			sip.EnsureRequestViaMulticast(r, raddr.Addr())
		}
		if tb.meta.Streamed() {
			r.Headers.Set(header.ContentLength(len(r.Body)))
		}
	})
	if err := req.Validate(); err != nil {
		return errors.Wrap(err)
	}

	sendOpts := util.LastSliceElem(opts, sip.SendRequestOptions{})

	return errors.Wrap(conn.WriteMessage(ctx, req, raddr, sendOpts.RenderOptions))
}

// SendResponse sends the response to a remote address resolved with steps
// defined in RFC 3261 Section 18.2.2. and RFC 3263 Section 5.
//
// Context can be used to cancel the response sending process through the deadline.
//
// The topmost [header.ViaHop] transport must match the transport protocol. In
// case of reliable transport, Content-Length header will be added automatically
// if it is missing.
//
// Options are optional, if nil is passed, default options are used (see [SendResponseOptions]).
func (tb *transpBase[L]) SendResponse(
	ctx context.Context,
	res *sip.ResponseEnvelope,
	opts ...sip.SendResponseOptions,
) error {
	ctx = sip.ContextWithTransport(ctx, tb.impl)

	if tb.isClosing() {
		return errors.Wrap(NewTransportClosedError())
	}

	sender := sip.InterceptOutboundResponse(
		slices.Collect(util.SeqFilter(
			tb.OutboundResponseInterceptors.All(),
			func(i sip.OutboundResponseInterceptor) bool { return i != nil },
		)),
		sip.ResponseSenderFunc(tb.sendRes),
	)
	return errors.Wrap(sender.SendResponse(ctx, res, opts...))
}

//nolint:gocognit // response send orchestration branches per message and transport state
func (tb *transpBase[L]) sendRes(
	ctx context.Context,
	res *sip.ResponseEnvelope,
	opts ...sip.SendResponseOptions,
) error {
	if tb.isClosing() {
		return errors.Wrap(NewTransportClosedError())
	}

	res.SetTransport(tb.meta)

	var tag string
	var via header.ViaHop
	res.WithMessage(func(r *sip.Response) {
		if v, ok := r.Headers.FirstVia(); ok && v != nil {
			via = v.Clone()
		}

		tag = sip.GenerateStableToTag(r, []byte(tb.pubAddr.String()))
		if tb.meta.Streamed() {
			r.Headers.Set(header.ContentLength(len(r.Body)))
		}
	})
	res.EnsureToTag(tag)
	if err := res.Validate(); err != nil {
		return errors.Wrap(err)
	}
	if !via.Transport.Equal(tb.meta.Proto) {
		return errors.ErrorfWrap("unexpected Via transport %q", via.Transport)
	}

	sendOpts := util.LastSliceElem(opts, sip.SendResponseOptions{})

	conn, err := tb.impl.AcquireConn(ctx, res.RemoteAddr(), AcquireConnOptions{
		LocalAddr: res.LocalAddr(),
		// TODO: how to verify host of response on secured transport?
		// Host: ...,
	})
	if err == nil {
		res.SetLocalAddr(conn.LocalAddr())

		if conn.RemoteAddr().IsValid() {
			// connected socket or conn-oriented transport
			if err = conn.WriteMessage(ctx, res, res.RemoteAddr(), sendOpts.RenderOptions); err == nil {
				return nil
			}
		}
	}

	// A nil error means the response connection fell through to the RFC
	// 3261 Section 18.2.2 resolution: checking ctx.Err() here would compare
	// nil to nil and return before any write is attempted.
	if err != nil && (errors.Is(err, ErrTransportClosed) || errors.Is(err, ctx.Err())) {
		return errors.Wrap(err)
	}

	// fallback to RFC 3261 Section 18.2.2. and RFC 3263 Section 5
	var errs []error
	for raddr := range tb.clnLctr.LookupResponseAddrs(ctx, via, sendOpts.LookupOptions) {
		var err error

		res.SetRemoteAddr(raddr.Addr)

		// Re-acquire whenever the current connection cannot carry the
		// response to this candidate address: no connection, a connection
		// without a valid remote (for example a conn-oriented listener
		// pseudo-connection that cannot write), or a connection bound to
		// a different remote.
		if conn == nil || !conn.RemoteAddr().IsValid() || conn.RemoteAddr() != raddr.Addr {
			if conn, err = tb.impl.AcquireConn(ctx, raddr.Addr, AcquireConnOptions{
				LocalAddr: res.LocalAddr(),
				Dial:      true,
				// TODO: how to verify host of response on secured transport?
				// Host: ...,
			}); err != nil {
				if errors.Is(err, ErrTransportClosed) || errors.Is(err, ctx.Err()) {
					return errors.Wrap(err)
				}

				errs = append(errs, errors.Errorf("acquire connection to %q: %w", raddr.Addr, err))
				continue
			}

			res.SetLocalAddr(conn.LocalAddr())
		}

		err = conn.WriteMessage(ctx, res, res.RemoteAddr(), sendOpts.RenderOptions)
		if err == nil || errclass.IsClosed(err) || errors.Is(err, ctx.Err()) {
			return errors.Wrap(err)
		}

		errs = append(errs, errors.Errorf("write response to %q: %w", raddr.Addr, err))
	}

	if len(errs) == 0 {
		return errors.Wrap(sip.NewNoAddressError())
	}
	return errors.JoinPrefixWrap("send response errors:", errs...)
}

func (tb *transpBase[L]) Respond(
	ctx context.Context,
	req *sip.RequestEnvelope,
	sts sip.ResponseStatus,
	opts ...sip.RespondOptions,
) error {
	ctx = sip.ContextWithTransport(ctx, tb.impl)

	if tb.isClosing() {
		return errors.Wrap(NewTransportClosedError())
	}

	resOpts := util.LastSliceElem(opts, sip.RespondOptions{})
	if resOpts.ResponseOptions.LocalTag == "" {
		req.WithMessage(func(r *sip.Request) {
			resOpts.ResponseOptions.LocalTag = sip.GenerateStableToTag(r, []byte(tb.pubAddr.String()))
		})
	}

	return errors.Wrap(sip.Respond(ctx, req, sts, tb, resOpts))
}
