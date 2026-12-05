## ADDED Requirements

### Requirement: A standalone manager owns outgoing registrations

The framework SHALL provide a client registration manager usable without a UserAgent. Within a manager, each AOR and configured registrar pair SHALL have at most one active registration, with independent state for distinct pairs. The manager SHALL use the explicitly selected Element without owning its lifecycle.

#### Scenario: Independent registrars and duplicate admission

- **WHEN** a standalone application starts registration for one AOR at two independent registrars and attempts a duplicate start at the first
- **THEN** the two registrations operate independently and the duplicate fails with an inspectable conflict without sending a REGISTER

### Requirement: Initial operation and registration have separate lifetimes

Registration startup SHALL expose a finite operation with an observable, repeatable final outcome and an accessible registration handle. Canceling a waiter SHALL NOT cancel the operation. Canceling a pending initial operation SHALL stop that startup and disarm its automatic work without sending SIP CANCEL. Canceling a completed initial operation SHALL NOT stop an active registration.

#### Scenario: Initial operation completes while refresh stays active

- **WHEN** the initial REGISTER is confirmed and the caller waits or cancels the already completed operation
- **THEN** the initial final response remains observable and automatic refresh remains enabled

#### Scenario: Cancellation wins before startup confirms

- **WHEN** startup is canceled before its outcome commits and a response arrives afterward
- **THEN** the outcome remains canceled, automatic work is not armed, and no SIP CANCEL is sent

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

### Requirement: Applications control each owned binding independently

Applications SHALL be able to add a Contact and manually refresh, replace, or unregister each owned binding independent of the others. A concurrent timer and manual action SHALL NOT produce overlapping exchanges. Contact replacement SHALL request removal of the old Contact and addition of the new one within the same REGISTER, and change the binding handle's Contact only after confirmation. Removal SHALL target only the selected Contact with zero expiry and SHALL NOT use wildcard removal.

#### Scenario: Replace or remove one of two bindings

- **WHEN** an application replaces or unregisters one of two confirmed bindings for the same registration
- **THEN** the request changes only that Contact binding, without removing or rescheduling the sibling as a side effect

#### Scenario: Failed replacement retains confirmed state

- **WHEN** the registrar rejects a Contact replacement
- **THEN** the caller sees the failure and the previous confirmed Contact and expiration are not replaced by the rejected values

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
