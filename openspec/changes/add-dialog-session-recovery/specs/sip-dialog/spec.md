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

### Requirement: Dialog SendAck sends prepared initial ACK statelessly

`Dialog.SendAck(ctx, ack)` SHALL accept only a prepared initial INVITE 2xx ACK built by `Dialog.NewAck`. It SHALL validate ACK method, dialog identity, UAC role, and initial INVITE CSeq before using the constructor-bound `RequestAttemptProducer` and `RequestAttempt.DoStateless` on a detached copy. It SHALL NOT create a transaction, await a response, or allocate a CSeq.

#### Scenario: Successful standalone send commits evidence

- **WHEN** a standalone UAC sends a valid prepared initial ACK with `Dialog.SendAck` and stateless delivery succeeds
- **THEN** the first successful local send commits initial ACK evidence without a transaction, response wait, or new CSeq

#### Scenario: Malformed or mismatched ACK is rejected before sending

- **WHEN** the ACK is malformed, is not an ACK, belongs to another dialog, uses the wrong initial INVITE CSeq, or is passed to a UAS dialog
- **THEN** `Dialog.SendAck` returns an inspectable error before using the producer and changes no state
- **AND** an ACK answering a re-INVITE is rejected rather than treated as the initial ACK

#### Scenario: Failed or bypassed send does not stabilize

- **WHEN** before the first successful send, the producer fails, every stateless attempt fails, or the caller bypasses `Dialog.SendAck` through an `Element`
- **THEN** initial ACK evidence is not committed and recovery capture remains rejected

#### Scenario: Repeated successful sends do not duplicate the transition

- **WHEN** a valid `Dialog.SendAck` call is repeated after the first successful local send
- **THEN** the first success alone commits initial ACK evidence and repetitions neither advance stability nor publish a duplicate revision

#### Scenario: Retained ACK replay survives termination independently

- **WHEN** the application replays a retained prepared ACK after dialog termination through the existing exchange or application sender
- **THEN** the replay neither resurrects dialog state, reroutes the dialog, nor publishes a duplicate revision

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
