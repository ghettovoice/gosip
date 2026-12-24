# gosip Architecture

This document describes the **current** architecture of the gosip SIP stack.
Candidate directions for the target architecture are captured in
[future-architecture.md](future-architecture.md); that document records a
discussion and is not a finalized design.

Audience: maintainers, contributors, and coding agents working on this
repository. Every section points to the packages and files it describes, so it
can be used as a navigation map into the codebase.

## 1. What gosip is

gosip is a Go implementation of the SIP protocol stack per RFC 3261 and related
RFCs (3263, 3581, 3966, 5954, 8217, 8898). It provides the **protocol-level
mechanics** — message parsing/rendering, transports, transactions, and a
composition root (`Element`) — owned by each UserAgent or assembled by an
application with standalone roles such as proxy and dialog manager. It deliberately does **not**
own authentication or business response policy.

The optional `sip/dialog` and `sip/useragent` packages add standalone dialogs
and managed endpoint sessions. REGISTER and registrar services are future
work. The root package is not a facade; `gosip.go` exposes `Version`.

## 2. Design principles

These recur throughout the code and explain most API shapes:

- **Composition root with private managers.** `sip.Element` owns a
  `TransportManager` and a `TransactionManager`; they are unexported fields and
  all operations go through element methods or component hooks.
- **Components over inheritance.** Extensions attach via
  `Element.UseComponent` and implement optional interceptor/handler
  interfaces; the core never depends on extensions (`sip/proxy`,
  `sip/redirector`, and `sip/stats` depend on `sip`, not the other way
  around).
- **Explicit lifecycle with admission control.** `Start`/`Shutdown`/`Close`
  are one-shot; operations and callbacks are admitted through WaitGroups so
  closing never races in-flight work.
- **Context propagation over parameters.** Element, transport, and
  transaction travel in `context.Context` and are retrievable from any
  callback.
- **Envelope model.** SIP messages are immutable-ish values wrapped in a
  concurrency-safe envelope that carries transport metadata, addresses, and
  serializable provenance.
- **Fail-loud errors with traces.** `internal/errors` is a drop-in stdlib
  replacement whose wrapping helpers record file/line segments
  (braces.dev/errtrace); `pkg/errclass` adds coarse classification
  (`closed`, `timeout`, `temporary`, ...).
- **Structured logging everywhere** via `log/slog` (`pkg/log` provides the
  default handler chain).

## 3. Repository layout

```text
github.com/ghettovoice/gosip
├── doc.go, gosip.go          # root package: TODO doc, Version const only
├── uri/                      # SIP/SIPS/TEL/generic URIs (RFC 3261 §19, RFC 3966)
├── sip/                      # CORE: messages, transactions, transports, Element
│   ├── header/               # typed SIP header implementations
│   ├── transport/            # transport implementations (conn-oriented / conn-less)
│   ├── proxy/                # proxy component (route-based forwarding)
│   ├── redirector/           # redirect server component (3xx answering)
│   ├── dialog/               # standalone dialog host (FSM, manager, in-dialog dispatch)
│   ├── useragent/            # endpoint operations and managed INVITE sessions (UAC+UAS)
│   ├── internal/dialogcore/  # private dialog/session protocol core shared by dialog and useragent
│   └── stats/                # statistics recorder component
├── pkg/                      # public support packages (importable by users)
│   ├── dns/                  # RFC 3263 resolver (SRV/NAPTR/A/AAAA) + opt-in cache
│   ├── errclass/             # error classification helpers
│   └── log/                  # default slog handlers
├── internal/                 # private support code
│   ├── errors/               # stdlib-errors replacement with errtrace wrapping
│   ├── grammar/              # ABNF grammars: internal/grammar/rfc3261, rfc3966
│   ├── shared/               # cross-package types: Addr, Values, TransportProto,
│   │                         #   RequestMethod, CallbackManager, mixin interfaces
│   ├── syncutil/             # OrderedList, ShardMap, RWMap
│   ├── netutil/              # conn decorators (logging/deadline/keepalive), HostIP
│   ├── ioutil/ util/ testutil/
├── openspec/                 # spec-driven workflow: specs/ + changes/archive/
├── docs/                     # proxy.md, redirector.md, useragent.md, authentication.md, this file, superpowers plans
└── Taskfile.yml              # task runner (test, lint, cover, ...)
```

