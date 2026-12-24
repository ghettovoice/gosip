# sip-dialog Specification

## Purpose

Provide reusable endpoint behavior for creating and managing RFC 3261
INVITE dialogs independently of the UserAgent operation and session layers.

## Requirements

### Requirement: Role-relative dialog matching

A dialog SHALL be identified by Call-ID, local tag, and remote tag. For an
incoming request, the To tag SHALL be local and the From tag remote. For a
response to the local initial INVITE, the From tag SHALL be local and the To
tag remote. Matching SHALL NOT mutate dialog state or claim a message.

#### Scenario: Roles reverse the tag orientation

- **WHEN** the caller and callee establish a dialog from the same INVITE and tagged 2xx
- **THEN** they have the same Call-ID and opposite local and remote tag assignments

#### Scenario: Responses from separate forks

- **WHEN** two responses to one INVITE carry different remote tags
- **THEN** they identify different dialogs even though the Call-ID, local tag, and INVITE CSeq are the same

#### Scenario: Incoming request has an unrelated tag

- **WHEN** an inbound request has the right Call-ID but a tag that does not match the dialog
- **THEN** it does not match and cannot change that dialog

### Requirement: Establishment and confirmation

A tagged 101-199 response to the initial INVITE SHALL establish an early
dialog; a valid tagged 2xx SHALL establish or confirm its matching dialog.
The dialog core SHALL NOT create a dialog for 100, an untagged provisional
response, or an unsuccessful final response. Malformed or mismatched
establishing messages SHALL NOT commit state. A late provisional response
or retransmitted 2xx for a confirmed dialog SHALL NOT mutate it or cause
another state transition.

#### Scenario: Confirmation without provisional dialog

- **WHEN** the first dialog-establishing response is a valid 2xx
- **THEN** the dialog is created in the confirmed state

#### Scenario: Same fork confirms after a provisional response

- **WHEN** a valid 2xx for the initial INVITE has the same identity as an early dialog
- **THEN** it confirms that dialog once without resetting its sequence state

#### Scenario: Late provisional response for a confirmed dialog

- **WHEN** a tagged provisional response for the initial INVITE arrives after its matching dialog is confirmed
- **THEN** the dialog stays confirmed and its routing and sequence state are unchanged

#### Scenario: Non-establishing provisional responses

- **WHEN** an INVITE receives 100 or an untagged 101-199
- **THEN** neither response creates a dialog

#### Scenario: Invalid establishing input

- **WHEN** a purported 2xx for the initial INVITE lacks a To tag or usable Contact, or has a different INVITE CSeq
- **THEN** the core reports an inspectable error without creating or updating a dialog

### Requirement: Dialog route set and remote target

The UAC SHALL take its route set from the response Record-Route in reverse
order and its initial remote target from the response Contact. The UAS
SHALL take both from the request, without reversing Record-Route. Route
parameters SHALL be preserved. On UAC confirmation of an early dialog,
only the route set SHALL be recomputed from the 2xx, even when empty.

#### Scenario: Record-Route in both directions

- **WHEN** the INVITE and response contain the same two Record-Route hops in wire order
- **THEN** the UAS stores them in wire order and the UAC stores them in reverse order, preserving URI parameters

#### Scenario: Final response removes the early route set

- **WHEN** a valid 2xx confirms an early UAC dialog with a non-empty route set but has no Record-Route and carries a Contact different from the one in the early response
- **THEN** the resulting route set is empty and the existing remote target and sequence state are unchanged

### Requirement: Outbound dialog routing

An in-dialog request SHALL preserve the dialog's Call-ID, From and To
identities and tags, and SHALL route using its route set and remote target.
The route set and message headers SHALL NOT be derived from the network
source address of the establishing response or request.

#### Scenario: No route or a loose first hop

- **WHEN** a request is sent in a dialog with no route set or with a loose first hop
- **THEN** the remote target is the Request-URI, and the next hop is the target or the first Route respectively

