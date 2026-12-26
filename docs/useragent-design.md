# UserAgent Design

- Date: 2026-11-17
- Status: phases 1-3 and 4A implemented; see the archived proposals
  [add-useragent-invite-sessions](../openspec/changes/archive/2026-11-28-add-useragent-invite-sessions/proposal.md)
  and
  [add-useragent-reinvite](../openspec/changes/archive/2026-12-04-add-useragent-reinvite/proposal.md)
- Scope: new packages `sip/dialog` and `sip/useragent`, and their integration
  with `sip.Element`
- Source discussion: [future-architecture.md](future-architecture.md)
  sections 3, 7, and 8; this document turns the recorded direction into a
  concrete design. It does not finalize anything else recorded there.

See [the user guide](useragent.md) for the current public API. Names for
future work below are illustrative.

## 1. Intent and why

Before the endpoint work, gosip provided protocol mechanics: messages,
transports, transactions, and the `Element` composition root. Applications
could build a proxy or a redirect server, but there was no endpoint role.
Phase 1 added MESSAGE/OPTIONS; phase 2 added the passive dialog core.
Phase 3 added managed INVITE and session lifecycle. Phase 4A added managed
re-INVITE updates on established sessions. The endpoint stack closes
that gap: the UserAgent (UA) combines outgoing client operations (UAC) with incoming
server handling (UAS), a reusable dialog manager handles in-dialog dispatch,
and the UA's session layer provides high-level session operations.

The why is recorded in future-architecture.md: gosip is a composable framework
where standalone roles attach as components, the endpoint owns its composition,
main roles come before SIP extensions, and the UA is the host layer for most
of the planned extensions (100rel, Replaces, tdialog, session timers,
outbound). Its internal boundaries decide
whether those extensions land cleanly later, which is why this design cares
about seams more than about feature count.

## 2. Goals

1. A self-contained endpoint role: one public `UserAgent` owns one private
   `Element`, exposes the operation API directly, and keeps the endpoint's
   inbound adapter private.
2. RFC 3261 UAC/UAS core: outgoing operations (MESSAGE, OPTIONS, REGISTER,
   INVITE with forking), incoming request handling, dialogs, in-dialog
   requests, sessions, and BYE.
3. A high-level operation API: op handles with event callbacks set at
   creation, `First`/`Wait` convenience methods, and cancellation mapped to
   CANCEL.
4. A separate dialog host package (`sip/dialog`) with an optional `Element`
   component for dialog lookup and dispatch, usable without the UA.
5. Session as the primary public abstraction, fully implemented and managed
   by the UA, with offer/answer generation behind an SPI and media entirely
   outside.
6. Replaceable authentication and redirect policies, application ownership
   of published forks, and event subscriptions for dialog lifecycle.
7. Architectural readiness for the extension list (100rel, Replaces, tdialog,
   timer, outbound, GRUU, RFC 3840) without implementing any of them now.

## 3. Non-goals

- Media: no RTP, no SDP parsing or generation in gosip. Message bodies are
  opaque bytes passed to and from application code.
- SIP extensions: not in this design. Only the seams they will need.
- B2BUA as a deliverable. It remains a possible later composition over two
  dialog sets.
- Registrar (the server side of REGISTER), location service, proxy behavior.
- SUBSCRIBE/NOTIFY, PUBLISH, REFER operations in the initial phases. The op
  pattern is method-agnostic and they can be added later.
- Service-Route consumption (RFC 3608): arrives with the Path extension
  group.
- Live attach/detach of the UA while stateful work is in flight.

## 4. Anti-goals

- Burying dialog state inside the UA package: dialog-level extensions would
  then depend on the whole UA, and extracting the layer later would be a
  breaking change.
- Rushing a universal public `Client` abstraction. The layering
  operation-over-transactions stays internal to the UA (future-architecture
  section 3).
- Policy defaults that cannot be replaced or disabled.
- Remounting or privileged access to Element internals: the UA and dialog
  manager use Element's public transaction/transport APIs. Dialog and UA may
  coordinate through the narrow `sip/internal/dialogcore` hooks.
- Any automatic commitment to a media engine.

## 5. Constraints

- Endpoint ownership: explicit construction, explicit one-shot `Start`,
  and public `Shutdown`/`Close`. The UA creates and owns its private Element;
  callers never register the UA with `UseComponent` or select a processing
  element per operation. Optional components supplied in `Options` attach
  inside that owned endpoint before the UA's private adapter.
