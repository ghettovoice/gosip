package useragent

import (
	"context"
	"encoding/json"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/shared"
	"github.com/ghettovoice/gosip/internal/testutil"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/header"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
)

// sessReadTimeout bounds every wire read and event wait in the session
// manager tests so a missing outcome fails fast instead of hanging until
// the package timeout.
const sessReadTimeout = 4 * time.Second

// sessInviteSeq is the fixture initial INVITE CSeq number.
const sessInviteSeq = 42

// sessAOR parses the shared address of record used across the internal
// session manager tests.
func sessAOR(tb testing.TB) *sip.URI {
	tb.Helper()

	aor, err := sip.ParseURI("sip:alice@example.com")
	if err != nil {
		tb.Fatalf("sip.ParseURI() error = %v, want nil", err)
	}
	return aor
}

// newSessUA builds a minimal user agent for the internal session
// manager tests.
func newSessUA(tb testing.TB) *UserAgent {
	tb.Helper()

	ua, err := New(sessAOR(tb))
	if err != nil {
		tb.Fatalf("New() error = %v, want nil", err)
	}
	return ua
}

// sessInvite builds the fixture's initial INVITE from alice to bob with
// one caller Contact header.
func sessInvite(tb testing.TB, callID string) *sip.Request {
	tb.Helper()

	callerURI := &sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("alice.example.test")}
	calleeURI := &sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("bob.example.test")}
	targetURI := &sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("example.com")}
	req, err := sip.NewRequest(sip.RequestMethodInvite, targetURI, callerURI, calleeURI, sip.RequestOptions{
		CallID:   callID,
		LocalTag: "alice",
		SeqNum:   sessInviteSeq,
		RPort:    true,
	})
	if err != nil {
		tb.Fatalf("sip.NewRequest(INVITE) error = %v, want nil", err)
	}
	req.Headers.Set(header.Contact{{URI: callerURI}})
	return req
}

// sessInviteRes builds a response to the fixture INVITE with the given
// status, bob's callee (To) tag, and one callee Contact header.
func sessInviteRes(tb testing.TB, invite *sip.Request, sts sip.ResponseStatus) *sip.Response {
	tb.Helper()

	res, err := invite.NewResponse(sts, sip.ResponseOptions{
		LocalTag: "bob",
		Headers: make(sip.Headers).Set(header.Contact{
			{URI: &sip.URI{User: sip.MakeUserInfo("bob"), Addr: sip.MakeHostAddr("bob.example.test")}},
		}),
	})
	if err != nil {
		tb.Fatalf("sip.Request.NewResponse(%v) error = %v, want nil", sts, err)
	}
	return res
}

// newSessDiag builds a caller-side fixture dialog on elm from the
// establishing response of status sts: a tagged provisional produces an
// early dialog, a 2xx a confirmed one. The returned request is the
// INVITE the dialog was built from, kept for later confirmations.
func newSessDiag(tb testing.TB, elm *sip.Element, callID string, sts sip.ResponseStatus) (*dialog.Dialog, *sip.Request) {
	tb.Helper()

	inv := sessInvite(tb, callID)
	res := sessInviteRes(tb, inv, sts)
	dlg, err := dialog.NewUAC(elm, inv, res)
	if err != nil {
		tb.Fatalf("dialog.NewUAC() error = %v, want nil", err)
	}
	return dlg, inv
}

// sessDiagReq builds an in-dialog request as the receiving element sees
// it from the dialog's remote endpoint: From carries the remote tag, To
// the local tag, Call-ID and CSeq the dialog's. rport lets the
// response routing pin the peer's real source port.
func sessDiagReq(tb testing.TB, id dialog.ID, method sip.RequestMethod, seq uint) *sip.Request {
	tb.Helper()

	req, err := sip.NewRequest(method, &sip.URI{Addr: sip.MakeHostAddr("target.example.test")},
		&sip.URI{Addr: sip.MakeHostAddr("from.example.test")}, &sip.URI{Addr: sip.MakeHostAddr("to.example.test")},
		sip.RequestOptions{
			CallID:    id.CallID,
			LocalTag:  id.RemoteTag,
			RemoteTag: id.LocalTag,
			SeqNum:    seq,
			RPort:     true,
		})
	if err != nil {
		tb.Fatalf("sip.NewRequest(%v) error = %v, want nil", method, err)
	}
	return req
}

// sessPeer is a raw loopback UDP endpoint acting as the remote SIP peer:
// it writes rendered requests to an element listener and parses inbound
// response datagrams.
type sessPeer struct {
	conn *net.UDPConn
	addr netip.AddrPort
}

func newSessPeer(tb testing.TB) *sessPeer {
	tb.Helper()

	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		tb.Fatalf("net.ListenUDP() error = %v, want nil", err)
	}
	tb.Cleanup(func() { conn.Close() })
	udp, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok {
		tb.Fatalf("peer listener addr type = %T, want *net.UDPAddr", conn.LocalAddr())
	}
	return &sessPeer{conn: conn, addr: udp.AddrPort()}
}