#### Scenario: Strict first hop

- **WHEN** a request is sent in a dialog whose first Route is strict
- **THEN** the first hop becomes the Request-URI, the remote target is appended after the remaining Routes, and the transformation occurs only once

### Requirement: Local CSeq allocation

Local CSeq SHALL start at the initial INVITE CSeq for the UAC and remain
unset for the UAS until it originates a request. After initialization, each
successful allocation for a new ordinary in-dialog request SHALL increment
by one without wrapping. ACK and CANCEL SHALL NOT use this allocator.

#### Scenario: Concurrent allocation on one dialog

- **WHEN** two new ordinary requests are constructed concurrently for one initialized dialog
- **THEN** they receive distinct consecutive local CSeq values with their own request methods

#### Scenario: Counter is exhausted

- **WHEN** the next local CSeq is outside the valid range
- **THEN** construction fails with an inspectable error, without wrapping or modifying the stored sequence

### Requirement: Remote CSeq validation

Remote CSeq SHALL start at the initial INVITE CSeq for the UAS and remain
unset for the UAC until its first ordinary inbound dialog request. A
matching ordinary request with a greater number SHALL advance remote
CSeq, including across gaps; a lower number SHALL yield an inspectable
out-of-order result without modifying state. ACK SHALL NOT advance it.

#### Scenario: Gap followed by stale request

- **WHEN** an ordinary request with a higher CSeq is accepted and an ordinary request with a lower CSeq then arrives
- **THEN** the second request is classified as out of order and neither CSeq counter is changed by it

#### Scenario: Request repeats an equal remote sequence

- **WHEN** validation sees an ordinary request with the same number as the current remote CSeq
- **THEN** the core does not advance the sequence or classify it as lower; transaction deduplication remains separate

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

### Requirement: Public APIs are sufficient for a complete dialog exchange

An endpoint consumer SHALL be able to use only public dialog and SIP APIs to establish both sides, send an end-to-end 2xx ACK, and send and receive a stateful BYE. The dialog package SHALL NOT require installing a UserAgent or taking ownership of an Element.

#### Scenario: Two endpoints exchange INVITE through BYE

- **WHEN** two Elements exchange an initial INVITE, 2xx, ACK, and then BYE with its final response using an independent consumer
- **THEN** both dialog identities and wire sequence numbers are correct and both dialog objects can reach termination without another BYE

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
- **THEN** detach reports success and sends nothing, and registering it again does not change its request attempt producer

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

The dialog manager SHALL route an ACK matching the initial INVITE of an owned confirmed UAS dialog or an accepted inbound re-INVITE of an owned confirmed session to that exchange without creating an ACK transaction, changing CSeq, or sending a response. It SHALL NOT claim CANCEL, unmatched ACK, or INVITE responses.

#### Scenario: End-to-end ACK is recorded by the dialog

- **WHEN** the transaction layer passes an end-to-end ACK with the confirmed UAS dialog identity and initial INVITE CSeq
- **THEN** the dialog records acknowledgment and notifies observers once without any response, ACK transaction, or change to either sequence counter

#### Scenario: Non-2xx ACK remains with the INVITE transaction

- **WHEN** a hop-by-hop ACK matches the server transaction of a failed INVITE
- **THEN** the transaction consumes it before the manager, and the dialog does not record or notify acknowledgment

#### Scenario: Re-INVITE ACK in either initial dialog role

- **WHEN** the transaction layer passes an ACK matching the dialog identity and CSeq of an accepted inbound re-INVITE
- **THEN** it acknowledges only that exchange, even on the initial UAC side, and does not affect the initial ACK event, initial BYE gate, or another re-INVITE

### Requirement: Dialog-owned request processing

The dialog SHALL respond to a valid matching BYE with a stateful 200 and terminate once without requiring any subscriber. It SHALL use 405 with Allow for recognized unsupported methods and 501 for unrecognized methods.

