package proxy

import (
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

// newSelectCandidate returns a downstream response envelope for the final
// selection tables; extra headers are appended verbatim to the response.
func newSelectCandidate(
	tb testing.TB,
	req *sip.RequestEnvelope,
	sts sip.ResponseStatus,
	hdrs ...sip.Header,
) *sip.ResponseEnvelope {
	tb.Helper()

	res := newInternalInRes(tb, req, sts)
	if len(hdrs) > 0 {
		res.WithMessage(func(msg *sip.Response) {
			msg.Headers.Append(hdrs[0], hdrs[1:]...)
		})
	}
	return res
}

// resChals returns every WWW-Authenticate and Proxy-Authenticate header
// the response carries, in header-name order.
func resChals(res *sip.ResponseEnvelope) []sip.Header {
	var challenges []sip.Header
	res.WithMessage(func(msg *sip.Response) {
		challenges = append(challenges, msg.Headers.Get("WWW-Authenticate")...)
		challenges = append(challenges, msg.Headers.Get("Proxy-Authenticate")...)
	})
	return challenges
}

// resToTag returns the response's To header tag parameter.
func resToTag(res *sip.ResponseEnvelope) string {
	var tag string
	res.WithMessage(func(msg *sip.Response) {
		if to, ok := msg.Headers.To(); ok {
			tag, _ = to.Tag()
		}
	})
	return tag
}

func TestDefaultFinalResponseResolver(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name     string
		statuses []sip.ResponseStatus
		want     int
		wantErr  bool
	}{
		{
			name:     "single final wins",
			statuses: []sip.ResponseStatus{404},
			want:     0,
		},
		{
			name:     "nil and provisional entries preserve the original index",
			statuses: []sip.ResponseStatus{0, 180, 404},
			want:     2,
			wantErr:  false,
		},
		{
			name:     "success outranks an earlier 6xx",
			statuses: []sip.ResponseStatus{600, 200},
			want:     1,
			wantErr:  false,
		},
		{
			name:     "success outranks a later 6xx",
			statuses: []sip.ResponseStatus{200, 600},
			want:     0,
		},
		{
			name:     "success outranks redirection",
			statuses: []sip.ResponseStatus{302, 200},
			want:     1,
		},
		{
			name:     "6xx outranks an earlier redirection",
			statuses: []sip.ResponseStatus{302, 600},
			want:     1,
			wantErr:  false,
		},
		{
			name:     "401 is preferred over 486",
			statuses: []sip.ResponseStatus{486, 401},
			want:     1,
			wantErr:  false,
		},
		{
			name:     "arrival order decides a plain 4xx tie",
			statuses: []sip.ResponseStatus{480, 486},
			want:     0,
			wantErr:  false,
		},
		{
			name:     "arrival order decides a 6xx tie",
			statuses: []sip.ResponseStatus{604, 600},
			want:     0,
			wantErr:  false,
		},
		{
			name:     "arrival order decides a preferred 4xx tie",
			statuses: []sip.ResponseStatus{484, 401},
			want:     0,
			wantErr:  false,
		},
		{
			name:     "lowest class wins without 6xx",
			statuses: []sip.ResponseStatus{500, 404, 302},
			want:     2,
			wantErr:  false,
		},
		{
			name:     "4xx outranks 5xx",
			statuses: []sip.ResponseStatus{503, 404},
			want:     1,
		},
		{
			name:     "407 is preferred over 486",
			statuses: []sip.ResponseStatus{486, 407},
			want:     1,
			wantErr:  false,
		},
		{
			name:     "415 is preferred over 486",
			statuses: []sip.ResponseStatus{486, 415},
			want:     1,
			wantErr:  false,
		},
		{
			name:     "420 is preferred over 486",
			statuses: []sip.ResponseStatus{486, 420},
			want:     1,
			wantErr:  false,
		},
		{
			name:     "484 is preferred over 486",
			statuses: []sip.ResponseStatus{486, 484},
			want:     1,
			wantErr:  false,
		},
		{
			name:     "empty candidates",
			statuses: []sip.ResponseStatus{},
			want:     -1,
			wantErr:  true,
		},
		{
			name:     "all nil candidates",
			statuses: []sip.ResponseStatus{0, 0},
			want:     -1,
			wantErr:  true,
		},
		{
			name:     "nil and provisional only candidates",
			statuses: []sip.ResponseStatus{0, 180, 183},
			want:     -1,
			wantErr:  true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			req := newInternalInviteReq(sip.MagicCookie + ".default-final-resolver")
			candidates := make([]*sip.ResponseEnvelope, len(tt.statuses))
			for i, status := range tt.statuses {
				if status != 0 {
					candidates[i] = newSelectCandidate(t, req, status)
				}
			}

			type candidateState struct {
				Status  sip.ResponseStatus
				Headers []string
			}
			snapshot := func() []candidateState {
				states := make([]candidateState, len(candidates))
				for i, candidate := range candidates {
					if candidate == nil {
						continue
					}
					candidate.WithMessage(func(msg *sip.Response) {
						states[i].Status = msg.Status
						for _, hdr := range msg.Headers.All() {
							states[i].Headers = append(
								states[i].Headers, string(hdr.CanonicName())+": "+hdr.RenderValue(),
							)
						}
					})
				}
				return states
			}
			before := snapshot()
			want, wantErr := tt.want, tt.wantErr

			got, err := DefaultFinalResponseResolver(t.Context(), FinalResponseSelection{Candidates: candidates})
			if (err != nil) != wantErr || got != want {
				t.Fatalf("proxy.DefaultFinalResponseResolver() = (%d, %v), want (%d, error=%t)", got, err, want, wantErr)
			}
			if wantErr && !errors.Is(err, errNoFinResCandidate) {
				t.Fatalf("proxy.DefaultFinalResponseResolver() error = %v, want %v", err, errNoFinResCandidate)
			}
			if diff := cmp.Diff(before, snapshot()); diff != "" {
				t.Errorf("candidate mutation (-before +after):\n%s", diff)
			}
		})
	}
}

