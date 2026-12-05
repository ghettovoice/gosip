# Proposal

## Why

A typical endpoint currently has to assemble an Element, attach a UserAgent component, choose the sending Element on each operation, and coordinate separate lifecycles. Make UserAgent the owner of one SIP endpoint before adding long-lived features such as registrations that need a single startup and shutdown boundary.

## What Changes

- **BREAKING**: UserAgent creates and owns one Element. Remove public mounting of a UA with `Element.UseComponent`, sharing a UA across Elements, and selecting an Element through outbound operation contexts. There is no compatibility mode or second endpoint wrapper.
- Add explicit managed `Start` and keep graceful `Shutdown` and forced `Close`, now covering the owned transport stack. Construct and validate without network I/O.
- Keep Proxy and Redirector standalone components. Allow the endpoint to install configured components ahead of its own inbound handling.
- Match new inbound requests against local destination identity before calling method handlers; provide an application hook for remaining unhandled requests. Keep existing dialog and transaction correlation ahead of that local filter.
- Keep SIP REGISTER, registration management, SIP Outbound, and dialog recovery out of scope. The existing REGISTER proposal will be reconciled separately after this redesign.

## Capabilities

### New Capabilities

None.

### Modified Capabilities

- `sip-useragent`: endpoint ownership and lifecycle, owned-Element operation binding, and inbound dispatch and fallback.

## Impact

Changes `sip/useragent` public configuration and lifecycle, tests, and examples. Preserves standalone `sip.Element`, `sip/dialog.Manager`, Proxy, and Redirector behavior. The endpoint reuses the existing Element managed transport and transaction APIs.
