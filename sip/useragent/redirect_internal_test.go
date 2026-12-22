package useragent

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

// TestRedirectPolicy_ContactOrder checks that a redirect Contact set is
// filtered (TEL scheme, expired, out-of-range and unparsable q values are
// dropped) and that the survivors are tried in descending q with a stable
// order between equals.
func TestRedirectPolicy_ContactOrder(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		var gateCalls []string
		fx := newInviteMemFixture(t, Options{
			RedirectPolicy: &RedirectPolicy{
				Timeout: 10 * time.Second,
				AllowTarget: func(_ context.Context, _ *sip.RequestEnvelope, target *sip.URI) (bool, error) {
					gateCalls = append(gateCalls, target.User.Username())
					return true, nil
				},
			},
		})
		peerURI := func(user string) *sip.URI {
			return sessPeerURI(memPeerAddr, user)
		}

		tel, err := sip.ParseAnyURI("tel:+1234")
		if err != nil {
			t.Fatalf("sip.ParseAnyURI() error = %v, want nil", err)
		}
		expired := header.ContactAddr{URI: peerURI("expired")}
		expired.Params = make(header.Values).Set("expires", "0")
		badQRange := header.ContactAddr{URI: peerURI("badqrange")}
		badQRange.Params = make(header.Values).Set("q", "2")
		badQSyntax := header.ContactAddr{URI: peerURI("badqsyntax")}
		badQSyntax.Params = make(header.Values).Set("q", "abc")
		lo := header.ContactAddr{URI: peerURI("lo")}
		lo.Params = make(header.Values).Set("q", "0.3")
		hi1 := header.ContactAddr{URI: peerURI("hi1")}
		hi1.Params = make(header.Values).Set("q", "0.9")
		hi2 := header.ContactAddr{URI: peerURI("hi2")}
		hi2.Params = make(header.Values).Set("q", "0.9")
		top := header.ContactAddr{URI: peerURI("top")}

		// An invalid contact URI cannot arrive over the wire at all: the
		// whole response fails message validation before it reaches the
		// redirect engine. The closest deliverable case is a malformed
		// Contact line that parses as a generic header and is skipped.
		contact := header.Contact{lo, {URI: tel}, expired, badQRange, badQSyntax, hi1, hi2, top}
		garbage := &header.Any{Name: "Contact", Value: "garbage"}

		op, err := fx.ua.DoMessage(sip.ContextWithElement(ctx, fx.elm), peerURI("bob"), MessageOperationOptions{
			Body: []byte("ping"),
		})
		if err != nil {
			t.Fatalf("UserAgent.DoMessage() error = %v, want nil", err)
		}
		if op == nil {
			t.Fatal("UserAgent.DoMessage() op = nil, want non-nil")
		}

		initial := fx.next(t, sip.RequestMethodMessage, "")
		hdrs := make(sip.Headers)
		hdrs.Append(contact)
		hdrs.Append(garbage)
		res, err := initial.env.NewResponse(sip.ResponseStatusMovedTemporarily, sip.ResponseOptions{Headers: hdrs})
		if err != nil {
			t.Fatalf("MESSAGE NewResponse() error = %v, want nil", err)
		}
		feed(t, initial, res)

		// Survivors pop in descending q with a stable order between
		// equals: top (default q=1), hi1, hi2 (q=0.9, header order), lo
		// (q=0.3). Ordinary final failures fall back to the next pending
		// sibling of the same redirect.
		for _, script := range []struct {
			user string
			sts  sip.ResponseStatus
		}{
			{"top", sip.ResponseStatusBusyHere},
			{"hi1", sip.ResponseStatusBusyHere},
			{"hi2", sip.ResponseStatusBusyHere},
			{"lo", sip.ResponseStatusOK},
		} {
			sent := fx.next(t, sip.RequestMethodMessage, "")
			ruri, ok := sent.env.URI().(*sip.URI)
			if !ok || ruri == nil {
				t.Fatalf("request URI = %v, want a SIP URI", sent.env.URI())
			}
			if got := ruri.User.Username(); got != script.user {
				t.Fatalf("request URI user = %q, want %q", got, script.user)
			}
			fres, err := sent.env.NewResponse(script.sts)
			if err != nil {
				t.Fatalf("MESSAGE NewResponse(%v) error = %v, want nil", script.sts, err)
			}
			feed(t, sent, fres)
		}

		out, err := op.Wait(ctx)
		if err != nil {
			t.Fatalf("MessageOperation.Wait() error = %v, want nil", err)
		}
		if got := out.Status(); got != sip.ResponseStatusOK {
			t.Fatalf("MessageOperation.Wait() status = %v, want %v", got, sip.ResponseStatusOK)
		}

		want := []string{"top", "hi1", "hi2", "lo"}
		if !slices.Equal(gateCalls, want) {
			t.Errorf("gate target order = %v, want %v", gateCalls, want)
		}
	})
}