func TestFinalizeRes(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name     string
		statuses []sip.ResponseStatus
		index    int
		want     sip.ResponseStatus
		rewrite  bool
		wantErr  bool
	}{
		{name: "empty candidates", index: 0, wantErr: true},
		{name: "negative index", statuses: []sip.ResponseStatus{486}, index: -1, wantErr: true},
		{name: "out of range", statuses: []sip.ResponseStatus{486}, index: 1, wantErr: true},
		{name: "selected nil", statuses: []sip.ResponseStatus{0, 486}, index: 0, wantErr: true},
		{name: "selected provisional", statuses: []sip.ResponseStatus{180, 486}, index: 0, wantErr: true},
		{name: "plain 486 keeps selected pointer", statuses: []sip.ResponseStatus{302, 486}, index: 1, want: 486},
		{name: "success keeps selected pointer", statuses: []sip.ResponseStatus{600, 200}, index: 1, want: 200},
		{name: "does not impose precedence", statuses: []sip.ResponseStatus{600, 200}, index: 0, want: 600},
		{name: "does not impose method rules", statuses: []sip.ResponseStatus{408}, index: 0, want: 408},
		{name: "lone 503 becomes owned 500", statuses: []sip.ResponseStatus{503}, index: 0, want: 500, rewrite: true},
		{
			name:     "lone final 503 ignores nil and provisional entries",
			statuses: []sip.ResponseStatus{0, 180, 503},
			index:    2,
			want:     500,
			rewrite:  true,
		},
		{name: "two 503s keep selected pointer", statuses: []sip.ResponseStatus{503, 503}, index: 1, want: 503},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			req := newInternalInviteReq(sip.MagicCookie + ".finalize")
			candidates := make([]*sip.ResponseEnvelope, len(tt.statuses))
			before := make([]string, len(candidates))
			for i, status := range tt.statuses {
				if status != 0 {
					candidates[i] = newSelectCandidate(t, req, status)
				}
				before[i] = candidates[i].String()
			}

			selected, err := finalizeRes(candidates, tt.index)
			if (err != nil) != tt.wantErr {
				t.Fatalf("proxy.finalizeRes() error = %v, want error=%t", err, tt.wantErr)
			}
			if tt.wantErr {
				if selected != nil || !errors.Is(err, ErrClass) {
					t.Fatalf("proxy.finalizeRes() = (%p, %v), want nil and proxy error", selected, err)
				}
				return
			}
			if selected == nil {
				t.Fatal("proxy.finalizeRes() = nil, want selected response")
			}
			if got := selected.Status(); got != tt.want {
				t.Fatalf("proxy.finalizeRes() status = %v, want %v", got, tt.want)
			}
			source := candidates[tt.index]
			wantReason := source.Reason()
			if tt.rewrite {
				wantReason = tt.want.Reason()
			}
			if got := selected.Reason(); got != wantReason {
				t.Errorf("proxy.finalizeRes() reason = %q, want %q", got, wantReason)
			}
			if tag := resToTag(selected); tag != resToTag(source) {
				t.Errorf("proxy.finalizeRes() To tag = %q, want %q", tag, resToTag(source))
			}
			if tt.rewrite {
				if selected == source {
					t.Fatal("proxy.finalizeRes() returned source pointer, want owned response")
				}
				selected.WithMessage(func(msg *sip.Response) {
					if to, ok := msg.Headers.To(); ok {
						to.Params.Set("tag", "rewritten-final-tag")
					}
				})
			} else if selected != source {
				t.Fatalf("proxy.finalizeRes() = (%p, %v), want original %p", selected, err, source)
			}
			for i, candidate := range candidates {
				if diff := cmp.Diff(before[i], candidate.String()); diff != "" {
					t.Errorf("candidate %d mutation (-before +after):\n%s", i, diff)
				}
			}
		})
	}

	for _, status := range []sip.ResponseStatus{401, 407} {
		t.Run(status.String()+" keeps selected tag and aggregates challenges", func(t *testing.T) {
			t.Parallel()

			req := newInternalInviteReq(sip.MagicCookie + ".finalize-auth")
			wwwA := sip.Header(&header.WWWAuthenticate{
				AuthChallenge: &header.DigestChallenge{Realm: "a.example", Nonce: "n-a"},
			})
			wwwA2 := sip.Header(&header.WWWAuthenticate{
				AuthChallenge: &header.DigestChallenge{Realm: "a2.example", Nonce: "n-a2"},
			})
			wwwB := sip.Header(&header.WWWAuthenticate{
				AuthChallenge: &header.DigestChallenge{Realm: "b.example", Nonce: "n-b"},
			})
			wwwC := sip.Header(&header.WWWAuthenticate{
				AuthChallenge: &header.DigestChallenge{Realm: "c.example", Nonce: "n-c"},
			})
			prxA := sip.Header(&header.ProxyAuthenticate{
				AuthChallenge: &header.DigestChallenge{Realm: "pa.example", Nonce: "np-a"},
			})
			prxB := sip.Header(&header.ProxyAuthenticate{
				AuthChallenge: &header.DigestChallenge{Realm: "pb.example", Nonce: "np-b"},
			})
			prxC := sip.Header(&header.ProxyAuthenticate{
				AuthChallenge: &header.DigestChallenge{Realm: "pc.example", Nonce: "np-c"},
			})
			candidates := []*sip.ResponseEnvelope{
				newSelectCandidate(t, req, 401, wwwA, wwwA2, prxA),
				newSelectCandidate(t, req, status, wwwB, prxB),
				newSelectCandidate(t, req, 407, wwwC, prxC),
				newSelectCandidate(t, req, 180, wwwA),
				nil,
			}
			before := make([]string, len(candidates))
			for i, candidate := range candidates {
				before[i] = candidate.String()
			}

			selected, err := finalizeRes(candidates, 1)
			if err != nil || selected == nil {
				t.Fatalf("proxy.finalizeRes() = (%p, %v), want response and nil error", selected, err)
			}
			if selected == candidates[1] {
				t.Fatal("proxy.finalizeRes() returned source pointer, want owned response")
			}
			if got := selected.Status(); got != status {
				t.Errorf("proxy.finalizeRes() status = %v, want %v", got, status)
			}
			if tag := resToTag(selected); tag != resToTag(candidates[1]) {
				t.Errorf("proxy.finalizeRes() To tag = %q, want %q", tag, resToTag(candidates[1]))
			}
			wantChallenges := []sip.Header{wwwB, wwwA, wwwA2, wwwC, prxB, prxA, prxC}
			if diff := cmp.Diff(wantChallenges, resChals(selected)); diff != "" {
				t.Errorf("challenges (-want +got):\n%s", diff)
			}
			selected.WithMessage(func(msg *sip.Response) {
				if to, ok := msg.Headers.To(); ok {
					to.Params.Set("tag", "aggregated-final-tag")
				}
			})
			for i, candidate := range candidates {
				if diff := cmp.Diff(before[i], candidate.String()); diff != "" {
					t.Errorf("candidate %d mutation (-before +after):\n%s", i, diff)
				}
			}
		})
	}

	t.Run("redirection preserves its contacts verbatim", func(t *testing.T) {
		t.Parallel()

		req := newInternalInviteReq(sip.MagicCookie + ".finalize-redirect")
		contact := sip.Header(header.Contact{{
			URI: &sip.URI{User: sip.MakeUserInfo("alice"), Addr: sip.MakeHostAddr("alt.example")},
		}})
		c302 := newSelectCandidate(t, req, sip.ResponseStatusMovedTemporarily, contact)
		c404 := newSelectCandidate(t, req, sip.ResponseStatusNotFound)

		selected, err := finalizeRes([]*sip.ResponseEnvelope{c302, c404}, 0)
		if err != nil || selected == nil {
			t.Fatalf("proxy.finalizeRes() = (%p, %v), want response and nil error", selected, err)
		}

		var (
			gotStatus   sip.ResponseStatus
			gotContacts []sip.Header
		)
		selected.WithMessage(func(msg *sip.Response) {
			gotStatus = msg.Status
			gotContacts = append(gotContacts, msg.Headers.Get("Contact")...)
		})
		if gotStatus != sip.ResponseStatusMovedTemporarily {
			t.Fatalf("selected=%v, want %v", gotStatus, sip.ResponseStatusMovedTemporarily)
		}
		if diff := cmp.Diff([]sip.Header{contact}, gotContacts); diff != "" {
			t.Fatalf("contacts (-want +got): %s", diff)
		}
	})
}