Dependency direction (arrows mean "imports"):

```text
uri ──► internal/{shared, grammar, ...}

sip ──► uri, sip/header, pkg/{dns, errclass, log}, internal/*
sip/transport ──► sip, pkg/dns, internal/*
sip/proxy   ──► sip, pkg/log, internal/*
sip/redirector ──► sip, pkg/log, internal/*
sip/dialog  ──► sip, sip/internal/dialogcore
sip/useragent ──► sip, sip/header, sip/dialog, sip/internal/dialogcore, pkg/errclass, internal/*
sip/stats   ──► sip, sip/proxy

pkg/dns     ──► internal/* (standalone otherwise)
```

The core `sip` package imports none of `sip/proxy`, `sip/redirector`,
`sip/useragent`, or `sip/stats`.

## 4. Layered model and message flow

Conceptual layers, bottom-up:

```text
┌───────────────────────────────────────────────────────────────┐
│ application / extension components (sip/proxy, sip/stats, ...) │
├───────────────────────────────────────────────────────────────┤
│ Element (sip/element.go) — composition root, send/recv paths,  │
│   capabilities, component wiring, lifecycle                    │
├───────────────────────────────────────────────────────────────┤
│ Transactions (sip/transaction_*.go) — RFC 3261 §17 FSMs,       │
│   keys, retransmissions, snapshots/restore, TransactionManager │
├───────────────────────────────────────────────────────────────┤
│ Transports (sip/transport.go, sip/transport/) — listeners,     │
│   connections, framing, TransportManager, RFC 3263 resolution  │
├───────────────────────────────────────────────────────────────┤
│ Messages (sip/message*.go, sip/header/, uri/, internal/grammar)│
└───────────────────────────────────────────────────────────────┘
```

### 4.1 Interceptor chains

Every transport routes messages through four interceptor chains owned by
`TransportManager` (`sip/transport_manager.go`):
inbound-request, inbound-response, outbound-request, outbound-response.

- **Inbound chains run in FIFO order**: the first registered interceptor is
  the outermost and runs first (`sip.InterceptInboundRequest`,
  `sip/message_recv.go`).
- **Outbound chains run in LIFO order**: the last registered interceptor runs
  first (`sip.InterceptOutboundRequest`).

During `Element.init` the manager registers, in order:
the `TransactionManager` (message matcher) first, the `Element` itself second,
then every user component in `UseComponent` order. So the effective
pipelines are:

```text
inbound request:   txm ─► element ─► component1 ─► component2 ─► ... ─► final receiver
outbound request:   ... ─► component2 ─► component1 ─► element ─► txm ─► transport write
```

A component that "claims" a message (e.g. proxy forwarding) stops calling
`next`; a component that only observes calls `next` and inspects the result.

### 4.2 Inbound request flow

```text
socket (net.PacketConn | net.Conn)
  │  sip/transport: read, frame by Content-Length, parse via sip.Parser,
  │  fill RequestEnvelope {transport, local addr, remote addr}
  ▼
TransportManager inbound-request interceptors
  ├─ TransactionManager.InterceptInboundRequest      (sip/transaction_manager.go)
  │    • matches top Via (branch+sent-by+method) against registered server
  │      transactions → retransmission is absorbed by the matched FSM
  │    • if a downstream receiver produced a RequestRejectedError and a
  │      server transaction was created, responds statefully through it
  ├─ Element.InterceptInboundRequest                  (context injection)
  ├─ user components (proxy claims matching routes, redirector answers
  │    matched requests, stats counts, ...)
  ▼
final receiver: unhandled request → 503 Service Unavailable (transport level)
```

Invalid messages (parse or validation failures) are rejected with
400 Bad Request before the interceptor chain runs.

A stateful application (or proxy) creates a server transaction via
`Element.NewServerTransaction` inside its interceptor, registers it, and
responds through it; `SendResponseStateful`/`RespondStateful` resolve the
destination per RFC 3261 §18.2.2 / RFC 3263 §5 (symmetric response routing,
`rport`).

### 4.3 Outbound request flow (stateful)

