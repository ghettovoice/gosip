# Proposal

## Why

The UserAgent handles standalone operations, and the passive dialog core can model an INVITE exchange, but applications still have to assemble call establishment, fork handling, and teardown themselves. Phase 3 adds that call flow while keeping dialog dispatch reusable by endpoints that do not install a UserAgent.

## What Changes

- Add a standalone-capable `dialog.Manager` for manager-scoped dialog ownership and routing by dialog ID across the Elements that use the same manager. Each UA creates and owns its own manager. Let `Dialog` own in-dialog protocol actions, including the shared BYE close path, and emit read-only lifecycle events. Registered dialogs can send ordinary in-dialog requests through their bound Element without a UA. Construct each Dialog with its required outbound Element; `RegisterDialog` only admits the already bound object.
- Add outgoing and incoming initial INVITE handling, including early dialogs, bounded auth and redirect retries, cancellation, end-to-end ACK, and UAS 2xx retransmission.
- Support basic early media on a tagged 183 with a provisional answer to an offer in INVITE. Applications can exchange media before any public Session exists, including exchanges that end with CANCEL and never confirm. Reliable provisionals (100rel/PRACK) are a follow-up, not part of phase 3.
- Expose each usable confirmed outgoing fork from one INVITE as a separate session tied to exactly one dialog. The application decides which sessions to keep or close. Canceling the INVITE operation leaves already published sessions alone and cleans up newly confirmed late forks without publishing them.
- Add bidirectional BYE, session termination subscriptions with replay for late subscribers, and an offer/answer SPI for opaque bodies. On the UAS side, make the session routable before sending 2xx and return it without waiting for ACK.
- **BREAKING:** Require an Element in `NewUAC`/`NewUAS` and replace the old dialog termination API directly with `Dialog.Terminate(ctx context.Context, cause error) error`. `Session.Terminate` delegates to the same exchange; no public terminal-result getter or compatibility method is introduced.
- Leave re-INVITE, UPDATE, registration, SIP extensions, and media outside this change.

## Capabilities

### New Capabilities

None.

### Modified Capabilities

- `sip-dialog`: Add managed registration, transaction-first ingress, lifecycle observations, and graceful or forced close without taking ownership of transports or transactions.
- `sip-useragent`: Add an initial INVITE and session lifecycle, including multi-session operation results, BYE, and shutdown behavior.

## Impact

The change adds APIs in `sip/dialog` and `sip/useragent` and composes them with the existing `sip.Element` and transaction interfaces. Existing standalone MESSAGE/OPTIONS behavior and non-UA component composition remain supported. No new external dependency is expected. No manager replacement API is introduced in phase 3.
