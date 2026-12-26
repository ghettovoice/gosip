# Design

## Context

See proposal.md for motivation. Registration state spans `Registration`, `Binding`, scheduling, exchanges, manager ownership, and UserAgent startup. `BindingSnapshot` is binding-scoped observation data, not portable whole-registration state. UserAgent dynamic registration already needs an internal final response for `RegisterOperation`, while standalone registration currently exposes a synchronous startup response. Unifying those paths requires one private startup runner and one breaking public startup contract. The design crosses `sip/registration`, `sip/useragent`, and `sip/internal/registercore`.

## Goals / Non-Goals

**Goals:**

- Stable, versioned, detached snapshots for application-owned JSON persistence.
- Strict dormant restore, asynchronous idle admission, preserved sequence/deadline state, and existing serialization/shutdown semantics.
- One shared startup mechanism for fresh, restored, configured, and dynamic registrations without exposing a UserAgent operation for restored history.

**Non-Goals:**

Persistence, fencing/freshness, storage migration, credentials, authorization headers, runtime handles/errors, in-flight exchanges, SIP Outbound flows, registrar state, implicit Contact rewriting, and a new public wait or operation API.

## Approaches

### Registration-owned committed snapshots

`Registration.Snapshot() (Snapshot, error)` atomically captures committed state under `Registration.mu`. Unlike `BindingSnapshot`, it carries registration identity, configured registrar, Call-ID/local tag, last allocated CSeq, interval floors, binding relationships, per-binding registrar/lifetimes/settings/deadlines/retry state, tombstones, revision, and UTC commit time. Capture fails with `ErrSnapshotUnstable` before initial confirmation, during an exchange, or during an unresolved unconfirmed addition.

Every stable commit strictly increases `Revision` per sequence and records `CommittedAt` as UTC wall clock; commit times need not be unique or monotonic, so `Revision` is the ordering key. Failed refresh counts after consuming CSeq. Reads, delivery, validation, and restore never advance revision.

`Registration.BindSnapshotHandler(SnapshotHandler) func()` and `SnapshotHandlerFunc` follow existing handler conventions, but snapshots are latest-state recovery rather than an event log. A subscription first receives any latest stable replay as nonreplaceable state. Later commits occupy at most one replaceable pending slot; a blocked observer therefore receives the blocked value followed by the newest pending value, not every intermediate revision. Delivery remains detached, serial per observer, and outside locks; unbind or `Stop` discards unclaimed work. No delivery options are added. Binding events remain the public startup outcome channel: replay is only current state, while `EventKindConfirmed` or `EventKindExchangeFailed` carries evidence through `evt.Snapshot.Response` or `evt.Snapshot.Error`.

### Asynchronous standalone startup

`func (r *Registration) Start(ctx context.Context) error` checks cancellation under `Registration.mu` immediately before claiming idle state, then returns without waiting for SIP. Only fresh startup claims an initial exchange lease. Cancellation before admission returns the cause without creating a lease or timer and leaves the registration idle and retryable. After admission, caller cancellation is irrelevant; work belongs to the registration lifecycle context until `Stop`.

The current synchronous exchange/commit tail moves into exactly `func (r *Registration) runInitial(ctx context.Context, done chan struct{}) (*sip.ResponseEnvelope, error)`. The initial binding is stable after the claim. Standalone `Start` invokes this runner in a goroutine tied to the registration lifecycle context, with stop cleanup and lease retirement preserved. A fresh registration sends its initial REGISTER, including bounded authentication/redirect/423 retries, even when later refresh is manual. A restored registration uses the same admission gate but only arms maintenance from saved state; it does not synthesize an initial response or startup event.

Duplicate, closed, invalid, and conflicting starts fail before a second lease. `Stop` prevents later work while an active lease is retired when settlement finishes. There is no public wait operation; subscribers that bind before start receive pending replay and then the committed confirmation or failure, while late subscribers receive ordered current state.

### Snapshot defaults, validation, and cost boundaries

Version 1 snapshots add `BindingDefaults BindingOptions`, encoded as normalized snake_case `binding_defaults` through direct JSON tags on the existing binding-option fields. Commit copies the registration's normalized defaults; every `SavedBinding` keeps its own settings. Restore uses the defaults for future `AddBinding` inheritance while constructing the first live binding with that binding's saved options.

Public `New` and `Restore` share a private constructor that validates identity once, initializes registration defaults, and initializes the first binding separately. Validation rejects a SIPS configured registrar paired with a SIP effective registrar or interval floor, rejects `math.MaxUint64` input revision, and never wraps revision during commit. When the sequence is exhausted the registration fails closed with `ErrInvalidSnapshot` rather than publishing revision zero.

External snapshots always receive strict shape, secret, URI, duplicate, time, and sequence validation. Trusted capture may avoid redundant URI reparsing and pairwise duplicate checks only after benchmarks show a benefit; secret checks remain mandatory. Benchmarks measure `Snapshot`, commit, and `Restore` for 1, 10, and 100 bindings. No indexes or manager rewrite are introduced.

