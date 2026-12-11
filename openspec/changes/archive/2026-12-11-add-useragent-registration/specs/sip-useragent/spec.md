# SIP UserAgent Spec Delta

## ADDED Requirements

### Requirement: UserAgent starts managed registrations

For both configured and dynamic registrations, the UA SHALL construct a `Registration` with its own Element, AOR, and explicit Contact, track it in its private manager, and run `Registration.Start`. Configured registrations SHALL start only after endpoint startup commits, without waiting for registrar responses or exposing operation handles. Invalid configuration or failed endpoint startup SHALL NOT send REGISTER.

#### Scenario: Configured startup for independent registrars

- **WHEN** a UA starts successfully with two configured registrars and one does not reply
- **THEN** no REGISTER was sent during construction, `Start` returns without waiting for either reply, and both registrars can receive their initial exchanges independently

#### Scenario: Endpoint startup fails

- **WHEN** endpoint startup fails or is canceled before it commits
- **THEN** none of the configured registrations sends REGISTER

#### Scenario: Dynamic startup uses the owned Element

- **WHEN** the application calls `Register` on a started UA with a context carrying a different Element
- **THEN** REGISTER uses only the UA's Element, and its operation leads to the same managed registration and binding controls as configured startup

#### Scenario: Dynamic startup is rejected outside the endpoint lifetime

- **WHEN** an application calls `Register` before startup or after shutdown begins
- **THEN** the UA rejects it without sending REGISTER

### Requirement: Dynamic registration exposes a UserAgent request operation

Dynamic `Register` on a started UA SHALL return a `useragent.RegisterOperation` for the initial exchange only. The operation SHALL expose the admitted `Registration` and a repeatable final outcome without waiting for background recovery. Canceling a waiter SHALL NOT cancel startup. Canceling the operation before the startup outcome commits SHALL abandon startup without sending SIP CANCEL; cancellation after that commit SHALL NOT rewrite the outcome or stop the registration.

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

- **WHEN** dynamic `Register` admits an exchange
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
