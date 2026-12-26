# sip-useragent Specification

## Purpose

Endpoint user-agent operations for gosip: component attachment to an element,
outgoing operation handles with retry policies, and MESSAGE/OPTIONS handling
on both client and server sides.

## Requirements

### Requirement: A UserAgent constructs and owns one Element

A UserAgent SHALL construct and own exactly one Element. It SHALL validate and copy configuration before acquiring runtime resources. The public API SHALL NOT accept an external Element, allow mounting the UA on another Element, or allow operation contexts to select a different Element.

#### Scenario: Construction has no network activity

- **WHEN** a UserAgent is constructed with valid network and component configuration
- **THEN** the caller need not attach it, and no listener is bound or served before Start

#### Scenario: Invalid configuration fails fast

- **WHEN** construction receives missing required identity or contradictory configuration
- **THEN** it returns an inspectable error before taking ownership or opening a listener

#### Scenario: A context cannot switch the sender

- **WHEN** an application starts an outbound operation on a running endpoint with a context that refers to a different Element
- **THEN** signaling still uses only the endpoint's own Element

### Requirement: UserAgent explicitly starts its owned network stack

UserAgent SHALL start its owned network stack only through `Start`, with all configured listeners bound before serving. It SHALL reject outbound operations before startup or after shutdown begins. Failure during resource acquisition SHALL release partial resources and leave no running endpoint.

#### Scenario: Endpoint becomes usable after Start

- **WHEN** a UA with a UDP listener is started successfully
- **THEN** it serves that listener and sends outbound operations without caller Element binding

#### Scenario: A later listener fails to bind

- **WHEN** binding fails after a previous listener was prepared
- **THEN** startup reports the failure, closes partial resources and does not serve requests or allow a restart on that endpoint

#### Scenario: Managed listener fails after Start returns

- **WHEN** a managed listener has an unexpected serve failure after startup
- **THEN** the optional endpoint runtime-error handler can observe the failure without the application managing the Element

### Requirement: Configured roles precede endpoint dispatch

The UA SHALL allow configured Element components to handle inbound requests before its own dispatcher, in declared order after transaction matching. The UA SHALL NOT process a request consumed by an earlier component. Standalone component behavior SHALL remain unchanged.

#### Scenario: Transit and local destinations share a listener

- **WHEN** a proxy is configured for transit requests but leaves local requests on the same listener unclaimed
- **THEN** the proxy handles transit traffic and the UA handles the local traffic without both processing the same request

### Requirement: Inbound claim rules

After registered transactions and configured components, the UA SHALL match existing dialogs and owned exchanges before applying local destination rules. New requests SHALL reach ordinary method handling only when their Request-URI matches the local AOR or configured Contact or the application explicitly extends that match. A method is handled only when its normal handler or OPTIONS auto-answer applies.

#### Scenario: Handler present claims request

- **WHEN** a new MESSAGE targets the AOR or configured Contact and OnMessage is set
- **THEN** the handler receives the request and decides its response

#### Scenario: No handler passes through

- **WHEN** a new local request has no ordinary handler, auto-answer does not apply, and the fallback is absent or declines without responding
- **THEN** the UA leaves the request to the downstream receiver without answering or allocating a fallback transaction

#### Scenario: A known dialog bypasses local destination matching

- **WHEN** a request matches a live managed dialog but its Request-URI does not match the standalone local identity rule
- **THEN** the dialog manager handles it through the existing dialog path

#### Scenario: Tagged lookup miss preserves method-specific claim rules

- **WHEN** a tagged INVITE misses dialog lookup
- **THEN** it does not become an initial INVITE; standalone local MESSAGE and OPTIONS handling is unchanged

#### Scenario: An application admits an alias

- **WHEN** a new request misses the default local match but the application's local matching hook accepts its alias
- **THEN** the applicable ordinary method handler can claim it

### Requirement: Unhandled inbound requests reach an optional application fallback

The UA SHALL offer an optional fallback with a reason for requests not handled by an earlier role, a dialog, or an ordinary method handler. The application MAY consume or respond through the stack, or decline. Declined requests without a response SHALL continue to the existing receiver. The fallback SHALL NOT answer ACK or send a second final response.

