# Spec Delta

## MODIFIED Requirements

### Requirement: A standalone registration starts its first exchange directly

`Registration.Start(ctx)` SHALL atomically admit one idle fresh or restored registration and return after admission without waiting for SIP. Fresh admission SHALL asynchronously run the initial REGISTER, including bounded protocol retries, even when later refresh is manual. Restored admission SHALL arm saved maintenance without synthetic initial history. Subsequent maintenance SHALL use the registration lifecycle context until `Stop`.

#### Scenario: Already canceled startup leaves idle state retryable

- **WHEN** `Start` is called with an already canceled context
- **THEN** it returns the context cause before admission, sends nothing, creates no timer or exchange lease, and leaves the registration idle so a later live-context `Start` can succeed

#### Scenario: Cancellation after admission does not cancel the exchange

- **WHEN** a live context is canceled immediately after successful admission but before the first response
- **THEN** the admitted initial REGISTER remains in flight without SIP CANCEL, and timing probes before and after cancellation show no duplicate exchange or premature maintenance timer

#### Scenario: Startup completes while refresh stays active

- **WHEN** an admitted fresh initial exchange confirms and the caller later cancels the startup context
- **THEN** the registration remains visible and automatic refresh remains enabled

#### Scenario: Cancellation wins before startup confirms

- **WHEN** cancellation becomes visible while `Start` is waiting to claim the idle registration, before admission commits
- **THEN** `Start` returns the cancellation cause without claiming the registration or starting network work

#### Scenario: Startup is called more than once

- **WHEN** another `Start` is called during or after the first admission
- **THEN** it fails as a conflict without sending another initial REGISTER or replacing the exchange lease

#### Scenario: A pre-start subscriber observes the initial outcome

- **WHEN** a handler is bound before `Start` and the initial exchange commits an ordinary 403, an unmatched 2xx, or a transport failure
- **THEN** pending `EventKindReplay` is not completion, and the following event is `EventKindExchangeFailed` with evidence in `evt.Snapshot.Response` or `evt.Snapshot.Error`, including nil error for ordinary rejection and `ErrUnconfirmed` for unmatched success

#### Scenario: Confirmation and late replay remain ordered

- **WHEN** the initial exchange confirms before another application subscribes
- **THEN** the earlier subscriber receives `EventKindConfirmed` in commit order and the late subscriber receives ordered replay of the committed state without a synthetic startup event

#### Scenario: Stop retires an active startup lease

- **WHEN** `Stop` occurs while the admitted initial exchange is active
- **THEN** no new maintenance starts, no removal REGISTER is sent, and a tracked registration is retired when the existing exchange lease settles

## ADDED Requirements

### Requirement: Registration snapshots preserve recovery state

A registration SHALL expose a detached registration-wide snapshot with stable versioned JSON encoding. It SHALL preserve the AOR, configured registrar, Call-ID, local tag, last allocated CSeq, 423 interval floors, normalized registration binding defaults, per-binding settings, retry state, and absolute UTC confirmation, expiry, next-refresh, and retry times.

#### Scenario: JSON round trip

- **WHEN** a stable multi-binding registration with interval floors and retry state is snapshotted and JSON-encoded
- **THEN** decoding preserves recovery state and mutation does not affect the registration

### Requirement: Snapshots model binding outcomes

Each snapshot SHALL record each owned Contact, effective registrar, requested/granted lifetime, manual setting, confirmation/expiry, and last stable grant including expired grants. Confirmed removals SHALL NOT revive; final removal SHALL remain a non-restorable tombstone.

#### Scenario: Expired and removed bindings

- **WHEN** one binding expired after confirmation and another was confirmed removed before capture
- **THEN** the snapshot retains the expired grant and the removal as a tombstone

### Requirement: Snapshots preserve registration binding defaults

Version 1 snapshots SHALL carry normalized registration binding defaults as `binding_defaults` with snake_case JSON fields on the existing binding-option type. Restore SHALL use those defaults for later `AddBinding` inheritance while preserving each saved binding's own options.

#### Scenario: Binding defaults JSON is normalized

- **WHEN** a v1 snapshot is encoded and decoded
- **THEN** `binding_defaults` uses normalized snake_case lifetime, fraction, and manual fields and decoding preserves them

#### Scenario: Defaults survive removal of the original binding

- **WHEN** the original automatic 600-second binding is removed, a manual 120-second binding remains, and the snapshot is restored and started
- **THEN** the manual binding remains manual with its 120-second setting, while a later `AddBinding` without options inherits automatic 600-second defaults

