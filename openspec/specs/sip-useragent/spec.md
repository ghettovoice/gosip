# sip-useragent Specification

## Purpose

Endpoint user-agent operations for gosip: component attachment to an element,
outgoing operation handles with retry policies, and MESSAGE/OPTIONS handling
on both client and server sides.

## Requirements

### Requirement: Explicit construction and element registration

A user agent SHALL be constructed explicitly from validated, copied
configuration and SHALL NOT register itself anywhere at construction.
Attachment to an element SHALL be a separate explicit call, and one instance
SHALL be attachable to several elements with unambiguous per-request element
binding. Invalid configuration SHALL fail construction before any binding.

#### Scenario: Construction binds nothing

- **WHEN** a user agent is constructed with valid configuration
- **THEN** no element is modified and no listener, interceptor, or background processing exists until an explicit registration call

#### Scenario: Invalid configuration fails fast

- **WHEN** construction receives missing required identity or contradictory options
- **THEN** it returns an inspectable error and no partially configured instance is returned

### Requirement: Inbound claim rules

The user agent SHALL claim an inbound request only when a handler is registered for the request method, when OPTIONS auto-answer is enabled, or when CANCEL matches an owned INVITE exchange. Requests matched by the dialog manager SHALL be handled through that manager rather than claimed again by the UA interceptor. Every unclaimed request SHALL be passed to the next interceptor unchanged.

#### Scenario: Handler present claims request

- **WHEN** an inbound MESSAGE arrives and an application handler for MESSAGE is registered
- **THEN** the user agent claims the request and the application handler decides its response

#### Scenario: No handler passes through

- **WHEN** an inbound request arrives for a method with no registered handler and auto-answer does not apply
- **THEN** the user agent does not respond and the request reaches the next interceptor unchanged

#### Scenario: Tagged lookup miss preserves method-specific claim rules

- **WHEN** an unmatched tagged INVITE, MESSAGE, or OPTIONS reaches the UA after dialog lookup
- **THEN** INVITE is not claimed as an initial request, while MESSAGE and OPTIONS follow their existing standalone claim rules

### Requirement: Operation handles resolve once

Every outgoing operation SHALL return a handle whose callbacks are set at
creation, whose final outcome is observable through a waiting call, and whose
outcome is reported exactly once regardless of how many waiting calls are
made.

#### Scenario: Waiting after completion

- **WHEN** a second waiting call is made after the operation already resolved
- **THEN** it returns the same final outcome without repeating side effects

#### Scenario: Creation-time callbacks

- **WHEN** the operation emits progress or final events
- **THEN** only callbacks present in the operation options at creation are invoked

### Requirement: Operation cancellation semantics

Canceling the operation context SHALL stop application waiting, release partial operation state, and report a canceled outcome. For non-INVITE methods it SHALL NOT emit CANCEL, and responses already in flight SHALL NOT surface after cancellation. An INVITE operation SHALL retain only the bounded protocol state needed to complete cancellation and handle late 2xx without publishing new sessions.

#### Scenario: Context canceled before final response

- **WHEN** the operation context is canceled before a final response arrives
- **THEN** the operation reports a canceled outcome and no later response for it is published as new progress or a new session

### Requirement: Authentication retry as exchange owner

When a configured authenticator exists and the operation receives a 401 or
407 challenge, it SHALL retry the request with the authenticator's
credentials, a fresh Via branch, and an incremented CSeq, preserving the
original request identity. Retries SHALL be bounded by a configurable
attempt limit, and each new protection space SHALL be challenged with
recomputed credentials. Without an authenticator, the challenge response
SHALL become the operation's final outcome.

#### Scenario: Challenge then success

- **WHEN** the operation receives a 401 challenge and the configured authenticator supplies credentials
- **THEN** the retry carries the credentials with a fresh branch and incremented CSeq and the operation completes with the final response to the retry

#### Scenario: No authenticator configured

- **WHEN** the operation receives a 401 or 407 and no authenticator is configured
- **THEN** the challenge response is the operation's final outcome and no retry is sent

#### Scenario: Challenge attempts exhausted

- **WHEN** the operation keeps receiving challenges after the configured attempt limit
- **THEN** it fails with an authentication-limited outcome that callers can distinguish from other failures