// send renders msg to the element listening on dst.
func (p *sessPeer) send(tb testing.TB, msg *sip.Request, dst netip.AddrPort) {
	tb.Helper()

	if _, err := p.conn.WriteToUDPAddrPort([]byte(shared.Render(msg)), dst); err != nil {
		tb.Fatalf("peer send %v error = %v, want nil", msg.Method, err)
	}
}

// readRes returns the next inbound response carrying callID, skipping
// requests and responses for other calls.
func (p *sessPeer) readRes(tb testing.TB, callID string) *sip.Response {
	tb.Helper()

	deadline := time.Now().Add(sessReadTimeout)
	for {
		if err := p.conn.SetReadDeadline(deadline); err != nil {
			tb.Fatalf("peer set read deadline error = %v, want nil", err)
		}
		buf := make([]byte, 64*1024)
		n, _, err := p.conn.ReadFrom(buf)
		if err != nil {
			tb.Fatalf("peer read error = %v, want a %s response datagram", err, callID)
		}
		msg, err := sip.ParseMessage(buf[:n])
		if err != nil {
			continue
		}
		res, ok := msg.(*sip.Response)
		if !ok {
			continue
		}
		if res.Status == sip.ResponseStatusTrying {
			continue
		}
		if cid, ok := res.Headers.CallID(); ok && string(cid) == callID {
			return res
		}
	}
}

// sessPeerURI renders addr as a SIP URI with the given user.
func sessPeerURI(addr netip.AddrPort, user string) *sip.URI {
	return &sip.URI{
		User: sip.MakeUserInfo(user),
		Addr: sip.MakeHostPortAddr(addr.Addr().String(), addr.Port()),
	}
}

// sessSink records the inbound requests that reach it — those the user
// agent chain passed through to the rest of the chain. It claims every
// recorded request so the element sends no fallback rejection.
type sessSink struct {
	mu   sync.Mutex
	reqs []*sip.Request
	seen chan sip.RequestMethod
}

func (s *sessSink) intercept(_ context.Context, _ sip.RequestReceiver, req *sip.RequestEnvelope) error {
	s.mu.Lock()
	s.reqs = append(s.reqs, req.Message())
	if s.seen != nil {
		select {
		case s.seen <- req.Method():
		default:
		}
	}
	s.mu.Unlock()
	return nil
}

// methods returns the recorded request methods in arrival order.
func (s *sessSink) methods() []sip.RequestMethod {
	s.mu.Lock()
	defer s.mu.Unlock()

	mtds := make([]sip.RequestMethod, 0, len(s.reqs))
	for _, req := range s.reqs {
		mtds = append(mtds, req.Method)
	}
	return mtds
}

// mount installs the sink behind the user agent on elm.
func (s *sessSink) mount(elm *sip.Element) {
	elm.UseComponent(sip.StdMessageInterceptor{
		InboundRequestInterceptor: sip.InboundRequestInterceptorFunc(s.intercept),
	})
}

// sortedMethods returns the advertised method list sorted for
// order-insensitive comparison.
func sortedMethods(caps sip.ElementCapabilities) []sip.RequestMethod {
	return slices.Sorted(slices.Values(caps.Methods))
}

type dialogSetupRecorder struct {
	calls     *atomic.Int32
	confirmed *atomic.Int32
	notify    chan<- dialog.Snapshot
}

func (r *dialogSetupRecorder) HandleDialog(_ context.Context, dlg *dialog.Dialog) {
	r.calls.Add(1)
	dlg.BindEventHandler(dialog.EventHandlerFunc(func(ev dialog.Event) {
		if ev, ok := ev.(dialog.ConfirmedEvent); ok {
			r.confirmed.Add(1)
			r.notify <- ev.Snapshot
		}
	}))
}

