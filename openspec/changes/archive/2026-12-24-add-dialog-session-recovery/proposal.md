# Proposal

## Why

Process loss currently discards dialog routing and sequence state even after a call is established. The current observation API cannot restore the same call, while a fresh INVITE would establish a different dialog.

## What Changes

- **BREAKING**: Replace the infallible `Dialog.Snapshot()` detached observation with a fallible, versioned recovery capture.
- Migrate ordinary reads to direct Dialog accessors, including early and in-flight state checks.
- Add validation, restorability classification, and explicit restoration of stable confirmed UAC and UAS dialog legs.
- **BREAKING**: Remove public `Dialog.NewRequest` and `Dialog.NewAck`. Keep `Dialog.DoRequest(ctx, method, opts...)` and move `dialog.RequestOptions.ContentType` into `Headers` alongside other application headers.
- Add `Dialog.SendAck(ctx, opts...) error` for dialog-owned initial INVITE 2xx ACK construction, stateless sending and replay. Only successful transport handoff establishes UAC recovery evidence.
- Add ordered asynchronous snapshot subscriptions at dialog, manager, session, and user-agent boundaries.
- Add atomic pre-start/running user-agent session restoration without implicit signaling or historical lifecycle replay.

## Capabilities

### New Capabilities

None.

### Modified Capabilities

- `sip-dialog`: Detached observation, recovery capture validation and publication, explicit restore, and manager registration behavior change.
- `sip-useragent`: Session recovery capture, restore admission and atomic visibility, lifecycle serialization, and subscription behavior change.

## Impact

- Affected code: `sip/internal/dialogcore`, `sip/dialog`, `sip/useragent`, their callers, tests, and documentation.
- Affected APIs: dialog request options and outbound operations; dialog snapshot observation and subscription APIs; session and user-agent restore APIs.
- Dependencies: no storage dependency is introduced.
- Compatibility: no compatibility with the legacy snapshot/recovery shape is retained.