```text
application
  │ Element.SendRequestStateful                       (sip/element.go)
  │   1. ResolveRequestTarget (request-URI → target URI)
  │   2. ProduceRequestAttempts: RemoteElementLocator.LookupRequestAddrs
  │      (RFC 3263: NAPTR → SRV → A/AAAA, transport priority order)
  │   3. per attempt: pick transport by proto, build client transaction,
  │      register in TransactionManager, start, send
  │   4. confirmClnTx: wait for accepted/completed final response;
  │      503/transport failure/timeout before any response → next candidate
  ▼
TransportManager outbound-request interceptors (LIFO: components first)
  ├─ user components
  ├─ Element.InterceptOutboundRequest
  │    • PrepareVia (top Via: transport, sent-by, branch)
  │    • EnsureFromTag, Max-Forwards, Content-Length
  │    • unreliable transport: compact-render / MTU-200 check
  ├─ TransactionManager.InterceptOutboundRequest
  ▼
transport write (connection pool for stream transports, per-packet for UDP)
```

`Element.SendRequest` sends only the first candidate;
`SendRequestStateless` iterates candidates with failover;
`SendRequestStateful` adds a client transaction and candidate confirmation.
RFC 2543 fallback and unreliable-transport fallback attempts are opt-in.

Responses to requests sent statefully are matched by
`TransactionManager.InterceptInboundResponse` to the client transaction
(Via branch), which absorbs retransmissions and exposes them through
`ClientTransaction.BindResponseHandler`.

## 5. Core `sip` package

### 5.1 Message model (`sip/message*.go`, `sip/header/`)

- `Message` interface — composition of mixin interfaces from
  `internal/shared`: `Renderer`, `Cloneable[Message]`, `Validatable`,
  `ValidFlag`, `Equalable`.
- Concrete messages: `Request` (`Method`, `URI`, `Proto`, `Headers`, `Body`)
  and `Response` (`Status`, `Reason`, `Proto`, `Headers`, `Body`) — plain
  value structs, not concurrency-safe by themselves.
- `Headers` — `map[Name][]Header` keyed by canonical header names
  (`sip/header.go`); iteration and rendering apply a canonical sort order.
  Typed header implementations live in `sip/header/` and are exposed through
  typed accessors (`CallID()`, `FirstVia()`, ...).
- `MessageEnvelope[T]` (`sip/message.go`) — the unit that flows through the
  stack: guards the message with `RWMutex`, caches the rendered form, and
  atomically stores transport metadata (`TransportMetadata`), local/remote
  `netip.AddrPort`, and a serializable `*MessageMetadata`. Typed wrappers:
  `RequestEnvelope`, `ResponseEnvelope` (e.g. `NewResponse`,
  `UpdateFrom`, provenance marks).
- `FlowToken` (`sip/flow.go`) — HMAC-signed RFC 5626-style flow identifier
  (transport + local + remote address). Standalone utility type; not yet
  wired into connection management.

### 5.2 Parsing and rendering (`sip/parser.go`, `internal/grammar/`)

- `Parser` interface: `ParsePacket([]byte)` for datagrams and
  `ParseStream(io.Reader)` returning a `StreamParser` iterator that frames
  stream messages by Content-Length. `StdParser` (obtained via
  `sip.DefaultParser()`) is the ABNF-based implementation.
- Grammar rules live in `internal/grammar/rfc3261` and `.../rfc3966` on top
  of `github.com/ghettovoice/abnf` with an enabled node cache.
- Rendering honors `RenderOptions` (compact form, etc.) and is cached on the
  envelope until the message mutates.

### 5.3 Transport layer (`sip/transport.go`, `sip/transport_manager.go`, `sip/transport/`)

- `Transport` interface: request/response senders, `Responder`, the four
  interceptor-chain hooks, `Metadata()`, `Listen()`, `MatchSentBy()`,
  `Close()`. Narrow roles `ClientTransport` / `ServerTransport` are used by
  transactions.
- `TransportMetadata` (`sip/transport_meta.go`): proto, network, default
  port, flags (`Reliable`/`Secured`/`Streamed`), NAPTR service, priority,
  MTU. Standard constructors: `UDPMetadata`, `TCPMetadata`, `TLSMetadata`,
  `SCTPMetadata`, `TLSSCTPMetadata`, `WSMetadata`, `WSSMetadata`.