func TestSessionManager_Association(t *testing.T) {
	t.Parallel()

	ua := newSessUA(t)
	elm := &sip.Element{}
	t.Cleanup(func() { elm.Close() })

	d, _ := newSessDiag(t, elm, "call-assoc@example.test", sip.ResponseStatusOK)
	b := newSessBranch(d)

	var setupCalls atomic.Int32
	var confCalls atomic.Int32
	confCh := make(chan dialog.Snapshot, 2)
	entered := make(chan struct{})
	var enteredOnce sync.Once
	unblock := make(chan struct{})

	// The first handler installs a confirmation observer during setup;
	// the second holds setup open on a barrier. On later registrations —
	// the abandoned and early branches below — the barrier is already
	// released, so the handler returns at once.
	unbindSetup := ua.BindDialogHandler(&dialogSetupRecorder{calls: &setupCalls, confirmed: &confCalls, notify: confCh})
	ua.BindDialogHandler(DialogHandlerFunc(nil))
	unbindBlock := ua.BindDialogHandler(DialogHandlerFunc(func(_ context.Context, _ *dialog.Dialog) {
		setupCalls.Add(1)
		enteredOnce.Do(func() { close(entered) })
		<-unblock
	}))

	regDone := make(chan error, 1)
	go func() { regDone <- ua.registerBranch(t.Context(), b, true) }()

	// While the blocking handler holds setup, the route is not published
	// and the confirmation replay queued by the first handler cannot
	// drain.
	waitOpChan(t, entered, "blocked setup handler")
	if _, ok := ua.dlgMng.LookupDialog(d.ID()); ok {
		t.Fatal("route visible during held setup, want missing")
	}
	select {
	case <-confCh:
		t.Fatal("confirmation delivered during held setup")
	default:
	}

	close(unblock)
	if err := <-regDone; err != nil {
		t.Fatalf("UserAgent.registerBranch() error = %v, want nil", err)
	}

	// After setup the route is visible, and the confirmation committed
	// before setup replays exactly once.
	if got, ok := ua.dlgMng.LookupDialog(d.ID()); !ok || got != d {
		t.Fatal("route missing after setup, want the registered dialog")
	}
	select {
	case v := <-confCh:
		if v.State != dialog.StateConfirmed {
			t.Fatalf("confirmation snapshot state = %v, want %v", v.State, dialog.StateConfirmed)
		}
	case <-time.After(sessReadTimeout):
		t.Fatal("confirmation replay not delivered")
	}
	// A fresh binding's own replay is queued behind the first handler's
	// delivery, so receiving it proves the queue drained: exactly one
	// confirmation ran.
	drained := make(chan struct{})
	d.BindEventHandler(dialog.EventHandlerFunc(func(ev dialog.Event) {
		if _, ok := ev.(dialog.ConfirmedEvent); ok {
			close(drained)
		}
	}))
	waitOpChan(t, drained, "confirmation drain")
	if got := confCalls.Load(); got != 1 {
		t.Fatalf("confirmation deliveries = %d, want 1", got)
	}
	if got := setupCalls.Load(); got != 2 {
		t.Fatalf("setup handler calls = %d, want 2", got)
	}

	// A duplicate-ID registration fails setup: the handlers still ran
	// for the abandoned branch, its dialog is finished locally without
	// BYE, the original route is untouched, and no session attaches.
	orphan, _ := newSessDiag(t, elm, "call-assoc@example.test", sip.ResponseStatusOK)
	ob := newSessBranch(orphan)
	if err := ua.registerBranch(t.Context(), ob, true); !errors.Is(err, dialog.ErrDuplicateRegistration) {
		t.Fatalf("UserAgent.registerBranch() duplicate error = %v, want %v", err, dialog.ErrDuplicateRegistration)
	}
	if got := setupCalls.Load(); got != 4 {
		t.Fatalf("setup handler calls after failed setup = %d, want 4", got)
	}
	if _, terminated := dialogcore.TerminalResult(orphan); !terminated {
		t.Fatal("abandoned dialog not finished, want local termination")
	}
	if got, ok := ua.dlgMng.LookupDialog(d.ID()); !ok || got != d {
		t.Fatal("duplicate registration replaced the original route")
	}
	if ob.attachSess(&Session{}) {
		t.Fatal("attachSess on an abandoned branch = true, want false")
	}

	// An early branch carries no session; promoting it to confirmed
	// retains the same dialog and does not rerun setup.
	earlyD, earlyInv := newSessDiag(t, elm, "call-early@example.test", sip.ResponseStatusSessionProgress)
	eb := newSessBranch(earlyD)
	if eb.sess != nil {
		t.Fatal("early branch carries a session, want none")
	}
	if err := ua.registerBranch(t.Context(), eb, true); err != nil {
		t.Fatalf("UserAgent.registerBranch() early error = %v, want nil", err)
	}
	if got := setupCalls.Load(); got != 6 {
		t.Fatalf("setup handler calls after early registration = %d, want 6", got)
	}

	res := sessInviteRes(t, earlyInv, sip.ResponseStatusOK)
	if ok, err := earlyD.Confirm(res); err != nil || !ok {
		t.Fatalf("dialog.Dialog.Confirm() on earlyD = %v, %v, want true, nil", ok, err)
	}
	if got := setupCalls.Load(); got != 6 {
		t.Fatalf("setup handler calls after promotion = %d, want 6", got)
	}
	select {
	case v := <-confCh:
		if v.State != dialog.StateConfirmed {
			t.Fatalf("promotion confirmation snapshot state = %v, want %v", v.State, dialog.StateConfirmed)
		}
	case <-time.After(sessReadTimeout):
		t.Fatal("promotion confirmation not delivered")
	}
	if got := earlyD.State(); got != dialog.StateConfirmed {
		t.Fatalf("promoted dialog state = %v, want %v", got, dialog.StateConfirmed)
	}

	// A session owned by one branch attaches nowhere else.
	shared := &Session{}
	if !eb.attachSess(shared) {
		t.Fatal("sessBranch.attachSess() on the promoted branch = false, want true")
	}
	other, _ := newSessDiag(t, elm, "call-other@example.test", sip.ResponseStatusOK)
	xb := newSessBranch(other)
	if xb.attachSess(shared) {
		t.Fatal("sessBranch.attachSess() on xb of an owned session on another branch = true, want false")
	}

	// Each confirmed branch admits exactly one session attachment.
	if !b.attachSess(&Session{}) {
		t.Fatal("sessBranch.attachSess() on a confirmed branch = false, want true")
	}
	if b.attachSess(&Session{}) {
		t.Fatal("duplicate attachSess = true, want false")
	}

	// A terminated branch admits no attachment.
	dead, _ := newSessDiag(t, elm, "call-dead@example.test", sip.ResponseStatusOK)
	db := newSessBranch(dead)
	if err := dead.Terminate(t.Context(), nil); err != nil {
		t.Fatalf("dialog.Dialog.Terminate() on dead error = %v, want nil", err)
	}
	if db.attachSess(&Session{}) {
		t.Fatal("sessBranch.attachSess() on a terminated branch = true, want false")
	}

	// A cleanup-only registration skips the bound setup handlers: only
	// the route publishes.
	clean, _ := newSessDiag(t, elm, "call-clean@example.test", sip.ResponseStatusOK)
	if err := ua.registerBranch(t.Context(), newSessBranch(clean), false); err != nil {
		t.Fatalf("UserAgent.registerBranch() cleanup error = %v, want nil", err)
	}
	if got := setupCalls.Load(); got != 6 {
		t.Fatalf("setup handler calls after cleanup registration = %d, want 6", got)
	}
	if got, ok := ua.dlgMng.LookupDialog(clean.ID()); !ok || got != clean {
		t.Fatal("cleanup route missing, want the registered dialog")
	}

	// Unbinding the setup subscription is idempotent; unbound handlers
	// observe no further branches.
	unbindSetup()
	unbindSetup()
	unbindBlock()
	unbindBlock()
	fresh, _ := newSessDiag(t, elm, "call-fresh@example.test", sip.ResponseStatusOK)
	if err := ua.registerBranch(t.Context(), newSessBranch(fresh), true); err != nil {
		t.Fatalf("UserAgent.registerBranch() after unbind error = %v, want nil", err)
	}
	if got := setupCalls.Load(); got != 6 {
		t.Fatalf("setup handler calls after unbind = %d, want 6", got)
	}
}

