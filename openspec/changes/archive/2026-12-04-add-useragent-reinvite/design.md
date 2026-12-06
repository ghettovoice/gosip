# Design

## Context

See `proposal.md` for motivation. `Session.Request` delegates to the
registered dialog's ordinary send path, which intentionally reserves
INVITE and UPDATE. `dialog.Manager` runs after Element transaction
dispatch, selects an exact dialog by tags and Call-ID, and creates
server transactions on the receiving Element. The existing dialog ACK
API and event are scoped to the initial INVITE. The initial UA INVITE
also owns fork publication, CANCEL correlation and 2xx replay; none
of those operations can be used unchanged for a session update.

## Goals / Non-Goals

**Goals:**

- Keep the same Session, Dialog, and Element bindings throughout updates.
- Make wire obligations independent of caller waits, application
  callbacks, and session retirement, with bounded cleanup.
- Give target refresh, final response selection, and teardown explicit
  ordering boundaries.

**Non-Goals:**

- No media interpretation, automatic answer generation, or changes to
  the initial `OfferAnswerNegotiator` contract.
- No standalone dialog negotiation API or general inbound method hook.
- No initial INVITE behavior changes or new policy/transaction layer.
  Deferred protocol features are listed in the proposal.

## Decisions

### Put re-INVITE policy on Session, not on Request or initial Invite

Add `(*Session).ReInvite(ctx context.Context, offer Body)
(*sip.ResponseEnvelope, error)` and an opt-in UA option `OnReInvite` of
type `func(context.Context, *IncomingReInvite)`. The responder exposes
`Session() *Session`, `Offer() Body`, `Accept(ctx context.Context, answer Body) error`,
and `Decline(ctx context.Context) error`. Offer and answer data are
detached and MIME-validated. `Accept` succeeds only once the 2xx send
and any live target update have succeeded; it does not wait for ACK.
`Decline` sends 488. An invalid answer fails before reserving a final
response. The caller of `ReInvite` supplies the offer and consumes the
answer from the detached response after ACK. A normal non-2xx is
returned as a final SIP response, not converted to a transport error.
A matching 2xx with malformed content is returned alongside an
inspectable error after the ACK attempt.

Run the callback under a bounded exchange context and outside locks; a
callback that ignores cancellation cannot hold up the response decision,
BYE, or shutdown. If the callback returns without deciding or its own
decision budget expires, send 488 unless a final or teardown already won.
The application can stage changes until `Accept` succeeds; success
confirms the local send, not peer receipt. Outbound can be used without
`OnReInvite`; inbound without it keeps the dialog's 405.
Top-level INVITE advertisement still only reflects `OnInvite`; dialog
Allow reflects whether the session has opted in. Decline a bodyless
re-INVITE with 488 when opted in, without dispatching it to application
code. Reject `Require: 100rel` with 420 and `Unsupported: 100rel`. Use
existing MIME/body validation and the UA Contact/AOR policy.

The generic request API would hide the ACK and cancellation obligations.
Reusing `UserAgent.Invite` or `OnInvite` would incorrectly treat the
exchange as initial setup, including retry or fork semantics. No
automatic authentication, redirect, or glare retry is added for this
session method; initial UA operation retry policies stay intact. Callers
who still want the update after 491 can submit a new offer using the
delay guidance in RFC 3261 Section 14.1.

### Split admission from response observation

Use a narrowly scoped internal dispatch binding on the UA-owned dialog;
install it with the session, not through a public lifecycle subscriber.
Run inbound INVITE only after dialog identity, transaction and remote
CSeq checks. Match ACK for a re-INVITE against its own accepted exchange
(dialog identity and INVITE CSeq, in either initial dialog role). Keep
the initial `MatchAck`, acknowledgment event and initial BYE gate
unchanged. Non-2xx ACKs remain with the transaction layer.

The session owns one negotiation admission slot. Reserve before first
wire send or handing an offer to the application. Locally reject overlap
with an inspectable busy result before allocating CSeq. Reuse the
dialog's first-send ordering with ordinary requests and BYE; release the
send gate after admission/send, not after the final response. Reject new
local re-INVITE while the initial INVITE is still establishing or awaiting
its ACK. A crossed inbound INVITE gets 491; a higher-CSeq inbound INVITE
while the previous inbound INVITE has no final decision on the wire
gets 500 with a randomized Retry-After of 0 to 10 seconds. Transaction
retransmissions do not reenter the application. The dialog's usual stale
CSeq rule still applies; a new transaction reusing an already admitted
INVITE CSeq does not start a second negotiation. Record the highest
valid inbound offer CSeq under the same lock that admits negotiations,
so an older request overtaken during dispatch cannot take a free slot.

