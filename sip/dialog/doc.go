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
// A zero-value [Manager] registers constructed dialogs by [ID] and, when
// mounted as a component on a SIP endpoint, routes inbound in-dialog requests
// to them: a recognized request reaches its registered dialog regardless of the
// receiving endpoint and is answered on a server transaction created there,
// while unmatched, untagged, foreign, and CANCEL requests fall through to the
// rest of the chain. [Manager.RegisterDialog] accepts only live
// constructor-built dialogs and rejects a second registration under an existing
// ID; [Manager.UnregisterDialog] detaches only the current registration of the
// exact object without sending anything or terminating it. [Manager.Shutdown]
// seals registration and drains every owned dialog through the shared close
// exchange — confirmed dialogs send their bounded BYE, early ones finish
// locally — while [Manager.Close] is the forced variant that finishes them all
// without SIP. Neither closes any endpoint.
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
// [dialogcore.Dialog.NewRequest] builds owned ordinary in-dialog request
// envelopes with fresh endpoint headers and no inherited transport, address,
// forwarding, or resolution state. Each successful build consumes a local CSeq
// number that is not rolled back when the caller drops the envelope, so callers
// serialize dispatch to keep wire order. Route-set resolution through the
// bound request attempt producer happens only at send time.
//
// [dialogcore.Dialog.ValidateRequest] accounts for the remote endpoint's
// sequence numbers on inbound in-dialog requests: a first or greater number
// advances the baseline, an equal retransmission is accepted unchanged, and a
// stale number reports [ErrCSeqOutOfOrder] without mutating state. The caller
// answers a stale request (500 per RFC 3261 Section 12.2.2) and keeps
// transaction-level deduplication separate.
//
// [dialogcore.Dialog.NewAck] builds the stateless ACK for a confirming 2xx on a
// UAC dialog, reusing the INVITE's CSeq number and credentials; the caller
// sends it through the endpoint's stateless request send and retains it per
// fork/attempt until response observation ends, never logging the copied
// credential values.
// [dialogcore.Dialog.MatchAck] recognizes a confirmed UAS dialog's inbound ACK
// without touching sequence state.
package dialog
