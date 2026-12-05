## ADDED Requirements

### Requirement: UserAgent starts managed REGISTER operations

The UA SHALL own a client registration manager and expose dynamic `Register` and explicit configured startup. Both paths SHALL use the same manager, the UA's configured AOR and initial Contact, and the Element supplied through context. Missing identity, Contact, or Element SHALL fail before sending.

#### Scenario: Configured startup for independent registrars

- **WHEN** a UA with two registrar configurations is constructed, attached, and then explicitly asked to start those registrations on a ready Element
- **THEN** no REGISTER is sent before startup and both registrar operations are returned without waiting for either registrar's response

#### Scenario: Dynamic startup exposes the same registration model

- **WHEN** the application uses `Register` with the configured UA identity and a sending Element
- **THEN** the operation exposes the same registration and binding controls as an operation started from configuration

### Requirement: Registration startup is explicit and outbound only

Construction and component attachment SHALL NOT initiate registration traffic. Configuring outbound registration SHALL NOT claim or advertise inbound REGISTER.

#### Scenario: Inbound behavior remains unchanged

- **WHEN** an application enables configured outbound registration and an inbound REGISTER is delivered to the UA
- **THEN** the UA does not claim the request and does not advertise REGISTER as an inbound capability

### Requirement: UserAgent stops only its owned registration manager

UA shutdown and close SHALL seal its registration manager and stop its automatic work without implicit deregistration, closing an attached Element, or affecting a standalone manager. Graceful shutdown SHALL drain its owned registration work only within the shutdown budget.

#### Scenario: UA and standalone manager share an Element

- **WHEN** the UA shuts down while it and an independent registration manager use the same Element
- **THEN** the UA stops its own registration work and the independent manager and Element remain usable