- Transactions absorb retransmissions and consume non-2xx ACKs. The UA
  matches inbound CANCEL to its initial INVITE; the UAS dialog records
  end-to-end 2xx ACK. The Element send path handles eligible outbound
  CANCEL. Because the UA owns exactly one endpoint, exchange correlation and
  teardown stay unambiguous; a separately constructed standalone component
  still owns its own Element lifecycle.
- Send path: `Element.SendRequestStateful` provides RFC 3263 candidate
  resolution, failover, and transaction confirmation; operations build on it.
- Authentication: `sip.ClientAuthenticator` supplies credentials only; the
  operation is the exchange owner that correlates the challenge and produces
  the retry request with fresh branch and incremented CSeq. Everything works
  without an authenticator attached.
- Redirect following (3xx contacts): bounded by depth, total attempts, loop
  detection, allowed targets, a shared deadline, and trust evaluation before
  credentials are recomputed for a new target. Credentials are never carried
  blindly to another target.
- Capabilities: attached, enabled, advertised, and negotiated are four
  different things; the UA advertises only what is both supported and
  configured (future-architecture section 8).
- Sequencing: main components before SIP extensions.
- Repo conventions: naming rules, `internal/errors` plus `errclass` error
  taxonomy, testing style, and the `task` lint/test gates documented in
  `.agents/rules/` and `.devin/rules/`.

## 6. Approaches considered

### 6.1 Session semantics: what is a session?

| Option | Description | Verdict |
| --- | --- | --- |
| A. SIP dialog only | `Invite` returns a dialog; bodies are opaque and the application negotiates | rejected: session management is a stated goal |
| B. Dialog plus SDP offer/answer | the UA owns typed SDP negotiation state | rejected: drags SDP parsing/generation into gosip |
| C. Managed session with offer/answer behind an SPI | the session knows when an offer or answer must appear; a pluggable provider decides the content | **picked** |

Picked as the middle ground, closer to B: the Session abstraction and its
management are fully implemented in the UA, while offer/answer generation and
media stay outside.

### 6.2 Decomposition: where the dialog layer lives

- A. Single package `sip/useragent` with dialogs as an internal layer.
  Fastest start, but every dialog-level extension would depend on the whole
  UA, and extracting the layer later is a breaking refactor.
- B. Two layers: `sip/dialog` as the dialog host, `sip/useragent` on top.
  **Picked.**
- C. Dialogs in core `sip` next to transactions. Rejected: the criterion is
  who consumes the feature, not which RFC defines it. Transports and
  transactions serve every role; dialog state serves only UA-like roles
  (UA, later B2BUA). Core would also balloon.

### 6.3 Operation API shape

- A. Blocking call: `sess, err := ua.DoInvite(...)`. Simple, but hides forking,
  early dialogs, and additional confirmed sessions.
- B. Event-only op: subscribe after creation. Full visibility, but there is a
  subscription race against the first responses, and ceremony for simple
  calls.
- C. Hybrid op handle: callbacks set in the options at creation (no race),
  `First`/`Wait` convenience, `Cancel`. **Picked.** Covers both "just make
  the call" and per-fork control for B2BUA-style applications.

### 6.4 Implementation order

- A. Operation skeleton on simple methods first (MESSAGE/OPTIONS), designed
  INVITE-shaped, then dialog core, then the INVITE vertical, then
  registration. **Picked.**
- B. Dialog core first. Solid foundation first, but long without user value
  and the contract is designed without a live consumer.
- C. INVITE vertical first. Core value first, but the hardest part (forking,
  CANCEL races, late 2xx, ACK ownership) with the least infrastructure.

Option A carries an explicit caveat: the op pattern must be designed for
INVITE from day one (op handles, creation-time event callbacks,
`First`/`Wait`), with MESSAGE merely as its first consumer.

## 7. Design

### 7.1 Package layout

```text
sip/dialog       Dialog FSM and Manager; usable standalone or owned by a UA.
sip/useragent    UserAgent endpoint: operations, endpoint policy, sessions.
```

Import direction is strictly downward: core `sip` never imports `dialog`;
`dialog` never imports `useragent`. Extensions pick their host layer (100rel
and Replaces target `dialog`; outbound targets transport plus the UA
registration hooks).

