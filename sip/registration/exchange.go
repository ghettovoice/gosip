package registration

import (
	"cmp"
	"context"
	"log/slog"
	"math"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/pkg/errclass"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

const exchangeTimeout = 32 * time.Second

type contactChange struct {
	cnt *sip.URI
	ttl time.Duration
}

type regRoute struct {
	trgt *sip.URI
	addr netip.AddrPort
	tp   sip.TransportMetadata
}

type regIntervalFloor struct {
	trgt *sip.URI
	ttl  time.Duration
}

type regChalSlots struct {
	www *sip.ResponseEnvelope
	prx *sip.ResponseEnvelope
}

func (r *Registration) intervalFloor(tgt *sip.URI) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()

	for _, floor := range r.intervalFloors {
		if floor.trgt.Equal(tgt) {
			return floor.ttl
		}
	}
	return 0
}

func (r *Registration) rememberIntervalFloor(trgt *sip.URI, ttl time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()

	for i, floor := range r.intervalFloors {
		if floor.trgt.Equal(trgt) {
			if ttl > floor.ttl {
				r.intervalFloors[i].ttl = ttl
				r.snapDirty = true
			}
			return
		}
	}

	r.snapDirty = true
	r.intervalFloors = append(r.intervalFloors, regIntervalFloor{
		trgt: cloneRegURI(trgt),
		ttl:  ttl,
	})
}

func applyIntervalFloor(changes []contactChange, floor time.Duration) []contactChange {
	if floor <= 0 {
		return changes
	}

	adjusted := make([]contactChange, len(changes))
	for i, change := range changes {
		adjusted[i] = change
		if change.ttl > 0 && change.ttl < floor {
			adjusted[i].ttl = floor
		}
	}
	return adjusted
}

func (r *Registration) buildReq(tgt *sip.URI, changes []contactChange, seq uint) (*sip.RequestEnvelope, error) {
	contacts := make(header.Contact, 0, len(changes))
	for _, change := range changes {
		if change.cnt == nil {
			continue
		}
		expires := strconv.FormatInt(int64(change.ttl/time.Second), 10)
		contacts = append(contacts, header.ContactAddr{
			URI:    cloneRegURI(change.cnt),
			Params: make(sip.Values).Set("expires", expires),
		})
	}

	hdrs := make(sip.Headers)
	if len(contacts) > 0 {
		hdrs.Set(contacts)
	}
	req, err := sip.NewRequest(
		sip.RequestMethodRegister,
		cloneRegURI(tgt),
		cloneRegURI(r.aor),
		cloneRegURI(r.aor),
		sip.RequestOptions{
			CallID:   r.callID,
			LocalTag: r.locTag,
			SeqNum:   seq,
			RPort:    true,
			Headers:  hdrs,
		},
	)
	if err != nil {
		return nil, errors.Wrap(err)
	}
	return sip.NewRequestEnvelope(req), nil
}

func (r *Registration) admitAttempt(ctx context.Context, _ *sip.RequestAttempt) bool {
	if ctx.Err() != nil {
		return false
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	return !r.admissionClosedLocked()
}

func lastReqAttemptErr(err error, match func(*sip.RequestAttemptError) bool) *sip.RequestAttemptError {
	var last *sip.RequestAttemptError
	var walk func(error)
	walk = func(cur error) {
		if cur == nil {
			return
		}
		if attErr, ok := cur.(*sip.RequestAttemptError); ok { //nolint:errorlint // joined-chain order requires inspecting only the current node
			if match == nil || match(attErr) {
				last = attErr
			}
			return
		}
		if joined, ok := cur.(interface{ Unwrap() []error }); ok {
			for _, child := range joined.Unwrap() {
				walk(child)
			}
			return
		}
		walk(errors.Unwrap(cur))
	}
	walk(err)
	return last
}

func finTxRes(tx sip.ClientTransaction) *sip.ResponseEnvelope {
	if tx == nil {
		return nil
	}
	res := tx.LastResponse()
	if res == nil || res.Status() < sip.ResponseStatusOK {
		return nil
	}
	return res
}

func (r *Registration) nextProposedCSeq() (uint, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.cseq >= math.MaxInt32 {
		return 0, errors.Wrap(newRegIncompleteErr("CSeq exhausted"))
	}
	return r.cseq + 1, nil
}

func (r *Registration) commitCSeq(seq uint) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.admissionClosedLocked() {
		return errors.Wrap(newRegClosedErr())
	}
	if seq > math.MaxInt32 || r.cseq >= math.MaxInt32 {
		return errors.Wrap(newRegIncompleteErr("CSeq exhausted"))
	}

	r.cseq = seq
	r.snapDirty = true
	return nil
}