### Requirement: Snapshot capture is stable and ordered

Capture SHALL be atomic under the registration lock and fail with `ErrSnapshotUnstable` before initial confirmation, during any exchange, or during an unresolved unconfirmed addition. Each stable commit, including failed refresh consuming CSeq, SHALL strictly increase `Revision` per sequence and record `CommittedAt` as UTC wall clock; `CommittedAt` need not be unique or monotonic, so `Revision` SHALL be the ordering key. Reads/restores SHALL NOT advance revision.

#### Scenario: Exchange capture and failed refresh

- **WHEN** capture is attempted during an exchange, or a refresh consumes CSeq then fails
- **THEN** capture returns `ErrSnapshotUnstable`; the failure later advances revision/CSeq without extending expiry

### Requirement: Snapshot observers receive latest stable state

Snapshot recovery SHALL represent latest stable state, not an event log. A snapshot observer SHALL receive a nonreplaceable latest stable replay at subscription when one exists, then at most one replaceable pending commit. Delivery SHALL be detached and serial per observer outside registration locks; unbinding or `Stop` SHALL discard unclaimed work. No delivery options SHALL be added.

#### Scenario: Blocked observer receives latest pending state

- **WHEN** revision 10 is blocked in delivery and revisions 11, 12, and 13 commit before it returns
- **THEN** the observer receives revision 10 followed by revision 13, not the replaced intermediate values

#### Scenario: Unbind discards pending state

- **WHEN** unbind or `Stop` occurs before a pending value is claimed
- **THEN** that value is never delivered

### Requirement: Snapshots exclude secrets and runtime state

Snapshots SHALL NOT contain passwords, authentication/authorization headers, runtime errors or handles, transactions, timers, connections, or senders. Restore validation SHALL reject password-bearing or otherwise unsafe URI userinfo.

#### Scenario: Unsafe URI rejected

- **WHEN** snapshot input contains password-bearing Contact or identity userinfo
- **THEN** restore rejects it before state changes or traffic

### Requirement: Restore validates before admission

Restore SHALL validate shape, version, revision bounds, SIP/SIPS URIs, scheme consistency, duplicates, time ordering, CSeq bounds, tombstones, policy, normalized binding defaults, and runtime option fields before visible state or side effects. Unknown policies SHALL be rejected and the last whole options value SHALL win.

#### Scenario: Malformed input has no effects

- **WHEN** input has an unsupported version, duplicate Contact, impossible time, out-of-range CSeq, or invalid runtime option
- **THEN** restore returns an inspectable error with no traffic or existing-state change

#### Scenario: SIPS downgrade rejected

- **WHEN** the configured registrar is SIPS but an effective registrar or interval floor is SIP
- **THEN** restore rejects the snapshot as unsafe before state changes or traffic

#### Scenario: Maximum revision rejected

- **WHEN** input revision is the maximum uint64 value
- **THEN** restore rejects it with `ErrInvalidSnapshot` and no side effects

### Requirement: Snapshot revision exhaustion fails closed

Snapshot commit SHALL never wrap revision. When no further revision can be allocated, capture SHALL fail closed with `ErrInvalidSnapshot` rather than publishing revision zero.

#### Scenario: Exhausted revision does not wrap

- **WHEN** a stable commit is attempted after revision exhaustion
- **THEN** revision does not wrap, no replacement recovery state is published, and capture reports `ErrInvalidSnapshot`

### Requirement: Snapshot validation respects trust boundaries

External restore input SHALL receive full strict validation. Trusted committed state SHALL retain secret and safety checks but MAY avoid redundant URI reparsing and pairwise duplicate checks only when benchmarks demonstrate a benefit. Benchmarks SHALL measure snapshot capture, commit, and restore for 1, 10, and 100 bindings without adding indexes or rewriting the manager.

#### Scenario: Optimization does not weaken external validation

- **WHEN** malformed external input with unsafe userinfo is restored after trusted-capture optimization
- **THEN** strict external validation still rejects it before side effects

### Requirement: Restored registrations are dormant before start

A restored standalone registration SHALL send nothing while dormant, permit inspection/subscription, and optionally be tracked by one manager. Its first `Start` SHALL use the same one-shot admission gate as a fresh registration but SHALL arm maintenance rather than send an initial REGISTER.

#### Scenario: Restored start does not synthesize history

- **WHEN** a tracked restored registration is started
- **THEN** admission succeeds once, no initial REGISTER or synthetic completion event is sent, and existing restored state remains visible

### Requirement: Restored start follows the selected policy

