# Design

## Context

Dialogs already serialize mutable state behind one core mutex and deliver lifecycle events asynchronously in commit order. The current `dialogcore.Snapshot` is only an infallible detached observation: it has no revision, no validation contract, no restorability boundary, and no way to distinguish a stable confirmed leg from early, pre-ACK, in-flight, or terminal state. User-agent sessions are created only by INVITE operations or accepted inbound INVITE branches, and visibility is tied to those establishment paths.

Recovery must resurrect exactly the same confirmed dialog leg after process loss without replaying its initial INVITE, ACK, callbacks, or transactions. It must not make networking, storage durability, media, authentication, or application identity recovery implicit.

## Goals / Non-Goals

**Goals:**

- Separate ordinary detached observation from fallible recovery capture.
- Serialize enough stable routing, identity, role, counter, and termination state to continue dialog sequence rules after explicit restore.
- Define when a confirmed UAC or UAS leg is stable enough to publish or restore.
- Publish snapshot commits asynchronously, in FIFO order per dialog, without letting storage or subscriber backlog block SIP processing.
- Restore a user-agent session atomically with route registration and lookup visibility, with complete rollback on failure.
- Keep recovery explicit, inspectable, versioned, and independent of any storage implementation.

**Non-Goals:**

- No durable storage interface, persistence implementation, fencing service, or durability guarantee.
- No recovery of in-flight transactions, passive late-response observer windows, media state, authentication state, or network reachability.
- No replay of initial INVITE, initial ACK, historical callbacks, lifecycle events, or old transactions.
- No synthetic historical events after restore.
- No legacy snapshot compatibility layer.
- No automatic overwrite or reconciliation of conflicting dialog or session registrations.

## Decisions

### Observation and recovery capture are separate APIs

Read live dialog state through `ID()`, `Role()`, `State()`, `Local()`, `Remote()`, `LocalCSeq()`, `RemoteCSeq()`, `RemoteTarget()` and `RouteSet()` in every lifecycle phase. Each accessor is concurrency-safe; separate calls need not reflect the same commit. Mutable results are independent deep copies. Use `Session.Dialog()` rather than duplicating these accessors on `Session`. `Dialog.Snapshot() (*Snapshot, error)` is now a recovery capture: it validates that the dialog is currently stable and returns an independently cloned versioned object, or an inspectable error when no capture is possible. `(*Snapshot).Restorable() bool` is a preliminary classification only; it is not a substitute for full validation during restore.

Rationale: a fork check needs only `dlg.State()`, not a copy of every route and party. A second aggregate observation type would duplicate snapshot fields without providing a recovery contract.

Alternative considered: an aggregate read could give callers a consistent set of fields even during an exchange. The current fork checks do not need that guarantee, so we avoid adding a second aggregate type.

### Versioned capture is a value object with no live dependencies

Version 1 is serializable as JSON and contains only detached data: `Version`, `Revision`, `Time` (the commit time, not the read time), dialog `ID`, tags, Call-ID, role, state, local and remote parties, route set, remote target, both local and remote CSeq values with explicit uninitialized representation where needed, `InitialInviteCSeq`, `Acknowledged`, and `TerminationReason`. It does not contain producers, transactions, callbacks, credentials copied from exchanges, or Go error values.

Rationale: recovery data must be safe to serialize, compare, and store without carrying process-local object graphs or secrets. Commit time and revision describe the state transition that made the snapshot current, rather than a later read that might falsely appear newer.

Alternative considered: serialize termination errors opaquely. Rejected because errors are process-local, may wrap sensitive details, and are not needed to preserve routing or sequence behavior; only the termination reason is normative.

### Stable capture begins only after initial acknowledgment evidence

`Dialog.DoRequest(ctx, method, opts...)` and `Dialog.SendAck(ctx context.Context, opts ...RequestOptions) error` own construction and dispatch. Remove public `Dialog.NewRequest` and `Dialog.NewAck`: handing a mutable request to the application separates CSeq allocation from ordered sending and exchange tracking. Keep `sip.NewRequest` as an internal building block. `dialog.RequestOptions` exposes `MaxForwards uint`, `Headers sip.Headers`, `Body []byte` and `RPort bool`, not identity, sequence, branch or transport overrides. Clone the headers and body and validate them before allocating CSeq or producing attempts. Require a valid Content-Type in Headers for nonempty bodies. Reject protected headers, including compact names and case variants, rather than silently overwriting them.

