# SIP UserAgent Spec Delta

## ADDED Requirements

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

The session SHALL delegate custom outbound in-dialog requests to its own dialog's managed send path. Applications MAY subscribe to semantic dialog events but SHALL NOT replace the dialog's built-in inbound actions through subscriptions. Re-INVITE and UPDATE negotiation are outside the initial session behavior.

#### Scenario: Unsupported method stays on the owned branch

- **WHEN** an unsupported valid request for an owned session arrives with dialog observers installed
- **THEN** the dialog sends the appropriate stateful 405 or 501 rather than invoking an application responder or passing the request to a proxy as unowned traffic

## MODIFIED Requirements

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

### Requirement: Operation cancellation semantics

Canceling the operation context SHALL stop application waiting, release partial operation state, and report a canceled outcome. For non-INVITE methods it SHALL NOT emit CANCEL, and responses already in flight SHALL NOT surface after cancellation. An INVITE operation SHALL retain only the bounded protocol state needed to complete cancellation and handle late 2xx without publishing new sessions.

#### Scenario: Context canceled before final response

- **WHEN** the operation context is canceled before a final response arrives
- **THEN** the operation reports a canceled outcome and no later response for it is published as new progress or a new session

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

A constructed UA SHALL advertise BYE for managed dialogs and INVITE only when OnInvite is configured. MESSAGE and OPTIONS SHALL retain their existing handler and auto-answer rules. A zero-value UA SHALL advertise neither INVITE nor BYE. The UA SHALL NOT advertise session-update methods or the 100rel option tag in phase 3.

#### Scenario: Advertised methods reflect handlers

- **WHEN** a constructed UA has a MESSAGE handler and OPTIONS auto-answer enabled but no OnInvite handler
- **THEN** its capabilities include MESSAGE, OPTIONS, and BYE, but not INVITE or session-update methods

#### Scenario: INVITE opt-in

- **WHEN** a constructed UA has an OnInvite handler
- **THEN** its capabilities include INVITE without changing its MESSAGE and OPTIONS advertisement