#### Scenario: Foreign destination does not reach the normal handler

- **WHEN** a new INVITE neither matches a configured transit role nor targets the local identity or an admitted alias
- **THEN** OnInvite is not called and the fallback receives the request with a non-local reason if configured

#### Scenario: Fallback answers or declines

- **WHEN** the fallback answers an eligible request through its responder or declines a different request without responding
- **THEN** the first request gets only that answer and the second continues to the existing receiver without creating a fallback transaction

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

Graceful shutdown SHALL seal new UA work and drain admitted operations and dialogs within the UA drain budget while its Element is still usable. It SHALL then shut down the owned Element. Forced Close SHALL finish UA work locally without initiating BYE, then close the owned Element. Neither path SHALL affect a separate endpoint.

#### Scenario: In-flight operation on shutdown

- **WHEN** shutdown runs while an operation awaits a final response
- **THEN** it resolves as canceled and the UA drain does not wait indefinitely for the remote peer

#### Scenario: New operation after shutdown

- **WHEN** an operation is issued after shutdown begins
- **THEN** it fails immediately with a closed-component error

#### Scenario: Retained inbound responder on shutdown

- **WHEN** shutdown runs after an inbound handler returned without a final response
- **THEN** the responder is canceled and released; MESSAGE and OPTIONS do not wait for transaction termination, and a pending INVITE gets a best-effort final while there is a graceful send budget

#### Scenario: Worker drain honors the deadline

- **WHEN** shutdown runs while a MESSAGE or OPTIONS completion callback is still active
- **THEN** the UA drain waits only up to its budget, and forced Close does not drain operation workers

#### Scenario: Active sessions during graceful shutdown

- **WHEN** shutdown starts with active sessions
- **THEN** dialog routing and transport remain usable for bounded close and late-2xx cleanup, then the UA releases its responders and observers, closes remaining managed dialogs and closes its Element
- **AND** a separate endpoint remains usable

#### Scenario: Close before Start

- **WHEN** an endpoint is closed without starting it
- **THEN** it releases its owned configuration resources without opening listeners or starting new protocol work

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

### Requirement: A UserAgent owns its endpoint dialog dispatch

Each UserAgent SHALL create and own its dialog manager and attach its own dialog dispatch internally. Outgoing INVITE SHALL need no incoming handler. Initial inbound INVITE SHALL be handled and advertised only when OnInvite is configured, subject to the local claim rules.

#### Scenario: Endpoint requires no separate manager attachment

- **WHEN** an application starts the endpoint without separately mounting a dialog manager
- **THEN** the UA can originate INVITE, accept local initial INVITE when OnInvite is configured, and route matching in-dialog requests

#### Scenario: Distinct endpoints do not share a registry

- **WHEN** a dialog is established on endpoint A and a matching request arrives on separate endpoint B
- **THEN** B cannot find or mutate A's dialog through its own manager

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

A CANCEL matching a live UA INVITE server transaction SHALL receive 200 on its own transaction. If it wins before the INVITE final response, the INVITE SHALL end with 487 and report cancellation once. If the INVITE has a final response, CANCEL SHALL NOT undo it or end an established session. An unowned CANCEL SHALL NOT cancel any exchange.

#### Scenario: CANCEL wins against Accept

- **WHEN** a matching CANCEL wins before Accept commits a final response
- **THEN** CANCEL receives 200 and INVITE receives one 487, the handler is notified once, and Accept does not establish a session

#### Scenario: Accept wins against CANCEL

- **WHEN** a matching CANCEL reaches a still-live UA INVITE server transaction after Accept commits the final response
- **THEN** CANCEL receives 200 without producing another final INVITE response or closing the session

#### Scenario: CANCEL on the wrong Element

- **WHEN** a CANCEL for a live INVITE owned by endpoint A arrives on separate endpoint B
- **THEN** it does not cancel an INVITE and can reach unhandled-request processing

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