- `TransportManager`: protocol→transport registry (`syncutil.RWMap`) plus
  the four interceptor chains; resolves outbound targets via
  `RemoteElementLocator` / `RemoteClientLocator` (RFC 3263).
- Implementations (`sip/transport/`) are **generic over the listener type**:
  `ConnLessTransport` wraps `net.PacketConn` (UDP), `ConnOrientedTransport`
  wraps `net.Listener` (TCP, TLS, WS, WSS — distinguished by metadata and
  configured `ListenConfig`/`ConnDialer`).
- `TransportOptions` (`sip/transport/transport.go`): public address template
  for Via sent-by (with send-time resolution rules), parser, client locator,
  DNS resolver, listen/dial config, message size limits, read/write/idle
  timeouts, custom-message handler.
- Connection management: pooling and reuse for stream transports, idle
  timeout reaping, keep-alive/deadline/logging decorators from
  `internal/netutil`.

### 5.4 Transaction layer (`sip/transaction*.go`)

- `Transaction` interface: type, state, message matching, `Start` (exactly
  once after registration), `Terminate`, bindable start/state/error handlers.
- Four RFC 3261 §17 FSMs built on `github.com/qmuntal/stateless`:
  client/server × INVITE/non-INVITE, with the standard states (`Trying`,
  `Calling`, `Proceeding`, `Accepted`, `Completed`, `Confirmed`,
  `Terminated`) and timers from `TimingConfig` (`T1`, `T2`, `T4`, `Timer D`,
  `Timer 100`; constants in `sip/timing.go`).
- Retransmissions over unreliable transports per RFC 3261 §17.1.1.2/§17.2.1;
  matched server transactions absorb request retransmissions.
- `ClientTransaction` / `ServerTransaction` add keys, initial/last messages,
  narrow transport roles, and `Respond`/response-handler binding.
- `TransactionManager` (`sip/transaction_manager.go`): shard-mapped
  registries keyed by `ClientTransactionKey`/`ServerTransactionKey` (top Via
  branch, sent-by, method); implements the inbound interceptor that routes
  responses/requests to transactions; watchdogs terminate stale
  (`StaleTransactionTimeout`, default 1h) and never-started
  (`TransactionStartTimeout`, default 1m) transactions; factories
  (`ClientTransactionFactory`, `ServerTransactionFactory`) are injectable
  through `Element` config.
- **Snapshots and restore**: every built-in transaction publishes stable,
  cloned, JSON-serializable snapshots (`ClientTransactionSnapshot`,
  `ServerTransactionSnapshot`) through optional `*Snapshotter` interfaces;
  `Restore*Transaction` functions rebuild a transaction from a snapshot.
  This is the basis for durable-state recovery (used by `sip/proxy`).
- On element close, proceeding INVITE client transactions receive a
  best-effort CANCEL before transports are torn down
  (`Element.close`, `sip/element.go`).

### 5.5 Element (`sip/element.go`)

`Element` is the composition root. The zero value is usable. Configuration
uses the embedded `sip.ElementOptions` value (factories, `DNSResolver`,
`URIConverter`, `Logger`, `StaleTransactionTimeout`,
`TransactionStartTimeout`, `Capabilities`) and must be set before first
use:

```go
elm := &sip.Element{
    ElementOptions: sip.ElementOptions{
        Logger:                  logger,
        StaleTransactionTimeout: time.Hour,
    },
}
```

Responsibilities:

- **Transport tracking**: `TrackTransport`/`UntrackTransport`,
  `LookupTransport`, metadata provider for resolution.
- **Listeners**: `Listen` (caller serves) and `ListenManaged` (retained for
  `Start`); `Start` is a one-shot managed runtime that starts dormant
  transactions and serves managed listeners under a detached context.
- **Send paths**: `SendRequest` / `SendRequestStateless` /
  `SendRequestStateful` (attempts, DNS failover, transaction confirmation),
  `SendResponse` / `SendResponseStateful`, `Respond` / `RespondStateful`,
  `LookupRequestAddrs`, `ProduceRequestAttempts`.
