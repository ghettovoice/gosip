# Spec Delta

## MODIFIED Requirements

### Requirement: Explicit ownership and termination

A dialog SHALL expose its current state through direct accessors and non-controlling subscriptions. Explicit termination SHALL be concurrency-safe and idempotent. A registered confirmed dialog SHALL attempt bounded BYE; an early or unregistered dialog SHALL terminate locally. Termination SHALL NOT send CANCEL or decide an initial INVITE response. Once terminated, the dialog SHALL reject new ordinary requests and state updates.

#### Scenario: Explicit termination carries an application cause

- **WHEN** a caller requests termination with an error and the local termination succeeds
- **THEN** the termination event retains that cause separately from a nil outcome error, and repeat calls return the committed outcome without changing it or sending again

#### Scenario: One caller stops waiting

- **WHEN** one caller's context expires while a shared local BYE exchange is still in flight and another caller is waiting
- **THEN** the canceled caller's wait ends alone, the concurrent waiter sees the committed BYE result, and no second BYE is sent

#### Scenario: An early or detached dialog is terminated

- **WHEN** termination is requested on an early or detached dialog
- **THEN** it ends locally with a sticky result and no SIP is sent

#### Scenario: Caller modifies data it owns

- **WHEN** the caller changes establishment messages, mutable accessor results, or a recovery snapshot after a dialog has recorded its state
- **THEN** the dialog's identity, routing, and sequences do not change

#### Scenario: Terminating one leg

- **WHEN** the consumer terminates a dialog more than once while another dialog from the same INVITE remains active
- **THEN** the ended leg stays terminated without a second exchange or event, and the other leg is unaffected

### Requirement: End-to-end ACK for INVITE 2xx

The dialog core SHALL provide an ACK for the matching 2xx using the same
remote target and Route handling as an ordinary in-dialog request. It
SHALL use the acknowledged INVITE CSeq number with method ACK and copy
that INVITE's credentials, if present. It SHALL NOT create a client
transaction, invoke an authenticator, or allocate an ordinary CSeq for
the ACK. The dialog SHALL retain its initial ACK per fork for replay on repeated 2xx without requiring the caller to store a request.

#### Scenario: Two answers and one retransmission

- **WHEN** one INVITE transaction delivers a valid 2xx from each of two distinct remote tags and then repeats one of those 2xx responses
- **THEN** the consumer can send three ACKs using the appropriate dialog routes; the repeated 2xx does not create, reconfirm, or mutate a dialog

#### Scenario: ACK uses the original INVITE number

- **WHEN** an ordinary request has already advanced local CSeq since the initial INVITE
- **THEN** ACK still uses the initial INVITE's number and leaves both counters untouched

#### Scenario: Prepared ACK outlives a terminated dialog

- **WHEN** a confirmed dialog with a cached initial ACK terminates and its initial 2xx repeats
- **THEN** the cached ACK can be retransmitted without reopening or mutating the dialog

#### Scenario: UAS validates a matching ACK separately

- **WHEN** an ACK matches a confirmed UAS dialog's tags and initial INVITE CSeq
- **THEN** it is recognizable without advancing remote CSeq or sending a response

## ADDED Requirements

### Requirement: Dialog accessors expose current state safely

Dialog accessors `ID()`, `Role()`, `State()`, `Local()`, `Remote()`, `LocalCSeq()`, `RemoteCSeq()`, `RemoteTarget()` and `RouteSet()` SHALL be safe for concurrent reads during early, confirmed, in-flight and terminal states. Mutable results SHALL be independent deep copies. Separate calls need not observe the same commit.

#### Scenario: State reads work before capture is stable

- **WHEN** `State()` is read on an early dialog before a recovery snapshot can exist
- **THEN** it returns the current early state without error and without implying restorability

#### Scenario: Mutating accessor results

- **WHEN** a caller mutates returned parties, routes, or the remote target
- **THEN** the dialog's stored state and future accessor results remain unchanged

### Requirement: Recovery snapshots are versioned detached state

