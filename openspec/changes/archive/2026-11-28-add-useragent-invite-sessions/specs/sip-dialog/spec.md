# SIP Dialog Spec Delta

## ADDED Requirements

### Requirement: Dialog registration is scoped to the manager

The manager SHALL work without a UserAgent and register dialogs by ID. It SHALL reject duplicate IDs in one manager and concurrent registrations of the same instance. `UnregisterDialog` SHALL detach only the exact live object, without SIP or termination, unless teardown has claimed it. It SHALL report whether it detached. Termination SHALL retire only the exact entry independently of public observers.

#### Scenario: Duplicate ID across Elements of one manager

- **WHEN** two distinct Dialog instances with the same ID are registered on one manager using different outbound Elements
- **THEN** the second registration fails without changing the first entry or its outbound binding

#### Scenario: An old object cannot unregister its replacement

- **WHEN** an owner detaches a dialog and registers a distinct dialog with the same ID, then calls `UnregisterDialog` with the old object
- **THEN** it returns false and the replacement and its state are unchanged

#### Scenario: Departure from the registry preserves the outbound dependency

- **WHEN** an idle live dialog is unregistered
- **THEN** detach reports success and sends nothing, and registering it again does not change its outbound Element

#### Scenario: One owner per registered dialog instance

- **WHEN** a consumer tries to register the same live Dialog instance in another manager before detaching it
- **THEN** the second registration fails without replacing or dropping the original route

### Requirement: Manager shutdown closes owned dialogs

Graceful shutdown SHALL reject registrations and keep existing routes available during bounded BYE attempts on confirmed dialogs. Forced close or expiration of that budget SHALL end remaining dialogs locally and remove their routes without starting new BYE exchanges. The manager SHALL NOT send CANCEL, decide an initial INVITE final response, or close an Element.

#### Scenario: Concurrent graceful close paths

- **WHEN** a confirmed dialog is being closed by its owner while its manager starts graceful shutdown
- **THEN** the shared dialog close path starts at most one BYE, the route can still accept a crossed BYE, and termination retires the route

#### Scenario: Graceful deadline or forced close

- **WHEN** a peer does not complete the graceful exchange before the shutdown budget expires, or the manager is forcibly closed with registered dialogs
- **THEN** the remaining managed dialogs terminate locally and their routes are gone, without a new BYE or a shutdown of their Elements

#### Scenario: Manager stops with an early dialog

- **WHEN** a manager stops while it still owns an early dialog
- **THEN** it ends that dialog locally and removes the route without sending BYE, CANCEL, or an initial INVITE final response

### Requirement: A confirmed dialog shares one local BYE exchange

Local close of a confirmed dialog SHALL start at most one bounded BYE exchange regardless of who requests close. A UAS SHALL NOT send local BYE before matching ACK or observed normal Timer L expiry on the initial INVITE server transaction; forced or error termination is not timeout evidence. An incoming BYE SHALL still be processed while local close is waiting. The first committed terminal result SHALL remain observable.

#### Scenario: UAS close before acknowledgment

- **WHEN** local close is requested for a confirmed UAS dialog before ACK and while its INVITE server transaction is live
- **THEN** it does not send BYE until ACK or observed normal Timer L expiry, and if the overall close budget expires first it ends locally without sending a premature BYE

#### Scenario: UA-managed UAC close while its initial ACK is pending

- **WHEN** termination is requested on a managed UAC dialog before its outbound initial ACK succeeds
- **THEN** it sends no BYE until the ACK succeeds and ends locally if the gate budget runs out

### Requirement: Inbound dispatch preserves transaction ownership and fallthrough

The transaction layer SHALL see requests before the dialog manager. Lookup SHALL use the manager's dialog ID namespace; ordinary server transactions and responses SHALL use the receiving Element. Only an owned dialog SHALL receive an ordinary request, which SHALL validate remote CSeq and use that transaction. A lower CSeq SHALL receive a stateful 500 response. Unowned requests SHALL pass through unchanged, including tagged ones. Processing SHALL NOT hold registry locks.

#### Scenario: Ordinary request and retransmission on an owned branch

- **WHEN** an ordinary in-dialog request and a retransmission of the same transaction arrive
- **THEN** the dialog processes the request once and the existing server transaction handles the retransmission

#### Scenario: A new BYE reaches a different Element

- **WHEN** a standalone manager is mounted on A and B, a dialog established through A is constructed with outbound A and registered in the manager, and a new matching BYE arrives on B
- **THEN** the same dialog handles BYE and terminates, and B owns the server transaction and sends 200
- **AND** a retransmission on B uses B's existing transaction; a retransmission rerouted across Elements is outside this contract

#### Scenario: Out-of-order request on an owned branch

- **WHEN** an ordinary request with a lower CSeq than the recorded remote sequence arrives on a new transaction for a registered dialog
- **THEN** the request receives 500 without running the request action or changing the recorded sequence

#### Scenario: Unowned tagged request shares an element with a proxy

- **WHEN** a tagged request does not match a dialog registered in the manager handling that request
- **THEN** the unchanged request reaches the next component and the manager does not send 481

