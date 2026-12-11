package sip

import (
	"cmp"
	"math"
	"slices"
	"strconv"
)

// RedirectTargets returns the usable SIP or SIPS Contact URIs in hdrs as
// detached request-target candidates ordered by descending q value. Contacts
// without q use priority 1, and ties preserve header order. Wildcard,
// malformed, non-SIP/SIPS, invalid, and explicitly expired Contacts are
// skipped, as are Contacts with malformed, non-finite, or out-of-range q.
// When requireSIPS is true, plain SIP targets are skipped.
//
// The helper performs no response-status inspection, trust decision, or send;
// callers own traversal, loop detection, credential handling, and retry
// budgets. Each returned URI is cleaned with [CleanRequestURI] and detached
// from the headers.
func RedirectTargets(hdrs Headers, requireSIPS bool) []*URI {
	type candidate struct {
		target *URI
		q      float64
	}
	var candidates []candidate
	for addr := range hdrs.Contacts() {
		if addr == nil {
			continue
		}
		target, ok := addr.URI.(*URI)
		if !ok || target == nil || !target.IsValid() || (requireSIPS && !target.Secured) {
			continue
		}
		if expires, ok := addr.Expires(); ok && expires <= 0 {
			continue
		}
		q := 1.0
		if raw, ok := addr.Params.Last("q"); ok {
			var err error
			q, err = strconv.ParseFloat(raw, 64)
			if err != nil || math.IsNaN(q) || q < 0 || q > 1 {
				continue
			}
		}
		candidates = append(candidates, candidate{target: CleanRequestURI(target), q: q})
	}
	slices.SortStableFunc(candidates, func(a, b candidate) int { return cmp.Compare(b.q, a.q) })
	targets := make([]*URI, 0, len(candidates))
	for _, candidate := range candidates {
		targets = append(targets, candidate.target)
	}
	return targets
}
