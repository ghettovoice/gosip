# Tasks

## 1. Registration snapshot contract

- [x] 1.1 Using the existing wire fixture before API migration, write failing tests for versioned JSON round trip, detached mutation, grants/tombstones, stability gates, strictly increasing revision ordering and UTC wall-clock commit time that need not be unique or monotonic, malformed input, and unsafe URIs; verify failure with `task test:unit PACKAGE=sip/registration COUNT=1`.
- [x] 1.2 Implement `Snapshot`, JSON encoding, atomic `Registration.Snapshot`, validation types, and `ErrSnapshotUnstable`; verify those tests pass.
- [x] 1.3 Write failing observer tests for latest-then-commit replay, subscription race, detached lock-free delivery, and unbind; implement `SnapshotHandler`/`SnapshotHandlerFunc` and verify package tests pass.

## 2. Asynchronous startup, restore, and migration

- [x] 2.1 Write failing synctest in-memory wire tests for the breaking startup contract and recovery: fresh asynchronous initial REGISTER and retries, pre-start event subscription, ordinary rejection/unmatched 2xx/transport failure evidence, canceled-before-admission retryability, post-admission cancellation, duplicate Start, Stop lease retirement, dormant restore, both policies, expired automatic bindings, manual silence, serialized next-CSeq/fresh-branch exchanges, no duplicate timers, and failed refresh semantics.
- [x] 2.2 Implement error-only `Start`, shared `runInitial`, private managed startup capability, restore validation/construction/options, dormant restored scheduling, and migration of registration and UserAgent call sites/tests in the same green change; verify `task test:unit PACKAGE=sip/registration COUNT=1` and `task test:unit PACKAGE=sip/useragent COUNT=1`.
- [x] 2.3 Add race tests for two concurrent `Start` calls, capture during exchange leases, start versus stop/tracking, and observer delivery; verify with `task test:unit PACKAGE=sip/registration COUNT=1 RACE=true`.

## 3. UserAgent restore integration

- [x] 3.1 Write failing UserAgent tests for AOR mismatch, rejected runtime overrides, pre-start visibility without traffic, public-start bypass, startup commit/rollback, collisions, `DoRegister` race, running operationless restore, startup/closed rejection, blocked event subscriber independence, wait/cancel response evidence, and shutdown; use synctest wire plus `_Integration` tests where sockets are required.
- [x] 3.2 Implement the shared `internal/registercore` start receiver, UserAgent sender wiring, restore admission/staging, startup commit/rollback, configured-worker migration, and collision synchronization; verify `task test:unit PACKAGE=sip/useragent COUNT=1`, `task test:integration PACKAGE=sip/useragent COUNT=1`, and registration unit tests.

## 4. Documentation and repository verification

- [x] 4.1 Document the breaking `Start` migration to events, restore APIs/options, exclusions, fencing, Contact reachability, policies, and UserAgent lifecycle in package/API/user docs; verify examples compile or match public signatures.
- [x] 4.2 Run `task test:unit`, `task test:integration`, `task lint`, and `task vuln`; verify all pass with zero new findings.

## 5. Recovery correctness and lifecycle refinement

- [x] 5.1 Write failing snapshot tests for normalized `binding_defaults`, default inheritance after original removal, shared constructor separation, SIPS downgrade rejection, and uint64 revision exhaustion; implement snapshot/restore/validation changes and verify `task test:unit PACKAGE=sip/registration COUNT=1`.
- [x] 5.2 Write failing UserAgent staged-lifecycle tests for actual-stop notification, synchronous stopped-entry release, same-key reuse, pre-canceled startup, and Start/Stop races; implement the private read-only closed lifecycle and verify registration/UserAgent unit tests.
- [x] 5.3 Write failing latest-only snapshot observer tests for nonreplaceable replay, replaceable pending coalescing, blocked revisions 10 through 13, serial unlocked delivery, and unbind/stop discard; implement and verify registration unit tests.
- [x] 5.4 Write failing scheduling tests proving explicit runtime deadlines do not rewrite saved `refreshAt` and preserve expiry, retry, and manual behavior; implement the scheduler signature refactor and verify restore/schedule tests.
- [x] 5.5 Add before/after benchmarks for Snapshot, commit, and Restore with 1, 10, and 100 bindings; retain strict external validation and apply measured trusted-capture optimization only if beneficial while preserving secret checks.
- [x] 5.6 Add an uncontended test-only context/`TryLock` proof that pre-admission `Err` evaluation occurs under `Registration.mu`; run existing cancellation race and concurrency tests.
- [x] 5.7 Update documentation for latest-state recovery and lifecycle corrections; verify `task test:unit`, `task test:integration`, `task --force lint`, `task --force vuln`, `openspec validate add-registration-recovery --strict`, and `git diff --check`.