func TestValidateFinalResIndex(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name     string
		statuses []sip.ResponseStatus
		index    int
		invite   bool
		wantErr  bool
	}{
		{name: "empty candidates", index: 0, wantErr: true},
		{name: "negative index", statuses: []sip.ResponseStatus{486}, index: -1, wantErr: true},
		{name: "out of range", statuses: []sip.ResponseStatus{486}, index: 1, wantErr: true},
		{name: "selected nil", statuses: []sip.ResponseStatus{0, 486}, index: 0, wantErr: true},
		{name: "selected provisional", statuses: []sip.ResponseStatus{180, 486}, index: 0, wantErr: true},
		{name: "non-INVITE 408", statuses: []sip.ResponseStatus{408}, index: 0, invite: false, wantErr: true},
		{name: "INVITE 408", statuses: []sip.ResponseStatus{408}, index: 0, invite: true, wantErr: false},
		{name: "486 cannot bypass 600", statuses: []sip.ResponseStatus{486, 600}, index: 0, wantErr: true},
		{name: "600 outranks 486", statuses: []sip.ResponseStatus{486, 600}, index: 1, wantErr: false},
		{name: "600 cannot bypass 200", statuses: []sip.ResponseStatus{600, 200}, index: 0, wantErr: true},
		{name: "200 outranks 600", statuses: []sip.ResponseStatus{600, 200}, index: 1, wantErr: false},
		{name: "486 may bypass 302", statuses: []sip.ResponseStatus{302, 486}, index: 1, wantErr: false},
		{name: "404 may bypass 401", statuses: []sip.ResponseStatus{401, 404}, index: 1, wantErr: false},
		{name: "later 6xx is selectable", statuses: []sip.ResponseStatus{604, 600}, index: 1, wantErr: false},
		{name: "later success is selectable", statuses: []sip.ResponseStatus{200, 202}, index: 1, wantErr: false},
		{
			name:     "non-INVITE 408 cannot bypass another final",
			statuses: []sip.ResponseStatus{408, 500},
			index:    0,
			invite:   false,
			wantErr:  true,
		},
		{
			name:     "nil and provisional entries do not block selected final",
			statuses: []sip.ResponseStatus{0, 180, 486},
			index:    2,
			wantErr:  false,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			req := newInternalInviteReq(sip.MagicCookie + ".validate-final")
			candidates := make([]*sip.ResponseEnvelope, len(tt.statuses))
			before := make([]string, len(candidates))
			for i, status := range tt.statuses {
				if status != 0 {
					candidates[i] = newSelectCandidate(t, req, status)
				}
				before[i] = candidates[i].String()
			}

			err := validateFinResIndex(candidates, tt.index, tt.invite)
			if (err != nil) != tt.wantErr {
				t.Fatalf("proxy.validateFinalResIndex() error = %v, want error=%t", err, tt.wantErr)
			}
			if err != nil && !errors.Is(err, ErrClass) {
				t.Errorf("proxy.validateFinalResIndex() error = %v, want proxy error", err)
			}
			for i, candidate := range candidates {
				if diff := cmp.Diff(before[i], candidate.String()); diff != "" {
					t.Errorf("candidate %d mutation (-before +after):\n%s", i, diff)
				}
			}
		})
	}
}