- **Transaction administration**: `NewClientTransaction`,
  `NewCancelClientTransaction`, `NewServerTransaction`, `Register*`,
  `Load*`, `All*`.
- **Errors**: unexpected runtime failures go to handlers bound via
  `BindErrorHandler` (e.g. `*ListenerServeError`).

Lifecycle (`sip/element.go`): states `ready → running → closing → closed`.
Operations are admitted via `opsWg`; element-wired component callbacks via
`cbWg` (sealed only during close, so final transaction termination can still
reach components). `Shutdown(ctx)` runs component `Shutdown` hooks in
registration order, then `Close()`. `Close()` sends best-effort CANCELs,
cancels the runtime context, closes the transaction and transport managers,
drains operations and callbacks, then unbinds and closes components in
registration order. An explicit **draining phase does not exist yet** — see
`TODO.md`.

Capabilities (`sip/element_capabilities.go`): `ElementCapabilities`
(methods, option tags, MIME types) merged from `Capabilities` and every
component implementing `Capabilities()`; recompute is
revision-guarded against concurrent registration.

### 5.6 Component model (`sip/element_component.go`)

`ElementComponent` is `any`; `UseComponent` type-switches the optional
interfaces a component may implement:

| Interface | Effect |
| --- | --- |
| `MessageInterceptor` (or any of the four `Inbound/Outbound{Request,Response}Interceptor`) | inserted into the transport interceptor chains |
| `TransactionHandler` (or `Client/ServerTransactionHandler`) | notified of transaction termination |
| `Capabilities() ElementCapabilities` | merged into element capabilities |
| `Shutdown(ctx) error` | invoked by `Element.Shutdown` |
| `io.Closer` | invoked by `Element.Close` |

Element adapters wrap every component callback with callback admission and
the element in the context. Registration order is significant (see §4.1).
Unbind is idempotent; after closing began it is a no-op because shutdown
retains ownership.

`sip.SoftwareIdentity` is the core opt-in component example: an outbound
interceptor stamping configured `User-Agent`/`Server` headers on endpoint
messages, skipping forwarded envelopes; registration is
`elm.UseComponent(sip.SoftwareIdentity{UserAgent: ..., Server: ...})`.

### 5.7 Context propagation (`sip/context.go`)

Three context keys carry the current `Element`, `Transport`, and
`Transaction`. `ContextWithTransaction` also installs the transaction's
transport. Passing `nil` masks an inherited value (used by transports before
intercepting a new inbound message). Typed getters:
`ElementFromContext`, `TransportFromContext`,
`TransactionFromContext`, `ClientTransactionFromContext`,
`ServerTransactionFromContext`.

### 5.8 Provenance and metadata (`sip/message_provenance.go`)

The envelope carries private metadata marks that switch helpers between
**endpoint** and **transit** behavior:

- `MarkForwarded` — the message is a forwarded (proxied) copy;
  `PrepareVia` then only updates the designated local top Via hop (matched
  by recorded branch) instead of adding a new one; `EnsureFromTag` /
  `EnsureToTag` become no-ops preserving dialog identity.
- `SetForwardedViaBranch` / `SetPreserveToTag` — finer-grained designations.

All marks live in `MessageMetadata`: serializable, survive envelope cloning,
and never appear on the wire. `sip/proxy` stamps its own observation metadata
the same way.

## 6. Extension packages

### 6.1 `sip/proxy` (`sip/proxy/`, user guide `docs/proxy.md`)

An inbound component claiming requests that match configured routes and
forwarding them in **stateful** (default) or **stateless** mode.

- `New(routes, opts)` is pure: validates and copies config, binds nothing;
  registration is an explicit `elm.UseComponent(prx)`; one instance may
  serve several elements.
- Routing: ordered `Route` list; per-route targets, branch selection,
  request snapshots and observation `Event`s (`BindEventHandler`,
  `BindSnapshotHandler`).
- Route-level final response resolution (latest rework): pluggable policy
  for when a branch set ends with a final response.
- Recovery: `RestoreRequest` validates a captured `RequestSnapshot`
  against `RestoreBindings` and installs the coordinator dormant until
  `Request.Start`.