`Dialog` itself is never registered with `UseComponent`. In phase 3 a UA
creates and owns its `dialog.Manager` and its internal session coordination.
The manager owns registered dialogs; a separate manager can also be used as
an `Element` component without a UA. Neither owns the Element it uses.

### 7.2 `sip/dialog`: scope

The passive phase 2 dialog core implements RFC 3261 section 12:

- `DialogID` (Call-ID, local tag, remote tag) and matching of incoming
  requests and responses to dialogs.
- Dialog FSM: early, confirmed, terminated, with the confirmed-on-2xx and
  early-dialog tracking rules.
- Route set, remote target, and CSeq tracking for both directions.
- Building and dispatching ordinary in-dialog requests via `Dialog.DoRequest`.
- Preparing and retaining the initial INVITE 2xx ACK on the original UAC
  leg. Standalone callers use `Dialog.SendAck` for both send and replay.
- The host contract for dialog-level extensions: detached snapshots,
  events, and explicit actions, never exported mutable state. The exact hook
  set is left to the builder; 100rel (RSeq/RAck state, PRACK correlation)
  and Replaces (matching by the Replaces header, early versus confirmed
  rules) are the pressure tests.

What `dialog` deliberately does not do: forking policy, authentication,
redirect handling, offer/answer, registration. Those are UA concerns.

#### Phase 3: Dialog FSM and manager

- The manager registers dialogs by role-relative `dialog.ID`. The UA-owned
  manager is scoped to the UA's one private endpoint. A standalone manager
  may still share its registry across its own explicit attachments when an
  application mounts it directly. Separate managers have separate registries.
- After transaction lookup, an owned request reaches `Dialog.RecvRequest`
  using a server transaction on the receiving Element, or no transaction
  for a matching 2xx ACK. Responses use that same server transaction.
  CANCEL, mismatched ACK, and lookup misses fall through unchanged.
- Both dialog constructors take a `dialog.RequestAttemptProducer`; a SIP
  Element satisfies that interface. `RegisterDialog(d)` does not change the outbound
  producer, nor does ingress on a different endpoint. Standalone UAS
  callers that need Timer L observation supply the exact transaction as
  `dialog.RegisterOptions{InitialServerInviteTransaction: tx}` at registration.
  A matching ingress ACK does not require this option. `UnregisterDialog(d)`
  detaches the live dialog without terminating it or sending SIP, and it
  cannot detach a route already claimed for closing. `LookupDialog(id)`
  finds a dialog by ID in that manager.
- The dialog validates CSeq and handles protocol actions. It sends 200 for
  BYE and terminates, 500 for lower CSeq, 405 with Allow for known unsupported
  methods, and 501 for unknown methods.
- `Dialog.Terminate(ctx, cause)` is the single public termination action.
  It attempts one bounded BYE on a registered confirmed dialog and
  otherwise ends locally. It never sends CANCEL or decides an initial
  INVITE response. The optional cause is recorded separately from the
  outcome error. Cancellation after admission stops only the caller's
  wait; forced shutdown uses a private local transition.
- Bind one observer on `Dialog` for typed confirmation, first-matching-ACK,
  and termination lifecycle events. Observers see committed outcomes in commit
  order and do not answer requests or block protocol work. Events committed
  before binding replay once in commit order before future events, so a late
  observer receives the committed terminal result after any earlier lifecycle
  events. Provisional progress belongs to the INVITE exchange.
- The manager automatically retires terminated dialogs without waiting for
  application observers. On shutdown it requests graceful BYE for confirmed
  dialogs and ends any remaining dialogs locally; initial INVITE policy
  stays with its owner. UAS local BYE waits for matching ACK or observed
  normal Timer L expiry of the initial INVITE server transaction; there is
  no separate idle watchdog. A UA-managed UAC dialog awaiting its initial
  ACK admits no ordinary send or BYE until ACK.

### 7.3 `sip/useragent`: endpoint shape

UserAgent construction and startup:

```go
opts := useragent.Options{
    Contact:        contact,  // optional; INVITE falls back to AOR
    Authenticator:  auth,     // optional, sip.ClientAuthenticator
    RedirectPolicy: policy,   // optional, bounded 3xx follower
    Negotiator:     neg,      // optional, default offer/answer SPI
    OnInvite:       func(ctx context.Context, inv *useragent.IncomingInvite) {},
    OnMessage: func(ctx context.Context, msg *useragent.IncomingMessage) error {
        return msg.Respond(ctx, sip.ResponseStatusOK)
    },
}
opts.Transports = []sip.Transport{tp}
opts.Listeners = []useragent.ListenerConfig{{Protocol: "UDP", Address: "127.0.0.1:5060"}}
ua, err := useragent.New(aor, opts)
if err == nil {
    err = ua.Start(ctx)
}
```