func restoreSnap(t *testing.T, ua *UserAgent) *SessionSnapshot {
	t.Helper()

	dlg, _ := newSessDiag(t, ua.elm, "restore@example.test", sip.ResponseStatusOK)
	dialogcore.MarkUACAckSent(dlg)
	snap, err := dlg.Snapshot()
	if err != nil {
		t.Fatalf("dialog.Dialog.Snapshot() error = %v, want nil", err)
	}
	data, err := json.Marshal(&SessionSnapshot{Version: 1, AOR: sessAOR(t), Contact: nil, Dialog: *snap})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v, want nil", err)
	}
	var saved SessionSnapshot
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatalf("json.Unmarshal() error = %v, want nil", err)
	}
	return &saved
}

// Cancel only once the private association has been staged.
type cancelStagedRestore struct {
	context.Context
	cancel context.CancelFunc
	reg    *sessRegistry
	sess   *Session
	branch *sessBranch
}

func (c *cancelStagedRestore) Err() error {
	if live := c.reg.snapshot(); len(live) != 0 {
		c.sess = live[0]
		c.branch = c.sess.branch.Load()
		c.cancel()
	}
	return c.Context.Err()
}

func TestUserAgent_RestoreSession(t *testing.T) {
	t.Parallel()
	t.Run("silent publication and inbound BYE", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, testRestoreIngress)
	})
	ua := newSessUA(t)
	t.Cleanup(func() { _ = ua.Close() })
	ctx := t.Context()
	if err := ua.Start(ctx); err != nil {
		t.Fatalf("UserAgent.Start() error = %v, want nil", err)
	}
	var setupCalls atomic.Int32
	t.Cleanup(ua.BindDialogHandler(DialogHandlerFunc(func(context.Context, *dialog.Dialog) { setupCalls.Add(1) })))
	snap := restoreSnap(t, ua)
	id := snap.Dialog.ID
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	staged, stop := context.WithCancel(ctx)
	t.Cleanup(stop)
	atCommit := &cancelStagedRestore{Context: staged, cancel: stop, reg: &ua.sessReg}
	for _, tt := range []struct {
		name   string
		ctx    context.Context
		change func(*SessionSnapshot)
		want   error
	}{
		{"version", ctx, func(s *SessionSnapshot) { s.Version++ }, dialog.ErrInvalidSnapshot},
		{"AOR", ctx, func(s *SessionSnapshot) { s.AOR = nil }, dialog.ErrInvalidSnapshot},
		{"Contact", ctx, func(s *SessionSnapshot) { s.Contact = &sip.URI{} }, dialog.ErrInvalidSnapshot},
		{"target", ctx, func(s *SessionSnapshot) { s.Dialog.RemoteTarget = &sip.URI{} }, dialog.ErrInvalidSnapshot},
		{"terminal", ctx, func(s *SessionSnapshot) { s.Dialog.State = dialog.StateTerminated }, dialog.ErrInvalidSnapshot},
		{"canceled", canceled, nil, context.Canceled},
		{"commit", atCommit, nil, context.Canceled},
	} {
		bad := *snap
		if tt.change != nil {
			tt.change(&bad)
		}
		if got, err := ua.RestoreSession(tt.ctx, &bad); got != nil || !errors.Is(err, tt.want) {
			t.Fatalf("UserAgent.RestoreSession(%s) = %p, %v, want nil, %v", tt.name, got, err, tt.want)
		}
		if _, ok := ua.dlgMng.LookupDialog(id); ok {
			t.Fatalf("dialog.Manager.LookupDialog() found a failed restore (%s)", tt.name)
		}
		if len(ua.sessReg.snapshot()) != 0 || len(ua.sessReg.published) != 0 {
			t.Fatalf("failed restore (%s) left a session association", tt.name)
		}
	}
	b := atCommit.branch
	if b == nil || b.sess != nil || b.ownerUA() != nil || atCommit.sess.Dialog() != nil {
		t.Fatal("cancellation did not roll back the staged attachment and owner")
	}
	if _, done := dialogcore.TerminalResult(b.dlg); !done {
		t.Fatal("cancellation left a live private dialog")
	}
	select {
	case <-atCommit.sess.Done():
		t.Fatal("session watcher reported a private rollback")
	default:
	}

	snap.Dialog.Revision = 2
	var wg sync.WaitGroup
	var sessions [2]*Session
	var errs [2]error
	for i := range sessions {
		wg.Go(func() { sessions[i], errs[i] = ua.RestoreSession(ctx, snap) })
	}
	wg.Wait()
	winner := 0
	if errs[0] != nil {
		winner = 1
	}
	restored := sessions[winner]
	if errs[winner] != nil || restored == nil || restored.Dialog() == nil ||
		sessions[1-winner] != nil || !errors.Is(errs[1-winner], dialog.ErrDuplicateRegistration) {
		t.Fatalf("concurrent UserAgent.RestoreSession() errors = %v, want one attached winner and one conflict", errs)
	}
	for _, rev := range []uint64{2, 1, 3} {
		dup := *snap
		dup.Dialog.Revision = rev
		if got, err := ua.RestoreSession(ctx, &dup); got != nil || !errors.Is(err, dialog.ErrDuplicateRegistration) {
			t.Fatalf("UserAgent.RestoreSession(revision %d) = %p, %v, want nil, dialog.ErrDuplicateRegistration", rev, got, err)
		}
	}
	if got, ok := ua.LookupSession(id); !ok || got != restored {
		t.Fatalf("UserAgent.LookupSession() = %p, %t, want %p, true", got, ok, restored)
	}
	if got, ok := ua.dlgMng.LookupDialog(id); !ok || got != restored.Dialog() {
		t.Fatalf("dialog.Manager.LookupDialog() = %p, %t, want %p, true", got, ok, restored.Dialog())
	}
	if len(ua.sessReg.snapshot()) != 1 || len(ua.sessReg.published) != 1 || setupCalls.Load() != 0 {
		t.Fatal("want one live association and no setup callbacks after competing restores")
	}
	checkSessSnap(t, restored, snap.AOR, nil)
}