At UAC creation, copy only the initial INVITE's Authorization and Proxy-Authorization values in addition to existing dialog state. Do not retain whole establishment messages in the dialog. Standalone and managed initial ACKs use one per-leg preparation path. Serialize first preparation, retaining a detached ACK only after successful construction. Send an independent copy through the bound `RequestAttemptProducer` and `RequestAttempt.DoStateless` without allocating a CSeq, creating a transaction or awaiting a response. Do not hold the dialog state lock across I/O. Keep the prepared ACK on send failure; subsequent calls must omit options. Only the first successful transport handoff can stabilize a confirmed UAC.

Only the first successful local send commits initial ACK evidence. That evidence proves transport handoff, not peer receipt. Construction, direct standalone sends through `Element`, and failed or invalid attempts neither establish nor revoke prior ACK evidence. The managed `UserAgent.DoInvite` path shares the same successful-send state transition internally; there is no public state marker, and managed gates cannot be bypassed.

A UAS dialog becomes stable only after the matching initial ACK is accepted. Timer L expiry is timeout evidence for teardown, not stability evidence.

For a repeated initial 2xx, the standalone caller invokes `SendAck(ctx)` on the original dialog; the managed response observer triggers replay internally for its own fork. The standalone response handler retains the original dialog handle per fork while observing the INVITE; the UA observer retains the branch independently of session registration. Replay does not require a manager lookup or a live registration. Retain the original ACK across target refresh and termination for replay without reconstructing it, reopening the dialog or changing recovery state. Termination permits replay only, not new preparation. Neither credentials nor the replay cache enter snapshots. Restored dialogs cannot send historical ACKs. Re-INVITE ACK handling remains separate.

Rationale: before those points, loss of process state can leave the peer and recovered endpoint with incompatible expectations about whether confirmation completed. The send API is the narrowest boundary that can observe standalone transport handoff without trusting a separate caller assertion.

Alternative considered: treat 2xx processing or ACK construction as sufficient. Rejected because neither proves initial acknowledgment reached the transport. Also considered a separate caller-controlled marker; rejected because it can diverge from the actual send. A new UAS event was also rejected because the existing matching-ACK commit is already the correct semantic boundary.

### Restore creates a fresh detached unregistered dialog

In package `dialog`, `RestoreDialog(attempts RequestAttemptProducer, snap *Snapshot) (*Dialog, error)` validates the attempt producer and snapshot, including typed-nil producer detection, and returns a fresh detached dialog with restored ordinary state. `attempts` is the existing `RequestAttemptProducer` dependency accepted by `NewUAC` and `NewUAS`. Restore does not call it, send or replay any message, install callbacks, register routes, or attach old transactions. Registration remains a separate `Manager.RegisterDialog` operation, and ID conflicts are detected only by the target manager at registration time.

Validation rejects malformed data, unsupported versions, inconsistent identity or role orientation, missing or incoherent routing data, invalid or wrapping counters, and role/acknowledgment inconsistency. It rejects early or pre-ACK captures, unfinished managed ordinary sends, BYE or re-INVITE in-flight state, and terminal captures as restorable input while still allowing terminal captures to be decoded and inspected. Rejection uses inspectable errors; there is no fallback to stale data.

Rationale: restore is a local reconstruction primitive. Network ownership and routing side effects belong to explicit registration so the caller can coordinate externally driven standalone work and handle conflicts at the manager boundary.

Alternative considered: registration inside restore. Rejected because it hides side effects, makes rollback semantics ambiguous, and prevents use of a restored object for validation or inspection before registration.

### Restored ordinary state preserves SIP sequencing exactly

The restored dialog preserves the next local CSeq without wrapping, the remote CSeq used for stale inbound rejection, the route set and strict/loose route behavior, remote target, and target-refresh behavior. A restored UAS or UAC rejects stale inbound ordinary requests exactly as the live dialog would have. There is no special post-restore grace window.

Rationale: sequence continuity is the central reason to restore the same dialog rather than establish a new one. Any reset or compatibility exception would create ambiguous wire behavior.

Alternative considered: conservative acceptance of repeated inbound requests after restore. Rejected because transaction deduplication and dialog CSeq validation are separate; weakening dialog validation can misorder application-visible requests.

### Only stable commits are published

A dialog publishes its first stable snapshot when it becomes restorable, then publishes each changed stable commit. Relevant changes include remote or local CSeq advancement, a rejected re-INVITE that changed CSeq, and target refresh. Under the dialog lock, track outstanding managed exchanges from admission through completion, including required ACK work. Accumulate changes while busy; only the last completion can publish a new stable state. Standalone callers coordinate exchanges outside the stack themselves. Passive replay windows alone do not block capture.

