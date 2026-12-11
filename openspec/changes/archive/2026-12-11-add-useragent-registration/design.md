# Design

## Context

`UserAgent` constructs and owns one private Element and dialog manager. `New` does no network work; `Start` starts the owned network stack. MESSAGE and OPTIONS expose finite operation handles, with authentication and redirect retries over `Element.SendRequestStateful`. REGISTER also needs a longer-lived owner for the sequence, binding state, and refresh work. A client registration is not a dialog or a server-side registrar.

## Goals / Non-Goals

**Goals:** independent registration at multiple registrars, configured and dynamic startup through the same path, automatic server-aware refresh by default, registration lookup and binding observation, explicit per-binding control, and a standalone manager that does not require a UA.

Keep the common application path short, and make explicit dependencies and optional controls easy to discover. Expose small SIP primitives when custom endpoints can use them independently of the built-in UA. Prefer direct composition over wrappers; keep application policy out of those primitives.

**Non-goals:** inbound REGISTER, wildcard removal, remote binding queries, shutdown deregistration, external-manager injection into a UA, persistent registration state, Service-Route consumption, and RFC 5626 Outbound including `+sip.instance`, `reg-id`, and flow recovery.

## Decisions

### An independent registration and an optional manager

`registration.New(elm *sip.Element, opts ...Options) (*Registration, error)` takes the sending Element explicitly. The last whole options value wins; zero options selects the zero value, which still must satisfy validation of required fields. Options supply AOR, Contact, registrar, and policy. The constructor validates inputs, copies configuration, and creates the initial binding without sending requests or arming timers. A registration borrows its Element, owns its exchange sequence and binding workers, and can be started and stopped without a manager. A context cannot replace the constructor's Element.

Like `dialog.Manager`, `registration.Manager` accepts objects that already exist. `TrackRegistration(reg *Registration) error` attaches a not-yet-started registration for duplicate detection, lookup, and coordinated shutdown. It neither constructs nor starts the registration. An object may be tracked by only one manager; keeping tracking before startup lets the manager reject a duplicate key before it can send. Neither registration nor manager closes the borrowed Element. No manager factory is needed.

### Startup and ownership

`Registration.Start(ctx) (*sip.ResponseEnvelope, error)` runs the first exchange, including its immediate protocol retries. `Start` claims that exchange once: a concurrent or subsequent call cannot send a second initial REGISTER. Ordinary SIP rejection is a final response; execution and confirmation failures return an error with the final response when available. The registration and its binding state, rather than a request handle, are the standalone observation API.

The UA uses its private Element and manager for both startup paths. UA `New` validates, constructs, and tracks configured registrations inertly. `ua.Start(ctx)` schedules them only after the owned network stack is ready and endpoint startup commits. It does not wait for registrar replies or expose operation handles. Failed or canceled endpoint startup sends no REGISTER and exposes no registrations. Configured exchanges and maintenance use the endpoint lifecycle, not the `ua.Start` context after startup commits.

Dynamic `ua.Register(ctx, registrar, opts ...RegisterOptions)` constructs and tracks a registration and returns a UA-owned `*RegisterOperation` that runs `Registration.Start` asynchronously. Operation handles remain in `sip/useragent` only. Both paths supply the UA identity, Contact, and policies. Keep existing UA policy types and other operations unchanged.

REGISTER uses the Element's stateful send and calls `sip.ClientAuthenticator` directly. Expose redirect candidate selection as `sip.RedirectTargets(hdrs Headers, requireSIPS bool) []*URI`. It takes headers so that applications can use it with a plain response or a response envelope, without a UA or transport. It returns cleaned SIP/SIPS Contact URIs in preference order, without deciding which response statuses to follow or which targets to trust. UA, registration, and custom callers own loop detection (`URI.Equal`), traversal, retry budgets, and credential handling. Do not introduce a separate redirect package, auth adapter, or generic retry loop.

AOR is the registered identity; the initial Contact must be explicitly configured (no fallback to AOR). For self-registration, From and To name the AOR and the Request-URI names the SIP/SIPS registrar without userinfo. No dialog, ACK, or CANCEL is created.

Keep one tracked registration per AOR and configured registrar within a manager, with an inspectable conflict on duplicate tracking. A registration uses the Element selected at construction and serializes binding actions behind its first exchange. Binding controls cannot send before `Start` claims that exchange. Keep one Call-ID and a single increasing CSeq in the base mode; allocate sequence numbers for each new REGISTER, including policy retries, with a fresh branch. A request retransmission is not a new REGISTER. Canceling an exchange locally does not let a replacement REGISTER bypass the prior transaction's final response or timeout.

Cancellation of `Registration.Start` before its outcome commits stops that registration locally, disarms automatic work, and sends no SIP CANCEL. `Start` reports `registration.ErrStartupCanceled` and preserves the caller's context error. A tracked registration disappears from lookup immediately; if a REGISTER was already sent, retransmission writes are bounded by Timer F rather than the caller's deadline, and the manager reserves its key until the transaction settles. A timeout of the exchange itself while the caller's startup context is still live is an exchange failure, not abandonment. Once startup settles without cancellation, later work has its own bounded contexts and is not tied to the caller's startup deadline.

The UA's `RegisterOperation` exposes `Wait`, `Done`, `Cancel`, and `Registration()`. `Wait` is repeatable and observes only the committed initial result, not background recovery; a waiter's context cancels only its wait. `Cancel` cancels the startup context, never calls `Registration.Stop`, and cannot replace a result already committed by the registration even if the UA has not published it yet. `Registration()` returns the managed handle from admission, before confirmation or after an initial exchange failure.