func TestUserAgent_RestoredSessionSendAck(t *testing.T) {
	t.Parallel()

	fx := newInviteMemFixture(t, Options{})
	snap := restoreSnap(t, fx.ua)
	restored, err := fx.ua.RestoreSession(t.Context(), snap)
	if err != nil {
		t.Fatalf("UserAgent.RestoreSession() error = %v, want nil", err)
	}
	if err := restored.Dialog().SendAck(t.Context()); !errors.Is(err, dialog.ErrInvalidState) {
		t.Fatalf("restored dialog.Dialog.SendAck() error = %v, want dialog.ErrInvalidState", err)
	}
	fx.quiet(t, "restored managed ACK")
}

func testRestoreIngress(t *testing.T) {
	orig := newInviteMemFixture(t, Options{Contact: inviteAttemptTarget(memLocAddr)})
	var onSessionCalls, setupCalls, snapshots atomic.Int32
	op, err := orig.ua.DoInvite(t.Context(), inviteAttemptTarget(memPeerAddr), InviteOptions{
		Offer: memOffer, OnSession: func(context.Context, *Session) { onSessionCalls.Add(1) },
	})
	if err != nil {
		t.Fatalf("UserAgent.DoInvite() error = %v, want nil", err)
	}
	inv := orig.next(t, sip.RequestMethodInvite, "")
	feed(t, inv, taggedRes(t, inv, sip.ResponseStatusOK, "bob", memAnswer))
	orig.next(t, sip.RequestMethodAck, "bob")
	snap := checkSessSnap(t, pubSess(t, op, 1), orig.ua.aor, inviteAttemptTarget(memLocAddr))
	if got := onSessionCalls.Swap(0); got != 1 {
		t.Fatalf("original OnSession calls = %d, want 1", got)
	}
	fx := newInviteMemFixture(t, Options{})
	ua := fx.ua
	t.Cleanup(ua.BindDialogHandler(DialogHandlerFunc(func(context.Context, *dialog.Dialog) { setupCalls.Add(1) })))
	t.Cleanup(ua.BindSessionSnapshotHandler(SessionSnapshotHandlerFunc(func(context.Context, *SessionSnapshot) {
		snapshots.Add(1)
	})))
	snap.AOR = sessAOR(t)
	id := snap.Dialog.ID
	bye := inReInviteEnvelope(sessDiagReq(t, id, sip.RequestMethodBye, 1))
	ctx := sip.ContextWithTransport(sip.ContextWithElement(t.Context(), fx.elm), fx.tp)
	missed := false
	next := sip.RequestReceiverFunc(func(context.Context, *sip.RequestEnvelope) error {
		missed = true
		return nil
	})
	var answered *Session
	fx.tp.sendRes = func(_ context.Context, res *sip.ResponseEnvelope, _ ...sip.SendResponseOptions) error {
		dlg, _ := ua.dlgMng.LookupDialog(id)
		answered = ua.sessReg.lookup(dlg)
		if answered == nil || !answered.published || !dialogcore.IsAppVisible(dlg) || res.Status() != sip.ResponseStatusOK {
			t.Error("inbound BYE reached an incomplete route or did not receive 200")
		}
		return nil
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		if err := ua.dlgMng.InterceptInboundRequest(ctx, next, bye); err != nil {
			t.Errorf("dialog.Manager.InterceptInboundRequest() error = %v, want nil", err)
		}
	})
	sess, err := ua.RestoreSession(t.Context(), snap)
	wg.Wait()
	if err != nil {
		t.Fatalf("UserAgent.RestoreSession() error = %v, want nil", err)
	}
	snap.AOR.Addr = sip.MakeHostAddr("changed.example.test")
	snap.Contact.Addr = snap.AOR.Addr
	if missed {
		checkSessSnap(t, sess, sessAOR(t), inviteAttemptTarget(memLocAddr))
		fx.deliver(t, bye)
	}
	testutil.WaitClosed(t, sess.Done(), "Session.Done()")
	synctest.Wait()
	if answered != sess || ua.sessReg.has(sess) {
		t.Fatal("restored session did not answer BYE and retire")
	}
	checkSessSnap(t, sess, sessAOR(t), inviteAttemptTarget(memLocAddr))
	if setupCalls.Load() != 0 || onSessionCalls.Load() != 0 || snapshots.Load() != 1 {
		t.Fatalf("setup/OnSession/snapshot calls = %d/%d/%d, want 0/0/1", setupCalls.Load(), onSessionCalls.Load(), snapshots.Load())
	}
	fx.quiet(t, "restore")
}