- `New` validates and copies configuration, performs no network I/O, and on
  success takes ownership of configured endpoint inputs. Empty transport
  configuration selects the built-in UDP transport; listeners are explicit
  and never implicit.
- `Start` is one-shot. Pre-admission cancellation does not consume it;
  failure after admission seals the endpoint and rolls back owned resources.
  Startup tracks transports, attaches configured components in order, binds
  listeners, and starts the private Element. Cancellation during startup is a
  startup failure and rolls back partial work; the admission-scope cancellation
  used after successful startup is bookkeeping and does not stop the detached
  runtime or a live listener.
- The public UA no longer implements the component registration seam.
  Internally it installs a narrow private adapter after configured
  components. Optional proxy/redirector or application components keep their
  standalone behavior, but their matchers must be scoped so they do not claim
  endpoint-local traffic accidentally.
- The UA delegates inbound dialog work to its private manager before
  standalone-method dispatch. Standalone dialog consumers can still mount a
  separate manager directly. `BindDialogHandler` accepts a `DialogHandler`
  (`DialogHandlerFunc` adapts a function) and runs once per public branch
  before its route or events become visible, not again on early-to-confirmed
  promotion.
- Inbound dispatch gives dialogs and owned CANCEL correlation priority, then
  matches standalone requests by exact Request-URI equality with the AOR or
  effective Contact (explicit or derived at startup). `MatchLocalRequest`
  can extend this identity on a detached clone; matching is not
  authorization. `OnUnhandledRequest` is the
  synchronous fallback for not-local, no-handler, and no-exchange cases: a
  committed final or handled result consumes; a plain decline passes
  downstream.
- `Shutdown(ctx)` stops new work, drains INVITE exchanges and closes
  confirmed dialogs through the manager while their routes still work, then
  shuts down the private Element and owned resources. `Close()` is the forced
  endpoint seal and does not start another graceful UA BYE, although Element
  transaction cleanup may make its documented best-effort cancellation.
  Both lifecycle operations stop registration maintenance locally. Neither
  removes bindings at the registrar; explicit `Binding.Unregister` is
  required when remote removal is part of the application shutdown flow.
