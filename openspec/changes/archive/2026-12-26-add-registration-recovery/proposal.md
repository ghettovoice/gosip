# Proposal

## Why

Applications cannot carry confirmed SIP registrations across process or endpoint reconstruction. Rebuilding loses sequence, deadlines, retry state, interval floors, and binding relationships, causing registrar conflicts and service gaps.

## What Changes

- **BREAKING**: Change standalone `Registration.Start(ctx)` to atomically admit asynchronous startup and return only an error. Fresh registrations perform the initial REGISTER in the background; restored registrations arm recovered maintenance. Callers observe outcomes through binding events rather than a startup response.
- Add guarded registration-wide snapshots: stable, detached, versioned JSON state for latest-state recovery, not an event log, with coalesced observer notification.
- Add standalone restore with resume/immediate-refresh policies, runtime options, strict validation, and preserved sequence, binding, deadline, and retry state.
- Add UserAgent restore staged privately before startup, started through a private capability at startup commit, and protected from identity collisions, stale staged startup, or public-start bypass.
- Refine recovery correctness: preserve normalized binding defaults, harden revision/URI validation, release stopped staged handles, schedule restored deadlines explicitly, and measure snapshot/restore costs without new public methods.
- Document exclusions: secrets, authorization headers, persistence, in-flight or SIP Outbound flow recovery, and registrar state.

## Capabilities

### New Capabilities

None.

### Modified Capabilities

- `sip-registration`: Replace synchronous startup cancellation/response semantics; add snapshot capture/latest-only notification, binding-default preservation, validation, restore, dormant state, asynchronous start, and restored maintenance.
- `sip-useragent`: Start managed registrations through a private shared startup path; add pre-start restore admission, staged lifecycle cleanup, collision handling, startup rollback, and handler-independent dynamic outcomes.

## Impact

Affected code covers `sip/registration` startup, state, scheduling, exchanges, manager tracking, events, benchmarks, and JSON types; `sip/useragent` registration startup, staged lifecycle, and endpoint wiring; and a private startup capability in `sip/internal/registercore`. Tests extend synctest wire fixtures plus integration and benchmark coverage. Documentation must describe the startup migration, latest-state recovery API, safety limits, and fencing obligations.