func TestUserAgent_LookupDialog(t *testing.T) {
	t.Parallel()
	ua := newSessUA(t)
	t.Cleanup(func() { _ = ua.Close() })
	early, _ := newSessDiag(t, ua.elm, "lookup-early@example.test", sip.ResponseStatusRinging)
	if err := ua.registerBranch(t.Context(), newSessBranch(early), true); err != nil {
		t.Fatalf("UserAgent.registerBranch(early) on ua error = %v, want nil", err)
	}
	id := early.ID()
	for _, agent := range []*UserAgent{nil, {}, ua} {
		if got, ok := agent.LookupDialog(id); got != nil || ok {
			t.Errorf("LookupDialog() without a started endpoint = %p, %t, want nil, false", got, ok)
		}
		if got, ok := agent.LookupSession(id); got != nil || ok {
			t.Errorf("LookupSession() without a started endpoint = %p, %t, want nil, false", got, ok)
		}
	}
	if err := ua.Start(t.Context()); err != nil {
		t.Fatalf("UserAgent.Start() on ua error = %v, want nil", err)
	}
	if got, ok := ua.LookupDialog(id); got != early || !ok {
		t.Errorf("LookupDialog(early) = %p, %t, want %p, true", got, ok, early)
	}
	if got, ok := ua.LookupSession(id); got != nil || ok {
		t.Errorf("LookupSession(early) = %p, %t, want nil, false", got, ok)
	}
	otherFork := id
	otherFork.RemoteTag = "other-fork"
	if got, ok := ua.LookupDialog(otherFork); got != nil || ok {
		t.Errorf("LookupDialog(other fork) = %p, %t, want nil, false", got, ok)
	}
	cleanup, _ := newSessDiag(t, ua.elm, "lookup-cleanup@example.test", sip.ResponseStatusOK)
	if err := ua.registerBranch(t.Context(), newSessBranch(cleanup), false); err != nil {
		t.Fatalf("UserAgent.registerBranch(cleanup) on ua error = %v, want nil", err)
	}
	if got, ok := ua.LookupDialog(cleanup.ID()); got != nil || ok {
		t.Errorf("LookupDialog(cleanup only) = %p, %t, want nil, false", got, ok)
	}
	dialogcore.Finish(early, dialogcore.TerminationReasonExplicit, nil, nil)
	if got, ok := ua.LookupDialog(id); got != nil || ok {
		t.Errorf("LookupDialog(terminated) = %p, %t, want nil, false", got, ok)
	}
}

