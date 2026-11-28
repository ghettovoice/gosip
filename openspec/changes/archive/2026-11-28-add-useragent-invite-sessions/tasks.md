# Tasks

## 1. Standalone dialog manager

- [x] 1.1 Require an outbound Element in `NewUAC`/`NewUAS` and migrate all callers. Add manager-scoped `RegisterDialog`, `UnregisterDialog`, and `LookupDialog` to `sip/dialog`, without branch handlers in the registry. Verify duplicate rejection within one manager, independent manager namespaces, and detach/re-registration without changing the dialog state or sending anything on the wire.
- [x] 1.2 Add transaction-first ingress, dialog-owned protocol actions/events, `Dialog.Terminate(ctx, cause)` with its bounded BYE and Timer L gate, automatic retirement, and forced manager close. Verify standalone BYE and retransmission, cross-Element ingress for a new BYE with same-Element retransmission, stale CSeq/500, 405/501, tagged fallthrough, ACK without transaction/response/CSeq changes, late termination replay, same-instance registration rejection across managers, and route retirement and force close independent of public observers.

## 2. UA composition and session core

- [x] 2.1 Construct the UA-owned manager and delegate ingress without separate attachment. Add one-to-one per-confirmed-branch dialog/session association and `BindDialogHandler`; verify setup ordering, explicit capability advertisement, shared UA dialog lookup across Elements, separate-manager isolation, incoming INVITE opt-in, and unchanged MESSAGE/OPTIONS behavior.
- [x] 2.2 Add `Session.Terminate(ctx, cause)` and `Session.BindTerminatedHandler` termination subscriptions, plus graceful manager shutdown over the dialog-owned BYE path. Verify a canceled waiter, shared BYE, crossed BYE, closure notification, late subscription replay, ACK/timeout gating, and forced deadline cleanup.
- [x] 2.3 Add managed `Dialog.Request` and make `Session.Request` delegate to it, with method guards and route/CSeq preservation. Verify a stateful round trip, stable outbound binding after ingress on a different Element, and dialog-owned 405/501 responses cannot be overridden by observers.

## 3. Incoming INVITE exchange

- [x] 3.1 Add the opaque offer/answer SPI, explicit body pass-through, and INVITE Contact selection. Verify body/content-type preservation without SDP parsing and preserve existing MESSAGE/OPTIONS Contact tests. Define detached provisional-answer body matching for reuse and final consistency.
- [x] 3.2 Add initial INVITE ownership and responder methods with stable To tag and a single final decision. Verify stateful ringing/decline, matched CANCEL before final (`200` plus INVITE `487`), matched CANCEL after a committed final (`200` only), fallthrough on unowned CANCEL, and wrong-Element CANCEL fallthrough despite a shared UA. Add `Progress` for a tagged 183 using the same responder and final gate.
- [x] 3.3 Stage the dialog route before 2xx, commit confirmation on successful send, and drive retransmission from the dialog's acknowledgment signal. Verify failed send produces no confirmation, `Accept` does not wait for ACK, matching ACK stops retransmission, and UAS BYE waits for ACK or timeout. Prove with a transport barrier that ACK and immediately following BYE can be handled before `Accept` returns, with ordered events, observable closure, and replay to a session observer bound after `Accept` returns. Reuse the sent preview in the accepting 2xx without a second answer.

## 4. Outgoing INVITE and fork observation

- [x] 4.1 Add attempt ownership and pre-Start response/state observation using `ClientTransactionHandler`, preserving `Element` DNS failover and existing logical auth/redirect limits. Prove an immediate response during `Start` is not lost or misattributed and verify INVITE auth retry, redirect, decline, and transport-candidate failover.
- [x] 4.2 Add branch coordination, per-branch negotiation, ACK preparation/replay, and `OnSession`, `First` and `Wait`. Verify the shared dialog-added setup path, early branch retirement, two successful forks without automatic BYE/CANCEL, mixed negotiation outcomes, offer-in-2xx/answer-in-ACK, and repeated 2xx after session close; early branches have no Session and promotion keeps their Dialog instance. Deliver one eligible early-media preview per branch before the final, and validate final consistency without renegotiating. Document keep-all and the use of dialog subscriptions.
- [x] 4.3 Separate application cancellation from bounded wire cleanup. Verify CANCEL before the first 2xx and after the first published session, including at most one eligible wire CANCEL, ACK then BYE for a new canceled fork, ACK replay only for an already published fork, and observer cleanup at the transaction boundary. Verify CANCEL after early-only media retires the branch without a Session.

## 5. Lifecycle and integrated checks

- [x] 5.1 Coordinate UA `Shutdown` and `Close` with the owned manager. Verify graceful pending-INVITE and late-2xx cleanup while dialog routing stays available, no new BYE during force close, and no effect on separate managers or borrowed Elements.
- [x] 5.2 Run the full two-Element INVITE flow with only UAs mounted, standalone manager dispatch, and proxy fallthrough under the race detector. Cover early-only cancellation and same-dialog confirmation end to end with application media stand-ins. Verify public cross-Element BYE on a shared UA without moving its outbound binding. Run `task --force test`, `task --force lint`, `openspec validate add-useragent-invite-sessions --strict`, and `git diff --check` before handing off for review.
