# Spec Delta

## MODIFIED Requirements

### Requirement: Registered dialogs can send ordinary in-dialog requests

Construction SHALL bind a non-nil request attempt producer. Registration and ingress SHALL NOT rebind it. A registered confirmed dialog SHALL send ordinary in-dialog requests using its routing and CSeq, with first-send ordering shared with BYE. The dialog SHALL NOT own transports or transactions. An unregistered, unconfirmed, closing, or terminated dialog SHALL reject managed sends before allocating CSeq. A UA-managed UAC awaiting its initial ACK SHALL also reject ordinary sends.

#### Scenario: Standalone send and detach

- **WHEN** the owner sends an ordinary in-dialog request on a registered confirmed dialog
- **THEN** it reaches the peer with the dialog's route and next CSeq and returns its final response
- **AND** detaching the entry keeps the dialog live and preserves its outbound binding but rejects subsequent managed sends without wire traffic or CSeq allocation

#### Scenario: Ingress does not rebind outbound sends

- **WHEN** an ordinary managed request arrives for the dialog on a different endpoint
- **THEN** the next new local request still uses the originally bound attempt producer, subject to its SIP route set and CSeq

#### Scenario: Missing outbound dependency

- **WHEN** a dialog constructor is called with a nil or typed-nil producer
- **THEN** it returns an unclassified error and no dialog is created

#### Scenario: A single outbound contract for both roles

- **WHEN** a consumer passes the same non-element implementation of request attempt production to either constructor with a valid establishing exchange for that role
- **THEN** construction succeeds without consulting transports or transactions, producing attempts, or sending SIP traffic

## ADDED Requirements

### Requirement: Standalone UAS registration can observe an explicit initial INVITE transaction

Standalone registration SHALL accept the exact initial INVITE server transaction for a UAS dialog and bind it before ingress publication. It SHALL NOT look up that transaction through the outbound dependency. A supplied transaction that does not belong to the initial UAS INVITE SHALL be rejected. Omitting the transaction SHALL NOT impair matching inbound ACK or be treated as evidence of Timer L expiry.

#### Scenario: Explicit initial transaction

- **WHEN** a standalone consumer registers a UAS dialog and supplies the matching initial INVITE transaction
- **THEN** the manager observes initial ACK and normal Timer L expiry on that transaction before publishing the dialog route

#### Scenario: Wrong initial transaction

- **WHEN** a consumer supplies a non-matching transaction at registration, or supplies an initial server transaction for a UAC dialog
- **THEN** registration returns `ErrInvalidRegistration` without publishing the dialog or binding transaction watchers

#### Scenario: No initial transaction supplied

- **WHEN** a consumer registers a confirmed UAS dialog without specifying the initial INVITE transaction
- **THEN** registration succeeds and a matching ingress ACK can still open the BYE gate
- **AND** local close without ACK or normal expiry evidence finishes without sending BYE if its close budget expires