### Registration lookup and events

`ua.LookupRegistration(registrar *sip.URI) (*registration.Registration, bool)` delegates to `Manager.LookupRegistration(aor, registrar *sip.URI) (*Registration, bool)` with the UA's AOR. Lookup uses the same AOR and configured registrar URI identity as tracking, not a resolved address or redirect target. It does not send or create anything. A tracked handle is visible before the first exchange starts or confirms; configured handles become visible through the UA only after endpoint startup commits. An initial failure, even a permanent rejection, remains observable until the registration is stopped. Canceling startup before confirmation commits or stopping the registration retires it from lookup.

`Registration.BindEventHandler` follows the typed handler and unbind conventions used for dialog and session subscriptions. Each subscription first receives a snapshot of each current owned binding, including a pending initial binding or its last outcome if it already settled. It then receives binding changes in commit order: confirmation (including successful refresh or replacement), exchange failure, expiry, and confirmed explicit removal. Events identify the stable binding and carry a detached state snapshot and the exchange outcome when relevant. Binding expiry is observable even in manual-only mode; observing expiry does not send a REGISTER.

Take the replay snapshot and establish the subscription at the same state boundary, so a concurrent commit appears either in replay or as a later event, not both. Invoke handlers outside state locks, without making exchange progress wait on application code. Unbind discards queued events and prevents new events from being claimed for delivery. A callback whose event was already claimed may start or finish after unbind returns. A failed refresh can be reported while the previous confirmation is still valid; only its confirmed deadline or removal ends that validity.

### Bindings and scheduling

A `Binding` is a stable handle, not keyed externally by a mutable Contact URI. It exposes the last confirmed state (Contact, expiry, and whether it is still active), and the latest exchange outcome so automatic failures are observable. Add contacts through the `Registration`; apply `Refresh`, Contact replacement, or `Unregister` to the selected handle. Replace with one REGISTER carrying the old Contact at zero expiry and the new Contact at a positive expiry; publish the change on confirmed success, not on send or on rejection. Explicit unregister sends only the selected Contact at zero. Do not copy foreign Contacts returned by the registrar into the owned bindings or extend their lifetimes. Do not report confirmed removal after a rejected or indeterminate exchange.

Per-registrar defaults apply to its initial and newly added bindings: configurable requested `TTL` (zero selects ten minutes), `RefreshFraction` (zero selects one half, otherwise strictly between zero and one), and `ManualRefresh` (default false). A newly added binding may override these defaults independently. A successful positive REGISTER confirms a binding only if it has a matching Contact and a usable positive expiry: use that Contact's `expires`, falling back to the response `Expires` when the parameter is absent. Match according to SIP URI comparison rules, not string formatting. Never substitute the requested TTL for missing confirmation data. Schedule automatic refresh from the confirmed lifetime; a manually triggered success replaces the old schedule. Manual-only mode sends no refresh or recovery retries in the background.

Honor a valid `423` with a higher `Min-Expires` using one immediate retry per exchange; remember the accepted request floor separately from the granted expiry. Bound authentication and opt-in redirects using the existing policies, and never forward credentials across redirect targets. Once a positive request was confirmed or may have been applied, keep using that registrar URI for the binding. Subsequent changes do not follow redirects, even if DNS later selects a different address for the same URI. Requests with a zero-expiry Contact never follow redirects: absence at another registrar does not prove removal where the Contact may exist.

Prefer the last confirmed network address as recommended by RFC 3261 section 10.2.4. Discard the hint after a retryable failure or after the caller abandons an attempt that used it without a final response, so the next exchange can resolve the same registrar URI again. Basic registration does not promise transport-flow affinity. Temporary transport, timeout, and retryable SIP failures use capped-delay backoff and respect applicable `Retry-After`. A lost connection is retryable; a closed transport or Element is not. Permanent rejections do not spin; report them for application action. Failed refresh does not extend the previous confirmation; after its deadline the binding is expired even if recovery is pending.

### Shutdown and future Outbound

`Registration.Stop` and manager shutdown stop local maintenance; neither sends a removal REGISTER. Manager `Shutdown(ctx)` rejects new work, cancels and drains owned work within the caller's budget; `Close` is the non-draining seal. Neither closes the borrowed Element. UA shutdown seals its private manager with endpoint admission and drains it within the existing shutdown budget before tearing down the owned Element. Forced UA close seals its manager without draining before closing that Element. Neither path affects independent managers or endpoints. Gate timer callbacks, queued work, and in-flight completions against terminal state so a stale reply cannot resume maintenance. A sent registration might still exist at the registrar until expiry; only explicit unregister confirms remote removal.

Do not make one Element, one Call-ID, or one local Contact a public identity guarantee. Outbound can later introduce multiple sequenced flows within a registration, a stable UA instance identifier, and per-flow reg-id without changing the operation/registration/binding split. This change neither emits the Outbound parameters nor advertises `outbound`.

## Risks / Trade-offs

- [A success lists all AOR bindings] Confirm only the affected owned Contact(s); a shorter server lifetime takes precedence over the request.
- [Timer and app commands contend] Serialize exchanges, invalidate superseded scheduled work, and verify cancellation and shutdown boundaries under an in-memory transport and deterministic time.
- [A lost response leaves remote state uncertain] Keep the last confirmed snapshot and expose the exchange outcome; never present a rejected or unconfirmed change as committed.
- [Shared code can blur request lifetimes] Keep REGISTER sequencing and retries in registration. The shared redirect helper does not send requests, track exchange lifetimes, or handle credentials.
- [A late subscriber can miss startup] Establish replay and subscription together; verify replay and live delivery under concurrent commits.
