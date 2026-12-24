package dialog

import (
	"context"
	"sync"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/util"
	"github.com/ghettovoice/gosip/pkg/errclass"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/internal/dialogcore"
)

// Manager is the registry and inbound dispatcher of live dialogs for one owner.
// It works without a user agent: standalone consumers mount one manager as a
// component on every receiving SIP endpoint and register constructed dialogs
// by [ID]. It is an [sip.InboundRequestInterceptor] when mounted as a
// component on a SIP endpoint.
//
// The zero value is ready for use. A registration stores the dialog
// object and a unique per-entry token only — never outbound data — and
// binds the dialog's ownership lease to this manager, so the same live
// instance cannot belong to two managers at once. An entry may be
// detached and replaced under the same ID; the token lets internal
// delayed retirement act only on the entry it observed.
//
// Inbound dispatch routes a recognized in-dialog request to its
// registered dialog regardless of the receiving endpoint and creates the
// server transaction on that endpoint; unmatched, untagged, foreign, and
// CANCEL requests fall through to the next receiver. The manager never
// closes or owns any endpoint.
type Manager struct {
	mu        sync.Mutex
	regs      map[ID]regEntry
	serial    uint64
	closed    bool
	closeOnce sync.Once
	snapshots dialogcore.SnapshotBindings

	// shutOnce runs the single graceful drain started by the first
	// Shutdown. draining seals registration admission — distinct from
	// the forced closed seal so inbound routes keep serving while the
	// drain's BYE exchanges settle — and drained publishes the drain's
	// completion to every Shutdown caller.
	shutOnce sync.Once
	draining bool
	drained  chan struct{}
}

// BindSnapshotHandler asynchronously observes future snapshot commits of
// registered dialogs without replaying existing state. Each subscription
// delivers commits in order per dialog ID; different IDs may run concurrently.
// The returned function idempotently discards pending deliveries without
// waiting for active callbacks. A nil handler returns a no-op.
//
// Slow handlers can build an unbounded in-memory backlog. Close and Shutdown
// allow accepted deliveries to drain without waiting for handlers. Delivery
// is not durable: SIP processing never waits for persistence and process
// exit can lose pending snapshots.
func (m *Manager) BindSnapshotHandler(h SnapshotHandler) func() {
	return m.snapshots.Bind(h)
}

// regEntry is one registered dialog plus the unique token distinguishing
// this registration from any later one under the same ID.
type regEntry struct {
	dlg *Dialog
	tkn uint64
}

// RegisterOptions carries the optional inputs of one
// [Manager.RegisterDialog] call. When several options are passed, the
// last whole option wins.
type RegisterOptions struct {
	// InitialServerInviteTransaction borrows the exact initial INVITE server
	// transaction of a registered UAS dialog for ACK and normal Timer L
	// expiry observation. It is validated against the dialog's captured
	// initial INVITE key before registration; a mismatch reports
	// [ErrInvalidRegistration]. Nil means no explicit transaction.
	// Non-nil values must be usable transactions (do not pass a typed
	// nil). The transaction value must be comparable (a
	// pointer is sufficient). Registration neither starts nor closes it.
	// Timer L observation requires the transaction to implement
	// AcceptedExpired() bool and report normal expiry.
	InitialServerInviteTransaction sip.ServerTransaction
}

