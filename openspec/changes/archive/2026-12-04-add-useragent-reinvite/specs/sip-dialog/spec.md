# SIP Dialog Delta

## ADDED Requirements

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

## MODIFIED Requirements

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