Starting a restored registration SHALL asynchronously schedule maintenance from absolute deadlines. `RestorePolicyResume` SHALL wait until saved deadlines or run due work; expiry SHALL NOT cancel a future retry deadline. `RestorePolicyRefreshImmediately` SHALL queue automatic bindings immediately, including when a future retry remains.

#### Scenario: Default resume preserves a future refresh

- **WHEN** an automatic binding starts without an explicit policy 20 seconds before its saved refresh deadline
- **THEN** the zero-value `RestorePolicyResume` sends nothing for those 20 seconds and queues one refresh at the deadline

#### Scenario: Immediate refresh overrides a future deadline

- **WHEN** the same binding starts with `RestorePolicyRefreshImmediately` 20 seconds before its saved refresh deadline
- **THEN** it queues one refresh immediately and the superseded deadline cannot trigger a second exchange

#### Scenario: Overdue resume

- **WHEN** start uses `RestorePolicyResume` after a saved automatic deadline passed
- **THEN** one maintenance exchange is queued without a synthetic response

### Requirement: Restored scheduling preserves saved deadline state

Restored scheduling SHALL compute runtime timer deadlines from saved refresh and retry state without rewriting the saved `refreshAt`. Expiry timers, retry deadlines, and manual-only behavior SHALL remain independent.

#### Scenario: Resume preserves retry and manual deadlines

- **WHEN** one automatic binding has a future retry deadline and one manual binding has a future expiry, and start uses `RestorePolicyResume`
- **THEN** automatic retry runs at the later of the start instant or retry deadline, the manual binding sends nothing, and both expiry obligations remain scheduled

### Requirement: Restored exchanges preserve sequence semantics

Restored exchanges SHALL use the existing exchange lease, saved Call-ID, next CSeq, and fresh branch. Starting SHALL create no duplicate timers, and failed refresh SHALL NOT extend a prior grant.

#### Scenario: Immediate multi-binding refresh

- **WHEN** `RestorePolicyRefreshImmediately` starts two due automatic bindings
- **THEN** REGISTERs serialize with increasing CSeq and fresh branches

### Requirement: Expiry respects maintenance mode

Expiry SHALL make a grant inactive without canceling pending retry state. Both policies SHALL re-register expired automatic bindings as unconfirmed due work when no future retry remains or the retry is overdue. `RestorePolicyResume` SHALL preserve a future retry, including one extended by Retry-After, while `RestorePolicyRefreshImmediately` SHALL queue one immediate exchange instead. Manual-only bindings SHALL never auto-send refresh/recovery, while expiry remains observable.

#### Scenario: Expired grant with future retry resumes at retry deadline

- **WHEN** an automatic grant expires while its Retry-After-informed retry remains in the future and start uses `RestorePolicyResume` before that deadline
- **THEN** the binding is inactive, no earlier REGISTER is sent, and one retry runs at the saved retry deadline

#### Scenario: Expired grant with future retry refreshes immediately

- **WHEN** the same saved state starts with `RestorePolicyRefreshImmediately`
- **THEN** one REGISTER runs at startup and the superseded retry deadline cannot trigger a duplicate exchange

#### Scenario: Manual-only expiry

- **WHEN** a restored manual-only binding reaches its saved expiration
- **THEN** expiry is observable and no automatic REGISTER is sent

### Requirement: Restore requires external freshness and reachable Contacts

Restore SHALL NOT rewrite Contacts implicitly or provide persistence. Applications SHALL assert saved Contacts remain reachable and provide external fencing/freshness because stale snapshots cannot guarantee CSeq freshness; otherwise they SHALL create a new registration.

#### Scenario: Changed Contact address

- **WHEN** an application restores after its reachable Contact changed
- **THEN** no silent substitution occurs; explicit replacement or fresh start is required

### Requirement: Startup cancellation is decided atomically with admission

`Start` SHALL evaluate pre-admission context cancellation inside the registration admission critical section before claiming idle state.

#### Scenario: Context check is inside the admission critical section

- **WHEN** a test-only context measures lock ownership during an uncontended start admission
- **THEN** its `Err` evaluation is observed under the registration lock and cancellation either rejects before claim or cannot affect admitted work

### Requirement: Recovery excludes unsupported scopes

Recovery SHALL NOT persist snapshots, recover in-flight exchanges or SIP Outbound flows, or restore registrar-side state. Documentation SHALL present these as exclusions, not partial recovery.

#### Scenario: Restart with only snapshot JSON

- **WHEN** an application restarts without live transaction or flow state
- **THEN** restore admits only committed state and claims no in-flight/flow recovery
