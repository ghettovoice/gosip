# SIP User Agent Delta

## ADDED Requirements

### Requirement: Confirmed sessions can exchange an offered re-INVITE

A live confirmed Session SHALL provide an explicit outbound re-INVITE
with a nonempty application offer. A configured inbound handler SHALL
receive a detached offer and supply an answer or decline it. The UA
SHALL keep bodies opaque, use the existing session, and resolve an
outbound SIP final response once. Success requires a valid answer and
a sent 2xx ACK.

#### Scenario: Hold and resume without creating a session

- **WHEN** either party sends a re-INVITE with an offer and its peer supplies a valid answer
- **THEN** the answer is carried in the 2xx, and the caller receives the detached response after sending ACK
- **AND** both applications keep their existing sessions and see no new initial-INVITE, dialog-added, or session-added event

#### Scenario: Rejected change preserves current session

- **WHEN** the application declines the offered update, returns without accepting, or exceeds its decision budget without another final decision winning
- **THEN** the peer gets 488, the original session remains usable, and neither endpoint starts a replacement INVITE or BYE

#### Scenario: Inbound acceptance exposes the local send outcome

- **WHEN** the handler supplies a valid answer and accepts a pending re-INVITE
- **THEN** acceptance reports success after sending the 2xx and applying any live target update, without waiting for ACK
- **AND** a failed send or a decision already won by another action does not report successful acceptance

#### Scenario: Bodyless or malformed offer

- **WHEN** a matching re-INVITE handled by this feature has no offer, or carries a malformed offer or Contact
- **THEN** the UA answers 488 for a bodyless request and 400 for malformed input, without invoking the handler

#### Scenario: Reliable provisionals are required

- **WHEN** a matching re-INVITE handled by this feature carries `Require: 100rel`
- **THEN** it receives 420 with `Unsupported: 100rel`, without invoking the handler or generating PRACK

#### Scenario: Incoming updates are not enabled

- **WHEN** a valid re-INVITE matches a live session but no re-INVITE handler is configured
- **THEN** that request receives a stateful 405 and does not call the initial INVITE handler or fall through

#### Scenario: Initial INVITE retry policy does not apply

- **WHEN** an outbound re-INVITE receives a normal non-2xx final response, including a 3xx redirect or a 401 or 407 challenge
- **THEN** the caller receives the final response without an automatic retry or a new session

#### Scenario: Unsendable session or invalid outbound offer

- **WHEN** the caller attempts re-INVITE on an unconfirmed, unregistered, closing, or closed session, before initial acknowledgment, or with an invalid or empty offer
- **THEN** the API reports an inspectable error without sending a request or allocating CSeq

### Requirement: Re-INVITE admission serializes negotiation

The session SHALL allow only one active offer/answer negotiation.
An overlapping local attempt SHALL report an inspectable conflict
without sending or allocating CSeq. A crossed inbound INVITE SHALL
receive 491. A second inbound INVITE with higher CSeq before the prior
inbound final response SHALL receive 500 with Retry-After in the
inclusive range 0 to 10 seconds.

#### Scenario: Both endpoints originate an update

- **WHEN** both outgoing re-INVITEs are in progress and each endpoint receives the other's request
- **THEN** both receive 491 without an inbound offer callback, an automatic retry, or session termination

#### Scenario: A second inbound exchange arrives before the final response

- **WHEN** an inbound offer is pending and a new inbound re-INVITE arrives with a higher CSeq
- **THEN** the new transaction gets 500 with randomized Retry-After and the pending negotiation can still settle

#### Scenario: Retransmit or reuse an INVITE CSeq

- **WHEN** a request retransmits, reuses an INVITE CSeq on another transaction, or is overtaken by a higher valid CSeq before negotiation admission
- **THEN** the application does not receive the offer again and no second negotiation is started

#### Scenario: Another inbound exchange arrives after the final response

- **WHEN** a higher-CSeq inbound re-INVITE arrives after the previous inbound 2xx was sent but before its ACK arrives
- **THEN** it can be admitted if otherwise eligible and its final response and ACK state are independent of the earlier exchange

### Requirement: Re-INVITE cancellation is exchange-scoped

Canceling an outbound re-INVITE SHALL stop the caller's wait, send
at most one CANCEL for an eligible transaction, and retain bounded
final-response observation. A matching inbound CANCEL SHALL be scoped
to its INVITE transaction on the receiving Element. It SHALL NOT
undo an already committed final response.

#### Scenario: Inbound CANCEL wins before the final response

- **WHEN** CANCEL wins while an incoming re-INVITE handler is computing its answer
- **THEN** CANCEL receives 200, re-INVITE receives 487, the handler's context is canceled, and its late answer does not send another final response or change the target
- **AND** the established session remains live

#### Scenario: Inbound CANCEL wins before the responder attaches

- **WHEN** CANCEL wins on the owning Element before an eligible offer's application responder attaches
- **THEN** CANCEL receives 200, re-INVITE receives 487, and the handler is not invoked

#### Scenario: Inbound CANCEL follows a final or reaches the wrong Element