### Requirement: Matched 2xx ACK dispatch has no transaction side effects

The dialog manager SHALL route an ACK matching the initial INVITE of an owned confirmed UAS dialog to that dialog without creating an ACK transaction, changing CSeq, or sending a response. It SHALL NOT claim CANCEL, unmatched ACK, or INVITE responses.

#### Scenario: End-to-end ACK is recorded by the dialog

- **WHEN** the transaction layer passes an end-to-end ACK with the confirmed UAS dialog identity and initial INVITE CSeq
- **THEN** the dialog records acknowledgment and notifies observers once without any response, ACK transaction, or change to either sequence counter

#### Scenario: Non-2xx ACK remains with the INVITE transaction

- **WHEN** a hop-by-hop ACK matches the server transaction of a failed INVITE
- **THEN** the transaction consumes it before the manager, and the dialog does not record or notify acknowledgment

### Requirement: Dialog-owned request processing

The dialog SHALL respond to a valid matching BYE with a stateful 200 and terminate once without requiring any subscriber. It SHALL use 405 with Allow for recognized unsupported methods and 501 for unrecognized methods.

#### Scenario: Standalone BYE does not depend on an observer

- **WHEN** a matching BYE arrives on a registered dialog with no subscribers or with a subscriber blocked on an earlier event
- **THEN** the dialog responds statefully with 200, commits termination, and exposes the terminal result without waiting for a subscriber

### Requirement: Dialog lifecycle events observe committed state

The dialog SHALL expose distinct confirmation, initial 2xx acknowledgment, and termination events. Confirmation SHALL NOT depend on acknowledgment. Duplicate input SHALL NOT replay a transition. Observers SHALL NOT supply responses, replace transitions, or block protocol processing. `Done` SHALL remain closed after committed termination; a late termination subscriber SHALL receive the saved result once.

#### Scenario: Confirmation and acknowledgment are distinct

- **WHEN** a UAS successfully sends the establishing 2xx and receives two matching copies of the initial ACK
- **THEN** observers see confirmation followed by one acknowledgment; neither ACK changes CSeq or produces a response

#### Scenario: A late observer sees the committed terminal result

- **WHEN** a termination subscription is bound after the dialog's Done signal closes
- **THEN** its notification receives the first committed reason, cause, and outcome once with no new transition

### Requirement: Registered dialogs can send ordinary in-dialog requests

Construction SHALL require a non-nil outbound Element; registration and ingress SHALL NOT change it. A registered confirmed dialog SHALL send ordinary in-dialog requests using its routing and CSeq, with first-send ordering shared with BYE. The Element SHALL retain transport and transaction ownership. An unregistered, unconfirmed, closing, or terminated dialog SHALL reject managed sends before allocating CSeq. A UA-managed UAC dialog awaiting its first ACK SHALL reject ordinary sends as well.

#### Scenario: Standalone send and detach

- **WHEN** the owner sends an ordinary in-dialog request on a registered confirmed dialog
- **THEN** it reaches the peer with the dialog's route and next CSeq and returns its final response
- **AND** detaching the entry keeps the dialog live and preserves its Element but rejects subsequent managed sends without wire traffic or CSeq allocation

#### Scenario: Ingress does not rebind outbound sends

- **WHEN** an ordinary managed request arrives for the dialog on a different Element
- **THEN** the next new local request still uses the originally bound Element, subject to its SIP route set and CSeq

#### Scenario: Missing outbound dependency

- **WHEN** a dialog constructor is called without an Element
- **THEN** it fails with an invalid-input error and no dialog is created

## MODIFIED Requirements

### Requirement: Explicit ownership and termination

A dialog SHALL expose detached state and non-controlling subscriptions. Explicit termination SHALL be concurrency-safe and idempotent. A registered confirmed dialog SHALL attempt bounded BYE; an early or unregistered dialog SHALL terminate locally. Termination SHALL NOT send CANCEL or decide an initial INVITE response. Once terminated, the dialog SHALL reject new ordinary requests and state updates.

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

- **WHEN** the caller changes establishment messages or a returned snapshot after a dialog has recorded its state
- **THEN** the dialog's identity, routing, and sequences do not change

#### Scenario: Terminating one leg

- **WHEN** the consumer terminates a dialog more than once while another dialog from the same INVITE remains active
- **THEN** the ended leg stays terminated without a second exchange or event, and the other leg is unaffected

### Requirement: Public APIs are sufficient for a complete dialog exchange

An endpoint consumer SHALL be able to use only public dialog and SIP APIs to establish both sides, send an end-to-end 2xx ACK, and send and receive a stateful BYE. The dialog package SHALL NOT require installing a UserAgent or taking ownership of an Element.

#### Scenario: Two endpoints exchange INVITE through BYE

- **WHEN** two Elements exchange an initial INVITE, 2xx, ACK, and then BYE with its final response using an independent consumer
- **THEN** both dialog identities and wire sequence numbers are correct and both dialog objects can reach termination without another BYE
