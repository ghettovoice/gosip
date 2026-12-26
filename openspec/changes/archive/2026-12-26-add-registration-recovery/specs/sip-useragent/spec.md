# Spec Delta

## MODIFIED Requirements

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

## ADDED Requirements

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