// RegisterDialog registers a live constructed or restored dialog under its
// immutable identity. Register a leg returned by [RestoreDialog] without an
// initial transaction. It reports [ErrInvalidRegistration] for a nil,
// uninitialized, or already terminated dialog,
// [ErrDuplicateRegistration] when the manager already holds the ID or
// the live instance is owned by another manager, and [ErrManagerClosed]
// after [Manager.Shutdown] or [Manager.Close]. The existing entry is
// never changed.
// Registration binds the dialog's initial INVITE server transaction
// only when explicitly supplied through [RegisterOptions]: no
// transaction is inferred from the endpoint or any registry. Omitting
// the option attaches no new watcher; a matching inbound ACK still
// opens the close exchange's BYE gate. Observation is sticky to the dialog: a
// successful [Manager.UnregisterDialog] detach does not remove a watch
// already bound on the live dialog. The entry is published for ingress
// only after the ownership lease is installed.
func (m *Manager) RegisterDialog(dlg *Dialog, opts ...RegisterOptions) error {
	if err := dialogcore.RegistrationError(dlg); err != nil {
		return errors.Wrap(newInvalidRegErr(err))
	}

	tx := util.LastSliceElem(opts, RegisterOptions{}).InitialServerInviteTransaction
	if tx != nil {
		if err := dialogcore.ValidateInitialInviteTransaction(dlg, tx); err != nil {
			return errors.Wrap(newInvalidRegErr(err))
		}
	}

	id := dlg.ID()

	m.mu.Lock()
	if m.closed || m.draining {
		m.mu.Unlock()
		return errors.Wrap(newMngClosedErr())
	}
	if _, dup := m.regs[id]; dup {
		m.mu.Unlock()
		return errors.Wrap(newDupRegErr("dialog ID %v", id))
	}

	if m.regs == nil {
		m.regs = make(map[ID]regEntry)
	}
	m.serial++
	tkn := m.serial
	m.mu.Unlock()

	// The lease installs before the entry is published: a dialog already
	// owned by another manager reports a registration conflict.
	if !dialogcore.AcquireRegistration(dlg, m, tkn, func() { m.retireEntry(id, tkn) }) {
		return errors.Wrap(newDupRegErr("dialog %v already registered", id))
	}

	// Binding happens before ingress visibility so a request admitted
	// right after publish already observes the bound transaction. It runs
	// outside both locks: the transaction replays queued items
	// synchronously, and those handlers take the dialog lock.
	rollback := dialogcore.BindRegisteredUASInvite(dlg, tx)

	// The final check admits exactly one outcome: a manager closed or
	// drained between the first check and the publish, a same-ID
	// registration admitted in the meantime, an activation rejected
	// because the dialog reached its terminal commit before
	// publication, or a successful publish that activates the lease.
	m.mu.Lock()
	var regErr error
	switch {
	case m.closed || m.draining:
		regErr = newMngClosedErr()
	default:
		if _, dup := m.regs[id]; dup {
			regErr = newDupRegErr("dialog ID %v", id)
		} else if active, err := dialogcore.ActivateRegistrationWithSnapshots(dlg, m, tkn, &m.snapshots); err != nil {
			regErr = err
		} else if !active {
			regErr = newInvalidRegErr("terminated dialog")
		}
	}
	if regErr == nil {
		m.regs[id] = regEntry{dlg: dlg, tkn: tkn}
	}
	m.mu.Unlock()

	if regErr != nil {
		if rollback != nil {
			rollback()
		}
		dialogcore.ReleaseRegistration(dlg, m, tkn)
		return errors.Wrap(regErr)
	}
	return nil
}

// UnregisterDialog synchronously detaches the current registration of
// the exact dialog and reports whether it detached. It sends nothing
// and never terminates the dialog. An entry held by a different object
// under the same ID — a replacement registered after an earlier detach —
// is left intact, and an explicit call on a re-registered pointer acts
// on its current registration. A registration claimed by a pending
// close or force-finish cannot be detached: the call returns false and
// the route stays until the terminal commit retires it.
func (m *Manager) UnregisterDialog(dlg *Dialog) bool {
	if dlg == nil {
		return false
	}

	id := dlg.ID()

	m.mu.Lock()
	defer m.mu.Unlock()

	entry, ok := m.regs[id]
	if !ok || entry.dlg != dlg {
		return false
	}
	if !dialogcore.ReleaseRegistration(dlg, m, entry.tkn) {
		return false
	}

	delete(m.regs, id)
	return true
}

// LookupDialog returns the dialog currently registered under id. An
// entry whose dialog already committed its terminal result retires here
// instead of being returned.
func (m *Manager) LookupDialog(id ID) (*Dialog, bool) {
	m.mu.Lock()
	entry, ok := m.regs[id]
	if !ok {
		m.mu.Unlock()
		return nil, false
	}

	dlg := entry.dlg
	tkn := entry.tkn
	m.mu.Unlock()

	if _, term := dialogcore.TerminalResult(dlg); term {
		m.retireEntry(id, tkn)
		return nil, false
	}
	return dlg, true
}

