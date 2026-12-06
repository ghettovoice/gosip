# Tasks

Use `design.md` for the exchange boundaries and the `sip-dialog` and
`sip-useragent` spec deltas for observable acceptance criteria.

## 1. Dialog routing and transaction seams

- [x] 1.1 Make the dialog's remote target a synchronized, detached routing snapshot for request builders, ACK, and `Dialog.Snapshot()`; add tests for a refresh with strict and loose routes, a failed commit, and mutation of returned data.
- [x] 1.2 Add an internal managed INVITE first-send path using the dialog's shared send gate and Element transaction attempts, without going through the ordinary final-only waiter. Test CSeq and first-send order against ordinary requests and BYE, early response capture, and continued rejection of reserved methods by generic `Request`.
- [x] 1.3 Add narrow inbound re-INVITE and accepted ACK dispatch for managed dialogs. Test the receiving Element's transaction ownership, stale INVITE CSeq, role-independent 2xx ACK matching, and unchanged initial ACK, non-2xx ACK, standalone 405, and unowned fallthrough behavior.

## 2. Session update exchange

- [x] 2.1 Add and document `Session.ReInvite`, `Options.OnReInvite`, and `IncomingReInvite`, with a per-session admission slot. Test invalid offers and unsendable states before CSeq allocation, concurrent local conflict, crossed 491, higher-CSeq 500 with Retry-After, and eligibility after the appropriate final/ACK boundary.
- [x] 2.2 Drive outbound offers over the concrete INVITE attempt. Test valid 2xx answer delivery after ACK, Contact-before-ACK routing, repeat 2xx replay, invalid-answer and invalid-Contact cleanup, unchanged target on non-2xx, 408/481 and normal transaction timeout, and no automatic retry for 491, 3xx, 401, or 407.
- [x] 2.3 Dispatch inbound offered re-INVITE to the opt-in handler on its existing session. Test detached bodies, 488/400/420 rejections, default 488 on handler exit or decision timeout, real-send outcome of `Accept`, target update only after successful send, and dialog-scoped Allow without changing Element capabilities.
- [x] 2.4 Track accepted inbound exchanges independently of the negotiation slot and retransmit each 2xx within its ACK budget. Use in-memory `synctest` cases to cover retransmitted requests, an ACK arriving during first send, lost/mismatched ACK, independent old/new ACK tracking, and the newer re-INVITE exception to timeout-driven BYE.

## 3. Cancellation and teardown

- [x] 3.1 Extend CANCEL ownership to re-INVITE without changing initial INVITE handling. Test correct and wrong receiving Elements, CANCEL versus 2xx, 487 with later session reuse, and at most one eligible outbound CANCEL per transaction.
- [x] 3.2 Separate bounded protocol cleanup from caller and session lifetimes. Test first and repeated late 2xx after cancellation or BYE, no additional BYE after termination, graceful and forced shutdown with a blocked handler, and release of responders, watchers, and admission state.

## 4. End-to-end Verification

- [x] 4.1 Add a loopback integration case using the public APIs for hold/resume initiated from both sides, then BYE. Verify that identity stays unchanged and no new session is published. Check wire routing against a scripted peer that changes Contact on an accepted exchange.
- [x] 4.2 Run `task test:unit`, `task test:integration`, `task lint`, and `openspec validate add-useragent-reinvite --strict` before requesting implementation review.
