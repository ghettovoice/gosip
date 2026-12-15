# Proposal

## Why

A dialog needs to produce outbound request attempts, not manage an endpoint's
transports or search its transaction registry. Keep routing and sequence state
in the dialog while leaving managed re-INVITE execution with the user agent.

## What Changes

- Make both `NewUAC` and `NewUAS` accept one `RequestAttemptProducer` interface
  instead of a concrete element. Remove concrete element references from dialog GoDoc.
- Reject a nil or typed-nil producer with an unclassified error: it signals a
  caller wiring mistake, not a SIP protocol error.
- Let a standalone consumer supply its exact initial INVITE server transaction
  when registering a UAS dialog. Preserve ACK handling and observe normal Timer L
  expiry only when the transaction supplies that evidence.
- Keep the managed re-INVITE single-transaction first-send policy and pre-Start
  observation in the user agent. Preserve CSeq ordering and inbound transaction
  ownership. Add no public methods to `sip.Element` or `sip.RequestAttempt`.
- **BREAKING**: Constructor and registration function types change, including
  explicitly typed function values or interfaces expecting the old signatures.
  `ErrMissingElement` is removed without an alias. Standalone UAS callers
  relying on automatic initial INVITE lookup must now provide the transaction at
  registration; merely passing an element at construction will not bind it.

## Capabilities

### New Capabilities

### Modified Capabilities

- `sip-dialog`: Use a shared outbound attempt producer for both roles and make
  initial INVITE transaction observation explicit at UAS registration.

## Impact

The change affects `sip/dialog` constructors, manager registration and GoDoc,
shared `sip/internal/dialogcore` dispatch, and private `sip/useragent` wiring.
Manager component mounting and the SIP wire behavior of managed sessions stay
unchanged.