// InterceptInboundRequest routes a recognized in-dialog request to its
// registered dialog regardless of the receiving endpoint. The
// transaction layer runs before this interceptor in the endpoint chain,
// so retransmissions and transaction-owned ACKs never reach it. A
// matching 2xx ACK is delivered without transaction or CSeq mutation;
// every other owned request gets a fresh server transaction on the
// receiving endpoint before the dialog processes it. Unmatched,
// untagged, foreign, and CANCEL requests fall through to next, as does a
// request on a closed manager.
func (m *Manager) InterceptInboundRequest(ctx context.Context, next sip.RequestReceiver, req *sip.RequestEnvelope) error {
	msg := req.Message()
	if msg == nil {
		return errors.Wrap(next.RecvRequest(ctx, req))
	}
	if msg.Method.Canonic() == sip.RequestMethodCancel {
		return errors.Wrap(next.RecvRequest(ctx, req))
	}

	id, err := IDFromRequest(msg)
	if err != nil {
		// Untagged or identity-malformed traffic cannot belong to a
		// registered dialog; leave it to the rest of the chain.
		return errors.Wrap(next.RecvRequest(ctx, req))
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return errors.Wrap(next.RecvRequest(ctx, req))
	}
	entry, ok := m.regs[id]
	m.mu.Unlock()
	if !ok {
		return errors.Wrap(next.RecvRequest(ctx, req))
	}

	dlg := entry.dlg
	if _, terminated := dialogcore.TerminalResult(dlg); terminated {
		m.retireEntry(id, entry.tkn)
		return errors.Wrap(next.RecvRequest(ctx, req))
	}

	// A dialog-owned ACK — a tracked re-INVITE exchange ACK or the
	// initial handshake ACK — is observed without transaction or
	// sequence work; everything else falls through.
	if msg.Method.Canonic() == sip.RequestMethodAck {
		if !dialogcore.DispatchDialogAck(dlg, req) {
			return errors.Wrap(next.RecvRequest(ctx, req))
		}
		return nil
	}

	elm, ok := sip.ElementFromContext(ctx)
	if !ok {
		return errors.Wrap(errclass.Classify(
			errors.Error("missing element in inbound request context"),
			ErrClass,
			sip.ErrClassElement,
		))
	}
	tp, ok := elm.LookupTransportForRequest(req)
	if !ok {
		return errors.Wrap(sip.NewNoTransportError("no transport for in-dialog request"))
	}

	// The server transaction belongs to the receiving element; the
	// dialog only borrows it through the context and retains nothing. A
	// bound inbound re-INVITE overrides only the transaction timing.
	var txOpts sip.ServerTransactionOptions
	if msg.Method.Canonic() == sip.RequestMethodInvite {
		txOpts.Timing = dialogcore.ReInviteServerTiming(dlg)
	}
	tx, err := elm.NewServerTransaction(ctx, req, tp, txOpts)
	switch {
	case err == nil:
	case errors.Is(err, sip.ErrTransactionDuplicate):
		// A retransmission slipped past the transaction manager's own
		// match; the owning transaction retransmits its response.
		return nil
	default:
		return errors.Wrap(err)
	}
	return errors.Wrap(dispatchDialogRequest(ctx, dlg, req, tx))
}

func dispatchDialogRequest(ctx context.Context, dlg *Dialog, req *sip.RequestEnvelope, tx sip.ServerTransaction) error {
	recv := func(ctx context.Context) error {
		ctx = sip.ContextWithTransaction(ctx, tx)
		if err := tx.Start(ctx); err != nil {
			return errors.Wrap(err)
		}
		return errors.Wrap(dlg.RecvRequest(ctx, req))
	}
	if req.Method().Canonic() == sip.RequestMethodInvite {
		return errors.Wrap(dialogcore.DispatchInboundReInvite(ctx, tx, recv))
	}
	return errors.Wrap(recv(ctx))
}

// retireEntry removes the route if it still carries the given token. The dialog's
// terminal commit releases the lease before calling this hook, so a
// superseded or already removed entry is left alone.
func (m *Manager) retireEntry(id ID, tkn uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if entry, ok := m.regs[id]; ok && entry.tkn == tkn {
		delete(m.regs, id)
	}
}