### Restore options and dormant reconstruction

`func Restore(snd StatefulRequestSender, snap Snapshot, opts ...RestoreOptions) (*Registration, error)` validates shape/version, SIP/SIPS URIs, unsafe userinfo, duplicates, time ordering, CSeq bounds, tombstones, and policy before visible admission or side effects. It has no separate runtime argument.

```text
type RestoreOptions struct {
    Policy RestorePolicy
    Authenticator sip.ClientAuthenticator
    MaxAuthAttempts int
    RedirectPolicy *RedirectPolicy
    Logger *slog.Logger
}
```

The last whole options value wins and unknown policies fail. Selected runtime fields are normalized, validated, copied, and assembled into the existing internal `Options`; saved binding settings remain snapshot-owned. Secrets and live runtime state are not serialized.

`RestorePolicyResume` is the zero/default and `RestorePolicyRefreshImmediately` queues automatic maintenance immediately. Expiry does not cancel a pending retry, including one extended by Retry-After: resume preserves a future retry even after the grant expires, while immediate policy queues maintenance at startup; an overdue retry is due. Expired automatic bindings without pending retry become unconfirmed due work under either policy. Manual-only bindings never auto-send. Exchanges use the existing lease, next CSeq, fresh branches, and no duplicate timers. Restored scheduling computes each runtime timer deadline explicitly and passes it to the scheduler; it does not temporarily overwrite the saved `refreshAt`. Expiry, retry, and manual-only state remain independent.

### Private UserAgent startup capability

Managed startup uses `sip/internal/registercore` file `start.go` with `type Start func(context.Context) (*sip.ResponseEnvelope, error)` and a `StartReceiver` accepting `SetStart` plus a read-only `RegistrationClosed() bool` lifecycle query. The atomic endpoint seal is no longer exposed through that interface. The UserAgent private sender wrapper in `U/registration.go` embeds `registration.StatefulRequestSender` and implements the receiver; construction installs `startManaged` without cyclic imports. The capability is inaccessible through the public registration handle.

`Registration.Stop` records local closure under the registration lock. After releasing registration and manager locks it calls `RegistrationStopped()` once. The sender hook, installed before publication, deletes that exact staged pointer under a separate mutex without acquiring `UserAgent.mu`. Startup takes and clears the staged map under that mutex, then invokes callbacks after releasing it. `RegistrationClosed()` reads only the endpoint seal; the sender needs no second copy of local stop state.

`func (r *Registration) startManaged(ctx context.Context) (*sip.ResponseEnvelope, error)` preserves the synchronous managed outcome needed by `RegisterOperation`. Dynamic `DoRegister` keeps `go op.run(opCtx, sender.start)`, retaining existing cancellation, response-evidence, and completion logic independently of blocked or unbound user event handlers. Configured workers invoke the private startup after endpoint commit; fresh public `Start` remains controlled by the UA-managed handle.

`func (ua *UserAgent) RestoreRegistration(snap registration.Snapshot, opts ...registration.RestoreOptions) (*registration.Registration, error)` accepts only `Policy` from the selected options and rejects nonzero runtime overrides before admission because the UA supplies runtime. Before startup, restorations are lookup/subscription-visible but dormant; startup commit invokes the same receiver internally, returning a nil response without an operation or network wait while arming the shared restored schedule. After startup, admission/tracking/start is atomic and operationless. Rollback, collision, and shutdown rules remain private to UA lifecycle management.

### Alternatives considered

Extending `BindingSnapshot` cannot version registration sequence. Keeping synchronous standalone startup would either block applications or duplicate the managed path. A second public startup method would duplicate the contract and create a managed-handle bypass. Built-in persistence makes fencing, migration, and deployment identity gosip concerns. Contact rewriting can violate registrar security/routing.

## Risks / Trade-offs

- Breaking callers that wait for startup response → Document migration to ordered binding events and classify response/error evidence there.
- Cancellation race before admission → Check context before claiming; after claim lifecycle ownership is explicit.
- Managed operation starved by blocked user handler → Keep the private response path independent of event delivery.
- Stale reuse → Require external fencing/freshness or fresh registration.
- Revision exhaustion → Reject max input revision and fail closed rather than wrapping.
- Coalesced snapshot delivery → Document that observers see latest recovery state, not every revision.
- Optimization without evidence → Measure 1/10/100 binding costs before changing trusted validation.
- Registrar rejects restored sequence → Ordinary failure; never extend the old grant.

## Migration Plan

Standalone callers replace response-returning `Start` logic with error-only admission plus a pre-start `BindEventHandler`; inspect the first non-replay event's response/error for startup outcome. Applications that need terminal synchronous behavior must sequence their own external waiting, not a new gosip operation. Restore users persist JSON externally, omit colliding configured entries, verify freshness/fencing, pass runtime through `RestoreOptions`, explicitly replace changed Contacts, and treat snapshots as latest recovery state rather than an ordered event log. UserAgent callers pass only restore policy; existing `DoRegister` operation semantics remain managed internally.