Each session SHALL support local and remote BYE using its own dialog. A matching incoming BYE SHALL receive a stateful success response and end the session. `Session.Terminate(ctx, cause)` SHALL forward the cause to the dialog's shared bounded BYE path and obey its ACK gates. `Done` SHALL close before public callbacks. `Session.BindEventHandler` SHALL deliver one `SessionTerminatedEvent` carrying the committed outcome, including to late subscribers, without blocking protocol or retirement.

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

BYE and UA shutdown SHALL seal new re-INVITE work and cancel pending application negotiation without waiting indefinitely for the application. An unfinished inbound exchange SHALL receive best-effort 487 while a graceful send budget remains. Cleanup SHALL NOT reopen a closed dialog or originate an additional BYE.

#### Scenario: Remote BYE races an unanswered re-INVITE

- **WHEN** a remote BYE arrives while the application still owes a re-INVITE answer
- **THEN** BYE receives 200 without waiting for the handler and a late answer cannot change the closed dialog

#### Scenario: Shutdown during an update

- **WHEN** UA shutdown begins while re-INVITE is pending or waiting for ACK
- **THEN** it rejects new updates, cancels application work, and drains signaling within its budget before releasing exchange state and the owned Element

#### Scenario: Forced close revokes retained transaction replay

- **WHEN** the application forces its endpoint closed during retained managed re-INVITE replay
- **THEN** replay is revoked without a new BYE and the owned Element closes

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

### Requirement: UserAgent starts managed registrations

For both configured and dynamic registrations, the UA SHALL construct a `Registration` with its own Element, AOR, and explicit Contact, track it in its private manager, and start it through a private shared startup capability rather than the public standalone `Registration.Start`. Configured registrations SHALL start only after endpoint startup commits, without waiting for registrar responses or exposing operation handles. Invalid configuration or failed endpoint startup SHALL NOT send REGISTER.

#### Scenario: Configured startup for independent registrars

- **WHEN** a UA starts successfully with two configured registrars and one does not reply
- **THEN** no REGISTER was sent during construction, `Start` returns without waiting for either reply, and both registrars can receive their initial exchanges independently

#### Scenario: Endpoint startup fails

- **WHEN** endpoint startup fails or is canceled before it commits
- **THEN** none of the configured registrations sends REGISTER

#### Scenario: Dynamic startup uses the owned Element

- **WHEN** the application calls `DoRegister` on a started UA with a context carrying a different Element
- **THEN** REGISTER uses only the UA's Element, and its operation leads to the same managed registration and binding controls as configured startup

#### Scenario: Dynamic startup is rejected outside the endpoint lifetime

- **WHEN** an application calls `DoRegister` before startup or after shutdown begins
- **THEN** the UA rejects it without sending REGISTER

### Requirement: Dynamic registration exposes a UserAgent request operation

Dynamic `DoRegister` on a started UA SHALL return a `useragent.RegisterOperation` for the initial exchange only. The operation SHALL expose the admitted `Registration` and a repeatable final outcome without waiting for background recovery. Canceling a waiter SHALL NOT cancel startup. Canceling the operation before the startup outcome commits SHALL abandon startup without sending SIP CANCEL; cancellation after that commit SHALL NOT rewrite the outcome or stop the registration.

#### Scenario: The application waits independently of startup

- **WHEN** a waiter gives up while the first REGISTER is pending and that exchange subsequently completes
- **THEN** the operation remains active until it publishes the final outcome, and subsequent waits observe the same outcome

#### Scenario: A cancel races publication of the committed startup outcome

- **WHEN** the registration commits confirmation before the operation is canceled, even if the operation has not published that confirmation yet
- **THEN** the operation publishes the committed result and registration maintenance remains active

### Requirement: UserAgent exposes managed registrations by registrar

The UA SHALL look up a `Registration` by configured registrar SIP URI using its own AOR. The lookup SHALL return the same managed handle for either startup path, including before a binding is confirmed. Lookup SHALL NOT start an exchange or require an initial operation handle.

#### Scenario: Configured handle is available after Start