func (route regRoute) applyHint(req *sip.RequestEnvelope, trgt *sip.URI) {
	if route.trgt == nil || !route.trgt.Equal(trgt) || !route.addr.IsValid() || !route.tp.IsValid() {
		return
	}
	if trgt.Secured && !route.tp.Secured() {
		return
	}
	req.SetRemoteAddr(route.addr).SetTransport(route.tp)
}

func resWithChalFamily(res *sip.ResponseEnvelope, prx bool) *sip.ResponseEnvelope {
	family := "WWW-Authenticate"
	opposite := "Proxy-Authenticate"
	if prx {
		family, opposite = opposite, family
	}
	if len(res.Headers().Get(sip.HeaderName(family))) == 0 {
		return nil
	}
	cloned := cloneRes(res)
	cloned.WithMessage(func(msg *sip.Response) {
		msg.Headers.Delete(sip.HeaderName(opposite))
	})
	return cloned
}

func hasAuthChal(res *sip.ResponseEnvelope) bool {
	return len(res.Headers().Get("WWW-Authenticate")) > 0 || len(res.Headers().Get("Proxy-Authenticate")) > 0
}

func (slots *regChalSlots) remember(res *sip.ResponseEnvelope) {
	if len(res.Headers().Get("WWW-Authenticate")) > 0 {
		slots.www = res
	}
	if len(res.Headers().Get("Proxy-Authenticate")) > 0 {
		slots.prx = res
	}
}

func authenticateReq(
	ctx context.Context,
	authr sip.ClientAuthenticator,
	req *sip.RequestEnvelope,
	chal *sip.ResponseEnvelope,
) error {
	if err := authr.AuthenticateRequest(ctx, req, chal); err != nil {
		if ctx.Err() != nil {
			return errors.JoinWrap(err, ctxErr(ctx))
		}
		return errors.Wrap(err)
	}
	if err := ctx.Err(); err != nil {
		return errors.Wrap(ctxErr(ctx))
	}
	return nil
}

func (slots *regChalSlots) apply(ctx context.Context, authr sip.ClientAuthenticator, req *sip.RequestEnvelope) error {
	if authr == nil || slots.www == nil && slots.prx == nil {
		return nil
	}
	if slots.www != nil && slots.www == slots.prx {
		return errors.Wrap(authenticateReq(ctx, authr, req, cloneRes(slots.www)))
	}
	if slots.www != nil {
		chal := resWithChalFamily(slots.www, false)
		if chal != nil {
			if err := authenticateReq(ctx, authr, req, chal); err != nil {
				return errors.Wrap(err)
			}
		}
	}
	if slots.prx != nil {
		chal := resWithChalFamily(slots.prx, true)
		if chal != nil {
			if err := authenticateReq(ctx, authr, req, chal); err != nil {
				return errors.Wrap(err)
			}
		}
	}
	return nil
}

func (r *Registration) sendReg(
	ctx context.Context,
	trgt *sip.URI,
	route regRoute,
	changes []contactChange,
	chals regChalSlots,
) (*sip.RequestEnvelope, *sip.ResponseEnvelope, error) {
	seq, err := r.nextProposedCSeq()
	if err != nil {
		return nil, nil, errors.Wrap(err)
	}

	changes = applyIntervalFloor(changes, r.intervalFloor(trgt))
	req, err := r.buildReq(trgt, changes, seq)
	if err != nil {
		return nil, nil, errors.Wrap(err)
	}
	route.applyHint(req, trgt)

	if err := chals.apply(ctx, r.opts.Authenticator, req); err != nil {
		return nil, nil, errors.Wrap(err)
	}

	if err := ctx.Err(); err != nil {
		return nil, nil, errors.Wrap(ctxErr(ctx))
	}
	if err := r.commitCSeq(seq); err != nil {
		return nil, nil, errors.Wrap(err)
	}

	tx, err := r.snd.SendRequestStateful(ctx, req, sip.SendRequestStatefulOptions{
		Logger:        r.opts.Logger,
		BeforeAttempt: r.admitAttempt,
	})
	if err != nil {
		attErr := lastReqAttemptErr(err, nil)
		var sent *sip.RequestEnvelope
		var res *sip.ResponseEnvelope
		if attErr != nil {
			sent = attErr.Request
			res = finTxRes(attErr.Transaction)
		}
		if ctx.Err() != nil {
			return sent, res, errors.JoinWrap(err, ctxErr(ctx))
		}
		return sent, res, errors.Wrap(err)
	}

	if tx == nil {
		return nil, nil, errors.Wrap(newRegIncompleteErr("missing client transaction"))
	}

	sent := tx.Request()
	res := finTxRes(tx)
	if res == nil {
		return sent, nil, errors.Wrap(newRegIncompleteErr("missing final response"))
	}
	return sent, res, nil
}