func TestUserAgent_DialogComposition(t *testing.T) {
	t.Parallel()

	aor := sessAOR(t)
	// Two constructed user agents own distinct private managers; New
	// attaches nothing to any element.
	ua1, err := New(aor)
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}
	ua2, err := New(aor)
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}
	if ua1.dlgMng == nil || ua2.dlgMng == nil {
		t.Fatal("constructed user agent has no private manager, want non-nil")
	}
	if ua1.dlgMng == ua2.dlgMng {
		t.Fatal("two constructors share one manager, want distinct instances")
	}

	// A route lives only in its own manager's namespace.
	elm := &sip.Element{}
	t.Cleanup(func() { elm.Close() })
	d, _ := newSessDiag(t, elm, "call-iso@example.test", sip.ResponseStatusOK)
	if err := ua1.dlgMng.RegisterDialog(d); err != nil {
		t.Fatalf("ua1 manager RegisterDialog() error = %v, want nil", err)
	}
	if _, ok := ua2.dlgMng.LookupDialog(d.ID()); ok {
		t.Fatal("route leaked across private managers, want isolated")
	}
	if got, ok := ua1.dlgMng.LookupDialog(d.ID()); !ok || got != d {
		t.Fatal("route missing from the owning manager")
	}

	// Capability advertisement follows the configured handlers: BYE for
	// managed dialogs on a constructed user agent, INVITE only with
	// OnInvite, and never PRACK or UPDATE.
	var noopInvite InviteHandler = func(context.Context, *IncomingInvite) {}
	tests := []struct {
		name string
		opts Options
		want []sip.RequestMethod
	}{
		{
			name: "message handler with options auto answer",
			opts: Options{OnMessage: func(context.Context, *IncomingMessage) error { return nil }},
			want: []sip.RequestMethod{sip.RequestMethodBye, sip.RequestMethodMessage, sip.RequestMethodOptions},
		},
		{
			name: "invite handler",
			opts: Options{
				OnInvite:  noopInvite,
				OnMessage: func(context.Context, *IncomingMessage) error { return nil },
			},
			want: []sip.RequestMethod{
				sip.RequestMethodBye,
				sip.RequestMethodInvite,
				sip.RequestMethodMessage,
				sip.RequestMethodOptions,
			},
		},
		{
			name: "bare options auto answer",
			opts: Options{},
			want: []sip.RequestMethod{sip.RequestMethodBye, sip.RequestMethodOptions},
		},
		{
			name: "options auto answer disabled",
			opts: Options{DisableOptionsAutoAnswer: true},
			want: []sip.RequestMethod{sip.RequestMethodBye},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ua, err := New(aor, tt.opts)
			if err != nil {
				t.Fatalf("New() error = %v, want nil", err)
			}
			caps := ua.capabils()
			if diff := cmp.Diff(tt.want, sortedMethods(caps)); diff != "" {
				t.Fatalf("UserAgent.capabils().Methods mismatch (-want +got):\n%s", diff)
			}
			for _, mtd := range []sip.RequestMethod{sip.RequestMethodPrack, sip.RequestMethodUpdate} {
				if caps.SupportsMethod(mtd) {
					t.Errorf("UserAgent.capabils() supports %s, want not advertised", mtd)
				}
			}
		})
	}

	// A zero-value user agent advertises neither INVITE nor BYE — nor any
	// phase 1 method.
	var zero UserAgent
	if got := zero.capabils(); len(got.Methods) != 0 {
		t.Fatalf("zero UserAgent.capabils().Methods = %v, want empty", got.Methods)
	}
}