- **WHEN** `Start` succeeds and the application looks up a configured registrar
- **THEN** it can subscribe to the registration's binding state whether the first REGISTER is still pending or already settled

#### Scenario: Dynamic handle and lookup agree

- **WHEN** dynamic `DoRegister` admits an exchange
- **THEN** lookup returns the same registration exposed through the initial operation

### Requirement: UserAgent registration is outbound only

Configuring or starting client registration SHALL NOT claim or advertise inbound REGISTER.

#### Scenario: Inbound behavior remains unchanged

- **WHEN** an application enables configured outbound registration and an inbound REGISTER is delivered to the UA
- **THEN** the UA does not claim the request as a registrar and does not advertise REGISTER as an inbound capability

### Requirement: UserAgent stops registration before closing its network stack

UA shutdown and close SHALL seal its registration manager and stop automatic work before closing its owned Element, without implicit deregistration. Graceful shutdown SHALL drain owned registration work only within the existing shutdown budget. Forced close SHALL NOT wait for registration exchanges. Independent managers and endpoints SHALL remain unaffected.

#### Scenario: UA shutdown races registration work

- **WHEN** a UA begins shutdown while a refresh is due or an exchange is in flight
- **THEN** it rejects new registration work, bounds the drain while its Element is usable, and stops further registration traffic before closing the Element

#### Scenario: Forced close and independent ownership

- **WHEN** a UA is force-closed while a registration exchange is in flight and a second endpoint or manager on a separate Element is running
- **THEN** the UA closes without waiting for a registrar reply or sending deregistration, and the independent endpoint or manager remains usable

### Requirement: Session snapshots preserve per-leg state

`Session.Snapshot()` SHALL return a detached versioned JSON `SessionSnapshot` containing the dialog snapshot, original AOR and last locally advertised Contact for that leg when known. The dialog SHALL supply the sole revision and commit time. A failed managed initial ACK send SHALL NOT enable capture, and replay of a retained prepared ACK SHALL NOT publish again. The session SHALL NOT serialize live dependencies or expose metadata from a different commit.

#### Scenario: A fork becomes stable

- **WHEN** one UAC fork in a `UserAgent.DoInvite` operation successfully sends its initial ACK while another fork still awaits acknowledgment
- **THEN** the first session can be captured independently with its own tags and target
- **AND** neither preparing an ACK nor receiving a 2xx alone makes a branch capturable

#### Scenario: Managed ACK failure prevents capture

- **WHEN** the initial ACK send in a `UserAgent.DoInvite` operation fails
- **THEN** no stable session snapshot can be captured or published for that branch

#### Scenario: Retained ACK replay does not republish

- **WHEN** the managed INVITE observer receives a repeated 2xx for a terminated session during response observation
- **THEN** it replays that fork's cached ACK without recreating the session, changing its terminal revision or publishing another session snapshot

#### Scenario: Managed ACK ownership

- **WHEN** `UserAgent.DoInvite` prepares an initial ACK
- **THEN** it uses the same dialog preparation path as standalone sending with that fork's negotiated answer, if any
- **AND** direct public `Session.Dialog().SendAck` calls are rejected for both live and restored sessions

#### Scenario: Capture while negotiating

- **WHEN** a UAS has not received the initial ACK or a `Session.DoRequest` exchange, inbound or outbound re-INVITE (including `Session.DoReInvite`) or BYE remains unfinished
- **THEN** capture returns an inspectable error rather than a previous stable snapshot

#### Scenario: Contact after replacement

- **WHEN** a session is restored from JSON on a UA with a different AOR and Contact
- **THEN** capture preserves the original AOR and saved Contact without substituting the new UA's configuration
- **AND** after the leg advertises a new local Contact the next stable snapshot reflects it, independently of the peer target

### Requirement: Session snapshot subscriptions share the dialog timeline

`Session.BindSnapshotHandler` and `UserAgent.BindSessionSnapshotHandler` SHALL accept single-method handlers with function adapters receiving a context and independent `*SessionSnapshot` values. Delivery SHALL be asynchronous, ordered per leg and subscriber, outside protocol locks, with idempotent reentrant unsubscribe. No separate deletion event SHALL be required.

