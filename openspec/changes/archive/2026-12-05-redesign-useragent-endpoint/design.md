# Design

## Context

Today `useragent.New` creates the dialog manager but borrows the Element, and outbound operations extract it from context. The same UA can be mounted on several Elements. An Element already supports `TrackTransport`, `ListenManaged`, and one-shot `Start`; `Element.Shutdown` invokes registered component hooks before closing transports. Its inbound request chain runs transaction matching and Element context binding, then components in registration order. A proxy route without `MatchRequest` can claim any request reaching it. The current UA checks method and handler presence but does not match the destination of a new request.

## Goals / Non-Goals

- Provide one application-facing endpoint lifecycle and preserve existing operation, offer/answer, and session behavior.
- Keep transport customization, optional role composition, and application control through handlers. Keep protocol ownership in the stack; SDP, RTP, and service logic stay outside.
- Do not add a second endpoint wrapper, a borrowed or shared Element mode, a public UA-as-component mode, SIP REGISTER, persistent dialog recovery, or changes to standalone roles.

## Decisions

### Endpoint composition

Replace the existing public UserAgent model in place. A separate Endpoint wrapper would make the sample shorter but keep two public lifecycles. A constructor that borrows an existing Element would retain questions about whether it is already started, who can attach, and who can close it. Neither alternative is needed for this pre-release API.

`useragent.New` validates and copies value configuration, creates one private Element and the UA-owned dialog manager, and makes no socket binds or runtime goroutines. The application does not supply the Element and the UA exposes no Element accessor. Keep the existing AOR, Contact, authentication, redirect, timing, negotiator, and handler options. Use `Listeners []ListenerOptions` (protocol and bind address), `Transports []sip.Transport`, and `Components []sip.ElementComponent` for network and optional roles. With no transports specified use built-in UDP; an empty listener list means outbound-only, not an implicit bind. Non-UDP listeners need a matching explicitly configured transport. Custom transports and components are for this endpoint only: a successful constructor takes lifecycle ownership of them; a failed constructor does not. Copy input slices, not the live objects they reference.

The public UA no longer implements Element hooks. A private adapter exposes inbound dispatch, client transaction observation, and capabilities to the Element, but not Close or Shutdown. Attach configured components in list order before that adapter. Keep explicit method handlers and outbound operation handles; SIP protocol hooks stay internal rather than becoming application callbacks.

### Start and stop

`Start(ctx)` tracks configured transports, prepares listeners with `ListenManaged`, and calls `Element.Start`; all listeners must bind before any is served. An already canceled startup context fails before acquiring resources. A failure after resource acquisition begins closes the endpoint and releases partially acquired resources. The same instance does not restart. After successful startup, the caller's startup context no longer controls the endpoint's lifetime. Outbound operations are rejected before successful startup and once shutdown begins. Sending always uses the internal Element, even if the caller supplied a different one in context. Bind the optional OnRuntimeError handler through Element.BindErrorHandler so async listener or transaction startup failures remain visible without exposing an Element accessor. Synchronous bind failures are returned by Start.

Graceful shutdown seals new UA work, drains INVITE exchanges and confirmed dialogs while the Element still sends and receives, and then delegates to `Element.Shutdown` for additional components and transport release. Keep dialog and transaction dispatch available during the drain. Carry the existing UA drain budget into the endpoint shutdown; do not promise a hard deadline for final transport Close or for non-cooperative additional components. On exhaustion, force-finish UA work and still release the Element. Forced Close stops owned protocol work without initiating new BYE, then closes the Element without first draining the UA or additional roles. Element's existing transaction cleanup is unchanged. Both close paths also release resources of a never-started endpoint. Do not synchronously call these endpoint lifecycle methods from a callback they may drain.

In the later registration change, configured registrations can start from this `Start` after transport startup and participate in this shutdown order. This redesign does not create a registration manager, call REGISTER, or edit the pending registration change.

### Inbound ownership and fallback

The order is existing server transaction, configured components, then the UA adapter. The adapter checks dialog identity and CANCEL correlation first, including during graceful drain. A matching request must not be rejected just because its Request-URI differs from the configured AOR or Contact. A configured proxy or redirector that should coexist with local handlers needs a route that leaves local traffic and live-dialog traffic to the endpoint; the endpoint does not override a component that already consumed a request.

For an unowned request eligible for standalone handling, compare its Request-URI with the UA AOR and explicitly configured Contact using SIP URI equality. Do not use To, the receiving socket, or a user-only wildcard as the default match. `MatchLocalRequest` can extend that rule for aliases or trunks; it does not authenticate callers and does not turn a tagged INVITE, unmatched ACK, or uncorrelated CANCEL into a new exchange. Preserve standalone MESSAGE and OPTIONS rules for local requests, including auto-answer when applicable.

`OnUnhandledRequest(ctx, *UnhandledRequest) (handled bool, err error)` is an optional synchronous fallback after configured roles and normal UA handlers. Its handle exposes a detached request view, a reason (not local, no local method handler, or no matching dialog or exchange), and a stateful final responder bound to the original incoming request. A decline without a response leaves the existing downstream receiver in control and does not allocate a transaction. The fallback may explicitly consume a request without a response. A response committed through the handle consumes the request regardless of a later decline, and ACK is never answered. Use the existing responder rules rather than an independent raw-send path. Neither fallback nor normal new-request handlers admit new work after shutdown seals the endpoint.

## Risks / Trade-offs

- A broad proxy route can shadow the endpoint. Demonstrate transit and local routes together and document the effect of an unfiltered route.
- Managed startup adds partial-failure and startup/close races. Test ownership transfer, cleanup, and one-shot admission with controlled transports, plus a real loopback listener.
- Tight destination matching deliberately rejects traffic previously claimed by method alone. Test dialed Contact versus AOR, foreign requests, and aliases, without changing dialog correlation.
- Forced close now closes the Element. Prove that it does not start a BYE and that it stops managed transaction replay. Do not infer that existing Element.Close cannot perform its own transaction cleanup.

## Migration Plan

Migrate callers, tests, and examples to endpoint configuration and `Start`. Remove manual mounting and per-operation Element injection. Keep tests of multi-Element routing at the standalone dialog or Element layer when they exercise those contracts; replace UA-specific multi-Element scenarios with isolation between distinct endpoints. Implement this change before adapting the deferred `add-useragent-registration` proposal. No compatibility adapter is planned. Update the sip-useragent capability purpose at spec sync or archive to describe the owned endpoint rather than component attachment.