Version 1 `Dialog.Snapshot()` data SHALL be serializable JSON containing `Version`, `Revision`, commit `Time`, dialog identity, tags, Call-ID, role, state, parties, route set, remote target, both CSeq values including uninitialized state, `InitialInviteCSeq`, `Acknowledged`, and `TerminationReason`, without live dependencies, exchange credentials, or error values.

#### Scenario: JSON round trip preserves recovery state

- **WHEN** a valid stable snapshot is encoded as JSON and decoded again
- **THEN** every normative field, including commit time, revision, uninitialized counters, routes, target, acknowledgment, and termination reason, survives unchanged

#### Scenario: Snapshot does not retain process-local objects

- **WHEN** a snapshot is inspected after the source dialog and its transactions terminate
- **THEN** it contains no producer, callback, transaction, credential, or Go error dependency whose lifetime or process identity affects its use

### Requirement: Recovery capture is fallible and stable-state only

`Dialog.Snapshot()` SHALL return an independent snapshot only for a stable confirmed dialog or final terminal commit. It SHALL reject early, pre-acknowledgment, unfinished `Dialog.DoRequest` exchange, active BYE, active re-INVITE, and otherwise inconsistent state with an inspectable error.

#### Scenario: Early dialog cannot be captured

- **WHEN** `Dialog.Snapshot()` is called before confirmation
- **THEN** it returns an inspectable error and publishes nothing

#### Scenario: In-flight work cannot be captured

- **WHEN** capture is attempted while a `Dialog.DoRequest` exchange, BYE exchange, or re-INVITE negotiation is unfinished
- **THEN** it fails with an inspectable error rather than serializing partial transaction or observer-window state

#### Scenario: Terminal capture remains inspectable

- **WHEN** capture is attempted after termination commits
- **THEN** a final snapshot carrying the committed termination reason may be read but `Restorable()` is false

### Requirement: Dialog owns outbound request construction

`Dialog.DoRequest(ctx, method, opts...)` and `Dialog.SendAck(ctx, opts...) error` SHALL construct and dispatch requests internally. The dialog SHALL NOT expose `NewRequest` or `NewAck`. `dialog.RequestOptions` SHALL contain only `MaxForwards uint`, `Headers sip.Headers`, `Body []byte` and `RPort bool`. Content-Type SHALL be supplied only through Headers and SHALL be valid when present and required for a nonempty body.

#### Scenario: Application options are detached

- **WHEN** a caller supplies MaxForwards, RPort, extension headers and a typed body
- **THEN** the request applies those options and subsequent caller mutations cannot change the prepared message or replay

#### Scenario: Invalid options do not consume protocol state

- **WHEN** options violate the Content-Type rules or Headers supplies Call-ID, From, To, CSeq, Route, Via, Content-Length, Max-Forwards or an ACK credential override, including case variants or compact aliases
- **THEN** the operation returns an inspectable error before CSeq allocation, ACK caching or attempt production

### Requirement: Dialog sends and replays its initial ACK statelessly

`Dialog.SendAck(ctx, opts...) error` SHALL prepare the initial INVITE 2xx ACK only for a confirmed standalone UAC with its original exchange context. It SHALL use the constructor-bound `RequestAttemptProducer` and `RequestAttempt.DoStateless` on a detached copy without creating a transaction, awaiting a response or allocating CSeq. It SHALL NOT accept a caller-built ACK or acknowledge a re-INVITE.

#### Scenario: Ineligible send is rejected

- **WHEN** a UAS, early, managed or restored dialog receives a public SendAck call, or a terminated dialog has no cached ACK
- **THEN** the call fails before using the producer or changing state

#### Scenario: Failed preparation versus failed delivery

- **WHEN** preparation fails
- **THEN** corrected options can be supplied on the next call
- **WHEN** preparation succeeds but production or stateless delivery fails
- **THEN** the ACK remains cached for `SendAck(ctx)` and the failure does not establish recovery evidence

#### Scenario: Only one preparation wins

- **WHEN** concurrent or subsequent calls supply options after an ACK has been cached
- **THEN** those calls fail without replacing or sending the cached message

#### Scenario: Successful handoff and replay

- **WHEN** the first stateless send succeeds and a later `SendAck(ctx)` repeats it, even after target refresh or termination
- **THEN** only the first success establishes evidence on the confirmed leg and replay uses the original ACK without rerouting, reopening the dialog, changing revision or commit time, or publishing another snapshot