#### Scenario: Standalone BYE does not depend on an observer

- **WHEN** a matching BYE arrives on a registered dialog with no subscribers or with a subscriber blocked on an earlier event
- **THEN** the dialog responds statefully with 200, commits termination, and exposes the terminal result without waiting for a subscriber

### Requirement: Dialog lifecycle events observe committed state

The dialog SHALL expose distinct typed confirmation, initial 2xx acknowledgment, and termination lifecycle events through one subscription. Events committed before subscription SHALL replay in commit order exactly once before future events. Confirmation SHALL NOT depend on acknowledgment. Duplicate input SHALL NOT replay a transition. Observers SHALL NOT supply responses, replace transitions, or block protocol processing. `Done` SHALL remain closed after committed termination.

#### Scenario: Confirmation and acknowledgment are distinct

- **WHEN** a UAS successfully sends the establishing 2xx and receives two matching copies of the initial ACK
- **THEN** observers see confirmation followed by one acknowledgment; neither ACK changes CSeq or produces a response

#### Scenario: A late observer sees the committed terminal result

- **WHEN** a lifecycle subscription is bound after the dialog's Done signal closes
- **THEN** prior events replay in commit order exactly once, and its terminal notification receives the first committed reason, cause, and outcome once with no new transition

### Requirement: Registered dialogs can send ordinary in-dialog requests

Construction SHALL bind a non-nil request attempt producer. Registration and ingress SHALL NOT rebind it. A registered confirmed dialog SHALL send ordinary in-dialog requests using its routing and CSeq, with first-send ordering shared with BYE. The dialog SHALL NOT own transports or transactions. An unregistered, unconfirmed, closing, or terminated dialog SHALL reject managed sends before allocating CSeq. A UA-managed UAC awaiting its initial ACK SHALL also reject ordinary sends.

#### Scenario: Standalone send and detach

- **WHEN** the owner sends an ordinary in-dialog request on a registered confirmed dialog
- **THEN** it reaches the peer with the dialog's route and next CSeq and returns its final response
- **AND** detaching the entry keeps the dialog live and preserves its outbound binding but rejects subsequent managed sends without wire traffic or CSeq allocation

#### Scenario: Ingress does not rebind outbound sends

- **WHEN** an ordinary managed request arrives for the dialog on a different endpoint
- **THEN** the next new local request still uses the originally bound attempt producer, subject to its SIP route set and CSeq

#### Scenario: Missing outbound dependency

- **WHEN** a dialog constructor is called with a nil or typed-nil producer
- **THEN** it returns an unclassified error and no dialog is created

#### Scenario: A single outbound contract for both roles

- **WHEN** a consumer passes the same non-element implementation of request attempt production to either constructor with a valid establishing exchange for that role
- **THEN** construction succeeds without consulting transports or transactions, producing attempts, or sending SIP traffic

### Requirement: Standalone UAS registration can observe an explicit initial INVITE transaction

Standalone registration SHALL accept the exact initial INVITE server transaction for a UAS dialog and bind it before ingress publication. It SHALL NOT look up that transaction through the outbound dependency. A supplied transaction that does not belong to the initial UAS INVITE SHALL be rejected. Omitting the transaction SHALL NOT impair matching inbound ACK or be treated as evidence of Timer L expiry.

#### Scenario: Explicit initial transaction

- **WHEN** a standalone consumer registers a UAS dialog and supplies the matching initial INVITE transaction
- **THEN** the manager observes initial ACK and normal Timer L expiry on that transaction before publishing the dialog route

#### Scenario: Wrong initial transaction

- **WHEN** a consumer supplies a non-matching transaction at registration, or supplies an initial server transaction for a UAC dialog
- **THEN** registration returns `ErrInvalidRegistration` without publishing the dialog or binding transaction watchers

#### Scenario: No initial transaction supplied

