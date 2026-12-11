# SIP Registration Spec Delta

## Purpose

Maintain outbound SIP registration bindings, observe their confirmed state, and control their lifetime independently of the UserAgent.

## ADDED Requirements

### Requirement: A registration can run without a manager

`registration.New` SHALL construct an inert registration using an explicit Element and copied options. A `Registration` SHALL be usable without a manager or UserAgent. The registration SHALL use the Element supplied to its constructor, regardless of later caller contexts, and SHALL NOT own that Element's lifecycle.

#### Scenario: A standalone caller uses a registration directly

- **WHEN** a caller constructs a registration with one Element and starts it with a context carrying a different Element
- **THEN** construction sends nothing and the first REGISTER uses only the constructor's Element

### Requirement: A manager tracks existing registrations

`TrackRegistration` SHALL accept an existing, not-yet-started registration for lookup and shutdown. It SHALL NOT create or start a registration. Within a manager, each AOR and configured registrar pair SHALL have at most one tracked registration, with independent state for distinct pairs. A registration SHALL NOT be tracked by more than one manager.

#### Scenario: Independent registrars and duplicate admission

- **WHEN** a standalone application tracks registrations for one AOR at two independent registrars and attempts to track another registration at the first
- **THEN** the two tracked registrations are available independently and the duplicate fails with an inspectable conflict, without any REGISTER sent by tracking

### Requirement: Applications can look up managed registrations

The manager SHALL return the tracked `Registration` for the AOR and configured registrar SIP URI without sending a request. The lookup SHALL NOT use a resolved address or redirect target as the key. A found registration need not have a confirmed binding. A stopped registration SHALL NOT be returned.

#### Scenario: Lookup during the initial exchange

- **WHEN** the initial REGISTER has not started or is still pending
- **THEN** lookup by the AOR and configured registrar returns the tracked registration with its pending initial binding

#### Scenario: Lookup after the initial exchange fails

- **WHEN** a tracked registration's initial exchange fails without canceling startup
- **THEN** lookup still returns the registration and its initial binding exposes the failed outcome

#### Scenario: Lookup is stable across routing changes

- **WHEN** REGISTER succeeds at an address selected by DNS or after a redirect to a different registrar URI
- **THEN** lookup by the original configured registrar URI still returns the same registration without sending another REGISTER

### Requirement: A standalone registration starts its first exchange directly

`Registration.Start(ctx)` SHALL run the initial exchange, including immediate protocol retries, and return its final response when available and an execution or confirmation error when applicable. It SHALL NOT require or expose a UserAgent operation handle. A registration SHALL admit only one initial exchange; subsequent maintenance is independent of the startup context.

#### Scenario: Startup completes while refresh stays active

- **WHEN** `Start` returns a confirmed result and the caller later cancels the startup context
- **THEN** the registration remains visible and automatic refresh remains enabled

#### Scenario: Startup is called more than once

- **WHEN** another `Start` is called during or after the first exchange
- **THEN** it fails without sending another initial REGISTER

#### Scenario: Cancellation wins before startup confirms

- **WHEN** the startup context is canceled before its outcome commits and a response arrives afterward
- **THEN** `Start` returns cancellation, the registration stops without arming automatic work or sending SIP CANCEL, and it is no longer visible if tracked
- **AND** the same manager cannot track a new registration for that pair before the prior transaction receives a final response or times out

### Requirement: REGISTER exchanges preserve their sequence

REGISTER SHALL use the registrar as Request-URI, the AOR as the registered identity, and the selected owned Contact as a binding. It SHALL use stateful non-INVITE transactions and serialize logical exchanges for the same registration. A new REGISTER in the sequence SHALL preserve Call-ID, increment CSeq, and use a fresh transaction branch.

#### Scenario: A new exchange follows the previous one

- **WHEN** a confirmed binding is refreshed
- **THEN** the new transaction uses the same Call-ID, the next CSeq, and a fresh branch without overlapping the previous exchange

### Requirement: REGISTER protocol retries are bounded

Configured authentication and safe redirect policies SHALL be bounded. A 423 with a higher valid Min-Expires for a positive-expiry request SHALL trigger one interval retry when the exchange budget permits, never a loop.

#### Scenario: Challenge and adjusted minimum interval

- **WHEN** the registrar challenges a REGISTER and then rejects its requested interval with 423 containing a higher valid Min-Expires
- **THEN** applicable retries preserve the registration identity, use increasing CSeq and fresh branches, and the interval retry requests at least the server's minimum

### Requirement: SIP clients can extract redirect targets without a UserAgent

`sip.RedirectTargets` SHALL return detached, cleaned SIP/SIPS Contact URIs from the supplied response headers in descending `q` order, preserving order at equal priority. It SHALL support requiring SIPS. Callers choose which responses to process, which targets to trust, and whether to send a request.

#### Scenario: A custom client examines redirect Contacts

- **WHEN** a client requires SIPS and supplies headers containing valid SIPS Contacts, plain SIP Contacts, and unusable Contacts
- **THEN** the helper returns only usable SIPS targets, removing URI headers and `method` without modifying the response headers or sending a request

### Requirement: Registration confirmation uses the granted binding lifetime