#### Scenario: External delivery is not recovery evidence

- **WHEN** the application bypasses the dialog and sends an ACK via an Element
- **THEN** that send does not establish recovery evidence

### Requirement: Initial acknowledgment defines dialog stability

A confirmed standalone UAC SHALL become stable only after its first successful local `Dialog.SendAck` handoff to the transport, which does not prove peer receipt. Managed `UserAgent.DoInvite` establishment SHALL use the same successful-send transition without a public marker or bypass. A UAS SHALL become stable only after matching initial ACK.

#### Scenario: ACK construction alone is not stability

- **WHEN** a confirmed standalone UAC receives 2xx or builds an initial ACK but has no successful `Dialog.SendAck` delivery
- **THEN** the dialog is not restorable and snapshot capture returns an inspectable error

#### Scenario: UAS timeout is not stability

- **WHEN** a confirmed UAS reaches observed normal Timer L expiry without matching ACK
- **THEN** the existing BYE gate rules still apply but expiry alone does not make the dialog restorable

### Requirement: Snapshot restorability is preliminary

`(*Snapshot).Restorable()` SHALL classify only whether the captured state shape is potentially restorable. It SHALL NOT validate storage freshness, producer suitability, registration availability, or every semantic consistency rule checked during restore.

#### Scenario: Potentially restorable stable snapshot

- **WHEN** `Restorable()` is evaluated for a complete stable confirmed capture
- **THEN** it returns true even though registration may still fail because the dialog ID is already owned

#### Scenario: Final snapshot is not restorable

- **WHEN** `Restorable()` is evaluated for a final snapshot caused by BYE or forced manager close
- **THEN** it returns false while the termination reason remains available for inspection

### Requirement: Restore validates before constructing state

`dialog.RestoreDialog(attempts, snap)`, where `attempts` is a `RequestAttemptProducer`, SHALL reject nil and typed-nil producers, nil or malformed snapshots, unsupported versions, inconsistent identity or role orientation, invalid routing, invalid or wrapping counters, role-acknowledgment inconsistency, unstable captures, and terminal captures with inspectable errors before side effects.

#### Scenario: Malformed or unsupported input

- **WHEN** restore receives malformed JSON-derived fields, an unsupported version, missing identity, or impossible counter values
- **THEN** it returns an inspectable error and constructs no dialog

#### Scenario: Producer validity is checked

- **WHEN** restore receives a nil producer or a typed-nil producer implementation
- **THEN** it returns an inspectable error before using or retaining it

#### Scenario: Role and acknowledgment must agree

- **WHEN** a snapshot claims UAC or UAS stability inconsistent with its acknowledgment state
- **THEN** restore rejects it without guessing or repairing the contradiction

### Requirement: Restore is explicit and side-effect free

`dialog.RestoreDialog(attempts, snap)` SHALL return a fresh detached unregistered dialog and SHALL NOT call the attempt producer, register a route, replay INVITE or ACK, invoke callbacks, attach old transactions, or emit synthetic historical events. `Manager.RegisterDialog` SHALL remain the only registration side effect.

#### Scenario: Restored object is silent

- **WHEN** a valid stable snapshot is restored before registration
- **THEN** no network send, producer call, lifecycle callback, historical event, or route registration occurs

#### Scenario: Registration conflict remains manager-scoped

- **WHEN** two different managers restore snapshots with the same dialog ID
- **THEN** restoration itself succeeds independently, while duplicate ownership is rejected only when both objects are registered in one manager

### Requirement: Restored dialogs preserve sequence and routing continuity

A restored stable dialog SHALL preserve the next local CSeq without wrapping, remote CSeq stale rejection, route set ordering, strict and loose route behavior, remote target, and target refresh exactly as if process state had not been lost. Restore SHALL NOT add a grace period or reset either counter.

#### Scenario: Independent outbound BYE uses the next sequence

- **WHEN** a restored stable dialog originates its first ordinary request
- **THEN** it uses the next unallocated local CSeq from the snapshot and does not reuse the initial INVITE or any captured in-flight sequence