- **WHEN** a consumer registers a confirmed UAS dialog without specifying the initial INVITE transaction
- **THEN** registration succeeds and a matching ingress ACK can still open the BYE gate
- **AND** local close without ACK or normal expiry evidence finishes without sending BYE if its close budget expires

### Requirement: Managed re-INVITE reuses dialog routing

A managed re-INVITE SHALL use the confirmed dialog's identity, route
set, remote target, and next local CSeq. Its first-send ordering SHALL
be shared with ordinary requests and local BYE. Inbound re-INVITE
SHALL use the receiving Element's server transaction and pass dialog
identity and remote CSeq checks before negotiation.

#### Scenario: Re-INVITE on a dialog established in either direction

- **WHEN** either side initiates re-INVITE on an established session
- **THEN** it sends a new INVITE transaction using the existing Call-ID and tags, with the next local CSeq and the existing dialog routing
- **AND** it neither creates nor confirms a dialog

#### Scenario: Re-INVITE arrives on another attached Element

- **WHEN** a session outbound-bound to Element A receives a matching re-INVITE on Element B
- **THEN** B owns the server transaction and sends its responses, but the dialog's outbound binding remains A

#### Scenario: Standalone manager or unowned request

- **WHEN** a standalone dialog receives a matching re-INVITE without a session negotiation owner, or a tagged re-INVITE matches no dialog
- **THEN** the owned unsupported request gets a stateful 405, while the unowned request falls through unchanged

### Requirement: Managed re-INVITE ACK belongs to its exchange

An end-to-end ACK for a matching re-INVITE 2xx SHALL carry that
INVITE's CSeq and credentials, use dialog routing, and allocate
neither a new CSeq nor a transaction. The prepared ACK SHALL be
reusable within bounded response observation independently of the
dialog's lifetime.

#### Scenario: Duplicate 2xx after a newer request or dialog close

- **WHEN** a matching re-INVITE 2xx repeats within response observation after a later request or dialog termination
- **THEN** the observer replays the prepared ACK for that exchange without rerouting it, allocating CSeq, or mutating dialog state

#### Scenario: First matching 2xx after dialog close

- **WHEN** the first matching re-INVITE 2xx arrives after the dialog closes but within response observation
- **THEN** the observer still sends the exchange's ACK without reopening the dialog or starting a new BYE

### Requirement: Re-INVITE can refresh the peer target

A confirmed dialog SHALL install a detached valid Contact URI from an
accepted inbound re-INVITE when its 2xx send succeeds, or from the
correlated 2xx to its outbound re-INVITE. The change SHALL affect
subsequent managed requests and the outbound 2xx ACK, as applicable,
without changing the route set or dialog identity.

#### Scenario: Peer publishes a changed Contact

- **WHEN** a successful request or response supplies a new peer Contact
- **THEN** the dialog snapshot and subsequent requests use the new remote target and the existing route set, including strict or loose routing as applicable
- **AND** mutating the message or the returned snapshot cannot change the stored target

#### Scenario: Outbound success overlaps another managed send

- **WHEN** a correlated outbound 2xx supplies a valid Contact while an ordinary in-dialog first send is still in flight
- **THEN** the target commit and mandatory ACK do not wait for that send, which keeps its existing routing snapshot

#### Scenario: No committed Contact update

- **WHEN** an incoming request has an invalid Contact or its 2xx send fails, an outbound exchange gets a non-2xx, or a successful exchange omits Contact
- **THEN** that exchange does not change the remote target

#### Scenario: Response cannot overwrite a newer or closed dialog

- **WHEN** a provisional response carries Contact, an older 2xx repeats after a newer refresh, or a 2xx arrives after termination
- **THEN** it does not write the dialog's target or alter its route set

#### Scenario: Correlated 2xx carries invalid Contact

- **WHEN** a matching re-INVITE 2xx has a malformed Contact
- **THEN** the dialog retains its remote target and the required ACK uses the previous target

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
