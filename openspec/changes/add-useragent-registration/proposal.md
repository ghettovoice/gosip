# Proposal

## Why

The user agent can originate and accept calls, but an application must build and maintain SIP registrations itself before a registrar can route calls to the endpoint. Applications need automatic registration at independent registrars and the ability to manage individual bindings without bypassing that automation.

## What Changes

- Add a standalone client-side `sip/registration.Manager` and reusable registration and binding handles.
- Add `ua.Register` with an initial `RegisterOperation` and configured startup for multiple independent registrars. Both paths use the same manager and the UA's configured AOR and Contact.
- Start in automatic refresh mode by default using each binding's registrar-confirmed expiry. Support manual-only mode, manual refresh, adding and replacing a Contact, and unregistering a single binding.
- Stop registration work on shutdown without implicitly removing remote bindings. Defer server-side registration, SIP Outbound and its instance and flow identifiers, Service-Route consumption, and persistent registration state.

## Capabilities

### New Capabilities

- `sip-registration`: outbound REGISTER exchanges, client registration and binding ownership, refresh scheduling, and explicit per-binding removal independent of the UA.

### Modified Capabilities

- `sip-useragent`: adds dynamic and configured registration startup and integrates the owned manager with the existing UA lifecycle.

## Impact

Adds `sip/registration` and extends `sip/useragent`. Uses Element's stateful non-INVITE transaction path and the existing authentication and redirect mechanisms. No new dependencies or changes to inbound method handling are expected.