- Lifecycle: `Proxy.Shutdown` seals admission and retires owned work across
  all elements; unbind detaches one element only.

### 6.2 `sip/redirector` (`sip/redirector/`, user guide `docs/redirector.md`)

An inbound component claiming requests that match configured routes and
answering them with redirection instead of forwarding: a 3xx response
carrying the route's resolved contacts, or a failure response.

- `New(routes, opts)` is pure: validates and copies config, binds nothing;
  registration is an explicit `elm.UseComponent(rdr)`; one stateless
  instance may serve several elements — the processing element is resolved
  per request from the interception context.
- Per-route `MatchRequest`, `AuthorizeRequest`, `ResolveContacts`, and
  `SelectStatus` callbacks; constant status default 302, supported set
  {300, 301, 302}.
- Policy failures map to responses: authorization 403, no contacts 404,
  resolver error or invalid selected status 500, matched CANCEL 481; ACK
  is never claimed.
- Responses go through `Element.RespondStateful`, so retransmission
  absorption and non-2xx ACK confirmation come from the existing
  transaction layer.
- Lifecycle: `Close` is a one-shot `io.Closer` that seals claiming on all
  elements at once; there is no `Shutdown` hook or request state to drain.

### 6.3 `sip/useragent` (`sip/useragent/`, user guide `docs/useragent.md`)

A self-contained endpoint adding the UAC and UAS roles: outgoing MESSAGE,
OPTIONS, and INVITE operations with bounded authentication retry and redirect
following, plus inbound handling, managed dialogs, sessions, and re-INVITE
updates.

- `New(aor, opts...)` validates and copies configuration and takes ownership of the
  configured endpoint inputs without network I/O. `useragent.Options` embeds
  `sip.ElementOptions` for the owned Element. `Start(ctx)` is the
  one-shot admission point: it tracks transports, attaches configured
  components in order, binds explicit listeners, and starts the private
  Element. Managed runtime work activates only after the startup commit, so
  rollback never serves a managed listener. Empty transport configuration
  selects the built-in UDP transport; no listener is implicit.
- A context canceled before startup admission does not consume the one-shot
  start. Failure after admission seals the endpoint and rolls back owned
  resources. Cancellation during startup rolls back partial work; the
  admission-scope cancellation used after successful startup is bookkeeping
  and does not stop the detached runtime or a live listener.
- Configured components run before the UA's private adapter. Standalone
  proxy and redirector roles keep their semantics there; route predicates
  must be scoped so they do not claim endpoint-local traffic accidentally.
- Operations use ordinary contexts and always run on the owned endpoint.
  There is no borrowed-element registration or per-operation Element
  selection for a UA.
- Inbound routing gives dialogs and owned INVITE/CANCEL correlation priority,
  then applies strict Request-URI identity against the AOR or explicit
  Contact. `MatchLocalRequest` can extend identity on a detached clone but is
  routing, not authorization. `OnUnhandledRequest` is the synchronous
  not-local/no-handler/no-exchange fallback: a final answer or handled result
  consumes; a plain decline passes downstream.
- `Shutdown` seals and drains UA work before shutting down the owned Element
  and resources; `Close` is the forced endpoint seal. Neither transfers
  live sessions or registration bindings to another endpoint.
- The UA owns a private dialog manager. Dialog owns identity, routing and CSeq;
  the receiving Element owns transactions. Session handles opaque offer/answer
  and re-INVITE admission. ACK and CANCEL stay scoped to their exchange. A
  successful Contact refresh changes the remote target, not the route set.
- `sip/internal/dialogcore` owns the per-leg recovery revision. The first
  live commit requires initial ACK handoff to the local transport (UAC)
  or matching ACK receipt (UAS). Overlapping tracked exchanges exclude
  live capture until all finish. `Session.Snapshot` wraps that same
  commit with the original AOR and last advertised local Contact.
  Use direct dialog accessors for observation, not the fallible
  `Dialog.Snapshot`.
- `UserAgent.RestoreSession` installs the inbound route, lookup entries
  and attached session atomically before startup or while running.
  Registration failure rolls back the staged attachment. Startup gates
  network use; admitted startup failure retires restored legs locally.
  ID conflicts are local to the manager. Applications persist snapshots,
  fence competing owners and route traffic to the replacement.