- The UA owns its dialog manager. If replacement becomes useful, prefer a
  factory creating one fresh implementation per owner, behind a small
  host-defined SPI; do not borrow a shared live manager implicitly. See
  [framework integration contracts](future-architecture.md#7-framework-and-public-integration-contracts).

### 7.4 Operations (UAC)

```go
op, err := ua.DoMessage(ctx, target, useragent.MessageOperationOptions{
    Body:        []byte("hello"),
    ContentType: "text/plain",
})
res, err := op.Wait(ctx) // final response envelope, or error
```

- Every operation returns an op handle created with its options; event
  callbacks are set in those options, so there is no subscribe-after-start
  race. `Wait(ctx)` resolves with the final outcome; `Cancel(ctx)` maps to
  CANCEL where the method allows it.
- Canceling the operation context ends application waiting. Its INVITE owner
  still completes bounded CANCEL and late-2xx cleanup; non-INVITE
  cancellation never sends CANCEL. Canceling only a Wait/First context does
  not cancel the operation.
- One logical operation may chain several transactions: the initial request,
  an authentication retry after 401/407 (fresh branch, incremented CSeq, new
  credentials from the authenticator), and redirect hops within the
  redirect policy limits. DNS and transport failover stay inside the
  element send path and are never conflated with these logical retries.
- Operations send statefully through `Element.SendRequestStateful`;
  stateless sending remains an element-level escape hatch.

INVITE additionally exposes forking:

```go
op, err := ua.DoInvite(ctx, target, useragent.InviteOptions{
    Offer: offer,                               // useragent.Body for early-media calls
    Negotiator: myNeg,                          // optional; falls back to UA default
    OnProgress: func(ctx context.Context, res *sip.ResponseEnvelope) {},
    OnEarlyMedia: func(ctx context.Context, d *dialog.Dialog, answer useragent.Body) {},
    OnSession: func(ctx context.Context, s *useragent.Session) {},
})
sess, err := op.First(ctx) // first confirmed session, ACK already sent
res, err := op.Wait(ctx)   // response observation ended; sessions may stay open
```

- One INVITE operation may observe zero or more early dialogs and publish
  zero or more sessions. An early dialog has no Session. A usable 2xx
  confirms the same Dialog if it already exists, or creates a confirmed
  Dialog directly; a repeated 2xx for that fork does not create another
  dialog. Only after sending ACK does the operation publish its Session.
- An offered INVITE may exchange media before confirmation. `OnEarlyMedia`
  exposes the first eligible tagged 183 answer preview and the same
  `Dialog` per branch. Attach application resources to that branch and
  observe its sticky `Done`. A conversation can end through `Cancel` on
  the original INVITE and never create a Session, or continue on the same
  Dialog once 2xx and ACK complete. Do not restart media on repeated
  responses, and do not inherit another fork's resources. Delivery is
  asynchronous: the preview can be queued while the branch is early and
  handled later. Check `Dialog.Done` before starting media. For this slice
  use bodyless `Ringing` followed by `Progress` for the preview; an earlier
  provisional carrying a different session description is outside the
  tagged-183-only contract.
- Keep every usable confirmed fork; `First` only observes the first session
  and does not cancel branches. The application can inspect `Sessions()` and
  close any leg independently. Cancelling the operation does not close
  published sessions: a newly confirmed late branch is ACKed then closed
  with BYE without being published. No CANCEL is sent for an accepted
  transaction.
- While observing responses, the UA retains the original leg per INVITE
  attempt and `dialog.ID`. A repeated 2xx automatically sends a fresh copy
  of that leg's prepared ACK, even after session termination and manager
  removal. Replay neither renegotiates nor republishes the session. The
  observation window is independent of session lifetime and is not restored.

### 7.5 Incoming handling (UAS)

```go
// Inside the handler passed as Options.OnInvite:
inv.Ringing(ctx)                                    // 180
inv.Progress(ctx, useragent.ProgressOptions{Body: answer}) // 183 before Accept
inv.OnCancel(func() {})                             // caller sent CANCEL
sess, err := inv.Accept(ctx, opts...)               // 2xx; body via SPI or options
inv.Decline(ctx, sip.ResponseStatusBusyHere)        // alternative: 486 and similar
```

- `Accept` stages the branch and session before sending 2xx. Confirmation
  is observable after a successful send, not after ACK. The INVITE exchange
  retransmits 2xx until the dialog records matching ACK or the window ends.
  An immediate ACK followed by BYE can close the session before `Accept`
  returns; `Session.Done()` still exposes that closure.
- `Progress` with a body requires an offer in INVITE. `Accept` reuses the
  answer from the first successful preview send on this branch, not a
  second negotiation.
- A CANCEL matching a live INVITE transaction receives 200 independently.
  If it wins before the final response, INVITE receives 487. After a final
  response it does not change the INVITE result or close a session.
- OnMessage and OnOptions handlers receive the request plus a responder
  that can send any status. OPTIONS is auto-answered from advertised
  capabilities unless `OnOptions` overrides it or `DisableOptionsAutoAnswer`
  is enabled; handlers take the existing `RequestHandler` signature and a
  retained responder.
- The session observes dialog termination to commit its own result; it
  does not implement inbound BYE. Custom outbound requests use the dialog's
  routing and CSeq. Event subscriptions do not override inbound responses.
  Managed re-INVITE uses `Session.DoReInvite` and `OnReInvite`; UPDATE is not
  implemented.

### 7.6 Sessions and the offer/answer SPI

```go
// Body is an opaque message body with its content type.
type Body struct {
    Data        []byte
    ContentType string
}

type OfferAnswerNegotiator interface {
    // MakeOffer supplies the offer for an initial INVITE.
    MakeOffer(ctx context.Context) (Body, error)
    // MakeAnswer supplies the answer to a remote offer on this branch.
    MakeAnswer(ctx context.Context, id dialog.ID, offer Body) (Body, error)
    // OnAnswer validates a remote answer on this branch.
    OnAnswer(ctx context.Context, id dialog.ID, answer Body) error
}
```

- Each Session wraps the same Dialog throughout its lifetime, starting
  from a confirmed branch.
  An INVITE can create zero or many early dialogs and zero or many
  independent sessions; a dialog can exist without a session.
  `SessionManager` owns active associations and retires closed sessions;
  it does not look up SIP requests or replace Dialog routing.
- The session layer knows when the protocol requires an offer or answer;
  the provider decides the content. Bodies stay opaque to gosip.
- The negotiator SPI serves the initial INVITE exchange only; session
  updates carry application bodies directly. A nil negotiator passes
  explicit bodies through unchanged and generates nothing.
- In phase 3, `Session.Terminate(ctx, cause)` forwards the cause to
  `Dialog.Terminate`, also used by `Manager.Shutdown`. `Session.DoRequest`
  delegates to `Dialog.DoRequest`. Inspect party identities and dialog
  state through `Local()`, `Remote()` and `State()` on `Session.Dialog()`.
  `Done()` stays closed after
  termination. After completion, `Terminate` returns the committed
  result. To observe it, use
  `Session.BindEventHandler(SessionEventHandler) (unbind func())`; each
  subscription receives the result once, even if the session already
  ended before `Accept` returned. Ordinary closure reports nil. `Done` is
  closed before callback delivery. A canceled waiter returns its context
  error without changing that result. There is no public result getter.
- Phase 4A handles explicit offers via `Session.DoReInvite` and the opt-in
  `OnReInvite` handler. It keeps the existing session, serializes negotiations,
  and handles glare without automatic retry. It does not add a session-update
  event or extend the initial-INVITE negotiator.

### 7.7 Managed registration

Client registration is split between the shared `sip/registration` package
and the user-agent endpoint:

- A standalone registration is constructed as
  `registration.New(elm, aor, contact, registrar, registration.Options{...})` and started explicitly
  with `Registration.Start(ctx) error`. This admits asynchronous work, not
  a SIP result. Cancellation before admission leaves startup retryable;
  after admission the registration owns the exchange. It borrows the supplied Element; `Stop`
  and manager lifecycle operations never close that Element.
- `registration.Manager` is optional. Applications that need lookup or
  coordinated shutdown track a registration before `Start`; lookup keys are
  the configured AOR and registrar URI, not a resolved or redirected target.
- The user agent owns its private registration manager because it owns the
  private Element and endpoint lifecycle. This manager is not an Element
  component: a standalone registration may borrow the same style of Element
  without becoming endpoint-owned state.
- Configured `Options.Registrations` are admitted after successful UA
  startup without making UA startup wait for registrar outcomes. Dynamic
  `ua.DoRegister` is the only registration path with a UA operation handle;
  that handle describes only the initial exchange. Its caller context and
  `Cancel` can cancel that exchange until settlement, independently of event
  delivery. Neither controls subsequent maintenance.
- `UserAgent.RestoreRegistration` reserves the endpoint AOR and original
  registrar under the lifecycle lock. Configured entries reserve their
  keys even before startup. Only staged restores are visible to lookup
  before startup. The UA alone can start managed handles: it arms staged
  maintenance at startup commit or starts a running restore before lookup
  can observe it. Stopping a staged handle removes its entry synchronously
  and permits the same registrar to be restored again. Startup rollback
  stops staged handles without traffic.
- Event subscriptions replay current binding state before future committed
  events, so observers do not need the initial response to reconstruct
  state.
- Refresh defaults to half the granted lifetime: a 120 second grant schedules
  refresh near 60 seconds. Refresh failure does not extend the existing
  expiry; bounded recovery applies only to retryable failures.
- `Registration.Snapshot` commits one revision for the shared REGISTER
  sequence, not one per Contact. An in-flight exchange or unresolved new
  binding prevents a partial commit. Distinct retired Contacts accumulate
  as removal records for the sequence until reused. An all-removed commit
  is terminal for recovery. Registration binding defaults are stored
  separately from the initial binding so later additions keep automatic
  package or configured defaults after that first binding is removed.
- Snapshot-handler delivery is latest-only recovery state, not a complete
  event FIFO: a new subscription replays the latest stable commit, and a
  slow subscriber may skip intermediate revisions because newer commits
  replace unclaimed pending state.
- `registration.Restore` reconstructs dormant bindings and their independent
  absolute deadlines, not transactions or live flows. Startup rechecks
  expiration even in manual mode. Expiry does not cancel a future automatic
  retry, including one extended by Retry-After: resume waits for it while
  immediate policy starts maintenance now; manual bindings remain silent.
  The application supplies persistence, exclusive ownership and reachable
  Contacts. See the
  [recovery guide](useragent.md#saving-and-restoring-registrations).
- Stop, Close, and Shutdown seal maintenance locally. They do not implicitly
  deregister at the registrar; remote removal is an explicit
  `Binding.Unregister` exchange.
- SIP Outbound instance-id/reg-id, Service-Route consumption, GRUU, and the
  server-side Registrar remain deferred extension work.

### 7.8 Extension readiness (seams, not implementations)

Where each planned extension plugs in:

- 100rel (RFC 3262): reliable provisional state lives with the INVITE
  operation and early dialogs in `sip/dialog`; PRACK runs as in-dialog
  transactions; offers in reliable 1xx surface at the negotiator SPI.
  Phase 3 boundary: 100rel/PRACK is the dedicated next early-media
  follow-up for reliable provisional offer/answer and offerless calls;
  phase 3 supports only previews for offered INVITEs, not advertised
  100rel. RTP/SDP stay with the app.
- Replaces (RFC 3891): dialog matching by header in `sip/dialog`; early
  versus confirmed rules; an authorization hook; teardown coordination on
  the accepting side.
- tdialog (RFC 4538): dialog existence query on the `sip/dialog` host.
- timer (RFC 4028): session refresh rides the phase 4 update machinery,
  with refresher-role policy as a replaceable piece.
- outbound (RFC 5626): flow runtime stays transport-level per
  future-architecture section 8; the UA side needs registration extensions
  for instance-id and reg-id later.
- GRUU (RFC 5627): contact parameters on REGISTER plus dialog usage; the
  registrar side is separate.
- RFC 3840: feature-tag advertisement via UA options; follows the
  capabilities four-way distinction.

### 7.9 Errors

- Domain classes `useragent.ErrClass` and `dialog.ErrClass`, following the
  `proxy.ErrClass` precedent.
- Sentinels as `errors.Error` constants per the project guide, with classes
  for operation outcomes (canceled, declined, authentication failed,
  redirect limit reached, and similar). The exact taxonomy is the
  builder's, within those rules.

### 7.10 Testing

- Black-box tests in `useragent_test`/`dialog_test` packages, two elements
  over loopback using the existing `siptest` utilities.
- Table-driven cases; race scenarios (forking, CANCEL versus 2xx, glare,
  late 2xx) with deterministic timing injection.

### 7.11 Dialog and session recovery

Direct dialog accessors replace aggregate observation. `Dialog.Snapshot`
is now fallible: neither early state nor the unversioned confirmation
event is a recovery point. A confirmed UAC needs successful initial ACK
transport handoff (`Dialog.SendAck` for standalone callers), not proof of
peer receipt. A UAS needs a matching ACK. Restore retains acknowledgment
evidence, not the ACK message or a retransmission schedule.

`dialogcore` stamps the revision and UTC commit time once per leg change.
While requests, re-INVITE negotiation or close overlap, live capture
returns `dialog.ErrSnapshotUnstable`. Changes can share one commit when
the last hold clears. A terminal commit records the reason, not live
errors, and cannot be restored. `SessionSnapshot` adds a format version,
the original AOR and the local Contact frozen for that commit, not a
second revision. Neither reading nor restoring advances the revision.

`UserAgent.RestoreSession` calls `dialog.RestoreDialog` with the private
Element. Under the lifecycle lock it rechecks admission and stages the
session. Route registration makes both lookups and the attached session
visible together. Cancellation detected before registration or an occupied
ID rolls back the staged entry without disturbing another owner. Restore
does not signal, invoke setup callbacks or publish historical events.

Admission is open before `Start` and while running, not during startup
(`ErrNotStarted`) or after sealing (`ErrClosed`). A pre-start leg supports
lookup and subscriptions. Both session and direct dialog paths gate sends
and CSeq allocation until startup commits. Startup rollback or pre-start
teardown retires the leg without BYE. Running legs follow normal shutdown.

`TestSession_Recovery_Integration` checks a JSON round trip across endpoints
with different AORs and Contacts. The restored UAC sends BYE to the refreshed
target through the saved route with the next CSeq. The UAS peer explicitly
addresses the replacement; its re-INVITE gets the replacement Contact and
its BYE gets 200. This does not establish automatic rerouting or crash
consistency. A crash between wire activity and durable storage can leave
the last saved revision stale. Duplicate detection is manager-local;
the application owns freshness, fencing, identity, authentication, media
and reachability. See the [migration guide](useragent.md#migrating-dialog-callers).

Recovering an in-flight initial INVITE requires a separate design for
correlating transaction snapshots, preserving retransmission deadlines,
and restoring prepared ACKs for forked 2xx responses. See the
[recovery contract](future-architecture.md#snapshot-and-restore-contracts).

## 8. Phases

1. **Operation skeleton (MESSAGE/OPTIONS).** The useragent component, the
   op handle pattern (INVITE-shaped), DoMessage/DoOptions operations with
   authentication retry and redirect policy, OnMessage/OnOptions handling,
   OPTIONS auto-answer. Exit: end-to-end MESSAGE between two elements,
   including auth-retry and redirect tests.
2. **`sip/dialog` core.** IDs and matching, FSM, route set, CSeq, in-dialog
   requests, 2xx ACK. Exit: dialog tests against the transaction layer;
   the extension hook surface pressure-checked against 100rel and
   Replaces on paper.
3. **INVITE vertical and component composition.** Add the UA-owned,
   standalone-capable `dialog.Manager` for inbound dialog dispatch and
   registry lifecycle.
   Drive dialog events from the FSM, add BindDialogHandler, and compose it
   with `InviteOperation` (`OnSession`/`OnEarlyMedia`/`First`/`Wait`/`Cancel`),
   `OnInvite` (`Ringing`/`Progress`/`Accept`/`Decline`/`OnCancel`), and the
   UA's internal SessionManager.
   Include BYE in both directions, the SPI and pass-through negotiator,
   keep-all fork publication, UAS 2xx retransmissions and late-2xx ACK
   replay, and tagged 183 early media with CANCEL-only and same-branch
   confirmation coverage.
   Exit: standalone dialog dispatch without a UA, fallthrough on a lookup
   miss, and a two-endpoint UA call flow with ACK/BYE, fork, decline,
   CANCEL and late-2xx coverage.
4. **Session updates.** Phase 4A shipped offered re-INVITE: `Session.DoReInvite`
   and the opt-in `OnReInvite` handler, serialized negotiation, glare per
   RFC 3261 section 14.1 without automatic retry. Remaining update
   extensions are deferred: UPDATE, offerless re-INVITE,
   application-selected Contact changes, automatic retry, and session
   timers.
5. **Registration.** Basic outbound client registration is implemented by
   shared `sip/registration` state plus UA-managed configured, dynamic and restored
   registrations: confirmation, refresh scheduling, bounded recovery,
   explicit removal, events, and lifecycle sealing. SIP Outbound,
   Service-Route, GRUU, and server-side Registrar support remain follow-up
   work.

Phases 1-3 and 4A carry the core value; the rest follows. Each phase lands
through the repo's plan-first workflow with its own task breakdown.

## 9. Left to the builder

- Final type, function, and field names; the shape of the options structs
  (follow the `New(..., opts ...Options)` pattern of proxy and redirector);
  event payload types.
- Dialog FSM granularity and any timers beyond the transaction timers.
- The dialog-level host contract surface (snapshots, events, actions) validated
  against 100rel, Replaces, and tdialog needs.
- Detailed per-fork provisional correlation and late-2xx bookkeeping.
- Additional method support and extension-specific policies beyond phase 4A.
- Error sentinels and classes per phase.
- The concurrency contract per public interface: state scope, ownership,
  callback reentrancy, deadlines, and cleanup, following the
  future-architecture section 7 minimums.
- The test plan per phase, including deterministic timing for race cases.
- Deferred post-4A update extensions and extension-specific timeout policy.

## 10. Calls made without the user, review these

1. `OfferAnswerNegotiator` operates on opaque bytes plus content type; a
   pass-through negotiator is the default.
2. Fan-out is keep-all: the application owns each published fork; First
   does not choose a winning leg.
3. OPTIONS is auto-answered from advertised capabilities unless an
   OnOptions handler is set.
4. Registration refresh defaults to half the expiry.
5. Package names `sip/useragent` and `sip/dialog`; the role type is
   `UserAgent` (distinct from the `User-Agent` header,
   `sip/header.UserAgent`).
6. Operations always send statefully; stateless sending stays an
   element-level escape hatch.
7. The UA-level UAS shape (OnInvite/OnMessage handlers, responder objects)
   was proposed during the discussion and not objected to; treat as mine.
8. Registration ownership is split rather than embedded in the endpoint
   adapter: `sip/registration` owns binding state and maintenance, while the
   UA owns a private registration manager for its configured, dynamic and restored
   registrations.
