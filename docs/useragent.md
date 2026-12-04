# SIP User Agent

The `github.com/ghettovoice/gosip/sip/useragent` package provides
`UserAgent`, an element component for a `sip.Element` that adds the
endpoint roles: outgoing request operations (the UAC side) and incoming
request handling (the UAS side). The core `sip` package does not depend
on `sip/useragent`.

This covers the endpoint core: MESSAGE, OPTIONS, and INVITE operations,
inbound handling for the same methods, authentication retry, bounded
redirect following, managed dialogs and sessions behind an opaque
offer/answer SPI, offered re-INVITE updates on established sessions, and
a graceful drain that closes live sessions through BYE. REGISTER, UPDATE,
offerless re-INVITE, session timers, and 100rel/PRACK remain out of scope
for the current API. See [the design roadmap](useragent-design.md#8-phases)
for planned work.

## Role boundary

A user agent is an *endpoint*: it starts request exchanges of its own
and answers requests addressed to it. It never forwards — routing,
branching, and record-routing belong to `sip/proxy`, and answering with
redirection belongs to `sip/redirector`.

```text
outgoing: Message/Options/Invite -> operation -> send -> auth retry / redirect -> outcome
incoming: inbound request -> claim -> server transaction -> handler respond
```

- **Operations are per-request exchanges; INVITE additionally grows
  sessions.** A MESSAGE or OPTIONS operation resolves with the first
  final response (after any authentication retries and redirect hops)
  and persists no dialog state. An INVITE operation tracks every fork
  and publishes a `Session` for each usable confirmed branch — see
  [INVITE and sessions](#invite-and-sessions).
- **Claiming stays inside the inbound interceptor chain.** In-dialog
  requests are offered to the agent's dialog manager first; a claimed
  request is dispatched to a handler through a per-request server
  transaction; an unclaimed request passes to the next interceptor
  unchanged and may end at the transport-level final receiver.
- **Cancellation follows the method.** A canceled non-INVITE operation
  ends the exchange with a canceled outcome — it never becomes a wire
  CANCEL, because there is none to send for these methods. Canceling an
  INVITE operation commits the canceled outcome and lets the element's
  CANCEL path end each still-pending INVITE transaction once; sessions
  already published stay owned by the application.

## Constructing a UserAgent

```go
ua, err := useragent.New(useragent.Options{
    AOR:       aor,
    OnMessage: onMessage,
})
unbind := elm.UseComponent(ua)
```

`useragent.New` accepts optional variadic `useragent.Options` values:
omitted, the zero options apply; when several values are supplied the
last whole value wins — fields are not merged. The constructor validates
and copies the options: later changes to the caller's URIs or redirect
policy do not affect the running user agent, and the constructor binds
no element.

`useragent.Options` configures the user agent.

| Field | Meaning |
| --- | --- |
| `AOR` | Local identity URI carried into outgoing requests. Required; must be a valid SIP URI. |
| `Contact` | URI carried in the Contact header of outgoing OPTIONS and INVITE requests; a MESSAGE request never carries Contact. For INVITE the address of record is the fallback when Contact is nil — the supplied address must be reachable by the peer. Nil emits no Contact header on OPTIONS. |
| `Authenticator` | `sip.ClientAuthenticator` answering 401/407 challenges. Nil disables authentication retry: a challenge response is the final outcome. |
| `RedirectPolicy` | `*useragent.RedirectPolicy` bounding automatic 3xx following. Nil disables redirect following: a redirect response is the final outcome. |
| `MaxAuthAttempts` | Bound on authentication retries per operation. Zero selects the default of 3; negative is invalid. |
| `DisableOptionsAutoAnswer` | Turns off the automatic 200 capabilities answer to inbound OPTIONS requests no handler claims. |
| `OnMessage` | `useragent.RequestHandler` for inbound MESSAGE requests. Nil means MESSAGE is not claimed and passes to the next interceptor. |
| `OnOptions` | `useragent.RequestHandler` for inbound OPTIONS, overriding the auto-answer. Nil falls back to the auto-answer unless it is disabled. |
| `OnInvite` | `useragent.InviteHandler` for inbound initial INVITE requests. Nil means INVITE is not claimed and passes to the next interceptor, and the method is not advertised. |
| `OnReInvite` | Handler for offered re-INVITE requests on established sessions, independent of `OnInvite`. Nil answers a matching re-INVITE with 405. |
| `InviteServerTiming` | `sip.TimingConfig` for the inbound INVITE and re-INVITE server transactions and matched CANCEL requests, including the 2xx retransmission schedule and ACK timeout. The zero value uses the standard SIP defaults. |
| `Negotiator` | `useragent.OfferAnswerNegotiator` consulted by the initial INVITE exchange over opaque `useragent.Body` values. Nil disables negotiation: an explicit body passes through unchanged and the stack never synthesizes offer or answer content. |
| `Logger` | Logger handed to the exchange's client transactions; nil lets each transaction inherit the element's logger. |

`useragent.RedirectPolicy` bounds redirect following by an operation.
Every limit is explicit: a chain never exceeds the configured depth,
total sends, or shared deadline.

| Field | Meaning |
| --- | --- |
| `MaxDepth` | Bound on followed redirect hops. Zero selects the default of 5; negative is invalid. |
| `MaxAttempts` | Bound on total logical sends — the initial request, every authentication retry, and every redirect hop. Zero selects the default of 10; negative is invalid. Element DNS failover inside one send never counts. |
| `Timeout` | Single shared deadline bounding the whole chain, created once at operation entry and never refreshed between hops. Zero selects the default of 32 s; negative is invalid. |
| `AllowTarget` | Decides whether a candidate target may be followed. Required: `New` rejects a policy without it. It runs before any send to the candidate and before any credential computation for it, and receives detached clones. |

## Element binding

`elm.UseComponent(ua)` returns an unbind `func()`, not an error. The
registration stays application-owned: calling the unbind detaches the
component from that one element and is never a shutdown path. `UseComponent` never
returns nil: a registration rejected because the element is already
closing yields a non-nil no-op unbind — the component stays
caller-owned and is never registered.

Outgoing operations resolve their sending element from the operation
context, not from a fixed field:

```go
op, err := ua.Message(sip.ContextWithElement(ctx, elm), target)
```

An operation context without an element fails synchronously with
`useragent.ErrMissingElement`. One `UserAgent` instance may serve
several elements at once: each operation runs on the element its
context carries, and each inbound claim dispatches on the element that
received the request.

Close semantics follow the shared instance. `ua.Shutdown(ctx)` seals the
lifecycle, cancels every admitted operation — the eligible CANCEL of a
pending INVITE included — releases inbound responders with one
best-effort final, asks every admitted session to close through the
shared dialog BYE path in parallel, and drains the handler and operation
workers — completion callbacks and retained INVITE observers included —
until they finish or the context is done; the agent-owned dialog
manager's graceful sweep closes what is still live under the same
budget. A caller without a deadline still bounds the whole drain by the
default SIP Timer L. `ua.Close()` is the non-graceful seal: it
cancels in-flight operations and returns without the drain. Both are
idempotent and instance-wide. Closing an attached element invokes these
component hooks, so shutting down one element seals the shared user
agent and cancels its operations while the other elements sharing the
instance stay open. Both hooks cancel and release retained inbound
responders and detach their transaction observers. Neither hook closes the
borrowed elements or calls the unbind the application holds.

## Operations

```go
op, err := ua.Message(ctx, target, useragent.MessageOperationOptions{Body: []byte("ping")})
res, err := op.Wait(waitCtx)
```

`ua.Message`, `ua.Options`, and `ua.Invite` start an exchange toward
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
reports `ErrCanceled`, a missing element `ErrMissingElement`, a
zero-value or sealed user agent `ErrClosed`, and a nil, typed-nil, or
invalid target — or a malformed content type — `ErrInvalidRequest`.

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
  while the callback blocks the send) and do not call `Shutdown` on the
  user agent (it drains in-flight callbacks and would wait on itself).
  Calling `Cancel` or `Close` inside a callback is allowed — `Close`
  seals and returns without draining.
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
| `ErrMissingElement` | Operation context carries no processing element. |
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

- Candidate extraction drops wildcard, non-SIP/SIPS, invalid, and
  expired contacts, orders the survivors by `q` value (stable within
  equal values; a malformed or out-of-range `q` discards the contact),
  and cleans each contact to a request URI. A secured operation — one
  whose target is `sips` — never follows a downgrade to plain `sip`.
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
op, err := ua.Invite(ctx, target, useragent.InviteOptions{Offer: offer})
sess, err := op.First(ctx) // first confirmed session, ACK already sent
res, err := op.Wait(ctx)   // response observation ended; sessions may stay open
```

`ua.Invite` shares the synchronous operation gate — element, target,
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
through `Dialog().View()`), `Done()` closes on the terminal commit,
`Terminate(ctx, cause)` shares one bounded BYE exchange across
concurrent callers — a failed BYE reports `ErrSessionByeFailed` — and
`BindTerminatedHandler` delivers the committed outcome exactly once per
subscription, even after the session already ended. A session does not
implement inbound BYE: the peer's BYE is answered by the dialog, whose
termination the session observes for its own commit.
`ua.BindDialogHandler` runs a synchronous setup handler on each public
branch before its route or events become visible.

## Updating an established session

`Session.ReInvite` sends an offered re-INVITE on a confirmed session —
the same dialog, never a new one — and `Options.OnReInvite` answers
offers arriving from the peer:

```go
func sendUpdate(ctx context.Context, sess *useragent.Session, offer []byte) (*sip.ResponseEnvelope, error) {
    return sess.ReInvite(ctx, useragent.Body{Data: offer, ContentType: "application/sdp"})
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

The user agent claims requests inside the element's inbound interceptor
chain. The agent-owned dialog manager gets in-dialog requests first,
including BYE and managed re-INVITE. If it does not claim a request, the
agent checks its endpoint handlers: initial INVITE with `OnInvite`,
MESSAGE with `OnMessage`, and OPTIONS with `OnOptions` or automatic
capability handling when enabled. Unclaimed requests pass to the next
interceptor unchanged; the transport's final receiver answers 503 if no
interceptor claims them.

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
- An OPTIONS request carries a Contact header only when a contact is
  configured.
- Non-INVITE operation cancellation is local: it never turns into a wire
  CANCEL — there is none to send for these methods. INVITE cancellation
  maps to the element's single wire CANCEL per still-pending INVITE
  transaction.

## Example

The runnable `ExampleUserAgent_Message` in
`sip/useragent/example_test.go` wires two real elements on loopback
UDP — the same track-transport/listen/serve shape a production
application uses — binds a user agent on each, and sends a MESSAGE from
one to the other; the peer's `OnMessage` handler answers `200 OK` and
the example prints the resolved status:

```go
op, err := uaAlice.Message(
    sip.ContextWithElement(opCtx, elmAlice),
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

See the example source for the complete compile-checked version,
including element construction, cleanup, and the `// Output: 200`
assertion. `ExampleUserAgent_Invite` in the same file shows the INVITE
flow: a downstream forked into two usable sessions, `BindDialogHandler`
lifecycle observation, and independent per-session teardown.