### Requirement: Redirect following is bounded

The operation SHALL follow usable contacts in 300, 301, and 302 responses
only with a configured policy, subject to depth and attempt limits, loop
detection, a shared deadline, and allowed-target checks. It SHALL recompute
credentials for a new target only after the target passes the policy.
Other 3xx responses, and any 3xx without a policy, SHALL resolve as final
without a redirect retry.

#### Scenario: Follow one redirect

- **WHEN** the operation receives a 301 with an allowed contact and the policy permits another attempt
- **THEN** the operation retries toward that contact and completes with that attempt's final response

#### Scenario: Redirect loop detected

- **WHEN** the redirect contacts repeat a previously visited target
- **THEN** the operation stops following and reports a redirect-loop outcome instead of retrying

#### Scenario: No eligible redirect candidates remain

- **WHEN** the operation receives a supported 3xx response and no redirect candidates remain after applying the allowed-target checks and policy limits
- **THEN** the operation stops following and that 3xx response becomes the final outcome

#### Scenario: Unsupported redirect status

- **WHEN** the operation receives a 3xx other than 300, 301, or 302, even with a configured policy and a usable contact
- **THEN** that response becomes the final outcome and no redirect retry is sent

### Requirement: MESSAGE operation

The user agent SHALL offer a MESSAGE operation that builds an endpoint
request carrying the configured local identity and the supplied body and
content type, sends it statefully so responses correlate to the operation's
request, and exposes the final response to the caller. The element handles
503 Service Unavailable as RFC 3263 candidate failover, not as an ordinary
final response. If that failover exhausts the candidates, the operation
SHALL expose the send error instead of a response.

#### Scenario: Delivered message

- **WHEN** the MESSAGE operation is issued toward a reachable target that answers 200
- **THEN** waiting on the operation resolves with that final response

#### Scenario: Final failure surfaces

- **WHEN** the target answers a final failure status other than 503
- **THEN** waiting resolves with that response and no retry occurs unless a policy applies to it

#### Scenario: Service unavailable exhausts failover

- **WHEN** the target answers 503 and the element has no remaining send candidates
- **THEN** waiting returns a send error and no response

### Requirement: OPTIONS operation and auto-answer

The user agent SHALL offer an OPTIONS operation issuing a stateful OPTIONS
request with the final response observable to the caller. On the server side,
an inbound OPTIONS with auto-answer enabled and no application handler
SHALL be answered 200 carrying the capabilities the user agent advertises for
the element.

#### Scenario: Capabilities auto-answer

- **WHEN** an inbound OPTIONS arrives, auto-answer is enabled, and no application handler is registered
- **THEN** the user agent responds 200 including its advertised method capabilities

#### Scenario: Handler overrides auto-answer

- **WHEN** an inbound OPTIONS arrives and an application handler is registered
- **THEN** the handler controls the response and automatic answering does not apply

### Requirement: Incoming MESSAGE handling

With an application handler registered, an inbound MESSAGE SHALL be delivered
to it together with responder control for any status. The response SHALL be
sent statefully so request retransmissions are absorbed rather than rehandled.

#### Scenario: Handler responds

- **WHEN** the application handler responds 200 to a claimed MESSAGE
- **THEN** the response is sent through the server transaction and a retransmission of the request does not invoke the handler again

### Requirement: Operation outcomes are classifiable

Operation failures SHALL be distinguishable by condition: canceled,
authentication-limited, redirect-loop, and timeout outcomes SHALL be
recognizable through the repository's error inspection helpers without
matching message text.

#### Scenario: Classify canceled operation

- **WHEN** an operation is canceled by context
- **THEN** the reported error is recognized as canceled by the error classification helpers

### Requirement: Shutdown drains operations

Graceful UA shutdown SHALL stop admitting new work, cancel in-flight operations, and drain initial INVITE exchanges within the shutdown budget. It SHALL retain dialog dispatch during bounded close and late-2xx cleanup, shut down its own manager, and release retained responders and transaction observers. Forced UA close SHALL close its own manager without starting new BYE exchanges. Neither path SHALL close an attached Element, unbind components, or affect a separate manager.

#### Scenario: In-flight operation on shutdown