A positive REGISTER SHALL confirm a binding only when a successful response contains its matching Contact and a usable positive expiry. The Contact expiry takes precedence; response Expires is used only when the matching Contact omits its expiry. The requested TTL and foreign Contacts SHALL NOT establish or extend confirmation.

#### Scenario: Registrar grants less than requested

- **WHEN** the registrar returns an owned Contact with a shorter lifetime than requested alongside unrelated Contacts
- **THEN** the binding's confirmation and refresh schedule use only its own granted lifetime

#### Scenario: Missing confirmation and expiry during recovery

- **WHEN** a refresh fails or a success response does not confirm the owned Contact with a usable expiry
- **THEN** the exchange does not extend the binding's previous expiry and the binding reports expiry if that time elapses before recovery

### Requirement: Automatic refresh and recovery are binding scoped

Automatic refresh SHALL be enabled by default at the configured fraction of the confirmed lifetime. Temporary failures SHALL be observable and retried with bounded-delay backoff without extending the confirmed expiry. Manual-only mode SHALL NOT send background refreshes or retries.

#### Scenario: Manual-only binding

- **WHEN** a manual-only registration is confirmed and the automatic refresh point passes before the application asks to renew it
- **THEN** no automatic REGISTER is sent and the application can explicitly refresh using the same binding handle

### Requirement: Registration subscriptions replay state and report binding changes

A new subscription SHALL receive the current state of its registration's bindings before subsequent binding changes. Each event SHALL identify its binding and carry its state at the event. Changes SHALL include confirmation, exchange failure, expiry, and confirmed removal. Delivery SHALL NOT omit or duplicate a change across the replay boundary.

#### Scenario: Subscription after the first exchange settles

- **WHEN** the application subscribes after the first exchange has confirmed or failed
- **THEN** the initial replay reflects the committed outcome without retaining the return value from `Start`

#### Scenario: A commit races the subscription

- **WHEN** a binding changes while the application subscribes
- **THEN** the change is represented either in the initial state or in the subsequent ordered events, not both

#### Scenario: Failed refresh and expiry are distinct

- **WHEN** a refresh fails and the previously confirmed lifetime later expires without another success
- **THEN** the application observes the failure without premature loss of confirmation, then a separate event for expiry at the confirmed deadline

#### Scenario: Manual-only binding expires or is removed

- **WHEN** a manual-only binding reaches its confirmed deadline or the registrar confirms its explicit removal
- **THEN** the application observes the respective expiry or removal without the manager initiating a background REGISTER

#### Scenario: Unbound handler sees no further events

- **WHEN** the application unbinds a handler and a binding later changes
- **THEN** no new delivery begins for that handler

### Requirement: Applications control each owned binding independently

Applications SHALL be able to add a Contact and manually refresh, replace, or unregister each owned binding independently. Timer and manual actions SHALL NOT overlap exchanges. Replacement SHALL remove the old Contact and add the new one in the same REGISTER, updating the handle only after confirmation. Removal SHALL target only the selected Contact at zero expiry, never a wildcard. A REGISTER containing a zero-expiry change SHALL NOT follow redirects.

#### Scenario: A binding control is called before startup

- **WHEN** an application calls a binding control before `Start` claims the initial exchange
- **THEN** the call fails without sending a REGISTER

#### Scenario: Replace or remove one of two bindings

- **WHEN** an application replaces or unregisters one of two confirmed bindings for the same registration
- **THEN** the request changes only that Contact binding, without removing or rescheduling the sibling as a side effect

#### Scenario: Failed replacement retains confirmed state

- **WHEN** the registrar rejects a Contact replacement
- **THEN** the caller sees the failure and the previous confirmed Contact and expiration are not replaced by the rejected values

#### Scenario: Removing a Contact whose registration was not confirmed

- **WHEN** a redirected positive REGISTER may have been applied without establishing a confirmed lifetime
- **THEN** subsequent removal targets the registrar that may hold the Contact and cannot confirm removal by following another redirect

#### Scenario: Refresh of a confirmed binding receives a redirect

- **WHEN** the registrar redirects a refresh of a confirmed binding
- **THEN** the redirect is returned as a SIP outcome without retargeting the binding, and subsequent removal still targets the same registrar URI

### Requirement: Management stops without implicit deregistration

Stopping a registration or closing its manager SHALL stop automatic work without initiating a removal REGISTER. Shutdown SHALL seal admission and bound draining to its shutdown context. A stopped registration SHALL NOT resume from a pending timer or a late response. The manager SHALL NOT close the sending Element.

#### Scenario: Shutdown races a scheduled refresh

- **WHEN** the manager shuts down with a timer due or with a REGISTER already in flight
- **THEN** it prevents new maintenance work and bounds the drain without sending a removal REGISTER or closing the Element

### Requirement: Basic registration does not advertise SIP Outbound

The basic registration manager SHALL NOT advertise the `outbound` option tag or originate `+sip.instance` or `reg-id` Contact parameters.

#### Scenario: Inspection of a basic REGISTER

- **WHEN** the manager sends a normal REGISTER through its built-in request path
- **THEN** the message includes no `outbound` option tag and no `+sip.instance` or `reg-id` Contact parameters
