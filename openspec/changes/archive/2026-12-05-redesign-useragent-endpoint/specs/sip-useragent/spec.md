## MODIFIED Requirements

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

## ADDED Requirements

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

### Requirement: A UserAgent owns its endpoint dialog dispatch

Each UserAgent SHALL create and own its dialog manager and attach its own dialog dispatch internally. Outgoing INVITE SHALL need no incoming handler. Initial inbound INVITE SHALL be handled and advertised only when OnInvite is configured, subject to the local claim rules.

#### Scenario: Endpoint requires no separate manager attachment

- **WHEN** an application starts the endpoint without separately mounting a dialog manager
- **THEN** the UA can originate INVITE, accept local initial INVITE when OnInvite is configured, and route matching in-dialog requests

#### Scenario: Distinct endpoints do not share a registry

- **WHEN** a dialog is established on endpoint A and a matching request arrives on separate endpoint B
- **THEN** B cannot find or mutate A's dialog through its own manager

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

### Requirement: Unhandled inbound requests reach an optional application fallback

The UA SHALL offer an optional fallback with a reason for requests not handled by an earlier role, a dialog, or an ordinary method handler. The application MAY consume or respond through the stack, or decline. Declined requests without a response SHALL continue to the existing receiver. The fallback SHALL NOT answer ACK or send a second final response.

#### Scenario: Foreign destination does not reach the normal handler

- **WHEN** a new INVITE neither matches a configured transit role nor targets the local identity or an admitted alias
- **THEN** OnInvite is not called and the fallback receives the request with a non-local reason if configured

#### Scenario: Fallback answers or declines

- **WHEN** the fallback answers an eligible request through its responder or declines a different request without responding
- **THEN** the first request gets only that answer and the second continues to the existing receiver without creating a fallback transaction

## REMOVED Requirements

### Requirement: Explicit construction and element registration

**Reason**: Explicit attachment and per-operation Element selection are incompatible with the new endpoint ownership contract.
**Migration**: Construct one endpoint per UserAgent and call Start; use standalone Element composition when the application owns the stack.

### Requirement: A UserAgent owns its dialog manager

**Reason**: The old contract shares UA dialog lookup across attached Elements. The replacement retains UA-owned dialog management but isolates one endpoint from another.
**Migration**: Start the UA without attaching a manager. For cross-Element dialog dispatch, mount a standalone dialog manager directly on those Elements.