- **WHEN** shutdown runs while an operation is awaiting a final response
- **THEN** the operation resolves with a canceled outcome and the shutdown completes without waiting indefinitely for the remote peer

#### Scenario: New operation after shutdown

- **WHEN** an operation is issued after shutdown has begun
- **THEN** it fails immediately with a closed-component error

#### Scenario: Retained inbound responder on shutdown

- **WHEN** shutdown runs after an inbound handler returns without a final response
- **THEN** the responder is canceled and released; MESSAGE/OPTIONS release registration and observers without waiting for their transaction to terminate, while a pending INVITE gets a best-effort final response if graceful shutdown still has a send budget

#### Scenario: Worker drain honors the deadline

- **WHEN** shutdown runs while a MESSAGE or OPTIONS completion callback is still active
- **THEN** graceful shutdown waits for it only up to the caller's deadline, and forced Close does not wait on it

#### Scenario: Active sessions during graceful shutdown

- **WHEN** UA shutdown starts with active sessions
- **THEN** the dialog manager remains available during the bounded BYE drain and closes all remaining UA-managed dialogs
- **AND** separately mounted managers and their dialogs remain unaffected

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

### Requirement: A UserAgent owns its dialog manager

Each UserAgent SHALL create and own its dialog manager. Attaching the UA alone SHALL dispatch requests to that manager after the transaction layer and before UA claims. A dialog miss SHALL preserve existing MESSAGE and OPTIONS behavior. Outgoing INVITE SHALL need no incoming handler; initial inbound INVITE SHALL be claimed and advertised only when such a handler is configured.

#### Scenario: UserAgent attachment needs no separate manager

- **WHEN** an application attaches a constructed UA to an Element without mounting a manager separately
- **THEN** the UA can originate INVITE, can accept initial INVITE when an incoming handler is configured, and routes in-dialog requests before UA claims

#### Scenario: An attached UA shares its dialog registry across Elements

- **WHEN** the same UA is attached to A and B, a session is established through A, and a new matching BYE arrives on B
- **THEN** the UA dispatches to the same dialog, which responds on B's server transaction and closes that session without creating another session

### Requirement: Applications can subscribe when the UA adds a dialog

The UA SHALL provide a dialog-added binding for new application-visible UAC and UAS branches. It SHALL call bound setup handlers once per new dialog, before exposing its route or publishing its lifecycle events, including when the first establishing response is a 2xx. Confirmation of an early dialog SHALL NOT invoke setup again. The setup hook SHALL NOT substitute for session publication or give applications control of protocol responses.

#### Scenario: Setup sees both directions and does not repeat on confirmation

- **WHEN** a bound setup handler subscribes to a newly added early dialog and that dialog later confirms
- **THEN** setup runs only once, and the installed subscription observes confirmation
- **AND** the same hook also allows subscription on a new dialog established directly by a 2xx

### Requirement: Outgoing INVITE exposes every established fork

An INVITE operation SHALL track early dialogs by response identity and expose one Session per usable confirmed fork, bound to that fork's Dialog for its entire lifetime. It SHALL successfully send the end-to-end ACK before publishing a session and SHALL NOT choose a winner or close additional usable forks. First waits for the first published session; Wait observes the terminal operation outcome, not the lifetime of any session. Neither waiting call changes fork disposition.

#### Scenario: Two separate successful forks

- **WHEN** two valid 2xx responses with distinct remote tags arrive for an outgoing INVITE and each exchange successfully establishes a session
- **THEN** the UA sends each dialog's ACK and publishes both independent sessions exactly once without sending BYE or CANCEL merely because one answered first
- **AND** First returns the first published session and Wait can finish while both sessions remain open

#### Scenario: Early branch has not yet confirmed

- **WHEN** an INVITE receives valid dialog-establishing tagged provisional responses
- **THEN** the dialog-added hook can observe the early branches, but neither a provisional response nor a call to First publishes a session
- **AND** no Session accompanies an early dialog, and a successful confirmation reuses the same Dialog instance

#### Scenario: A declined outgoing INVITE creates no session

- **WHEN** the final outcome is an unsuccessful response and no configured retry applies
- **THEN** First reports an inspectable failure, the final response remains available in the operation outcome, and no session is published

### Requirement: ACK replay does not depend on session lifetime

