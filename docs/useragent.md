# SIP User Agent

The `github.com/ghettovoice/gosip/sip/useragent` package provides
`UserAgent`, a self-contained SIP endpoint built on one private
`sip.Element`. It adds the endpoint roles: outgoing request operations
(the UAC side) and incoming request handling (the UAS side). The core
`sip` package does not depend on `sip/useragent`.

This covers the endpoint core: MESSAGE, OPTIONS, and INVITE operations,
inbound handling for the same methods, authentication retry, bounded
redirect following, managed registration client bindings, managed dialogs
and sessions behind an opaque offer/answer SPI, offered re-INVITE updates
on established sessions, explicit [session recovery](#session-snapshots),
and a graceful drain that closes live sessions
through BYE. UPDATE, offerless re-INVITE, session timers, and 100rel/PRACK
remain out of scope for the current API. See
[the design roadmap](useragent-design.md#8-phases) for planned work.

## Role boundary

A user agent is an *endpoint*: it starts request exchanges of its own
and answers requests addressed to it. It never forwards — routing,
branching, and record-routing belong to `sip/proxy`, and answering with
redirection belongs to `sip/redirector`.

```text
outgoing: DoMessage/DoOptions/DoInvite -> operation -> send -> auth retry / redirect -> outcome
incoming: inbound request -> dialog/exchange routing -> local identity match -> handler or fallback
```

- **Operations are per-request exchanges; INVITE additionally grows
  sessions.** A MESSAGE or OPTIONS operation resolves with the first
  final response (after any authentication retries and redirect hops)
  and persists no dialog state. An INVITE operation tracks every fork
  and publishes a `Session` for each usable confirmed branch — see
  [INVITE and sessions](#invite-and-sessions).
- **Routing stays inside the owned endpoint's inbound chain.** Dialogs
  and owned exchanges have priority; a claimed local request dispatches to
  a handler through a per-request server transaction; an unhandled request
  is offered to the synchronous fallback before passing downstream.
- **Cancellation follows the method.** A canceled non-INVITE operation
  ends the exchange with a canceled outcome — it never becomes a wire
  CANCEL, because there is none to send for these methods. Canceling an
  INVITE operation commits the canceled outcome and lets the element's
  CANCEL path end each still-pending INVITE transaction once; sessions
  already published stay owned by the application.

## Constructing and starting a UserAgent

A user agent is a public endpoint. It owns a private `sip.Element`; the
application configures identity, listeners, transports, optional components,
and handlers, then starts the endpoint:

```go
ua, err := useragent.New(aor, useragent.Options{
    Listeners: []useragent.ListenerConfig{{Protocol: "UDP", Address: "127.0.0.1:0"}},
    OnMessage: onMessage,
})
if err != nil {
    // Invalid configuration; no endpoint or network runtime exists.
    return err
}
defer ua.Close()
if err := ua.Start(ctx); err != nil {
    return err
}
```

This uses the default UDP transport and derives Contact after binding.

`useragent.New` takes the local address of record as its first argument.
The URI is required and must be a valid SIP URI; the constructor copies
it, so later caller mutation does not affect the running user agent.
`useragent.New` accepts optional variadic `useragent.Options` values:
omitted, the zero options apply; when several values are supplied the
last whole value wins — fields are not merged. The constructor validates
and copies scalar configuration, detached URIs, and redirect policy.
Construction performs no network I/O and binds no listener. On success the
user agent takes ownership of the configured transport and component inputs;
on validation failure the caller retains them. After a successful `New`, do
not close those inputs directly: use the user agent lifecycle, even if `Start`
is never called.

`useragent.Options` configures the endpoint.

| Field | Meaning |
| --- | --- |
| `Contact` | Explicit URI carried in the Contact header of outgoing OPTIONS and INVITE requests; a MESSAGE request never carries Contact. An explicit value always wins. If nil, successful `Start` derives a Contact for a non-SIPS address of record from one unsecured listener or a UDP/TCP pair on the same concrete IP and port. See [endpoint lifecycle](#endpoint-lifecycle-and-composition) for the exact rules. Without an effective Contact, INVITE falls back to the address of record and OPTIONS omits Contact. |
| `Authenticator` | `sip.ClientAuthenticator` answering 401/407 challenges. Nil disables authentication retry: a challenge response is the final outcome. |
| `RedirectPolicy` | `*useragent.RedirectPolicy` bounding automatic 3xx following. Nil disables redirect following: a redirect response is the final outcome. |
| `MaxAuthAttempts` | Bound on authentication retries per operation. Zero selects the default of 3; negative is invalid. |
| `DisableOptionsAutoAnswer` | Turns off the automatic 200 capabilities answer to inbound OPTIONS requests no handler claims. |
| `OnMessage` | `useragent.RequestHandler` for inbound MESSAGE requests. Nil means MESSAGE is not claimed and the unhandled-request fallback runs. |
| `OnOptions` | `useragent.RequestHandler` for inbound OPTIONS, overriding the auto-answer. Nil falls back to the auto-answer unless it is disabled. |
| `OnInvite` | `useragent.InviteHandler` for inbound initial INVITE requests. Nil means INVITE is not claimed, is not advertised, and uses the fallback when standalone. |
| `OnReInvite` | Handler for offered re-INVITE requests on established sessions, independent of `OnInvite`. Nil answers a matching re-INVITE with 405. |
| `InviteServerTiming` | `sip.TimingConfig` for the inbound INVITE and re-INVITE server transactions and matched CANCEL requests, including the 2xx retransmission schedule and ACK timeout. The zero value uses the standard SIP defaults. |
| `Negotiator` | `useragent.OfferAnswerNegotiator` consulted by the initial INVITE exchange over opaque `useragent.Body` values. Nil disables negotiation: an explicit body passes through unchanged and the stack never synthesizes offer or answer content. |
| `Logger` | Logger configures user-agent diagnostics and exchange client transactions. Nil uses [log.Default]. |
| `Listeners` | Network listeners that `Start` binds. If empty, `Start` opens no listener. Incoming requests on an existing outbound connection can still be handled. |
| `Transports` | Transports owned by the endpoint. Empty selects one built-in transport per configured UDP or TCP listener protocol, or a single UDP transport when outbound-only; a nonempty list is used exactly as configured and must cover every listener protocol. TLS and WebSocket protocols always require an explicit transport. |
| `Components` | Optional Element components attached before the user agent's private inbound adapter. |
| `OnRuntimeError` | Observer for asynchronous endpoint runtime failures after startup. It must not synchronously call `Close` or `Shutdown`. |
| `MatchLocalRequest` | Optional extension of the built-in local Request-URI identity match, evaluated on a detached clone. It is a routing alias hook, not authorization. |
| `OnUnhandledRequest` | Synchronous fallback for a request the endpoint did not route. It may answer once or pass the request downstream. |
| `Registrations` | Managed registrar bindings started after successful endpoint startup. Every entry requires a registrar Request-URI and uses the endpoint AOR, effective Contact, authenticator, authentication bound, and redirect policy. |

`useragent.Options` embeds `sip.ElementOptions`, so the owned Element's
construction options travel with the endpoint options. A nil
`ElementOptions.Logger` falls back to `Options.Logger`; `Options.Logger`
also configures user-agent diagnostics and exchange client transactions. Base capabilities
are detached during construction, so later mutation of the caller's slices
does not change the owned Element:

```go
methods := []sip.RequestMethod{sip.RequestMethodRegister}
opts := useragent.Options{
    ElementOptions: sip.ElementOptions{
        InstanceID: sip.NextElementID(),
        Capabilities: sip.ElementCapabilities{
            Methods: methods,
        },
    },
    Contact: contact,
}
ua, err := useragent.New(aor, opts)
```

`useragent.RedirectPolicy` bounds redirect following by an operation.
Every limit is explicit: a chain never exceeds the configured depth,
total sends, or shared deadline.

| Field | Meaning |
| --- | --- |
| `MaxDepth` | Bound on followed redirect hops. Zero selects the default of 5; negative is invalid. |
| `MaxAttempts` | Bound on total logical sends — the initial request, every authentication retry, and every redirect hop. Zero selects the default of 10; negative is invalid. Element DNS failover inside one send never counts. |
| `Timeout` | Single shared deadline bounding the whole chain, created once at operation entry and never refreshed between hops. Zero selects the default of 32 s; negative is invalid. |
| `AllowTarget` | Decides whether a candidate target may be followed. Required: `New` rejects a policy without it. It runs before any send to the candidate and before any credential computation for it, and receives detached clones. |

## Endpoint lifecycle and composition

`Start` is one-shot. A context already canceled before startup admission
fails without consuming the start, so the caller may retry with a live
context. This cancellation stops staged registrations; restore them again
before retrying. Once startup is admitted, any construction, bind, or runtime start
failure seals the endpoint and rolls back the resources it owns. Startup
tracks transports, attaches configured components in list order, binds each
configured listener, and starts the private Element. Element-managed listener
serves and dormant transaction starts remain parked behind startup admission:
they activate only after the successful startup commit, and a failed or
canceled startup closes the Element without serving a managed listener.
Canceling the caller's context while startup is still in progress fails
startup and rolls back the partially transferred resources. When startup
completes successfully, Start cancels only the startup admission scope as
bookkeeping; because the Element runtime is detached, that cancellation does
not stop a live listener.

With no `Listeners`, the endpoint can send requests and receive responses
without opening a listening socket. This is not an inbound request filter:
requests arriving on a connection opened for an outbound operation still go
through normal dialog and Request-URI routing.

After `Start`, `ListenAddrs(protocol)` reports the bound local addresses,
including the assigned port for a listener configured with `:0`. Startup uses
those bound addresses to resolve the effective Contact before admitting an
initial REGISTER. It never rewrites an explicit `Contact`; automatic
derivation is limited to a non-SIPS address of record: either exactly one
configured listener on an unsecured transport with exactly one concrete
unicast bound IP and port, carrying the transport parameter when the
listener is not UDP, or exactly one UDP and one TCP listener bound to the
same concrete unicast IP and port, sharing one URI without a transport
parameter. Startup never forces a shared port on listeners configured with
`:0`; a pair bound to distinct ports or addresses yields no derived Contact.
Wildcard, multicast, and scoped addresses yield no
derived Contact, and the stack does not guess NAT, external routability, or a
certificate identity: a secured transport or a SIPS address of record
requires an explicit Contact.

Configured components run before the user agent's private adapter in the
inbound chain. This is the composition point for optional roles: a standalone
`sip/proxy` or `sip/redirector` keeps its normal semantics, but its route
`MatchRequest` predicate must be scoped to requests that role owns. A broad
proxy route can claim even a request addressed to the local endpoint before
the user agent sees it. Matching order is composition order, not a security
boundary.

A custom transport or optional role is supplied explicitly. In this sketch a
proxy is configured inside the endpoint and its matcher is deliberately
scoped to transit traffic:

```go
tp, err := transport.NewConnLessTransport(sip.UDPMetadata(), transport.TransportOptions{
    PublicAddr: sip.MakeHostAddr("203.0.113.10"),
})
if err != nil {
    return err
}
prx, err := proxy.New([]proxy.Route{{
    Name:         "transit",
    MatchRequest: matchTransitOnly,
}})
if err != nil {
    return err
}

opts := useragent.Options{Contact: contact}
opts.Transports = []sip.Transport{tp}
opts.Listeners = []useragent.ListenerConfig{{Protocol: "UDP", Address: "203.0.113.10:5060"}}
opts.Components = []sip.ElementComponent{prx}
ua, err := useragent.New(aor, opts)
if err != nil {
    return err
}
if err := ua.Start(ctx); err != nil {
    return err
}
```

The proxy itself remains the standalone proxy implementation documented in
[proxy.md](proxy.md): route evaluation, forwarding, recovery, and observation
are unchanged. Supplying it in `Options.Components` only fixes endpoint
composition order and ownership.

An application-defined endpoint that owns its own lifecycle can embed
`sip.StandaloneEndpoint`. This prevents a foreign `Element.UseComponent`
from mounting or managing it. `useragent.Options.Components` also rejects
marked endpoints.

`Start` errors are synchronous startup failures. Errors after the endpoint
has started — transport serving failures, asynchronous transaction errors,
and managed runtime failures — are reported through `OnRuntimeError`. Treat
that hook as observation. If the application decides to close the endpoint,
do so after returning from the callback or from another goroutine: `Close`
and `Shutdown` must not be invoked synchronously from any callback they may
drain.

`ua.Shutdown(ctx)` is the graceful endpoint lifecycle. It seals new UA work,
cancels admitted operations and responders, asks confirmed sessions to close
through BYE, drains operation and handler workers within the caller's budget
(or the default SIP Timer L budget for a context without a deadline), then
shuts down the private Element, its components, and its transports. Final
resource cleanup can continue beyond the caller's context budget. A repeated
or concurrent call returns the first call's cached result.

`ua.Close()` is the forced endpoint lifecycle. It finishes local UA state
without starting a new graceful UA BYE, closes the owned dialog manager, and
closes the private Element and all owned resources. Element transaction
cleanup may still make its documented best-effort protocol cancellation.
Close does not wait for the graceful drain. Both operations are idempotent.
Both methods stop registration maintenance locally. Neither removes bindings
at the registrar; call `Binding.Unregister` before shutdown when remote
removal is required.

Operations use ordinary contexts. There is no public element registration or
unbind for a user agent and no caller-supplied `sip.ContextWithElement` hop:
the endpoint that sends and receives is the one the user agent owns.

## Managed registration

A configured registration uses the endpoint's effective, reachable Contact:
an explicit `Contact` when configured, otherwise the concrete
unsecured listener address derived during `Start` when eligible. If neither exists,
construction or startup rejects the registration configuration. The stack
binds no extra listener and does not infer a NAT or externally routable
address; when the derived local binding is not the address the registrar can
use, configure `Contact` explicitly. Configured registrations share the user
agent's authenticator, authentication-attempt bound, and redirect policy.
This example assumes the registrar can reach the loopback listener:

```go
ua, err := useragent.New(aor, useragent.Options{
    Listeners: []useragent.ListenerConfig{{Protocol: "UDP", Address: "127.0.0.1:0"}},
    Registrations: []useragent.RegistrationConfig{{
        Registrar: registrar,
    }},
})
if err != nil {
    return err
}
defer ua.Close()
if err := ua.Start(ctx); err != nil {
    return err
}

reg, ok := ua.LookupRegistration(registrar)
if !ok {
    return errMissingRegistration
}
unbind := reg.BindEventHandler(registration.EventHandlerFunc(
    func(event registration.Event) {
        // Inspect event.Snapshot; it is detached and safe to retain.
    },
))
defer unbind()
```

Endpoint `Start` admits configured registrations but does not wait for a
registrar answer, so startup success is not registration readiness. Lookup
can return a pending or failed `registration.Registration`. Readiness comes
from the binding snapshot and events: a new subscription first replays every
current binding, then reports confirmed, failed, expired, and removed
outcomes. The application does not need to retain the initial REGISTER
response to reconstruct state later.

Never call `Registration.Start` on a managed handle, even before endpoint
startup. `ua.LookupRegistration(registrar)` uses the endpoint AOR and
original registrar URI, not a redirect target. Before startup it finds
only staged restores; while running it also finds configured and dynamic
registrations. After sealing it reports a miss.

A dynamic registration can be added to a started user agent when that
registrar has no live registration. It requires the endpoint's effective,
reachable Contact — either `useragent.Options.Contact` or the derived
listener Contact established by successful `Start`:

```go
op, err := ua.DoRegister(ctx, registrar, useragent.RegisterOptions{
    ManualRefresh: true,
})
if err != nil {
    return err
}
res, err := op.Wait(waitCtx)
if err != nil {
    return err
}
if res == nil || !res.Status().IsSuccessful() {
    return errRegistrationRejected
}
reg := op.Registration()
```

`RegisterOperation` belongs only to this dynamic initial exchange. A nil
error means the exchange reached a final outcome; an ordinary non-2xx final
response is still a rejection outcome with response evidence, not success. A
malformed or otherwise unconfirmed 2xx reports `registration.ErrUnconfirmed`
with that response evidence. A `Wait` context deadline fails only that
waiter. Canceling the `DoRegister` context or calling `op.Cancel()` can
cancel the initial exchange before its outcome commits. Neither sends SIP
CANCEL or unregisters a Contact. Cancellation cannot undo a committed
outcome or stop confirmed maintenance.

The returned `registration.Registration` exposes stable binding handles.
Use `Registration.AddBinding` for another Contact, `Binding.Refresh` for an
explicit refresh, `Replace` for a different Contact, and `Unregister` for
confirmed zero-expiry removal. Omitting the options to `AddBinding` inherits
the registration's binding settings; an explicit `BindingOptions{}` uses the
package defaults (10 minutes, refresh at half the confirmed lifetime, and
automatic refresh and recovery enabled). Once a registrar may hold the
Contact, subsequent changes stay at that registrar. Replacement and removal
never follow redirects: another registrar cannot confirm that the old
Contact was removed. Automatic mode refreshes at half the granted lifetime
by default: a 120 second grant schedules refresh near 60 seconds. A refresh
failure does not extend the existing expiry. Retryable failures use bounded
recovery while the old expiry continues to run; a permanent rejection does
not spin forever. `ManualRefresh` disables automatic refresh and recovery,
so the application must call `Refresh` itself.

`Registration.Stop`, user-agent `Shutdown`, and user-agent `Close` stop
maintenance locally. None sends a zero-expiry deregistration. Call
`Binding.Unregister` before shutdown when remote removal is required.
SIP Outbound instance-id/reg-id flow registration and Service-Route
processing remain deferred extension work.

### Migrating standalone startup

**Breaking change:** replace `res, err := reg.Start(ctx)` with an admission
check. `Start` now returns only `error`, never a SIP response. Cancellation
before admission leaves the registration idle and retryable. After admission
the caller's context no longer controls the exchange or maintenance.

For a fresh registration, subscribe **before** starting. Ignore the pending
replay and capture the first confirmation or failure. If the application
needs to wait, use its own synchronization, for example:

```go
first := make(chan registration.Event, 1)
var once sync.Once
unbind := reg.BindEventHandler(registration.EventHandlerFunc(func(evt registration.Event) {
    switch evt.Kind {
    case registration.EventKindConfirmed, registration.EventKindExchangeFailed:
        once.Do(func() { first <- evt })
    }
}))
defer unbind()
if err := reg.Start(ctx); err != nil {
    return err
}
select {
case evt := <-first:
    res, err := evt.Snapshot.Response, evt.Snapshot.Error
    switch {
    case err != nil:
        return err // Includes an unconfirmed 2xx; res may still be available.
    case res == nil || !res.Status().IsSuccessful():
        return errRegistrationRejected
    }
case <-waitCtx.Done():
    return waitCtx.Err() // Stops only this wait.
}
```

An ordinary rejection has a final response but no local error. Keep the
registration alive for maintenance and call `reg.Stop()` when done.
`registration.New(elm, aor, contact, registrar, ...)` borrows the Element
and never closes it. Defaults are ten minutes requested lifetime, refresh
at half the grant, three authentication retries, and five redirect hops,
ten sends and 32 seconds for an opt-in redirect policy.

### Saving and restoring registrations

Save the whole `registration.Snapshot` from `reg.Snapshot()` as JSON, not
a `BindingSnapshot`. All Contacts share a Call-ID, local tag and CSeq. Its
`binding_defaults` field preserves the registration's current default
binding settings independently of the first binding, so a restored manual or
automatic first Contact does not become the default for later additions.
Alternatively, `reg.BindSnapshotHandler` asynchronously replays the last
safe commit, if any, then delivers subsequent latest commits. Delivery is
latest-only, not a complete FIFO: a slow subscriber can skip intermediate
revisions while a newer commit replaces unclaimed pending state. Snapshots
are recovery state, not an event log. The application owns durable storage.
Keep the newest delivered or captured `Revision` for each sequence and keep
credentials out of storage.

`registration.ErrSnapshotUnstable` means no stable capture is available:
wait for initial confirmation and for exchanges to settle. Even after a
failed `AddBinding` exchange, an unresolved addition blocks capture for
the entire sequence until that binding is confirmed or removed. A confirmed
removal retires the handle. The sequence retains one removal record per
distinct retired Contact; re-adding it creates a new handle. Save an
all-removed revision to supersede older state, but do not restore it.

Before restoring, ensure **exclusive ownership** and verify freshness.
A crash after CSeq allocation can leave even the newest stored revision
stale. If freshness is uncertain, start a new sequence instead. Saved
state is not proof of registrar state. Recovery neither replays historical
exchanges nor restores live flows. Restore strictly validates saved state:
it rejects malformed or unsafe URIs, a SIPS registration downgraded to a SIP
effective registrar or interval floor, inconsistent schedules, duplicate
Contacts, and the reserved maximum revision. Capture fails closed with
`registration.ErrInvalidSnapshot` rather than wrapping the revision space.
Saved Contacts must remain reachable: a new listener address does not rewrite
them. Use `Binding.Replace` for an explicit change on a running registration.

For standalone recovery, [restore, optionally track, then start](../sip/registration/example_test.go).
Supply runtime settings such as the authenticator through `registration.RestoreOptions`.
`registration.Restore` creates a dormant handle; `Start` resumes maintenance
without replaying the initial REGISTER. There may be no immediate event.

For managed recovery, call this before `ua.Start` or while running, not
during startup or shutdown:

```go
reg, err := ua.RestoreRegistration(snap, registration.RestoreOptions{
    Policy: registration.RestorePolicyRefreshImmediately,
})
if err != nil {
    return err
}
```

Only `Policy` may be set. The UA supplies authentication, redirect and
logging settings. The saved AOR must match the endpoint; a configured
`Options.Registrations` entry or a live registration for that registrar
conflicts. A staged handle allows inspection and subscriptions but cannot
send until startup succeeds. Stopping it removes the staged entry
synchronously and permits restoring the same registrar again. Failed or
canceled startup stops it without traffic. A running UA starts maintenance
without waiting for a response.

Both paths evaluate each binding at startup:

- The default `RestorePolicyResume` keeps absolute refresh or retry
  deadlines and retry backoff. Expiry does not cancel a future retry,
  including one extended by Retry-After: an inactive expired binding still
  waits for that retry. Overdue work runs immediately. Downtime never
  extends a grant.
- `RestorePolicyRefreshImmediately` queues every automatic binding now,
  even when a future retry remains. Under either policy, expired grants are
  inactive; expired automatic bindings must register again and get a new
  confirmation.
- Manual-only bindings still expire and report expiration. Neither policy
  sends for them; call `Binding.Refresh` explicitly.

## Operations

```go
op, err := ua.DoMessage(ctx, target, useragent.MessageOperationOptions{Body: []byte("ping")})
res, err := op.Wait(waitCtx)
```

`ua.DoMessage`, `ua.DoOptions`, and `ua.DoInvite` start an exchange toward
`target` and return a handle — `*MessageOperation`, `*OptionsOperation`,
or `*InviteOperation`. The first two embed the operation whose `Wait`,
`Cancel`, and `Done` are described below; the INVITE handle grows
sessions and is described under
[INVITE and sessions](#invite-and-sessions). Options is parameterless
beyond the shared `OperationOptions`; `MessageOperationOptions` adds `Body`
(copied before the operation starts and sent verbatim) and
`ContentType` (validated as a MIME media type, `text/plain` by default).
The target scheme is not restricted: non-SIP URIs are left to the
element's URI converter for routing.

The synchronous gate runs before any worker starts: a done context
reports `ErrCanceled`; a zero-value or sealed user agent reports
`ErrClosed`; an endpoint whose startup has not completed reports
`ErrNotStarted`; and a nil, typed-nil, or invalid target — or a malformed
content type — reports `ErrInvalidRequest`.

- `Wait(waitCtx)` blocks until the operation publishes its terminal
  outcome or `waitCtx` is done, whichever comes first. A waiter's
  deadline fails only that waiter — it never cancels the operation —
  and a publication simultaneous with the waiter error still wins.
  Repeated and concurrent `Wait` calls resolve the same outcome through
  independent response clones.
- `Cancel` requests the operation to stop; it is idempotent and never
  blocks. Cancellation observed before the outcome commits produces the
  canceled outcome; a cancel arriving after publication changes nothing.
- `Done` closes when the terminal outcome is published — for every
  outcome, including cancellation — so it can drive a `select`.

`OperationOptions` binds callbacks at operation creation, so there is no
subscribe-after-start race.

| Field | Meaning |
| --- | --- |
| `Timing` | `sip.TimingConfig` for the exchange's transactions. |
| `OnProgress` | Reports provisional responses. |
| `OnComplete` | Reports the terminal outcome. |

- `OnProgress` receives only `101`–`199` responses — a bare `100 Trying`
  is never delivered — each as a deep clone, and it is suppressed once
  the operation context is done. The callback runs inside the send path:
  do not call `Wait` on the same operation (the outcome cannot publish
  while the callback blocks the send), and do not synchronously call
  `Close` or `Shutdown` from a callback they may drain. `Cancel` is the
  operation-local escape; endpoint lifecycle belongs outside the callback
  or in a separate goroutine.
- `OnComplete` fires exactly once for every terminal outcome — success,
  failure, or cancellation — after the outcome is published, so the
  callback may safely call `Wait` or observe `Done`.

## Outcomes and errors

An ordinary final response — success *or failure* — resolves the
operation with that response and a nil error: a 404 produced by the peer
is an outcome, not a Go error. `Wait` resolves an error for send-path
failures (a transport error, or the 503 that ends the element's
candidate confirmation), authentication-limit and redirect failures,
cancellation, and shutdown. A canceled operation reports an
`ErrCanceled` error that also matches `context.Canceled` or
`context.DeadlineExceeded` according to its cause. An INVITE operation's
`Wait` additionally resolves `ErrInviteDeclined` for a non-2xx final
response and `ErrInviteNoUsableSession` when no successful fork could
publish a session.

Classify errors — never string-match. Every user agent error carries
`useragent.ErrClass` (`"useragent"`), so `useragent.IsError` recognizes
the domain; `errors.Is` matches the sentinels; and the `pkg/errclass`
predicates (`IsClosed`, `IsCanceled`, `IsTimeout`, `IsConflict`) match
the broader categories through wrapped and joined errors.

| Sentinel | Condition |
| --- | --- |
| `ErrInvalidConfig` | `New` options failed validation. |
| `ErrCanceled` | Operation context canceled or deadline exceeded; classified canceled or, for a deadline cause, timeout. |
| `ErrAuthenticationLimited` | A 401/407 challenge chain reached `MaxAuthAttempts`. |
| `ErrRedirectLoop` | A redirect chain returned to an already visited target. |
| `ErrClosed` | Operation attempted on a sealed user agent, or an inbound responder call after shutdown; classified `errclass.ClassClosed`. |
| `ErrStarted` | Duplicate or concurrent endpoint startup; classified `errclass.ClassConflict`. |
| `ErrNotStarted` | Operation attempted before endpoint startup completed. |
| `ErrInvalidRequest` | Request or response failed validation before any send. |
| `ErrResponseFinal` | A second final response attempted on an answered inbound request; classified `errclass.ClassConflict`. |
| `ErrCSeqExhausted` | A retry could not allocate a fresh CSeq: the sequence reached its maximum value. |
| `ErrNoFinalResponse` | The exchange produced no final response. |
| `ErrInviteDeclined` | An outgoing INVITE ended with a non-2xx final response before any session was published. |
| `ErrInviteNoUsableSession` | An outgoing INVITE's successful responses produced no publishable branch: every fork failed negotiation or its ACK never left the endpoint. |
| `ErrInviteAckTimeout` | An accepted inbound session's matching ACK never arrived before the initial INVITE server transaction's Timer L expired; classified `errclass.ClassTimeout` and wraps `context.DeadlineExceeded`. |
| `ErrSessionByeFailed` | A session's dialog close exchange committed a failed BYE; keeps the exchange cause for inspection. |

## Authentication retry

With a configured `Authenticator`, a 401/407 final response starts a
retry chain instead of resolving the operation:

- Each retry is a fresh send: the retried request is a clone of the
  actually sent request with the CSeq sequence number incremented and a
  fresh RFC 3261 top-Via branch — a new transaction — while the Call-ID,
  From tag, and To identity stay stable.
- The authenticator mutates only the retry clone and observes the
  challenge as a detached copy, so the transaction's stored request is
  never altered.
- The retry budget is operation-wide: `MaxAuthAttempts` counts all
  retries of the operation, and a redirect chain shares the same bound —
  plus the policy's shared `MaxAttempts` send budget, which gates
  retries exactly like hops.
- Exhausting the attempts bound fails the operation with
  `ErrAuthenticationLimited`; the outcome still carries the last
  challenge response.
- A challenge with no authenticator configured resolves as an ordinary
  final response.

## Redirect following

With a configured `RedirectPolicy`, a 300, 301, or 302 final response
starts a depth-first chain over its surviving Contact header addresses;
any other 3xx resolves the response directly.

- Candidate extraction uses `sip.RedirectTargets`, the framework's filtered
  and ordered Contact list: it drops wildcard, non-SIP/SIPS, invalid, and
  expired contacts, orders survivors by `q` value (stable within equal
  values; a malformed or out-of-range `q` discards the contact), and cleans
  each contact to a request URI. This list is not a trust decision.
  `AllowTarget` remains the trust policy. A secured operation — one whose
  target is `sips` — never follows a downgrade to plain `sip`.
- `AllowTarget` gates every candidate: it runs before any send to the
  candidate and before any credential computation for it, and it
  receives detached clones so a callback cannot alter the candidate or
  the sent request.
- Credentials never cross targets: a retargeted retry replaces the
  request URI and deletes the Authorization and Proxy-Authorization
  families, so a new target's first send is always unauthenticated and a
  fresh challenge starts a new retry leg under the same budgets.
- A visited-target set detects loops and fails the chain with
  `ErrRedirectLoop`. A chain stopped by the send budget, the depth
  bound, a denied gate, or a redirect without approved candidates
  resolves with the most recent redirect response — never a synthetic
  error.
- A non-3xx final failure falls back to the redirect's pending sibling
  contacts; a 6xx global failure ends the chain.

## INVITE and sessions

```go
op, err := ua.DoInvite(ctx, target, useragent.InviteOptions{Offer: offer})
sess, err := op.First(ctx) // first confirmed session, ACK already sent
res, err := op.Wait(ctx)   // response observation ended; sessions may stay open
```

`ua.DoInvite` shares the synchronous operation gate — startup state, target,
options, and the generated or explicit offer are validated before any
worker starts — and returns `*InviteOperation`. Keep-all is the only
fork policy: every usable confirmed branch publishes its own `*Session`
exactly once, after that branch's ACK left the endpoint, and no branch
is canceled or terminated because a sibling succeeded. `First` waits
for the first published session without picking a winner, `Sessions()`
returns the publication history, and `Wait` resolves when response
observation ends — published sessions may stay open. The
`InviteOptions` callbacks are bound at creation, so there is no
subscribe-after-start race: `OnProgress` for provisional responses,
`OnEarlyMedia` for the first valid tagged 183 answer preview per branch,
and `OnSession` for every published session.

`op.Cancel(ctx)` commits the canceled outcome: the element's CANCEL path
ends each still-pending INVITE transaction once — an already accepted
transaction is never canceled — while sessions published before the
commit stay owned by the application and a late successful fork is ACKed
then closed with BYE instead of publishing.

An inbound INVITE is claimed when `OnInvite` is configured; the handler
receives an `IncomingInvite` responder it may retain past return:

```go
inv.Ringing(ctx)
inv.Progress(ctx, useragent.ProgressOptions{Body: answer})
sess, err := inv.Accept(ctx, useragent.AcceptOptions{Body: answer})
inv.Decline(ctx, sip.ResponseStatusBusyHere)
```

- `Accept` commits the final decision with a 2xx, publishes the
  confirmed session once its send committed — without waiting for the
  peer's ACK — and the exchange retransmits the 2xx until a matching ACK
  or the transaction's Timer L stops it. An ACK that never arrives ends
  the session with `ErrInviteAckTimeout`.
- `Decline` commits a non-2xx final; a second final of either kind fails
  with `ErrResponseFinal`. A matching CANCEL is answered 200 on its own
  transaction and ends the INVITE exchange with 487 when no final was
  committed yet.

Offer and answer content stays opaque: `useragent.Body` carries raw
bytes plus a MIME content type the stack validates and detaches but
never parses — SDP stays application-side. The
`OfferAnswerNegotiator` SPI supplies the offer (`MakeOffer`), the answer
to a remote offer (`MakeAnswer`), and answer validation (`OnAnswer`),
per branch; a nil negotiator passes explicit bodies through and
generates nothing.

Each `Session` binds one established session to a confirmed dialog
branch: `Dialog()` exposes the bound dialog (party identities and state
through `Local()`, `Remote()`, and `State()`), `Done()` closes on the terminal commit,
`Terminate(ctx, cause)` shares one bounded BYE exchange across
concurrent callers — a failed BYE reports `ErrSessionByeFailed` — and
`BindEventHandler` accepts a `SessionEventHandler` and delivers one
`SessionTerminatedEvent` exactly once per subscription, even after the session
already ended; its `Error` is the committed outcome, nil for a clean end. Use
`SessionEventHandlerFunc` to adapt a function. A session does
not implement inbound BYE: the peer's BYE is answered by the dialog, whose
termination the session observes for its own commit.
`ua.BindDialogHandler` accepts a `DialogHandler` (`DialogHandlerFunc` adapts a
function) and runs a synchronous setup handler on each newly established branch before
its route or events become visible.

### Session snapshots

`Session.Snapshot()` returns `(*SessionSnapshot, error)`. Each detached
snapshot contains the original AOR, the last local Contact advertised
on this leg (if known), and
the dialog snapshot. The dialog supplies the revision and commit time.
Capture each fork separately. The caller's initial ACK must have reached
the local transport (not necessarily the peer). On the answering side,
`Accept` alone is too early: wait for a matching ACK. Until then, or while
any tracked exchange is unfinished, capture returns `dialog.ErrSnapshotUnstable`
instead of an older revision. Canceling a wait does not necessarily finish
the exchange. Subscribe to observe the next commit without polling.

Both subscription scopes accept `SessionSnapshotHandler` or its function
adapter, `SessionSnapshotHandlerFunc(func(context.Context, *SessionSnapshot))`:

- `Session.BindSnapshotHandler` delivers the current stable snapshot once,
  then future commits. During an unstable exchange it waits for the next
  stable or final commit instead of replaying an older revision.
- `UserAgent.BindSessionSnapshotHandler` delivers future commits across public
  sessions only. Binding, attaching a session, and restoring saved state
  do not replay historical commits. Failed and cleanup-only branches
  produce no session deliveries.

Termination delivers a final, non-restorable snapshot with the reason.
Binding to an ended session returns that final snapshot asynchronously once.
Each subscriber receives independent copies in revision order per leg.
Callbacks run asynchronously; a blocked callback can accumulate an unbounded
backlog without delaying SIP or other subscribers. The returned unbind
function is idempotent and safe inside a callback. It drops pending deliveries
without waiting for a running callback. A nil handler or nil function is a
no-op. Shutdown lets accepted deliveries drain without waiting for them;
process exit can lose queued writes. Applications own durable storage.

### Recovering a session on a replacement endpoint

1. Encode the whole `SessionSnapshot` with `encoding/json` (`json.Marshal`).
   Preserve both version fields. Order writes by `Dialog.Revision` within
   each `Dialog.ID`, not by callback arrival time. Record a final revision
   as a tombstone so a late write cannot resurrect a terminated leg.
2. Fence the old owner before taking over. There is no cross-process lock
   or durability guarantee. A crash after sending a request but before
   saving its commit can leave a stale CSeq or target; a lost final commit
   can hide a BYE. Decide whether the saved state is still safe to use.
3. Decode with `json.Unmarshal` into a fresh `useragent.SessionSnapshot`.
   Check both JSON errors. `saved.Dialog.Restorable()` only checks shape;
   `UserAgent.RestoreSession(ctx, &saved)` validates the data and returns
   `(*Session, error)`. Invalid or terminal data returns
   `dialog.ErrInvalidSnapshot`; `dialog.ErrDuplicateRegistration` means
   the local ID is occupied. Restore never replaces its owner.

Restore before `Start` or while running, not during startup or shutdown.
Before startup, `LookupDialog`, `LookupSession`, and subscriptions work,
but neither the session nor its dialog can send or consume CSeq until
startup succeeds. Restore itself sends no SIP messages and replays no
setup callbacks, lifecycle events, or UA-wide snapshots. It cannot resume
an INVITE operation, transaction, or ACK retransmission. Bind handlers
on the returned session for subsequent activity.

The replacement uses its own private Element, handlers and effective
Contact for new exchanges. Its AOR and Contact may differ from the saved
values. The dialog keeps its parties, tags, routes and remote target;
the snapshot keeps the original AOR and the prior Contact until a new
local advertisement updates that Contact. Restore does not tell the peer
where to send requests. Arrange reachability yourself, including traffic
sent to the old Contact. Identity policy, authentication, media and
offer/answer state are application responsibilities, not JSON bindings.

### Migrating dialog callers

Replace aggregate view reads with direct dialog accessors such as `ID()`,
`State()` and `RemoteTarget()`. Separate reads can span commits. For recovery,
handle the error from `Dialog.Snapshot()` or use `Session.Snapshot()` for
a managed session.
Use `dialog.RestoreDialog` with a live producer and explicitly register the
result with `Manager.RegisterDialog` for inbound routing. Managed callers
use `RestoreSession` instead.

Pass options directly to the dialog instead of building request envelopes.
Put Content-Type in `Headers` as a single valid `*header.ContentType`.
It is required for a nonempty body and optional for an empty one. Header
keys must match their values' names, including compact equivalents. Use
`MaxForwards` and `RPort` rather than overriding Max-Forwards or Via.

```go
func sendInfo(ctx context.Context, dlg *dialog.Dialog, body []byte) (*sip.ResponseEnvelope, error) {
    ct := &header.ContentType{Type: "text", Subtype: "plain"}
    opts := dialog.RequestOptions{Headers: make(sip.Headers).Set(ct), Body: body}
    return dlg.DoRequest(ctx, sip.RequestMethodInfo, opts)
}
```

For a standalone UAC, retain the original dialog for each INVITE attempt
and fork while observing responses. For example, when the first 2xx
contains an offer, send the negotiated answer once and reuse it on duplicates:

```go
func sendAnswer(ctx context.Context, fork *dialog.Dialog, body []byte) error {
    ct := &header.ContentType{Type: "application", Subtype: "sdp"}
    opts := dialog.RequestOptions{Headers: make(sip.Headers).Set(ct), Body: body}
    return fork.SendAck(ctx, opts)
}

func onRepeated2xx(ctx context.Context, fork *dialog.Dialog) error {
    return fork.SendAck(ctx)
}
```

The first valid preparation fixes the ACK, including routing and INVITE
credentials. If sending fails, retry with `fork.SendAck(ctx)`. Passing
options again, even unchanged, returns `dialog.ErrInvalidState`. Each
options-free replay requests another send, even after a target refresh or
termination. A terminated leg cannot prepare its first ACK. Only the first
successful local handoff establishes acknowledgment on a confirmed leg;
it does not prove peer receipt.

`UserAgent.DoInvite` handles replay automatically while observing responses,
even if the session ends first. Do not call `SendAck` on a managed dialog.
The observation window is not a session lifetime or a cache expiry timer
for standalone handles. Process recovery restores neither the observer
nor the ACK.

Outbound exchanges now use `DoRequest`, `DoReInvite`, `DoInvite`,
`DoMessage`, `DoOptions`, and `DoRegister`. Message accessors are unchanged.

## Updating an established session

`Session.DoReInvite` sends an offered re-INVITE on a confirmed session —
the same dialog, never a new one — and `Options.OnReInvite` answers
offers arriving from the peer:

```go
func sendUpdate(ctx context.Context, sess *useragent.Session, offer []byte) (*sip.ResponseEnvelope, error) {
    return sess.DoReInvite(ctx, useragent.Body{Data: offer, ContentType: "application/sdp"})
}
```

```go
func onUpdate(answerOffer func(context.Context, useragent.Body) (useragent.Body, error)) func(context.Context, *useragent.IncomingReInvite) {
    return func(ctx context.Context, in *useragent.IncomingReInvite) {
        answer, err := answerOffer(ctx, in.Offer())
        if err != nil {
            _ = in.Decline(ctx)
            return
        }
        _ = in.Accept(ctx, answer)
    }
}
```

Set the `OnReInvite` field to `onUpdate(answerOffer)`; a real handler
should report the errors of `Accept` and `Decline` rather than dropping
them. `in.Session()` returns the session the offer arrived on.

To hold a call, build the hold SDP in the application and send it with
`sendUpdate`; build the resume SDP and send it the same way to take the
call off hold. Test the returned error and require a 2xx response; read
the peer's answer from `res.Message().Body`.

- An ordinary non-2xx final response returns with a nil error. The
  stack never retries a rejected update automatically. Wire and
  validation failures are reported separately through the error and can
  still carry the final response.
- A usable 2xx is returned only after its ACK has been sent. Bodies stay
  opaque: there is no `Negotiator` for updates — the application owns the
  offer and answer content end to end.
- `Accept` waits for the 2xx send and a live target refresh, not for the
  peer's ACK; the handler must decide before returning, or the stack
  declines with 488. Without `OnReInvite` a matching re-INVITE is
  answered 405, and INVITE appears in the dialog's Allow only when the
  handler is enabled.
- One negotiation at a time per session: a locally initiated re-INVITE
  while another exchange is pending fails with `ErrReInvitePending`
  before any CSeq is consumed, a crossed inbound offer is answered 491,
  and an overlapping inbound offer during an inbound negotiation is
  answered 500 with a Retry-After hint. Canceling the caller context stops
  the wait, not the wire cleanup: the stack can send CANCEL and must ACK
  a correlated late 2xx within its observation window. If the session is
  still live after that late success, it closes through the shared BYE path.
- A successful Contact refresh changes the dialog's remote target, never
  its route set, and the update changes nothing about dialog or
  `Session` identity.

## Inbound handling

Inbound dispatch first preserves protocol ownership: registered dialogs
receive in-dialog requests, and an owned CANCEL is correlated with its
INVITE exchange before lifecycle or standalone-method routing. ACK and
tagged INVITE requests are exchange-scoped and never use the local alias
hook.

Standalone local identity is strict Request-URI equality with the configured
address of record or effective Contact. `MatchLocalRequest` can extend that
match on a detached clone — for example, for a DNS alias or advertised
alternative identity — but it never replaces the built-in exact match and it
is not authorization. Authentication, access control, and trusted-network
policy remain application responsibilities.

Once a standalone request is local, the agent checks its endpoint handlers:
initial INVITE with `OnInvite`, MESSAGE with `OnMessage`, and OPTIONS with
`OnOptions` or automatic capability handling when enabled. Configured
components have already had a chance to claim the request.

A request the endpoint does not route reaches `OnUnhandledRequest`
synchronously, if configured. Its reason is one of:

- `UnhandledReasonNotLocal`: the Request-URI is not the endpoint identity;
- `UnhandledReasonNoHandler`: the request is local but no ordinary handler claims
  its method;
- `UnhandledReasonNoExchange`: an ACK, tagged INVITE, or CANCEL has no owned
  exchange to join.

`UnhandledRequest.Request()` returns a detached clone. The hook runs before
a fallback transaction exists; `UnhandledRequest.Respond` creates or uses a
real server transaction only when a response is needed. The fallback may send
only non-2xx final responses to INVITE: accepting INVITE with a dialog
requires local routing through the endpoint identity match or
`MatchLocalRequest`, the `OnInvite` handler, and `IncomingInvite.Accept`. A
successfully sent final response consumes the request even if the hook later
declines or returns an error. Returning `(true, nil)` consumes without a
response; returning `false` with no error and no committed final passes the
request downstream unchanged. A hook error uses the normal rejection path
when a response is still possible, except that ACK can never be answered; a
typed rejection with a non-final status (or a 2xx for INVITE) is normalized
to 500. The fallback handle expires when the hook returns and cannot answer
asynchronously afterward. Do not call endpoint `Close` or `Shutdown`
synchronously from this callback.

A claimed MESSAGE or OPTIONS request is dispatched to the handler as an
`IncomingMessage` — a claimed initial INVITE as the `IncomingInvite`
responder described above — bound to a freshly registered server
transaction, so retransmissions are absorbed by the transaction match
and never reach the handler twice. The responder rules below apply to
`IncomingMessage`.

- `in.Request()` returns an immutable snapshot of the inbound request.
- `in.Respond(ctx, status, opts...)` sends through the request's server
  transaction. A provisional (1xx) response does not commit the
  responder; a final (2xx–6xx) response commits it once its send
  succeeded, and later calls fail with `ErrResponseFinal`. A failed send
  leaves the gate open, and a sealed user agent reports `ErrClosed`,
  which outranks even a committed final.
- The responder may be retained: the handler can return without
  answering and respond later — the handle stays live until a final
  response commits it, the transaction terminates, or the user agent
  shuts down.
- A handler error is reported as a 500 rejection that the transaction
  manager's deferred responder answers once through the registered
  server transaction; a `*sip.RequestRejectedError` answers through the
  same path with its own status and respond options — send options
  included.
- The OPTIONS auto-answer returns 200 advertising the user agent's *own*
  configured capabilities — the element's aggregated set is never
  leaked — and sets Allow, Supported, and Accept only when non-empty.
  `OnOptions` overrides the auto-answer entirely, and
  `DisableOptionsAutoAnswer` turns it off.

## Protocol limits

- A MESSAGE request never carries a Contact header; that is a package
  contract, not an RFC 3428 prohibition.
- A successful response to a MESSAGE request carries no body and no
  Contact header; `Respond` enforces this with `ErrInvalidRequest`
  before anything is sent.
- An OPTIONS request carries a Contact header only when the endpoint has an
  explicit or startup-derived Contact.
- Non-INVITE operation cancellation is local: it never turns into a wire
  CANCEL — there is none to send for these methods. INVITE cancellation
  maps to the element's single wire CANCEL per still-pending INVITE
  transaction.

## Example

The runnable `ExampleUserAgent_DoMessage_integration` in
`sip/useragent/example_test.go` constructs two independent endpoints. Bob
starts a loopback UDP listener on `:0` and Alice targets the bound address
reported by `ListenAddrs`. Neither configures a transport or Contact, and the
MESSAGE sender does not need a listener. Bob's `OnMessage` handler answers
`200 OK`; Alice resolves the operation status:

```go
op, err := uaAlice.DoMessage(
    opCtx,
    target,
    useragent.MessageOperationOptions{Body: []byte("ping")},
)
if err != nil {
    fmt.Println("error:", err)
    return
}
res, err := op.Wait(opCtx)
if err != nil {
    fmt.Println("error:", err)
    return
}
fmt.Println(int(res.Status()))
```

The example output is exactly `200`. `ExampleUserAgent_DoInvite_integration`
shows the analogous INVITE endpoint flow: Bob accepts in `OnInvite`, Alice
waits for `op.First`, and the published session terminates through BYE. Both
endpoints listen so their automatically derived Contacts can route in-dialog
requests. Its output is `established: true` and `terminated: <nil>`. See the
example source for the complete setup, short loopback timing, and bounded
shutdown cleanup.