func TestUserAgent_DialogIngressViaUA_Integration(t *testing.T) {
	t.Parallel()

	var inviteCalls atomic.Int32
	msgCh := make(chan *IncomingMessage, 1)
	ua, err := New(sessAOR(t), Options{
		MatchLocalRequest: func(context.Context, *sip.RequestEnvelope) bool { return true },
		OnInvite: func(context.Context, *IncomingInvite) {
			inviteCalls.Add(1)
		},
		OnMessage: func(ctx context.Context, in *IncomingMessage) error {
			select {
			case msgCh <- in:
			default:
			}
			return in.Respond(ctx, sip.ResponseStatusOK)
		},
	})
	if err != nil {
		t.Fatalf("New() error = %v, want nil", err)
	}
	elm, addr := startLoopbackUA(t, ua)
	peer := newSessPeer(t)
	// Whatever the user agent chain passes through is recorded and
	// claimed by the sink mounted behind it on the same element.
	sink := &sessSink{seen: make(chan sip.RequestMethod, 8)}
	sink.mount(elm)

	// A confirmed dialog outbound-bound to the serving element registers
	// directly in the user agent's private manager.
	inv := sessInvite(t, "call-wire@example.test")
	inv.Headers.Set(header.Contact{{URI: sessPeerURI(peer.addr, "alice")}})
	res := sessInviteRes(t, inv, sip.ResponseStatusOK)
	d, err := dialog.NewUAC(elm, inv, res)
	if err != nil {
		t.Fatalf("dialog.NewUAC() error = %v, want nil", err)
	}
	if err := ua.dlgMng.RegisterDialog(d); err != nil {
		t.Fatalf("dialog.Manager.RegisterDialog() error = %v, want nil", err)
	}
	id := d.ID()

	termCh := make(chan dialog.Termination, 1)
	d.BindEventHandler(dialog.EventHandlerFunc(func(ev dialog.Event) {
		if ev, ok := ev.(dialog.TerminatedEvent); ok {
			termCh <- ev.Termination
		}
	}))

	// The remote BYE arrives at the same element: the private manager
	// resolves the route by dialog ID and the element's transaction answers it.
	peer.send(t, sessDiagReq(t, id, sip.RequestMethodBye, sessInviteSeq+1), addr)
	if got := peer.readRes(t, id.CallID).Status; got != sip.ResponseStatusOK {
		t.Fatalf("BYE response status = %v, want %v", got, sip.ResponseStatusOK)
	}
	testutil.WaitClosed(t, d.Done(), "d.Done()")

	select {
	case term := <-termCh:
		if term.Reason != dialog.TerminationReasonRemoteBye {
			t.Fatalf("termination reason = %v, want %v", term.Reason, dialog.TerminationReasonRemoteBye)
		}
	case <-time.After(sessReadTimeout):
		t.Fatal("termination event not delivered")
	}
	if _, ok := ua.dlgMng.LookupDialog(id); ok {
		t.Fatal("terminated route still resolves, want retired")
	}
	if mtds := sink.methods(); len(mtds) != 0 {
		t.Fatalf("owned BYE reached the downstream chain: %v, want none", mtds)
	}

	// A tagged INVITE that matches no registered dialog falls through to
	// the rest of the chain unchanged; the configured OnInvite handler is
	// never invoked.
	missID := dialog.ID{CallID: "call-miss@example.test", LocalTag: "b", RemoteTag: "a"}
	peer.send(t, sessDiagReq(t, missID, sip.RequestMethodInvite, 1), addr)
	if got := testutil.WaitResult(t, sink.seen, "INVITE passthrough"); got != sip.RequestMethodInvite {
		t.Fatalf("pass-through method = %v, want %v", got, sip.RequestMethodInvite)
	}
	if got := inviteCalls.Load(); got != 0 {
		t.Fatalf("opts.OnInvite calls = %d, want 0", got)
	}

	// An unowned CANCEL passes through as well.
	peer.send(t, sessDiagReq(t, missID, sip.RequestMethodCancel, 1), addr)
	if got := testutil.WaitResult(t, sink.seen, "CANCEL passthrough"); got != sip.RequestMethodCancel {
		t.Fatalf("pass-through method = %v, want %v", got, sip.RequestMethodCancel)
	}

	// Tagged MESSAGE and OPTIONS misses keep the phase 1 claim rules:
	// the handler answers MESSAGE, and the auto answer claims OPTIONS.
	msgID := dialog.ID{CallID: "call-msg@example.test", LocalTag: "b", RemoteTag: "a"}
	peer.send(t, sessDiagReq(t, msgID, sip.RequestMethodMessage, 7), addr)
	if got := peer.readRes(t, msgID.CallID).Status; got != sip.ResponseStatusOK {
		t.Fatalf("MESSAGE response status = %v, want %v", got, sip.ResponseStatusOK)
	}
	select {
	case <-msgCh:
	case <-time.After(sessReadTimeout):
		t.Fatal("opts.OnMessage handler not invoked")
	}
	if mtds := sink.methods(); len(mtds) != 2 {
		t.Fatalf("claimed MESSAGE reached the downstream chain: %v, want unchanged misses", mtds)
	}

	optID := dialog.ID{CallID: "call-opt@example.test", LocalTag: "b", RemoteTag: "a"}
	peer.send(t, sessDiagReq(t, optID, sip.RequestMethodOptions, 3), addr)
	res = peer.readRes(t, optID.CallID)
	if got := res.Status; got != sip.ResponseStatusOK {
		t.Fatalf("OPTIONS response status = %v, want %v", got, sip.ResponseStatusOK)
	}

	// The auto answer advertises the constructed user agent's
	// capabilities: MESSAGE, OPTIONS, INVITE and BYE — never PRACK or
	// UPDATE.
	var allow header.Allow
	for _, h := range res.Headers.Get("Allow") {
		if a, ok := h.(header.Allow); ok {
			allow = append(allow, a...)
		}
	}
	wantAllow := header.Allow{
		sip.RequestMethodMessage,
		sip.RequestMethodOptions,
		sip.RequestMethodInvite,
		sip.RequestMethodBye,
	}
	if diff := cmp.Diff(wantAllow, allow); diff != "" {
		t.Fatalf("Allow header mismatch (-want +got):\n%s", diff)
	}
	if mtds := sink.methods(); len(mtds) != 2 {
		t.Fatalf("auto-answered OPTIONS reached the downstream chain: %v, want unchanged misses", mtds)
	}
}
