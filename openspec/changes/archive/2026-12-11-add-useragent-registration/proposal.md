# Proposal

## Why

The user agent can originate and accept calls, but an application must build and maintain SIP registrations itself before a registrar can route calls to the endpoint. Applications need automatic registration at independent registrars and the ability to manage individual bindings without bypassing that automation.

## What Changes

- Add standalone client-side `Registration` objects constructed with an explicit `*sip.Element`. Callers can start one directly with `Registration.Start(ctx)`, without a manager or operation handle. An optional `sip/registration.Manager` tracks existing registrations for lookup and shutdown.
- Start configured registrations through `ua.Start` without waiting for registrar responses. Add `ua.Register` for dynamic startup with a `useragent.RegisterOperation` for the initial exchange. Operation handles are a UserAgent-only request API; both UA startup paths delegate to the same standalone registration code using the UA identity, Contact, and owned network stack.
- Allow applications to subscribe to `Registration` for its current binding state followed by changes, including exchanges that complete before the application can subscribe.
- Start in automatic refresh mode by default using each binding's registrar-confirmed expiry. Support manual-only mode, manual refresh, adding and replacing a Contact, and unregistering a single binding.
- Stop registration work on shutdown without implicitly removing remote bindings. Defer server-side registration, SIP Outbound and its instance and flow identifiers, Service-Route consumption, and persistent registration state.

## Capabilities

### New Capabilities

- `sip-registration`: outbound REGISTER exchanges, managed registration lookup, observable binding state, refresh scheduling, and explicit per-binding removal independent of the UA.

### Modified Capabilities

- `sip-useragent`: adds dynamic and configured registration startup and integrates the owned manager with the existing UA lifecycle.

## Impact

Adds `sip/registration`, extends `sip/useragent`, and exposes `sip.RedirectTargets` for built-in and custom SIP clients. Uses Element's stateful non-INVITE transaction path and the existing client authenticator contract. No new dependencies or changes to inbound method handling are expected.