- See [the recovery guide](useragent.md#recovering-a-session-on-a-replacement-endpoint) for the API and
  [the design roadmap](useragent-design.md#8-phases) for deferred work.

### 6.4 `sip/stats` (`sip/stats/`)

`Recorder` implements the element component and transaction-handler
interfaces of the core plus the proxy event-handler contract; `Report()`
returns a JSON-serializable report with Transports, Transactions, and Proxy
counter sections.

### 6.5 `sip/auth` (`sip/auth/`)

Optional basic authentication mechanisms (Digest, Bearer) built on the
consumer-owned `sip.ClientAuthenticator` and `sip.ServerAuthenticator[P]`
contracts declared in the core package. Authentication mechanics are opt-in:
no component is registered automatically, credentials/tokens/account stores
stay with the application, a server authenticator returns a typed principal
instead of inferring identity, and the package never sends, retries, or owns
SIP exchanges. See `docs/authentication.md` for the contract and ownership
model.

## 7. Support packages

- **`uri/`** — `SIP`/`SIPS` (RFC 3261 §19.1 with §19.1.4 equality), `Tel`
  (RFC 3966, `ToSIP` conversion), `Any` (generic, `net/url.URL`-based);
  unified `URI` interface; text/JSON serialization.
- **`pkg/dns`** — SIP-oriented resolver (SRV, NAPTR, A/AAAA with RFC 2782 /
  RFC 3263 ordering) on `codeberg.org/miekg/dns`; `NewCachedResolver` wraps
  any lookup implementation with an opt-in TTL cache (fixed application
  lifetime, not record TTL).
- **`pkg/errclass`** — error classification: `Classify`, `Classes`
  (`closed`, `timeout`, `temporary`, `canceled`, `not found`, `conflict`),
  `Is*` helpers.
- **`pkg/log`** — default `slog` handler chain for dev/console output.

## 8. Internal packages (`internal/`)

- **`errors`** — stdlib replacement: `errors.New`-like constructors plus
  wrapping variants (`Wrap`, `ErrorfWrap`, `JoinWrap`, `JoinPrefixWrap`)
  that record errtrace segments; used repository-wide.
- **`grammar`** — ABNF rules for RFC 3261 / RFC 3966, escaping helpers,
  node cache setup.
- **`shared`** — types shared across packages: `Addr`, `Values`,
  `TransportProto`, `RequestMethod`, `ResponseStatus`, mixin interfaces
  (`Renderer`, `Cloneable`, `Validatable`, `ValidFlag`, `Equalable`),
  `CallbackManager[T]` (ordered bind/unbind callback registry).
- **`syncutil`** — `OrderedList[T]`, `ShardMap[K,V]`, `RWMap[K,V]`.
- **`netutil`** — connection decorators (logging, deadlines, keep-alive,
  auto-close), `HostIP`, address conversion helpers.
- **`ioutil`, `util`, `testutil`** — small IO, misc, and test helpers.

## 9. Development workflow

- **Specs**: `openspec/specs/` — `sip-message-provenance`,
  `sip-non-invite-transactions`, `sip-proxy`, `sip-proxy-recovery`;
  completed changes are archived under `openspec/changes/archive/`.
- **Plans**: `docs/superpowers/plans/` — implementation plans for larger
  reworks.
- **Conventions**: `AGENTS.md` points to `.agents/rules/` (Go base/testing/
  error guides, project conventions, commit-message rules).
- **Tasks**: `Taskfile.yml` (test, lint with `.golangci.yml`, coverage).
- **CI**: `.github/workflows/` — tests, CodeQL.

## 10. Known gaps and deferred work

- **Element draining** — designed as an explicit phase for
  `Element.Shutdown` (admission rules for completion traffic, component registration
  freeze, drain criteria); open questions listed in `TODO.md`.
- **Public facade** — use the component packages directly rather than the
  root package.
- **Endpoint extensions** — REGISTER, UPDATE, offerless re-INVITE, session
  timers, and 100rel/PRACK remain future work.
- **Flow tokens** — `FlowToken` exists but is not used by connection
  management (outbound interface setting, RFC 5626, would be its consumer).