type regRedirectCandidate struct {
	trgt  *sip.URI
	depth int
}

type regRedirectState struct {
	policy   *RedirectPolicy
	visited  []*sip.URI
	pending  []regRedirectCandidate
	curDepth int
	sends    int
}

func newRegRedirectState(policy *RedirectPolicy, initial *sip.URI) *regRedirectState {
	return &regRedirectState{
		policy:  policy,
		visited: []*sip.URI{cloneRegURI(initial)},
	}
}

func isRegRedirect(sts sip.ResponseStatus) bool {
	return sts.Equal(sip.ResponseStatusMultipleChoices) ||
		sts.Equal(sip.ResponseStatusMovedPermanently) ||
		sts.Equal(sip.ResponseStatusMovedTemporarily)
}

func (rs *regRedirectState) collect(res *sip.ResponseEnvelope, requireSIPS bool) {
	tgts := sip.RedirectTargets(res.Headers(), requireSIPS)
	depth := rs.curDepth + 1
	candidates := make([]regRedirectCandidate, 0, len(tgts)+len(rs.pending))
	for _, tgt := range tgts {
		candidates = append(candidates, regRedirectCandidate{trgt: tgt, depth: depth})
	}
	rs.pending = append(candidates, rs.pending...)
}

func (rs *regRedirectState) budgetExhausted() bool {
	return rs != nil && rs.sends >= rs.policy.MaxAttempts
}

func (rs *regRedirectState) nextTarget(
	ctx context.Context,
	sent *sip.RequestEnvelope,
	res *sip.ResponseEnvelope,
	requireSIPS bool,
) (*sip.URI, error) {
	sts := res.Status()
	switch {
	case isRegRedirect(sts):
		rs.collect(res, requireSIPS)
	case sts.IsRedirection():
		return nil, nil //nolint:nilnil // nil target means the response ends traversal
	case !sts.IsSuccessful() && !sts.IsGlobalFailure():
	default:
		return nil, nil //nolint:nilnil // nil target means the response ends traversal
	}

	for len(rs.pending) > 0 {
		cand := rs.pending[0]
		rs.pending = rs.pending[1:]
		if !cand.trgt.User.IsZero() {
			continue
		}

		visited := false
		for _, prior := range rs.visited {
			if cand.trgt.Equal(prior) {
				visited = true
				break
			}
		}

		if visited || requireSIPS && !cand.trgt.Secured || cand.depth > rs.policy.MaxDepth || rs.budgetExhausted() {
			continue
		}

		detachedReq := sent.Clone().(*sip.RequestEnvelope) //nolint:forcetypeassert // Clone preserves the concrete envelope type
		detachedTarget := cand.trgt.Clone().(*sip.URI)     //nolint:forcetypeassert // Clone preserves the concrete type
		ok, err := rs.policy.AllowTarget(ctx, detachedReq, detachedTarget)
		if err != nil {
			if ctx.Err() != nil {
				return nil, errors.JoinWrap(err, ctxErr(ctx))
			}
			return nil, errors.Wrap(err)
		}

		if err := ctx.Err(); err != nil {
			return nil, errors.Wrap(ctxErr(ctx))
		}
		if !ok {
			continue
		}

		rs.curDepth = cand.depth
		rs.visited = append(rs.visited, cand.trgt.Clone().(*sip.URI)) //nolint:forcetypeassert // Clone preserves the concrete type
		return cand.trgt, nil
	}

	return nil, nil //nolint:nilnil // nil target means the response ends traversal
}