// Close seals registration admission and force-finishes every dialog
// still owned by this manager with [TerminationReasonManagerClosed]: it sends
// no SIP and never closes or waits on any endpoint. Entries claimed by an
// admitted close exchange are still finished; entries detached first are
// skipped. The call is idempotent, and managers and endpoints unrelated
// to this one stay usable.
func (m *Manager) Close() error {
	m.closeOnce.Do(func() {
		m.mu.Lock()
		m.closed = true
		entries := make([]regEntry, 0, len(m.regs))
		for _, entry := range m.regs {
			entries = append(entries, entry)
		}
		m.mu.Unlock()

		for _, entry := range entries {
			if !dialogcore.ClaimRegistration(entry.dlg, m, entry.tkn) {
				continue
			}
			dialogcore.Finish(entry.dlg, dialogcore.TerminationReasonManagerClosed, nil, nil)
		}
		m.snapshots.Retire()
	})
	return nil
}

// Shutdown gracefully drains the manager: it seals registration admission, then
// ends every dialog it still owns. Each confirmed dialog goes through the
// dialog's own shared close exchange — [dialogcore.TerminateRegistered] scoped
// to this manager's registration — so it sends its single bounded BYE after its
// acknowledgment gate opens, at the dialog's selected timing. Early dialogs
// finish locally without touching the initial INVITE exchange: no BYE and no
// CANCEL. Entries detached before the drain reaches them are skipped entirely.
// Inbound routes stay usable while the drain runs, so a crossed remote BYE is
// still answered and still wins its terminal commit.
//
// The drain is bounded: ctx bounds the whole drain, and a caller without a
// deadline gets the default Timer L bound — the lifetime of any unopened
// acknowledgment gate. An expired drain — or a racing forced [Manager.Close] —
// finishes the remaining dialogs locally with [dialogcore.Finish] and cancels
// their pending wire work; that forced path sends no SIP, preserves
// already-committed terminal results, and never waits for observers. A caller
// whose own ctx expired during the wait reports the context error; a settled
// drain — even one that had to force-finish its stragglers — reports nil.
// Repeated and concurrent calls share the first drain — they never send again —
// and the call never closes an element.
func (m *Manager) Shutdown(ctx context.Context) error {
	done := ctx.Done()
	m.shutOnce.Do(func() {
		m.mu.Lock()
		m.draining = true
		m.drained = make(chan struct{})
		entries := make([]regEntry, 0, len(m.regs))
		for _, entry := range m.regs {
			entries = append(entries, entry)
		}
		m.mu.Unlock()

		go m.drain(ctx, entries)
	})

	select {
	case <-m.drained:
		// A caller whose own context expired during the wait reports
		// the context error even when the drain's forced finish already
		// settled every dialog.
		select {
		case <-done:
			return errors.Wrap(ctx.Err())
		default:
			return nil
		}
	case <-done:
		return errors.Wrap(ctx.Err())
	}
}

// drain runs the manager's single graceful shutdown: it runs one context-aware
// owner-scoped close per snapshot entry concurrently —
// [dialogcore.TerminateRegistered] finishes confirmed dialogs through the
// shared BYE exchange, ends early dialogs locally, and skips entries this
// manager no longer owns — then waits only for the workers. An expired ctx
// force-finishes the entries still owned before drained closes; the forced
// finish cancels pending wire work and preserves any already-committed terminal
// result.
func (m *Manager) drain(ctx context.Context, entries []regEntry) {
	defer close(m.drained)
	defer m.snapshots.Retire()

	// A caller without a deadline still bounds the drain by the default
	// Timer L budget — the upper bound of any unopened ACK gate.
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, sip.TimingConfig{}.TimeL())
		defer cancel()
	}

	var wg sync.WaitGroup
	for _, entry := range entries {
		wg.Go(func() { dialogcore.TerminateRegistered(ctx, entry.dlg, m, entry.tkn) })
	}
	wg.Wait()
	if ctx.Err() != nil {
		// The budget expired: finish the stragglers locally. Finish
		// also cancels the pending close exchanges and preserves any
		// already-committed terminal result.
		for _, entry := range entries {
			if dialogcore.ClaimRegistration(entry.dlg, m, entry.tkn) {
				dialogcore.Finish(entry.dlg, dialogcore.TerminationReasonManagerClosed, nil, nil)
			}
		}
	}
}