Stamp the new revision and time at commit, not on delivery. Reads, retransmissions and restore neither publish nor change these fields. The next commit increments the saved revision. Termination supersedes unfinished work and publishes one final non-restorable snapshot with its reason, distinguishing forced manager close from BYE. Detach is not termination and produces no deletion event.

Rationale: subscribers need a monotonic sequence of recoverable states plus a terminal tombstone. Publishing unstable states would encourage invalid recovery attempts, while read/restore publication would create feedback loops and false revisions.

Alternative considered: publish every state mutation. Rejected because many mutations are not independently recoverable and because intermediate in-flight states cannot be faithfully resumed.

### Subscriptions use independent context-aware handlers

`Dialog.BindSnapshotHandler`, `Manager.BindSnapshotHandler`, `Session.BindSnapshotHandler`, and `UserAgent.BindSessionSnapshotHandler` expose single-method handler interfaces and function adapters. Handlers receive a context plus an independent `*Snapshot` or `*SessionSnapshot`; there are no event wrapper types.

A dialog object that is already stable, including a finally terminated dialog, first delivers its current snapshot once and then future snapshots. A dialog not yet stable does not manufacture a stale or empty capture; it waits for the first stable commit. Managers and user agents are future-only owners: they do not scan registered objects or publish restored historical state when a subscriber attaches.

Serialize object subscription with commit so the current snapshot and future deliveries have no gap or duplicate. Enqueue detached values per subscription and leg; drain FIFO outside state and registry locks. Unsubscribe is idempotent, safe inside its own handler, stops pending deliveries, and does not wait for a running callback. Queue the final commit before retiring the entry. Let active subscriptions drain asynchronously without making teardown wait on user code. A blocked handler can accumulate backlog; process exit can lose queued writes.

Rationale: snapshot publication is observational persistence input, not a control-plane transaction. SIP deadlines are mandatory, so durability work cannot participate in protocol locks or synchronous dispatch.

Alternative considered: reuse lifecycle event wrappers or synchronous event delivery. Rejected because recovery snapshots have a different cadence and delivery contract, and synchronous persistence would violate SIP timing requirements.

### In-flight work is excluded rather than approximated

A dialog is unstable while ordinary managed send work through `Dialog.DoRequest` or `Session.DoRequest` is unfinished, a BYE exchange is active, or an inbound or outbound re-INVITE exchange (including `Session.DoReInvite`) is unfinished. Passive late-response observer windows and in-flight correlated transactions are not serialized, and their deadlines or ACK replay machinery are not recovered.

Rationale: reconstructing transaction state would require far more timing and correlation state than the stable dialog needs, and partial reconstruction can duplicate or suppress protocol behavior incorrectly. Rejecting capture in these states makes the limitation explicit.

Alternative considered: quiesce-and-capture or approximate transaction snapshots. Rejected for this phase as too invasive; controlled quiesce/resume is a future direction.

### Session capture is a thin versioned wrapper

`Session.Snapshot() (*SessionSnapshot, error)` validates and captures its dialog snapshot as the sole revision timeline, wrapping it with the original AOR and the last locally advertised per-leg Contact when known. That Contact is retained through restore until the leg advertises a new Contact. Mismatches with current UA configuration are allowed. Restored sessions use the restoring UA's dependencies and effective Contact for new exchanges; the application owns identity, authentication, media, and network reachability.

Rationale: session identity is still the dialog. Revising a separate session sequence would create two conflicting freshness orders. Contact and AOR metadata are application-routing context, not proof of current network configuration.

Alternative considered: infer AOR/Contact solely from the restoring UA. Rejected because the original routing identity is needed for auditing and intentional mismatches, even though new signaling must use the restoring endpoint's effective configuration.

### User-agent restore has one atomic visibility boundary

`UserAgent.RestoreSession(ctx, snap) (*Session, error)` accepts no options. It validates the complete input and UA lifecycle stage before side effects, then crosses one serialized commit boundary that registers the dialog route, makes `LookupSession` succeed, and attaches the session branch together. If any part fails, including context cancellation before commit, all partial registration and attachment state rolls back. A concurrent BYE therefore sees either no restored route or the complete restored session, never a partial object.