func positiveRequestedExpiry(changes []contactChange) time.Duration {
	var pos time.Duration
	for _, change := range changes {
		if change.ttl > pos {
			pos = change.ttl
		}
	}
	return pos
}

func resMinExpires(res *sip.ResponseEnvelope) (time.Duration, bool) {
	hdrs := res.Headers().Get("Min-Expires")
	if len(hdrs) != 1 {
		return 0, false
	}
	hdr, ok := hdrs[0].(*header.MinExpires)
	if !ok || hdr == nil || !hdr.IsValid() || hdr.Duration <= 0 {
		return 0, false
	}
	return hdr.Duration, true
}

func (r *Registration) authRetryAllowed(res *sip.ResponseEnvelope, authRetries int, redirects *regRedirectState) bool {
	return r.opts.Authenticator != nil &&
		authRetries < r.opts.MaxAuthAttempts &&
		(redirects == nil || !redirects.budgetExhausted()) &&
		hasAuthChal(res)
}

func (r *Registration) intervalRetryFloor(
	trgt *sip.URI,
	changes []contactChange,
	res *sip.ResponseEnvelope,
	intervalRetried bool,
	redirects *regRedirectState,
) (time.Duration, bool) {
	if intervalRetried || !res.Status().Equal(sip.ResponseStatusIntervalTooBrief) {
		return 0, false
	}
	floor, valid := resMinExpires(res)
	requested := positiveRequestedExpiry(applyIntervalFloor(changes, r.intervalFloor(trgt)))
	if !valid || requested == 0 || floor <= requested || redirects != nil && redirects.budgetExhausted() {
		return 0, false
	}
	return floor, true
}

func (r *Registration) exchangeTimeout() time.Duration {
	if r.opts.RedirectPolicy != nil && r.opts.RedirectPolicy.Timeout > 0 {
		return r.opts.RedirectPolicy.Timeout
	}
	return exchangeTimeout
}

// exchange runs with the caller's exclusive registration exchange permit held.
//
//nolint:gocognit // exchange branches correspond to distinct SIP outcome and retry classes
func (r *Registration) exchange(
	ctx context.Context,
	bnd *Binding,
	changes []contactChange,
) (sent *sip.RequestEnvelope, res *sip.ResponseEnvelope, err error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, errors.Wrap(err)
	}

	exchangeCtx, cancel := context.WithTimeout(ctx, r.exchangeTimeout())
	//nolint:contextcheck // lifecycle cancellation deliberately links the independent registration lifetime
	undo := context.AfterFunc(r.lcCtx, cancel)
	defer func() {
		undo()
		cancel()
	}()

	r.mu.Lock()
	route := bnd.route
	r.mu.Unlock()
	trgt := route.trgt
	if trgt == nil {
		trgt = sip.CleanRequestURI(r.registrar)
	}
	// Once a registrar may hold the Contact, keep subsequent changes at that registrar.
	canRedirect := route.trgt == nil && !slices.ContainsFunc(changes, func(change contactChange) bool {
		return change.ttl == 0
	})
	var redirects *regRedirectState
	if r.opts.RedirectPolicy != nil {
		redirects = newRegRedirectState(r.opts.RedirectPolicy, trgt)
	}

	var chals regChalSlots
	var authRetries int
	var intervalRetried bool

	for {
		if redirects != nil {
			redirects.sends++
		}

		attReq, attRes, sendErr := r.sendReg(exchangeCtx, trgt, route, changes, chals)
		sent, res = cmp.Or(attReq, sent), cmp.Or(attRes, res)
		if sendErr != nil {
			if exchangeCtx.Err() != nil || attRes == nil || attRes.Status() != sip.ResponseStatusServiceUnavailable {
				return sent, res, errors.Wrap(sendErr)
			}
			// Keep any earlier attempt that may have applied before treating the 503 as an ordinary response.
			if canRedirect {
				r.mu.Lock()
				bnd.rememberPossibleDestLocked(attReq, attRes, errors.Wrap(sendErr))
				canRedirect = bnd.route.trgt == nil
				r.mu.Unlock()
			}
		}

		if res == nil {
			return sent, nil, errors.Wrap(newRegIncompleteErr("missing final response"))
		}

		sts := res.Status()
		if sts.Equal(sip.ResponseStatusUnauthorized) || sts.Equal(sip.ResponseStatusProxyAuthenticationRequired) {
			if !r.authRetryAllowed(res, authRetries, redirects) {
				return sent, res, nil
			}
			chals.remember(res)
			authRetries++
			r.opts.Logger.DebugContext(exchangeCtx, "registration retrying REGISTER",
				slog.String("call_id", r.callID),
				slog.String("reason", "authentication"),
				slog.Int("status_code", int(sts)),
			)
			continue
		}

		if floor, retry := r.intervalRetryFloor(trgt, changes, res, intervalRetried, redirects); retry {
			intervalRetried = true
			r.rememberIntervalFloor(trgt, floor)
			r.opts.Logger.DebugContext(exchangeCtx, "registration retrying REGISTER",
				slog.String("call_id", r.callID),
				slog.String("reason", "min_expires"),
				slog.Int("status_code", int(sts)),
				slog.Duration("min_expires", floor),
			)
			continue
		}

		if redirects == nil || !canRedirect || sts.IsSuccessful() || sts.IsGlobalFailure() {
			return sent, res, nil
		}

		next, nextErr := redirects.nextTarget(exchangeCtx, sent, res, trgt.Secured)
		if nextErr != nil {
			return sent, res, errors.Wrap(nextErr)
		}
		if next == nil {
			return sent, res, nil
		}

		trgt = cloneRegURI(next)
		chals = regChalSlots{}
		r.opts.Logger.DebugContext(exchangeCtx, "registration retrying REGISTER",
			slog.String("call_id", r.callID),
			slog.String("reason", "redirect"),
			slog.Int("status_code", int(sts)),
		)
	}
}

