# Design

## Context

`UserAgent` owns a `dialog.Manager` but borrows Elements. It is inert at construction, may be attached to multiple Elements, and selects an outbound Element from the caller's context. MESSAGE and OPTIONS expose finite operation handles, with authentication and redirect retries over `Element.SendRequestStateful`. REGISTER needs a similar initial operation but also a longer-lived owner for the sequence, confirmed binding state, and refresh work. A client registration is not a dialog or a server-side registrar.

## Goals / Non-Goals

**Goals:** independent registration at multiple registrars, configured and dynamic startup through the same path, automatic server-aware refresh by default, explicit per-binding control, and a standalone manager that does not require a UA.

**Non-goals:** inbound REGISTER, wildcard removal, binding queries, shutdown deregistration, external-manager injection into a UA, persistent registration state, Service-Route consumption, and RFC 5626 Outbound including `+sip.instance`, `reg-id`, and flow recovery.

## Decisions

### One manager implementation, two composition paths

Use `sip/registration.Manager`, which depends on `sip` but not on `sip/useragent`. The manager owns admission, live registrations, their workers, and shutdown. Standalone callers supply AOR, Contact, registrar, policy, and an Element via `sip.ContextWithElement`. Each UA owns a private instance and supplies its existing identity, Contact, and authentication and redirect settings. It does not maintain a second registration registry. Reuse stateful send, authentication, and redirect logic through an internal seam as needed; keep the existing public UA policy types and existing operation behavior intact.

The competing approaches were a public one-shot REGISTER plus an optional manager, and a manager coupled to the UA. The first lets application calls bypass managed state; the second does not give standalone users a reusable owner. Use a shared manager with a finite initial operation on top instead.

### Startup and ownership

`ua.Register(ctx, registrar, opts ...RegisterOptions)` returns `*RegisterOperation`. The manager exposes the same operation contract, so the UA can expose the shared type without wrapping lifecycle state. `Options.Registrations` holds registrar addresses and the same per-registrar policy. `ua.StartRegistrations(ctx)` explicitly starts the configured entries through the context's Element and returns the admitted operations. Synchronous admission failures are reported alongside any already admitted handles; one registrar's SIP response never gates startup at another. Neither `New` nor component attachment sends REGISTER or starts timers.

Validate and copy URI and policy inputs before admission. AOR is the registered identity; the initial Contact must be explicitly configured (no fallback to AOR). For self-registration, From and To name the AOR and the Request-URI names the SIP/SIPS registrar without userinfo. No dialog, ACK, or CANCEL is created.

Keep one live registration per AOR and configured registrar within a manager; a duplicate start reports a conflict rather than starting a second sequence. A registration borrows the chosen Element and serializes all its binding actions. Keep one Call-ID and a single increasing CSeq in the base mode; allocate sequence numbers for each new REGISTER, including policy retries, with a fresh branch. A request retransmission is not a new REGISTER. Canceling an exchange locally does not let a replacement REGISTER bypass the prior transaction's final response or timeout.

`Wait`, `Done`, and `Cancel` apply to the initial exchange, including its immediate protocol retries. `Wait` exposes the final SIP response when available and reports a classified execution or confirmation error when applicable. It does not wait for background recovery. Canceling the initial operation before its outcome is committed abandons startup and disarms its automatic work, not a registration already committed. A waiter's context cancels only its wait. `Registration()` is available after admission even before confirmation or after a temporary startup failure. Once startup settles without cancellation, later work has its own bounded exchange contexts and is not tied to the caller's startup deadline.

### Bindings and scheduling

A `Binding` is a stable handle, not keyed externally by a mutable Contact URI. It exposes the last confirmed state (Contact, expiry, and whether it is still active), and the latest exchange outcome so automatic failures are observable. Add contacts through the `Registration`; apply `Refresh`, Contact replacement, or `Unregister` to the selected handle. Replace with one REGISTER carrying the old Contact at zero expiry and the new Contact at a positive expiry; publish the change on confirmed success, not on send or on rejection. Explicit unregister sends only the selected Contact at zero. Do not copy foreign Contacts returned by the registrar into the owned bindings or extend their lifetimes. Do not report confirmed removal after a rejected or indeterminate exchange.

Per-registrar defaults apply to its initial and newly added bindings: configurable requested `TTL` (zero selects ten minutes), `RefreshFraction` (zero selects one half, otherwise strictly between zero and one), and `ManualRefresh` (default false). A newly added binding may override these defaults independently. A successful positive REGISTER confirms a binding only if it has a matching Contact and a usable positive expiry: use that Contact's `expires`, falling back to the response `Expires` when the parameter is absent. Match according to SIP URI comparison rules, not string formatting. Never substitute the requested TTL for missing confirmation data. Schedule automatic refresh from the confirmed lifetime; a manually triggered success replaces the old schedule. Manual-only mode sends no refresh or recovery retries in the background.

Honor a valid `423` with a higher `Min-Expires` using one immediate retry per exchange; remember the accepted request floor separately from the granted expiry. Bound authentication and opt-in redirects using the existing policies, and never forward credentials across redirect targets. Keep a successful redirect destination for subsequent maintenance; prefer the network address returned by the successful registration when available, as recommended by RFC 3261 section 10.2.4. Basic registration does not promise transport-flow affinity. Temporary transport, timeout, and retryable SIP failures use capped-delay backoff and respect applicable `Retry-After`. Permanent rejections do not spin; report them for application action. Failed refresh does not extend the previous confirmation; after its deadline the binding is expired even if recovery is pending.

### Shutdown and future Outbound

`Registration.Stop` and manager shutdown stop local maintenance; neither sends a removal REGISTER. Manager `Shutdown(ctx)` rejects new work, cancels and drains owned work within the caller's budget; `Close` is the non-draining seal. Neither closes the borrowed Element. UA shutdown propagates to its owned manager only. Gate timer callbacks, queued work, and in-flight completions against terminal state so a stale reply cannot resume maintenance. A sent registration might still exist at the registrar until expiry; only explicit unregister confirms remote removal.

Do not make one Element, one Call-ID, or one local Contact a public identity guarantee. Outbound can later introduce multiple sequenced flows within a registration, a stable UA instance identifier, and per-flow reg-id without changing the operation/registration/binding split. This change neither emits the Outbound parameters nor advertises `outbound`.

## Risks / Trade-offs

- [A success lists all AOR bindings] Confirm only the affected owned Contact(s); a shorter server lifetime takes precedence over the request.
- [Timer and app commands contend] Serialize exchanges, invalidate superseded scheduled work, and verify cancellation and shutdown boundaries under an in-memory transport and deterministic time.
- [A lost response leaves remote state uncertain] Keep the last confirmed snapshot and expose the exchange outcome; never present a rejected or unconfirmed change as committed.
- [A public package can accidentally depend on UA internals] Share only the exchange/retry mechanisms necessary to maintain equivalent policy behavior. Keep registration state and timers outside that seam.