- **WHEN** CANCEL arrives after a final response on the owning Element while the re-INVITE transaction is retained, or arrives on an Element that owns no matching transaction
- **THEN** the former gets 200 without changing the final, while the latter falls through unchanged

#### Scenario: Outbound cancellation gets an ordinary final response

- **WHEN** an eligible local re-INVITE is canceled and the peer answers 487
- **THEN** the caller sees a canceled outcome, transaction cleanup completes, and the session can be updated again without BYE

#### Scenario: A late 2xx wins against outbound cancellation

- **WHEN** a matching 2xx arrives after the outbound caller has received a canceled outcome
- **THEN** the UA sends ACK and terminates a still-live session through its shared close path, without reporting a second operation outcome
- **AND** a valid Contact refresh on that live dialog is used by both ACK and cleanup BYE

### Requirement: Re-INVITE cleanup honors dialog teardown

BYE and UA shutdown SHALL seal new re-INVITE work and cancel pending
application negotiation without allowing application code to delay
teardown. An unfinished inbound exchange SHALL receive best-effort 487
while a graceful response budget remains. Bounded cleanup SHALL NOT
reopen a closed dialog or originate an additional BYE.

#### Scenario: Remote BYE races an unanswered re-INVITE

- **WHEN** a remote BYE arrives while the application has not returned its answer to an inbound re-INVITE
- **THEN** BYE receives 200, the session closes without waiting for the handler, and a late answer cannot commit 2xx or change the closed dialog

#### Scenario: Shutdown during an update

- **WHEN** UA shutdown begins while a re-INVITE is pending or waiting for ACK
- **THEN** it rejects new updates, cancels application work, drains signaling only within the shutdown budget, and releases exchange state without closing an attached Element

#### Scenario: Forced close revokes retained transaction replay

- **WHEN** `UserAgent.Close` finishes with an attached Element still live
- **THEN** a retained managed re-INVITE transaction no longer replays its final response or non-2xx ACK on retransmission

### Requirement: Failed re-INVITE signaling has bounded resolution

The UA SHALL retransmit a sent inbound 2xx until its matching ACK or
the bounded exchange stop. It SHALL use the session's shared close
path when signaling leaves the session unusable, rather than starting
more INVITE exchanges or creating a replacement session.

#### Scenario: Accepted inbound update is not acknowledged

- **WHEN** a re-INVITE 2xx is sent and the normal ACK deadline expires without a matching ACK
- **THEN** the UA stops retransmitting and requests shared BYE, unless the update refreshed the target and a valid higher-CSeq inbound re-INVITE was observed after the first successful 2xx send

#### Scenario: Outbound update loses the dialog or times out

- **WHEN** an active outbound re-INVITE receives final 408 or 481, or its client transaction times out without a final response
- **THEN** the session enters its shared close path and the caller can observe the final response or a timeout error

#### Scenario: Successful response cannot complete negotiation

- **WHEN** a correlated 2xx carries an absent or invalid answer or a malformed Contact, or the bounded ACK send attempts fail
- **THEN** the UA attempts its mandatory ACK, reports an inspectable failure with the final response, and closes the session through its shared close path

## MODIFIED Requirements

### Requirement: Capability advertisement follows configuration

A constructed UA SHALL advertise BYE for managed dialogs and INVITE at the Element level only when OnINVITE is configured. MESSAGE and OPTIONS SHALL retain their existing handler and auto-answer rules. A zero-value UA SHALL advertise neither INVITE nor BYE. An opted-in session SHALL include INVITE in its dialog-scoped Allow. The UA SHALL NOT advertise UPDATE or the 100rel option tag.

#### Scenario: Advertised methods reflect handlers

- **WHEN** a constructed UA has a MESSAGE handler and OPTIONS auto-answer enabled but no OnINVITE handler
- **THEN** its capabilities include MESSAGE, OPTIONS, and BYE, but not INVITE or session-update methods

#### Scenario: INVITE opt-in

- **WHEN** a constructed UA has an OnINVITE handler
- **THEN** its capabilities include INVITE without changing its MESSAGE and OPTIONS advertisement

#### Scenario: Dialog-only INVITE opt-in

- **WHEN** an outbound session's UA opts into incoming re-INVITE but has no initial INVITE handler
- **THEN** the session can accept and advertise INVITE in its dialog-scoped Allow without enabling or advertising out-of-dialog INVITE

### Requirement: Applications can send custom in-dialog requests

The session SHALL delegate custom outbound in-dialog requests to its own dialog's managed send path. Applications MAY subscribe to semantic dialog events but SHALL NOT replace the dialog's built-in inbound actions through subscriptions. Re-INVITE SHALL use the dedicated session API, not the generic request path. UPDATE negotiation remains unsupported.

#### Scenario: Unsupported method stays on the owned branch

- **WHEN** an unsupported valid request for an owned session arrives with dialog observers installed
- **THEN** the dialog sends the appropriate stateful 405 or 501 rather than invoking an application responder or passing the request to a proxy as unowned traffic