The UA SHALL process each matching 2xx received during INVITE response observation. It SHALL replay a prepared ACK for a repeated 2xx of the same exchange without renegotiating, recreating a session, or repeating closure. Session removal SHALL NOT remove replay state needed by the response observer.

#### Scenario: Repeated 2xx after BYE

- **WHEN** a 2xx retransmission arrives before response observation ends but after the corresponding session has been closed
- **THEN** the UA repeats the branch's ACK without publishing a session or sending another BYE

#### Scenario: Cleanup does not block sibling forks

- **WHEN** an unusable 2xx is ACKed and its cleanup BYE is awaiting a final response
- **THEN** a usable sibling is ACKed and published without waiting for the first branch's BYE

### Requirement: Initial INVITE cancellation preserves published sessions

Canceling an active INVITE operation SHALL report cancellation and prevent new session publications without closing sessions already published. It SHALL send at most one CANCEL per eligible pending INVITE transaction, not per early dialog. The UA SHALL continue bounded protocol cleanup: a new valid 2xx after cancellation receives ACK followed by BYE without a session publication.

#### Scenario: CANCEL wins before the first 2xx

- **WHEN** an INVITE is canceled while pending and a new matching 2xx races the cancellation
- **THEN** the application sees cancellation, the late branch receives ACK followed by BYE, and no session is published

#### Scenario: CANCEL after the first published fork

- **WHEN** the application cancels observation after one session is published but before another branch confirms
- **THEN** the previously published session is untouched, a new successful branch is ACKed and closed without publication, and the already accepted transaction does not get a CANCEL

### Requirement: Incoming INVITE establishes a routable session before response visibility

A configured initial INVITE handler SHALL be able to ring, accept, or decline the exchange and observe cancellation. Acceptance SHALL make the dialog and session routable before the peer can see the 2xx and return the session after sending it, without waiting for ACK. The UAS SHALL retransmit the 2xx until matching ACK or its bounded timeout; a missing ACK SHALL lead to session teardown.

#### Scenario: ACK and BYE arrive before Accept returns

- **WHEN** the peer receives the accepting response and immediately sends ACK and then BYE before the application sees the Accept result
- **THEN** ACK stops response retransmission, BYE reaches the new session and is answered statefully, and `Accept` can return the already-closed session; subscribing after `Accept` receives the committed result once

#### Scenario: ACK is lost or never sent

- **WHEN** no matching ACK arrives immediately after an accepting response
- **THEN** the 2xx is retransmitted until ACK or the configured protocol timeout; on timeout the UA ends the session with best-effort BYE

### Requirement: Incoming CANCEL is matched to its owned INVITE exchange

A CANCEL matching a live UA INVITE server transaction on the Element that owns that transaction SHALL receive 200 on its own transaction. If it wins before an INVITE final response, the INVITE SHALL end with 487 and report cancellation once. If the INVITE already has a final response, the CANCEL SHALL NOT change that response or end an established session. Unowned CANCEL requests SHALL fall through unchanged.

#### Scenario: CANCEL wins against Accept

- **WHEN** a matching CANCEL acquires the pending incoming exchange before Accept commits a final response
- **THEN** CANCEL receives 200, INVITE receives one 487, the handler is notified once, and Accept does not establish a session

#### Scenario: Accept wins against CANCEL

- **WHEN** a matching CANCEL reaches a still-live INVITE transaction on which Accept already committed 2xx
- **THEN** CANCEL receives 200 and neither an extra INVITE final nor a session close is produced

#### Scenario: CANCEL on the wrong Element

- **WHEN** the same UA serves Elements A and B and a CANCEL reaches B for an INVITE transaction owned by A
- **THEN** it falls through unchanged on B and does not affect the initial exchange on A

### Requirement: Initial INVITE negotiates opaque bodies per branch

The UA SHALL offer an application-provided offer/answer SPI for the initial exchange, without interpreting media descriptions. Application-supplied bodies and content types SHALL be usable without generating content in gosip. When the offer is supplied in a 2xx, the required answer SHALL be carried in ACK; a negotiation failure SHALL NOT publish an unusable UAC session or skip transaction cleanup.

#### Scenario: Offer in INVITE

