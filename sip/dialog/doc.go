// Package dialog provides RFC 3261 INVITE-created SIP dialog state for
// SIP endpoints.
//
// A [Dialog] records one dialog leg: its role-relative identity, parties,
// sequence baselines, and lifecycle state. Each constructor permanently binds
// the dialog to the [RequestAttemptProducer] its sends will use; the dialog
// never owns or closes it.
//
// Both endpoint roles are supported through role-specific constructors:
// [NewUAC] establishes a caller-side dialog from the sent initial INVITE and a
// dialog-establishing response, and [NewUAS] establishes the callee-side dialog
// from the received INVITE and the endpoint's tagged response. Both require a
// non-nil request attempt producer. A nil or typed-nil producer returns an
// unclassified error.
// [dialogcore.Dialog.Confirm] promotes an early dialog to confirmed once.
//
// Use the [Dialog] accessors to observe a leg at any lifecycle stage, even
// while a request is in flight. Each call reads independently; separate
// calls may observe different commits. [dialogcore.Dialog.Local],
// [dialogcore.Dialog.Remote], [dialogcore.Dialog.RemoteTarget] and
// [dialogcore.Dialog.RouteSet] return detached copies that callers can modify.
//
// [dialogcore.Dialog.Snapshot] returns (*Snapshot, error) for recovery.
// It reports [ErrSnapshotUnstable] before initial acknowledgment or while
// an exchange is unfinished. Terminal snapshots record the termination
// reason without its errors and cannot be restored. The unversioned
// [ConfirmedEvent] snapshot is for observation only.
//
// [RestoreDialog] validates a stable snapshot and returns a detached leg.
// It restores acknowledgment evidence, not ACK messages, transactions or
// past events. Storage, freshness and exclusive ownership are application
// responsibilities. Explicitly call [Manager.RegisterDialog] for each
// restored fork that should receive inbound requests. Registration conflicts
// are local to a manager; separate managers can register distinct restored
// instances with the same [ID].
//
// Standalone callers must finish exchanges they drive outside the dialog
// before saving a recovery snapshot. The dialog cannot track transactions
// started directly through an element.
//
// A zero-value [Manager] registers constructed dialogs by [ID] and, when
// mounted as a component on a SIP endpoint, routes inbound in-dialog requests
// to them: a recognized request reaches its registered dialog regardless of the
// receiving endpoint and is answered on a server transaction created there,
// while unmatched, untagged, foreign, and CANCEL requests fall through to the
// rest of the chain. [Manager.RegisterDialog] accepts only live
// constructed or restored dialogs and rejects a second registration under an existing
// ID; [Manager.UnregisterDialog] detaches only the current registration of the
// exact object without sending anything or terminating it. [Manager.Shutdown]
// seals registration and drains every owned dialog through the shared close
// exchange — confirmed dialogs send their bounded BYE, early ones finish
// locally — while [Manager.Close] is the forced variant that finishes them all
// without SIP. Neither closes any endpoint.
//
// [dialogcore.Dialog.BindSnapshotHandler] starts with the current stable or
// terminal snapshot, if available, then observes new commits in order.
// [Manager.BindSnapshotHandler] observes only future commits while registered.
// Registration, restoration and detach do not publish historical state.
// Each delivery is an independent copy dispatched asynchronously.
//
// Dialog lifecycle is observable through
// [dialogcore.Dialog.BindEventHandler]: one subscription receives typed
// [ConfirmedEvent], [AcknowledgedEvent], or [TerminatedEvent] notifications in
// commit order. Events committed before binding replay once in commit order
// before future events, while the sticky [dialogcore.Dialog.Acknowledged],
// [dialogcore.Dialog.Done], and [dialogcore.Dialog.ReceivedAck] signals remain
// independent of callbacks. Use [EventHandlerFunc] to adapt a function value.
// Observer delivery never holds dialog or manager locks, so a blocked observer
// cannot stall protocol progress.
//
// [dialogcore.Dialog.Terminate] ends a dialog through a bounded close exchange:
// an early or unregistered dialog finishes locally without SIP, while a
// registered confirmed dialog sends one shared BYE after its initial-ACK gate
// opens — released by the matching ACK, by normal Timer L expiry of the bound
// INVITE server transaction, or not at all — and a remote BYE or manager
// force-finish can still win the terminal commit. The call is concurrency-safe
// and idempotent: all callers share exactly one committed [Termination] result,
// and a canceled caller abandons only its own wait. Termination never closes
// the bound request attempt producer.
//
// Dialog support is limited to tagged RFC 3261 establishment; tagless
// RFC 2543 dialogs are out of scope.
//
// Establishing input is validated before any state is committed. A
// malformed message reports [ErrInvalidMessage]. A well-formed exchange
// that cannot create a tagged dialog — a 100 Trying, an untagged
// provisional, or an unsuccessful final response — reports
// [ErrNotEstablishing] and is a normal no-dialog outcome, not an input
// error. A well-formed response belonging to another fork or INVITE
// attempt reports [ErrMismatch].
//
// [dialogcore.Dialog.DoRequest] builds and sends an ordinary request on a
// registered, confirmed dialog. It validates [RequestOptions] before allocating
// a local CSeq and serializes initial dispatch. A send failure does not roll
// back an allocated number.
//
// [dialogcore.Dialog.ValidateRequest] accounts for the remote endpoint's
// sequence numbers on inbound in-dialog requests: a first or greater number
// advances the baseline, an equal retransmission is accepted unchanged, and a
// stale number reports [ErrCSeqOutOfOrder] without mutating state. The caller
// answers a stale request (500 per RFC 3261 Section 12.2.2) and keeps
// transaction-level deduplication separate.
//
// For each standalone UAC fork, keep the original [Dialog] while observing
// initial INVITE responses. Call [dialogcore.Dialog.SendAck] on confirmation
// to prepare and send the stateless ACK. After preparation, omit options to
// retry a failed send or answer each repeated 2xx. The leg retains the original
// routing, INVITE CSeq, credentials and answer even after termination, when
// replay is still possible but first preparation is not. Only the first
// successful local handoff through SendAck establishes acknowledgment for
// capture; it does not prove peer receipt. Managed INVITE operations handle
// replay automatically.
//
// [dialogcore.Dialog.MatchAck] recognizes a confirmed UAS dialog's inbound ACK
// without touching sequence state.
package dialog