Exact dialog/session ID conflicts fail regardless of whether the existing object is older, newer, identical, restored, or concurrently being registered. One concurrent registration wins; there is no overwrite or merging. Restore does not send INVITE, re-INVITE, ACK, BYE, or any other network message, does not invoke `OnSession`, and does not synthesize historical lifecycle events.

Rationale: one commit boundary is the only way to keep route dispatch, lookup, and session ownership coherent under concurrent BYE, registration, startup, and shutdown.

Stage the branch privately, without running the new-INVITE setup path. Use a shared publication gate for ingress lookup and session lookup, rechecking lifecycle, ID ownership and cancellation at commit. Do not hold the gate during callbacks or request handling. Pre-start lookup and subscriptions work immediately, but the send gate must cover both the session and `Session.Dialog()` until startup commits.

Alternative considered: register first and attach afterward. Rejected because a peer BYE in that gap could reach a route with no complete session. Also considered overwrite by newer revision; rejected because revision is meaningful only within one dialog timeline and cannot safely arbitrate independent ownership or fencing.

### Restore is lifecycle-gated and serialized with Start and Shutdown

Restore is rejected while startup is in progress. It is admitted before `Start` and while the UA is running, but not after shutdown begins or after close. Admission is serialized with `Start` and `Shutdown`. If startup subsequently fails or rollback is required before `Start`, restored state is closed locally without sending BYE. Running-state restore failures roll back without affecting existing sessions.

Rationale: pre-start restore is needed so a restarted endpoint can recover calls before accepting traffic, but partial startup must not turn local recovery into wire teardown. Running restore is needed for normal operation; shutdown has no safe ownership horizon.

Alternative considered: allow restore during startup. Rejected because listener and component acquisition already has complex rollback, and adding route/session visibility would make cancellation ordering ambiguous.

## Risks / Trade-offs

- [A blocked snapshot subscriber can accumulate unbounded backlog] → Delivery is isolated per subscriber and documented as nonblocking; applications must hand persistence to their own bounded queue. Teardown retains only best-effort final delivery rather than stopping SIP progress.
- [Successful transport handoff is not peer receipt] → Capture validation can prove only the local send boundary; applications retain ordinary ACK retransmission responsibility and must not treat recovery state as delivery confirmation.
- [A standalone caller bypasses `Dialog.SendAck` through an `Element`] → Such sends cannot commit recovery evidence. The standalone contract requires the first initial ACK send to use `Dialog.SendAck` so capture stability reflects actual transport handoff.
- [Restored endpoint configuration differs from the captured Contact or AOR] → Restore intentionally permits mismatch. New exchanges use the restoring UA dependencies and effective Contact; applications own reachability and identity consistency.
- [Two processes restore the same snapshot concurrently] → One manager-local registration wins, but cross-process fencing is impossible without coordination. This phase documents the limitation instead of adding storage or fencing dependencies.
- [Recovery during in-flight transactions is unavailable] → Capture is rejected rather than risking inconsistent replay. Future controlled quiesce/resume support can address this without weakening stable-state semantics.
- [Final snapshots can be mistaken for restorable state] → `Restorable` and restore validation both reject termination while preserving the reason for inspection.
- [A snapshot can be stale after restore or after another writer advances state] → Restore never falls back silently; conflict is surfaced at registration or coordination boundaries, and applications own cross-process freshness.
- [More state in versioned JSON creates forward-compatibility pressure] → Version 1 rejects unsupported versions and malformed fields; future versions must evolve the schema deliberately rather than accepting unknown semantics.

## Migration Plan

1. Introduce direct Dialog accessors and migrate all ordinary readers, including fork checks, from `dlg.Snapshot().State` to `dlg.State()`.
2. Replace `Dialog.Snapshot()` with the fallible recovery capture and update call sites and tests as a breaking API change, with no compatibility alias.
3. Add validation, versioned JSON representation, stability gates, `Dialog.SendAck`, and `RestoreDialog` in the dialog core/public dialog package.
4. Add snapshot publication and handler bindings at dialog and manager boundaries, then session and user-agent wrappers.
5. Add `Session.Snapshot()` and `UserAgent.RestoreSession()` with atomic registration/lookup/attachment and rollback.
6. Update invite acceptance, manager dispatch, lifecycle, race, JSON roundtrip, fork, target-refresh, ordering, restore silence, and no-residue tests before implementation of each behavior slice.
7. Update user-facing and architecture documentation after behavior is implemented.

Rollback strategy: because this is a breaking source-level API change with no storage format already deployed, rollback is reverting the implementation before release. No persisted legacy recovery data is supported or migrated.

## Open Questions

None.