Release inbound negotiation admission at the final response boundary;
keep the accepted ACK tracker separately. A newer inbound re-INVITE can
be admitted after that boundary even if the previous inbound 2xx is
still being acknowledged. Local initiation waits for the applicable
ACK/transaction boundary of an inbound exchange. On the outbound side,
keep admission until the non-2xx transaction completes or the 2xx ACK
is sent (or bounded cleanup decides the exchange cannot continue). Do
not hold admission for the entire 2xx replay window after a successful
ACK. An old tracker cannot release a newer slot or consume its ACK.

### Keep target state on Dialog and retry state on the exchange

Request construction needs a coherent target/route snapshot; the
existing `prepareReq` reads a target that was immutable. Move mutable
target reads and writes under the dialog's state synchronization,
including the dialog snapshot and every request builder. Validate and detach
Contact before committing it. On inbound success, publish the target
after the 2xx send succeeds and order that commit with subsequent
managed request admission. Stage the ACK matcher before making the 2xx
visible. Do not install a target on a rejected, canceled-before-success,
or failed-send exchange. An inbound malformed Contact is a 400; an absent
Contact leaves the target unchanged.

On outbound success, use a valid Contact from the correlated 2xx to
prepare its ACK and update the live dialog under its state lock. Do not
wait for the first-send gate: a request already built keeps its routing
snapshot; requests built after the commit see the new target. If Contact is absent, retain the previous target. If it
is malformed, use the previous target for the mandatory ACK, report an
invalid response and enter the shared close path. Never take a target
from Record-Route, a network address, or a provisional response in this
profile. Never replace the route set. Repeated old 2xx can replay their
own ACK but cannot overwrite a newer target. This is the 2xx-only
refresh path of RFC 6141 Section 4; it does not send other requests to a
candidate target before accepting it.

Observe the concrete on-wire INVITE attempt through its transaction,
including responses that arrive before the send returns. Build ACK from
the exchange's tags, CSeq, target/route snapshot and INVITE credentials,
then retain the prepared ACK in the response observer, not on Session.
Concurrent session teardown must not prevent building or replaying it
within the bounded observation window. Use the existing INVITE
transaction timing facilities and extract small reusable helpers where
useful; do not reuse the initial branch or notification state machine.

### Let final response selection and dialog termination settle independently

Correlate CANCEL by receiving Element and concrete INVITE server
transaction key. One retained inbound record covers both CANCEL
correlation and shutdown revocation, including early rejections.
Remember a CANCEL that wins before an eligible offer's responder
attaches; select 487 without invoking the handler. A CANCEL after a
committed final gets its own 200 and does not replace the final.
For an outbound cancellation after first send, stop the
caller's wait, send at most one eligible CANCEL, and keep a bounded
observer for the final response. A 487 or other ordinary non-2xx
requires no BYE. If a late 2xx wins after the caller has stopped
waiting, ACK it and, if the dialog is still live, close through the
existing shared BYE path using the refreshed target. Caller cancellation
does not prevent this refresh; a closing or closed dialog is not changed.

BYE or UA shutdown seals new negotiation, cancels pending application
work, and settles unanswered inbound re-INVITEs with a best-effort 487
when signaling remains available. A committed final cannot be replaced.
No late result can revive a dialog; ACK cleanup must not start a second
BYE. UA teardown revokes retained managed re-INVITE transactions, even
if only transaction-layer replay remains. That retention does not
extend the graceful worker drain. On the UAC side invalid 2xx answer, exhausted ACK send budget,
active INVITE transaction timeout, and final 408 or 481 use the shared
close path instead of leaving an ambiguous live session. Distinguish
normal transaction timeout from cancellation, other teardown, and
pre-send errors. On the UAS side run bounded 2xx retransmissions until
the matching ACK or timeout; after a normal missing-ACK timeout use the
shared BYE path, except when a target-refreshing re-INVITE has already
been followed by a valid higher-CSeq inbound re-INVITE observed after
the first successful 2xx send (RFC 6141 Section 5.4).
Re-INVITE ACK does not introduce a new BYE gate.

## Risks / Trade-offs

- Keep each request's target and route snapshot coherent. Order inbound
  acceptance with the first-send gate, but do not make the mandatory
  outbound ACK wait on that gate. Avoid registry/state locks across
  network I/O or application callbacks.
- A slow or canceled callback can race CANCEL, 2xx send and unregister.
  Use one final decision per exchange and reject responder calls after
  that decision. Verify event order without wall-clock sleeps.
- Limiting the profile to offers in requests makes it suitable for
  offer-driven media changes, not every peer workflow. Document the
  inbound 488 and that caller retry policy is explicit.

## Migration Plan

No configuration migration. Existing callers keep their current inbound
behavior unless they set `OnReInvite`; outbound use is explicit. Removing
opt-in disables incoming negotiation without altering initial INVITE.