#### Scenario: Stale inbound request remains stale

- **WHEN** an inbound ordinary request arrives after restore with a CSeq lower than or inconsistent with the captured remote CSeq rules
- **THEN** it is rejected or classified exactly as the live dialog would classify it, without mutating either counter

#### Scenario: Target refresh survives restore

- **WHEN** a valid target refresh and strict or loose routes are captured and restored
- **THEN** subsequent outbound requests use the refreshed target and the same route transformation rules as before process loss

### Requirement: Stable snapshot commits are published selectively

A dialog SHALL publish its first stable snapshot and later changed stable commits with strictly increasing revisions and commit times recorded at capture boundaries. This includes CSeq advancement, rejected re-INVITE with changed CSeq, and target refresh. Reads, restores, retransmissions and detach SHALL NOT publish snapshots; termination SHALL publish one final reason-bearing snapshot.

#### Scenario: First stable then changed commits

- **WHEN** a dialog becomes stable and later accepts ordinary requests that advance local or remote CSeq
- **THEN** subscribers receive the first stable snapshot followed by snapshots for the changed stable commits in commit order

#### Scenario: Rejected re-INVITE can still advance remote sequence

- **WHEN** an inbound re-INVITE is rejected after its valid higher remote CSeq has been consumed
- **THEN** the resulting changed stable remote CSeq is published even though negotiation did not succeed

#### Scenario: No publication for observation or restore mechanics

- **WHEN** a snapshot is read repeatedly and then restored
- **THEN** revision and commit time remain unchanged and no additional snapshot is published
- **AND** the next changed stable commit advances from the saved revision

#### Scenario: Manager forced close has a distinct final snapshot

- **WHEN** a registered stable dialog is force-finished by manager teardown rather than BYE
- **THEN** the final published snapshot carries the manager-closed termination reason and is not restorable

#### Scenario: Detach is not deletion

- **WHEN** a live stable dialog is unregistered without termination
- **THEN** no deletion event, terminal snapshot, or synthetic state change is published

### Requirement: Snapshot subscriptions are ordered and nonblocking

`Dialog.BindSnapshotHandler` and `Manager.BindSnapshotHandler` SHALL use single-method context-aware handler interfaces and function adapters receiving independent snapshot pointers. Delivery SHALL be asynchronous FIFO per dialog, independent per subscriber, outside state and registry locks, and SHALL never block SIP processing.

#### Scenario: Stable object subscription starts current

- **WHEN** a handler is bound to a dialog that is already stable or finally terminated
- **THEN** it first receives that object's current snapshot once and then receives future commits once each

#### Scenario: Unstable object waits for first stable commit

- **WHEN** a handler is bound before a dialog becomes stable
- **THEN** it receives no empty, stale, or synthetic capture before the first stable commit

#### Scenario: Manager subscription is future-only

- **WHEN** a handler is bound to a manager that already owns stable or restored dialogs
- **THEN** the manager does not scan or replay their existing snapshots and publishes only future object-level commits through that binding

#### Scenario: Slow subscriber does not block signaling

- **WHEN** one snapshot handler blocks or performs slow storage while BYE, re-INVITE, or target-refresh processing continues
- **THEN** protocol processing and other subscribers are not blocked behind that handler

#### Scenario: Reentrant unsubscribe is idempotent

- **WHEN** a handler invokes its own unsubscribe function and the caller invokes it again
- **THEN** both calls are safe, future delivery stops, and the unsubscribe does not wait for the active callback

### Requirement: Recovery excludes passive and in-flight transaction windows

Recovery SHALL NOT serialize passive late-response observer windows, in-flight correlated transaction deadlines, ACK replay state, or old transaction ownership. A capture affected by such unfinished work SHALL be rejected rather than approximated.

#### Scenario: ACK replay machinery is not restored

- **WHEN** a dialog is restored after its initial acknowledgment became stable
- **THEN** no old response observer, retransmission timer, or transaction is revived by restore

#### Scenario: No partial transaction fallback

- **WHEN** a process loss occurs during a correlated in-dialog exchange
- **THEN** recovery input from that unfinished state is rejected instead of reconstructing a partially valid transaction window
