# Proposal

## Why

Applications can establish and end a managed INVITE session, but cannot
change its parameters in place for features such as hold and resume.
Handling re-INVITE in the existing session also allows the endpoint to
honor a peer's Contact refresh without rebuilding the dialog.

## What Changes

- Add an explicit session API for outgoing re-INVITE and opt-in handling
  for incoming re-INVITE on an existing confirmed UA session. The request
  carries an application-supplied offer and the 2xx carries its answer;
  gosip transports opaque bodies and does not manage SDP or RTP.
- Serialize new INVITE exchanges per dialog, distinguish crossed INVITEs
  from overlapping inbound INVITEs, and correlate 2xx ACK and replay to
  the specific exchange without affecting initial INVITE lifecycle events.
- Apply validated peer Contact updates to the remote target at the
  successful exchange boundary, preserving dialog identity and route set.
- Keep ordinary rejection and cancellation separate from session
  termination. Define bounded cleanup for BYE, shutdown, and lost ACK.
- Defer offerless re-INVITE, application-selected local Contact changes,
  automatic re-INVITE retries, UPDATE, session timers, and 100rel/PRACK.

## Capabilities

### New Capabilities

None.

### Modified Capabilities

- `sip-dialog`: managed re-INVITE dispatch, exchange-specific ACK routing,
  and synchronized remote target refresh.
- `sip-useragent`: session re-INVITE API, inbound application policy,
  overlap and cancellation behavior, and cleanup.

## Impact

Extends `sip/useragent`, `sip/dialog`, and `sip/internal/dialogcore` using
the existing Element transaction APIs. The ordinary `Request` API stays
unchanged, and standalone managers without a session owner keep their
current unsupported-method behavior. No new dependencies.