#### Scenario: Binding races a commit

- **WHEN** a session subscription races a stable change
- **THEN** it receives the current capture at binding if available, then each subsequent commit once in revision order
- **AND** binding during an unstable exchange waits for the next stable or final commit without replaying stale state

#### Scenario: Owner subscribes to multiple sessions

- **WHEN** an endpoint observer binds after calls exist and another session is restored
- **THEN** neither binding nor restore publishes historical state to the observer
- **AND** it receives future commits across those sessions without one blocked subscriber delaying SIP or other subscribers

#### Scenario: Termination

- **WHEN** a session terminates
- **THEN** its last publication contains the final non-restorable dialog and reason, and a late session subscriber receives that final snapshot once

### Requirement: Restore uses the replacement endpoint without signaling

`UserAgent.RestoreSession(ctx, snap)` SHALL reconstruct one confirmed, acknowledged session using the new UA's private Element, managers and runtime configuration. It SHALL preserve dialog identity and routing, allow AOR and Contact mismatches, and leave reachability, ownership coordination and media to the application. Restore SHALL NOT send traffic, start negotiation or replay establishment callbacks or lifecycle events.

#### Scenario: Silent reconstruction

- **WHEN** a valid session is restored with different endpoint configuration
- **THEN** the returned session is available through `LookupSession` without INVITE, ACK, BYE, dialog setup, `OnSession` or historical confirmation notifications
- **AND** new exchanges use the replacement endpoint's dependencies and effective Contact where applicable

#### Scenario: Remote termination after replacement

- **WHEN** the running replacement receives a matching valid BYE for the restored dialog
- **THEN** it replies statefully with 200 and terminates only that session

#### Scenario: Local termination after replacement

- **WHEN** the application terminates a different restored session with an initialized local sequence
- **THEN** its BYE uses the saved route set, current peer target, original identifiers and next local CSeq

### Requirement: Session restore commits exclusively and atomically

Restore SHALL publish the attached session, dialog route and lookup entry together or leave no residue. It SHALL reject invalid or unsupported session or dialog data, non-restorable state, cancellation before commit and an occupied dialog ID with inspectable errors. It SHALL NOT overwrite, merge or return an existing session as a successful restore.

#### Scenario: Failed admission

- **WHEN** a snapshot is malformed, terminal or unsupported, or cancellation wins before publication
- **THEN** no route, session, watcher or callback from that attempt remains and existing entries are unchanged

#### Scenario: Concurrent or repeated restore

- **WHEN** two callers restore the same free ID concurrently and the winner remains registered
- **THEN** exactly one succeeds and the other reports a conflict
- **AND** identical, older and newer valid snapshots all conflict while that ID is occupied

#### Scenario: Ingress races commit

- **WHEN** a matching BYE races restore
- **THEN** it either follows ordinary lookup-miss behavior or reaches a fully attached session capable of answering and retiring, never a partial route

### Requirement: Recovery respects endpoint lifecycle

The UA SHALL admit local restore before startup and while running, serialize publication with lifecycle transitions, and reject restore during startup, after shutdown begins or after close. Pre-start restoration SHALL NOT admit networking before startup succeeds.

#### Scenario: Loaded before traffic

- **WHEN** a session is restored before `Start`
- **THEN** lookup and subscriptions work but network operations through the session or exposed dialog cannot send or consume CSeq
- **AND** after successful startup the route is ready when the endpoint first serves traffic

#### Scenario: Startup rollback or close before startup

- **WHEN** admitted startup fails or an endpoint with preloaded sessions closes before starting
- **THEN** it releases those sessions locally without BYE

#### Scenario: Lifecycle race

- **WHEN** restore races startup or shutdown
- **THEN** the transition either observes the whole restored session or prevents its publication, without orphaned routes

### Requirement: Dynamic registration outcomes are independent of event handlers

A dynamic `RegisterOperation` SHALL collect startup response/error evidence through the private startup path, independent of binding event delivery. Blocked, unbound, or absent application event handlers SHALL NOT delay, lose, or rewrite the operation outcome, and cancellation SHALL NOT emit SIP CANCEL.

