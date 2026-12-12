package registration

import (
	"cmp"
	"context"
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
	contact *sip.URI
	ttl     time.Duration
}

type regRoute struct {
	target *sip.URI
	addr   netip.AddrPort
	tp     sip.TransportMetadata
}

type regIntervalFloor struct {
	target *sip.URI
	ttl    time.Duration
}

type regChalSlots struct {
	www *sip.ResponseEnvelope
	prx *sip.ResponseEnvelope
}

func (r *Registration) intervalFloor(target *sip.URI) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()

	for _, floor := range r.intervalFloors {
		if floor.target.Equal(target) {
			return floor.ttl
		}
	}
	return 0
}

func (r *Registration) rememberIntervalFloor(target *sip.URI, ttl time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()

	for i, floor := range r.intervalFloors {
		if floor.target.Equal(target) {
			if ttl > floor.ttl {
				r.intervalFloors[i].ttl = ttl
			}
			return
		}
	}
	r.intervalFloors = append(r.intervalFloors, regIntervalFloor{
		target: cloneRegURI(target),
		ttl:    ttl,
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

func (r *Registration) buildReq(target *sip.URI, changes []contactChange, seq uint) (*sip.RequestEnvelope, error) {
	contacts := make(header.Contact, 0, len(changes))
	for _, change := range changes {
		if change.contact == nil {
			continue
		}
		expires := strconv.FormatInt(int64(change.ttl/time.Second), 10)
		contacts = append(contacts, header.ContactAddr{
			URI:    cloneRegURI(change.contact),
			Params: make(sip.Values).Set("expires", expires),
		})
	}

	hdrs := make(sip.Headers)
	if len(contacts) > 0 {
		hdrs.Set(contacts)
	}
	req, err := sip.NewRequest(
		sip.RequestMethodRegister,
		cloneRegURI(target),
		cloneRegURI(r.opts.AOR),
		cloneRegURI(r.opts.AOR),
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

	return !r.stopped
}

func lastReqAttemptErr(err error, match func(*sip.RequestAttemptError) bool) *sip.RequestAttemptError {
	var last *sip.RequestAttemptError
	var walk func(error)
	walk = func(cur error) {
		if cur == nil {
			return
		}
		if attemptErr, ok := cur.(*sip.RequestAttemptError); ok { //nolint:errorlint // joined-chain order requires inspecting only the current node
			if match == nil || match(attemptErr) {
				last = attemptErr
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

func finalTxRes(tx sip.ClientTransaction) *sip.ResponseEnvelope {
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

	if r.stopped {
		return errors.Wrap(newRegClosedErr())
	}
	if seq > math.MaxInt32 || r.cseq >= math.MaxInt32 {
		return errors.Wrap(newRegIncompleteErr("CSeq exhausted"))
	}
	r.cseq = seq
	return nil
}

func (route regRoute) applyHint(req *sip.RequestEnvelope, target *sip.URI) {
	if route.target == nil || !route.target.Equal(target) || !route.addr.IsValid() || !route.tp.IsValid() {
		return
	}
	if target.Secured && !route.tp.Secured() {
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

func (slots *regChalSlots) apply(
	ctx context.Context,
	authr sip.ClientAuthenticator,
	req *sip.RequestEnvelope,
) error {
	if authr == nil || slots.www == nil && slots.prx == nil {
		return nil
	}
	if slots.www != nil && slots.www == slots.prx {
		return authenticateReq(ctx, authr, req, cloneRes(slots.www))
	}
	if slots.www != nil {
		challenge := resWithChalFamily(slots.www, false)
		if challenge != nil {
			if err := authenticateReq(ctx, authr, req, challenge); err != nil {
				return errors.Wrap(err)
			}
		}
	}
	if slots.prx != nil {
		challenge := resWithChalFamily(slots.prx, true)
		if challenge != nil {
			if err := authenticateReq(ctx, authr, req, challenge); err != nil {
				return errors.Wrap(err)
			}
		}
	}
	return nil
}

func (r *Registration) sendReg(
	ctx context.Context,
	target *sip.URI,
	route regRoute,
	changes []contactChange,
	chals regChalSlots,
) (*sip.RequestEnvelope, *sip.ResponseEnvelope, error) {
	seq, err := r.nextProposedCSeq()
	if err != nil {
		return nil, nil, errors.Wrap(err)
	}
	changes = applyIntervalFloor(changes, r.intervalFloor(target))
	req, err := r.buildReq(target, changes, seq)
	if err != nil {
		return nil, nil, errors.Wrap(err)
	}
	route.applyHint(req, target)

	if err := chals.apply(ctx, r.opts.Authenticator, req); err != nil {
		return nil, nil, errors.Wrap(err)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, errors.Wrap(ctxErr(ctx))
	}
	if err := r.commitCSeq(seq); err != nil {
		return nil, nil, errors.Wrap(err)
	}

	tx, err := r.sender.SendRequestStateful(ctx, req, sip.SendRequestStatefulOptions{
		Logger:        r.opts.Logger,
		BeforeAttempt: r.admitAttempt,
	})
	if err != nil {
		attemptErr := lastReqAttemptErr(err, nil)
		var sent *sip.RequestEnvelope
		var res *sip.ResponseEnvelope
		if attemptErr != nil {
			sent = attemptErr.Request
			res = finalTxRes(attemptErr.Transaction)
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
	res := finalTxRes(tx)
	if res == nil {
		return sent, nil, errors.Wrap(newRegIncompleteErr("missing final response"))
	}
	return sent, res, nil
}

type regRedirectCandidate struct {
	target *sip.URI
	depth  int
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
	targets := sip.RedirectTargets(res.Headers(), requireSIPS)
	depth := rs.curDepth + 1
	candidates := make([]regRedirectCandidate, 0, len(targets)+len(rs.pending))
	for _, target := range targets {
		candidates = append(candidates, regRedirectCandidate{target: target, depth: depth})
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
		candidate := rs.pending[0]
		rs.pending = rs.pending[1:]
		if !candidate.target.User.IsZero() {
			continue
		}
		visited := false
		for _, prior := range rs.visited {
			if candidate.target.Equal(prior) {
				visited = true
				break
			}
		}
		if visited || requireSIPS && !candidate.target.Secured || candidate.depth > rs.policy.MaxDepth || rs.budgetExhausted() {
			continue
		}

		detachedReq := sent.Clone().(*sip.RequestEnvelope)    //nolint:forcetypeassert // Clone preserves the concrete envelope type
		detachedTarget := candidate.target.Clone().(*sip.URI) //nolint:forcetypeassert // Clone preserves the concrete type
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

		rs.curDepth = candidate.depth
		rs.visited = append(rs.visited, candidate.target.Clone().(*sip.URI)) //nolint:forcetypeassert // Clone preserves the concrete type
		return candidate.target, nil
	}
	return nil, nil //nolint:nilnil // nil target means the response ends traversal
}

func positiveRequestedExpiry(changes []contactChange) time.Duration {
	var positive time.Duration
	for _, change := range changes {
		if change.ttl > positive {
			positive = change.ttl
		}
	}
	return positive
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

func (r *Registration) authRetryAllowed(
	res *sip.ResponseEnvelope,
	authRetries int,
	redirects *regRedirectState,
) bool {
	return r.opts.Authenticator != nil &&
		authRetries < r.opts.MaxAuthAttempts &&
		(redirects == nil || !redirects.budgetExhausted()) &&
		hasAuthChal(res)
}

func (r *Registration) intervalRetryFloor(
	target *sip.URI,
	changes []contactChange,
	res *sip.ResponseEnvelope,
	intervalRetried bool,
	redirects *regRedirectState,
) (time.Duration, bool) {
	if intervalRetried || !res.Status().Equal(sip.ResponseStatusIntervalTooBrief) {
		return 0, false
	}
	floor, valid := resMinExpires(res)
	requested := positiveRequestedExpiry(applyIntervalFloor(changes, r.intervalFloor(target)))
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
func (r *Registration) exchange(ctx context.Context, bnd *Binding, changes []contactChange) (sent *sip.RequestEnvelope, res *sip.ResponseEnvelope, err error) {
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
	target := route.target
	if target == nil {
		target = sip.CleanRequestURI(r.opts.Registrar)
	}
	// Once a registrar may hold the Contact, keep subsequent changes at that registrar.
	canRedirect := route.target == nil && !slices.ContainsFunc(changes, func(change contactChange) bool {
		return change.ttl == 0
	})
	var redirects *regRedirectState
	if r.opts.RedirectPolicy != nil {
		redirects = newRegRedirectState(r.opts.RedirectPolicy, target)
	}
	var chals regChalSlots
	var authRetries int
	var intervalRetried bool

	for {
		if redirects != nil {
			redirects.sends++
		}
		attemptReq, attemptRes, sendErr := r.sendReg(exchangeCtx, target, route, changes, chals)
		sent, res = cmp.Or(attemptReq, sent), cmp.Or(attemptRes, res)
		if sendErr != nil {
			if exchangeCtx.Err() != nil || attemptRes == nil || attemptRes.Status() != sip.ResponseStatusServiceUnavailable {
				return sent, res, errors.Wrap(sendErr)
			}
			// Keep any earlier attempt that may have applied before treating the 503 as an ordinary response.
			if canRedirect {
				r.mu.Lock()
				bnd.rememberPossibleDestLocked(attemptReq, attemptRes, sendErr)
				canRedirect = bnd.route.target == nil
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
			continue
		}

		if floor, retry := r.intervalRetryFloor(target, changes, res, intervalRetried, redirects); retry {
			intervalRetried = true
			r.rememberIntervalFloor(target, floor)
			continue
		}

		if redirects == nil || !canRedirect || sts.IsSuccessful() || sts.IsGlobalFailure() {
			return sent, res, nil
		}
		next, nextErr := redirects.nextTarget(exchangeCtx, sent, res, target.Secured)
		if nextErr != nil {
			return sent, res, errors.Wrap(nextErr)
		}
		if next == nil {
			return sent, res, nil
		}
		target = cloneRegURI(next)
		chals = regChalSlots{}
	}
}

func (b *Binding) rememberPossibleDestLocked(sent *sip.RequestEnvelope, res *sip.ResponseEnvelope, err error) {
	if res == nil || !res.Status().IsSuccessful() {
		attempt := lastReqAttemptErr(err, func(attempt *sip.RequestAttemptError) bool {
			if attempt.Transaction == nil {
				return false
			}
			if final := finalTxRes(attempt.Transaction); final != nil {
				return final.Status().IsSuccessful()
			}
			return attempt.Sent || errclass.IsDeadline(attempt.Cause) || errclass.IsCanceled(attempt.Cause) || errors.Is(attempt.Cause, sip.ErrTransactionTimedOut)
		})
		if attempt == nil {
			return
		}
		sent = attempt.Transaction.Request()
	}
	if sent != nil {
		if target, ok := sent.URI().(*sip.URI); ok && target != nil {
			b.route.target = cloneRegURI(target)
		}
	}
}

func (b *Binding) rememberDestLocked(sent *sip.RequestEnvelope) {
	if sent == nil {
		return
	}
	target, ok := sent.URI().(*sip.URI)
	if !ok || target == nil {
		return
	}
	route := regRoute{target: cloneRegURI(target)}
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