- **WHEN** the UAC sends an offer with INVITE and a successful fork returns an answer
- **THEN** the answer is delivered to the applicable negotiator for that branch and a retransmission does not repeat application negotiation

#### Scenario: Offer in the accepting response

- **WHEN** an offerless INVITE receives a 2xx that carries an offer
- **THEN** the configured negotiator supplies the answer for the branch's ACK, and any replay includes the same answer

### Requirement: Initial INVITE can expose media before confirmation

For an INVITE carrying an offer, the UA SHALL let the UAS send a 183 with an opaque provisional answer and let the UAC observe the first valid tagged 183 preview once per attempt and dialog while that branch is early. This SHALL NOT publish a Session or complete negotiation. The final 2xx on the same branch SHALL carry the same answer. Phase 3 SHALL NOT advertise 100rel or send PRACK. Applications own media resources and fork selection.

#### Scenario: A conversation ends without confirmation

- **WHEN** an offered INVITE receives a tagged 183 with a provisional answer and the application exchanges media before a final response, then cancels the original INVITE
- **THEN** the UA sends one CANCEL on the eligible original INVITE transaction, the early dialog terminates at the exchange boundary and its media can be released through its lifecycle signal, no Session is published, and ordinary early cleanup sends no BYE

#### Scenario: A conversation continues after confirmation

- **WHEN** the peer sends a tagged 183 with a provisional answer followed by a 2xx carrying the same answer on that branch
- **THEN** the preview is queued when 183 is processed without waiting for 2xx, repeats do not re-notify, and the published Session after ACK uses the same Dialog, so the application can retain its existing media binding

#### Scenario: Early media belongs only to its fork

- **WHEN** one branch provides an early answer and a different branch confirms
- **THEN** that session uses only its own branch's answer and the early-media branch remains distinct until it confirms or terminates

#### Scenario: Incoming INVITE requires reliable provisionals

- **WHEN** a claimed initial INVITE requires 100rel
- **THEN** it receives 420 with `Unsupported: 100rel` before application dispatch

#### Scenario: Outgoing provisional response requires reliability

- **WHEN** an outgoing INVITE receives a provisional response requiring 100rel
- **THEN** generic progress remains observable, but it triggers no early-media notification or PRACK

### Requirement: Sessions support bidirectional BYE and observable closure

Each session SHALL support local and remote BYE using its own dialog. A matching incoming BYE SHALL receive a stateful success response and end the session. `Session.Terminate(ctx, cause)` SHALL forward the cause to the dialog's shared bounded BYE path and obey its ACK gates. `Done` SHALL close before public callbacks. `BindTerminatedHandler` SHALL deliver the committed session outcome once per subscription, including to late subscribers, without blocking protocol or retirement.

#### Scenario: Application closes one of two sessions

- **WHEN** the application closes one fork while another confirmed session is active
- **THEN** only the selected dialog sends BYE and closes, and the other session remains usable

#### Scenario: BYE retransmission or crossed BYE

- **WHEN** a peer retransmits a BYE or both peers initiate BYE while the session is closing
- **THEN** the incoming exchange is answered statefully, and the local session publishes only one terminal closure

#### Scenario: Session termination carries the application cause

- **WHEN** the application calls `Session.Terminate` with a cause and the dialog's BYE succeeds
- **THEN** the dialog's termination event retains that cause, `Terminate` returns nil and the session's termination subscriber receives nil, and a subsequent call does not replace the result or start another exchange

#### Scenario: Subscription races session termination

- **WHEN** an application subscribes while a session is committing its terminal result
- **THEN** the subscriber observes `Done` closed and the committed outcome exactly once, regardless of whether subscription or termination won the race

### Requirement: Applications can send custom in-dialog requests

The session SHALL delegate custom outbound in-dialog requests to its own dialog's managed send path. Applications MAY subscribe to semantic dialog events but SHALL NOT replace the dialog's built-in inbound actions through subscriptions. Re-INVITE SHALL use the dedicated session API, not the generic request path. UPDATE negotiation remains unsupported.

#### Scenario: Unsupported method stays on the owned branch

- **WHEN** an unsupported valid request for an owned session arrives with dialog observers installed
- **THEN** the dialog sends the appropriate stateful 405 or 501 rather than invoking an application responder or passing the request to a proxy as unowned traffic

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