#### Scenario: Blocked subscriber does not block Wait

- **WHEN** an application event handler blocks while the initial REGISTER completes and `RegisterOperation.Wait` is called
- **THEN** Wait observes the committed outcome without waiting for that handler

#### Scenario: Cancel races preserved response evidence

- **WHEN** operation cancellation races a final response or transport error
- **THEN** the operation preserves the outcome committed by the private startup path, sends no SIP CANCEL, and does not stop confirmed registration maintenance

### Requirement: A UserAgent validates restored registrations

The UserAgent SHALL restore only a snapshot matching its AOR, bind it to the private runtime, and reject mismatched or malformed input before visible admission. Only restore policy is accepted; nonzero authenticator, attempt, redirect, or logger overrides SHALL be rejected because the UA supplies runtime.

#### Scenario: AOR mismatch or runtime override

- **WHEN** an application restores a snapshot for another AOR or supplies a nonzero runtime override
- **THEN** restore returns an inspectable error, sends nothing, and is not discoverable

### Requirement: Pre-start restore is staged dormant

Before successful startup, restore SHALL stage the registration for lookup/subscription without startup or traffic. The public handle SHALL NOT start or send maintenance before the startup commit supplies private startup capability.

#### Scenario: Pre-start lookup

- **WHEN** restore succeeds before `Start` and the application inspects, subscribes to, or publicly starts it
- **THEN** restored state is visible, public start fails as a bypass, and no REGISTER or maintenance is sent

### Requirement: Startup commit controls restored startup

Successful startup SHALL start staged restorations atomically with its commit through the private capability. Failure or cancellation SHALL roll them back without traffic, preserving startup errors.

#### Scenario: Startup rollback

- **WHEN** startup fails after restored registrations are staged
- **THEN** rollback sends no maintenance and discards private startup capability

### Requirement: Restore rejects identity collisions

Restore SHALL reject collision with a configured registration key, even pre-start, or a tracked AOR/configured-registrar pair. A concurrent restore and `DoRegister` for one pair SHALL have exactly one winner.

#### Scenario: Collision and race

- **WHEN** restore duplicates a configured registrar or races `DoRegister`
- **THEN** the collision or loser reports conflict and no duplicate is tracked

### Requirement: Running restore is atomic and operationless

After successful startup and before shutdown, restore SHALL validate, track, and privately start atomically. It SHALL return only the registration handle, without a `RegisterOperation` or fabricated response.

#### Scenario: Running endpoint restore

- **WHEN** a running endpoint admits a valid noncolliding snapshot
- **THEN** the active registration becomes discoverable as one outcome with no operation handle or network wait

### Requirement: Staged restore lifecycle reflects actual local stop

The private managed lifecycle SHALL expose closure through a read-only query rather than shared atomic ownership. `Registration.Stop` SHALL atomically seal local admission under the registration lock and notify its managed owner only after registration and manager locks are released. Stopped staged entries SHALL be released synchronously without re-entering `UserAgent.mu`; stale startup SHALL be impossible.

#### Scenario: Stopped staged key can be restored again

- **WHEN** the application stops a staged restored registration before startup and restores the same key again
- **THEN** the first handle is not restarted, the replacement stages cleanly, and startup produces no stale duplicate maintenance

#### Scenario: Startup cancellation and stop race cleanup

- **WHEN** startup is pre-canceled or races `Stop` of a staged restore
- **THEN** staged entries are retired without `UserAgent.mu` re-entry; if `Stop` wins no new traffic is admitted, already admitted work is not undone, and a later startup cannot restart a stale handle

### Requirement: Restore respects endpoint lifecycle

Restore SHALL be rejected during startup or after shutdown/close begins. Shutdown SHALL stop restored maintenance under existing rules without implicit deregistration.

#### Scenario: Shutdown races maintenance

- **WHEN** shutdown begins while restored maintenance is due or active
- **THEN** no new maintenance is admitted and no removal REGISTER is initiated