func newSettledResReq(t *testing.T, req *sip.RequestEnvelope) *Request {
	t.Helper()

	route := Route{Name: "test", ForwardMode: ForwardModeStateful}
	elm, prx, _ := newInternalTestProxy(t, route, Options{})
	r := newReq(t.Context(), elm, prx, &route, req, "final-selection")
	r.begun = true
	r.targets["A"] = &targetState{started: true, done: true}
	return r
}

// TestProxyRequest_FinalOutcomeSelection verifies how finishLocked handles
// settled attempts: it commits a usable final response when present and
// classifies the outcome otherwise. Declined branches contribute nothing.
func TestProxyRequest_FinalOutcomeSelection(t *testing.T) {
	t.Parallel()

	req := newInternalInviteReq(sip.MagicCookie + ".final-outcome")
	cand := func(sts sip.ResponseStatus) *sip.ResponseEnvelope {
		return newSelectCandidate(t, req, sts)
	}
	timeoutErr := func() error { return errors.Wrap(sip.NewTransactionTimedOutError()) }
	sendErr := func() error { return errors.ErrorWrap("dial failed") }

	t.Run("lone 503 maps to 500 despite a sibling timeout outcome", func(t *testing.T) {
		t.Parallel()

		rq := newSettledResReq(t, req)
		rq.targets["B"] = &targetState{started: true, done: true}
		rq.finals = []*sip.ResponseEnvelope{cand(sip.ResponseStatusServiceUnavailable)}
		rq.outcomes = []BranchOutcome{
			{TargetID: "B", Error: timeoutErr(), Completed: true},
		}

		rq.finishLocked()
		selected := rq.final
		if got := rq.outcome; got != OutcomeResponse {
			t.Fatalf("rq.outcome = %v, want %v", got, OutcomeResponse)
		}
		if selected == nil {
			t.Fatal("rq.final = nil, want selected response")
		}
		if got := selected.Status(); got != sip.ResponseStatusServerInternalError {
			t.Fatalf("committed final=%v, want %v", got, sip.ResponseStatusServerInternalError)
		}
		if got := rq.finResIndex; got != 0 {
			t.Errorf("rq.finalResIndex = %d, want 0", got)
		}
	})

	t.Run("a racing success commits over an earlier 6xx", func(t *testing.T) {
		t.Parallel()

		rq := newSettledResReq(t, req)
		rq.targets["B"] = &targetState{started: true, done: true}
		rq.finals = []*sip.ResponseEnvelope{
			cand(sip.ResponseStatusBusyEverywhere),
			cand(sip.ResponseStatusOK),
		}
		rq.outcomes = []BranchOutcome{
			{TargetID: "A", Response: rq.finals[0], Completed: true},
			{TargetID: "B", Response: rq.finals[1], Completed: true},
		}

		rq.finishLocked()
		selected := rq.final
		if got := rq.outcome; got != OutcomeResponse {
			t.Fatalf("rq.outcome = %v, want %v", got, OutcomeResponse)
		}
		// The committed final is the 2xx itself, by pointer identity: the
		// send dedup then makes the committed send a no-op for an
		// already-forwarded success.
		if selected != rq.finals[1] {
			t.Fatalf("committed final=%v, want the 200 candidate", selected)
		}
		if got := rq.finResIndex; got != 1 {
			t.Errorf("rq.finalResIndex = %d, want 1", got)
		}
	})

	t.Run("selection ranks the accumulated finals", func(t *testing.T) {
		t.Parallel()

		rq := newSettledResReq(t, req)
		rq.targets["B"] = &targetState{started: true, done: true}
		rq.finals = []*sip.ResponseEnvelope{
			cand(sip.ResponseStatusBusyHere),
			cand(sip.ResponseStatusUnauthorized),
		}
		rq.outcomes = []BranchOutcome{
			{TargetID: "A", Response: rq.finals[0], Completed: true},
			{TargetID: "B", Response: rq.finals[1], Completed: true},
		}

		rq.finishLocked()
		selected := rq.final
		if got := rq.outcome; got != OutcomeResponse {
			t.Fatalf("rq.outcome = %v, want %v", got, OutcomeResponse)
		}
		if selected == nil {
			t.Fatal("rq.final = nil, want selected response")
		}
		if got := selected.Status(); got != sip.ResponseStatusUnauthorized {
			t.Fatalf("committed final=%v, want %v", got, sip.ResponseStatusUnauthorized)
		}
		if got := rq.finResIndex; got != 1 {
			t.Errorf("rq.finalResIndex = %d, want 1", got)
		}
	})

	t.Run("a timeout outcome classifies when no response arrived", func(t *testing.T) {
		t.Parallel()

		rq := newSettledResReq(t, req)
		rq.targets["B"] = &targetState{started: true, done: true}
		rq.outcomes = []BranchOutcome{
			{TargetID: "A", Error: sendErr(), Completed: true},
			{TargetID: "B", Error: timeoutErr(), Completed: true},
		}

		rq.finishLocked()
		selected := rq.final
		if got := rq.outcome; got != OutcomeTimeout {
			t.Fatalf("rq.outcome = %v, want %v", got, OutcomeTimeout)
		}
		if selected != nil {
			t.Fatal("committed a final response for an all-error request")
		}
		if got := rq.finResIndex; got != -1 {
			t.Errorf("rq.finalResIndex = %d, want -1", got)
		}
	})

	t.Run("non-timeout errors classify as send failure", func(t *testing.T) {
		t.Parallel()

		rq := newSettledResReq(t, req)
		rq.outcomes = []BranchOutcome{
			{TargetID: "A", Error: sendErr(), Completed: true},
		}

		rq.finishLocked()
		selected := rq.final
		if got := rq.outcome; got != OutcomeSendFailure {
			t.Fatalf("rq.outcome = %v, want %v", got, OutcomeSendFailure)
		}
		if selected != nil {
			t.Errorf("rq.final = %p, want nil", selected)
		}
		if got := rq.finResIndex; got != -1 {
			t.Errorf("rq.finalResIndex = %d, want -1", got)
		}
	})

	t.Run("declined-only request classifies as timeout", func(t *testing.T) {
		t.Parallel()

		rq := newSettledResReq(t, req)
		// A declined target is completed without starting or recording an outcome.
		rq.targets["A"].started = false

		rq.finishLocked()
		selected := rq.final
		if got := rq.outcome; got != OutcomeTimeout {
			t.Fatalf("rq.outcome = %v, want %v", got, OutcomeTimeout)
		}
		if selected != nil {
			t.Errorf("rq.final = %p, want nil", selected)
		}
		if got := rq.finResIndex; got != -1 {
			t.Errorf("rq.finalResIndex = %d, want -1", got)
		}
	})
}
