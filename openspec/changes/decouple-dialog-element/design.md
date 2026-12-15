# Design

## Context

The dialog owns routing, sequence state, and a first-send gate shared by
ordinary requests, BYE, and managed re-INVITE. `ProduceRequestAttempts` resolves
outbound candidates but does not create or start a transaction. The user-agent
re-INVITE observer binds the first transaction before `Start` and expects the
send to return that same transaction. `RequestAttempt.DoStateful` can create a
second transaction when switching from UDP to a reliable transport after a
size error. The managed re-INVITE path avoids that mismatch as a local policy,
not a blanket SIP prohibition on transport fallback.

## Goals / Non-Goals

- Express the dialog's sole constructor dependency as outbound attempt
  production, for both roles. Keep transport selection and the managed
  re-INVITE observation policy out of that contract.
- Preserve first-send ordering, transaction identity, teardown, and receiving
  endpoint ownership. Do not redesign retry policy or add SIP runtime methods.

## Decisions

### Give both constructors the same outbound dependency

Define `RequestAttemptProducer` in `sip/internal/dialogcore` and alias it in
`sip/dialog`, like the existing public dialog types:

```go
type RequestAttemptProducer interface {
    ProduceRequestAttempts(context.Context, *sip.RequestEnvelope, ...sip.LookupMessageAddrsOptions) (iter.Seq[*sip.RequestAttempt], error)
}

func NewUAC(attempts RequestAttemptProducer, invite *sip.Request, res *sip.Response) (*Dialog, error)
func NewUAS(attempts RequestAttemptProducer, invite *sip.Request, res *sip.Response) (*Dialog, error)
```

The dialog borrows the producer and never closes it. Constructors use
`util.IsNil` before validating the messages and perform no lookup or I/O. A nil
or typed-nil producer is a caller wiring mistake. Return a traced, unclassified
error without a dedicated sentinel. Remove `ErrMissingElement` without an
alias. Ordinary requests and BYE keep the current
`ProduceRequestAttempts` and `DoStateful` path. The returned attempts still carry
SIP runtime state; this is a narrower contract, not a new transport abstraction.

### Keep the managed re-INVITE send policy in the user agent

The internal `StartReInvite` keeps admission, routing snapshot, next CSeq,
request preparation, and attempt production under the shared first-send gate.
It calls a synchronous starter while still holding that gate and returns its
transaction and error without waiting for the final response. Use this internal
signature:

```go
func StartReInvite(
    ctx context.Context,
    dlg *Dialog,
    opts RequestOptions,
    contact *sip.URI,
    start func(context.Context, iter.Seq[*sip.RequestAttempt], sip.TimingConfig) (sip.ClientTransaction, error),
) (ReInviteRoute, sip.ClientTransaction, error)
```

`useragent` supplies the starter, closing over the managed wire context and the
original branch element. Move the existing candidate loop there: skip RFC 2543
fallback candidates, use the candidate's transport and Via, register with the
stamped admission context, and start with the managed wire context. Try another
candidate only when no transaction was created. Return the first registered
transaction even on first-send failure, and preserve termination without
starting if admission was canceled after registration. The pre-Start observer,
ACK/CANCEL routing and response observation continue to use that transaction.

Use `newSessBranch(d *dialog.Dialog, elm *sip.Element)` to retain concrete
identity on the private branch. Pass the same element to the branch and the
corresponding dialog constructor. Load it from the session's branch rather than
recovering it via `dialogcore.ReInviteElement` or substituting `ua.elm`. A
receiving element may differ from the outbound one; manager ingress continues to
create server transactions on the receiving endpoint.

### Observe a supplied initial UAS transaction, not a registry

Expose `RegisterOptions{InitialServerInviteTransaction sip.ServerTransaction}` on
`Manager.RegisterDialog(dlg *Dialog, opts ...RegisterOptions) error`, with the
last whole option winning. The option borrows an exact transaction; it does not
start or close it. Validate a supplied non-nil transaction's INVITE type and its
server transaction key against the UAS dialog's captured initial INVITE key
before acquiring a lease. Reject a supplied non-matching transaction (including
use on a UAC) as `ErrInvalidRegistration`. Nil, including typed nil, means no
explicit transaction. Do not search the outbound provider, the inbound context,
or any transaction registry.

Reuse the existing registration-time watcher install and rollback for the
supplied transaction, outside both locks and before ingress visibility. Preserve
transaction timing adoption without overwriting an explicit override, and retain
the post-bind check for normal Timer L expiry. The user agent already knows the
actual server transaction and keeps its direct binding on acceptance, before
sending 2xx. It needs no registration-time lookup.

Matching ingress ACK still releases the UAS BYE gate without a registered
transaction option. Missing evidence, a registry miss, and forced transaction
termination do not establish a Timer L timeout. Without ACK or normal expiry
evidence, exhaustion of the close budget finishes locally without sending BYE.

## Risks / Trade-offs

- A wrong branch element can discard the pre-Start callback or misroute ACK or
  CANCEL. Bind the original element at branch creation and retain the identity
  comparison.
- Attaching an unrelated INVITE could admit BYE on the wrong timer. Validate the
  role and key before installing watchers, and keep the existing rollback.
- Existing standalone callers might compile but lose automatic Timer L
  observation. Document the migration in the registration GoDoc.

## Migration Plan

Ordinary constructor calls passing an element remain source-compatible; typed
constructor function values must take `dialog.RequestAttemptProducer`. The
registration method now accepts optional `dialog.RegisterOptions`, so update
explicit method signatures or method values as needed. Standalone UAS callers
that need transaction-backed ACK and Timer L observation pass
`dialog.RegisterOptions{InitialServerInviteTransaction: tx}` before making the dialog
reachable. Existing ACK-driven registration without an option remains valid.
A missing producer is an internal error, not a condition to match by sentinel
or a SIP response to generate in the constructor.
