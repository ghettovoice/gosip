# Spec Delta

## ADDED Requirements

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