func (b *Binding) rememberPossibleDestLocked(sent *sip.RequestEnvelope, res *sip.ResponseEnvelope, err error) {
	if res == nil || !res.Status().IsSuccessful() {
		att := lastReqAttemptErr(err, func(att *sip.RequestAttemptError) bool {
			if att.Transaction == nil {
				return false
			}
			if final := finTxRes(att.Transaction); final != nil {
				return final.Status().IsSuccessful()
			}
			return att.Sent || errclass.IsDeadline(att.Cause) || errclass.IsCanceled(att.Cause) || errors.Is(att.Cause, sip.ErrTransactionTimedOut)
		})
		if att == nil {
			return
		}
		sent = att.Transaction.Request()
	}
	if sent != nil {
		if target, ok := sent.URI().(*sip.URI); ok && target != nil {
			b.route.trgt = cloneRegURI(target)
		}
	}
}

func (b *Binding) rememberDestLocked(sent *sip.RequestEnvelope) {
	if sent == nil {
		return
	}
	tgt, ok := sent.URI().(*sip.URI)
	if !ok || tgt == nil {
		return
	}
	route := regRoute{trgt: cloneRegURI(tgt)}
	if sent.RemoteAddr().IsValid() && sent.Transport().IsValid() {
		route.addr = sent.RemoteAddr()
		route.tp = sent.Transport()
	}
	b.route = route
}

func exchangeTxSettled(state sip.TransactionState) bool {
	return state == sip.TransactionStateCompleted || state == sip.TransactionStateTerminated
}

func (r *Registration) releaseExchange(done chan struct{}) {
	r.mu.Lock()
	if r.exchangeDone == done {
		r.exchangeDone = nil
		r.commitSnapLocked(time.Now())
	}

	var owner *Manager
	if r.stopped {
		owner = r.owner
	}
	r.mu.Unlock()
	if owner != nil {
		owner.removeReg(r)
	}

	close(done)
}

func (r *Registration) finishExchange(done chan struct{}, err error) {
	tx := lastReqAttemptErr(err, nil)
	var transaction sip.ClientTransaction
	if tx != nil {
		transaction = tx.Transaction
	}
	if transaction == nil || exchangeTxSettled(transaction.State()) {
		r.releaseExchange(done)
		return
	}

	settled := make(chan struct{})
	signal := sync.OnceFunc(func() { close(settled) })
	unbind := transaction.BindStateHandler(sip.TransactionStateHandlerFunc(func(_ context.Context, _, to sip.TransactionState) {
		if exchangeTxSettled(to) {
			signal()
		}
	}))
	if exchangeTxSettled(transaction.State()) {
		signal()
	}

	go func() {
		<-settled
		unbind()
		r.releaseExchange(done)
	}()
}
