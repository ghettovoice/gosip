package useragent_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/dialog"
	"github.com/ghettovoice/gosip/sip/useragent"
)

// inviteWireTimeout bounds every wire wait so a missing datagram fails the
// test quickly instead of hanging until the package timeout.
const inviteWireTimeout = 6 * time.Second

// fastInviteTiming shrinks every RFC timer the INVITE exchange derives from
// T1, so Timer M — the response-observation window an accepted outgoing
// INVITE keeps open — resolves in a few seconds. T1 stays large enough for
// the response to clear an instrumented, heavily parallel inbound pipeline
// before the client transaction times out at 64*T1.
var fastInviteTiming = sip.TimingConfig{T1: 50 * time.Millisecond, T4: 100 * time.Millisecond}

// reqToTag reads the To tag of a received request.
func reqToTag(req *sip.Request) string {
	to, _ := req.Headers.To()
	if to == nil {
		return ""
	}
	tag, _ := to.Tag()
	return tag
}

// newInviteUA builds an agent with the test AOR and the supplied option
// overrides; nil-safe defaults keep construction simple.
func newInviteUA(tb testing.TB, o useragent.Options) *useragent.UserAgent {
	tb.Helper()

	if o.AOR == nil {
		o.AOR = testAOR(tb)
	}
	ua, err := useragent.New(o)
	if err != nil {
		tb.Fatalf("useragent.New() error = %v, want nil", err)
	}
	tb.Cleanup(func() { _ = ua.Close() })
	return ua
}

// scriptNegotiator is a recording offer/answer negotiator. Each callback
// records its dialog ID and payload; per-case hooks drive the scripted
// outcomes.
type scriptNegotiator struct {
	mu             sync.Mutex
	offer          useragent.Body
	offerErr       error
	makeOfferCalls int
	answerErr      error
	answerHook     func(dialog.ID, useragent.Body) (useragent.Body, error)
	makeAnswer     []scriptAnswerCall
	onAnswerErr    error
	onAnswerHook   func(dialog.ID, useragent.Body) error
	onAnswer       []scriptAnswerCall
}

type scriptAnswerCall struct {
	id   dialog.ID
	body useragent.Body
}

func (n *scriptNegotiator) MakeOffer(context.Context) (useragent.Body, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.makeOfferCalls++
	return n.offer, n.offerErr
}

func (n *scriptNegotiator) MakeAnswer(_ context.Context, id dialog.ID, offer useragent.Body) (useragent.Body, error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.makeAnswer = append(n.makeAnswer, scriptAnswerCall{id: id, body: offer})
	if n.answerHook != nil {
		return n.answerHook(id, offer)
	}
	return n.offer, n.answerErr
}

func (n *scriptNegotiator) OnAnswer(_ context.Context, id dialog.ID, answer useragent.Body) error {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.onAnswer = append(n.onAnswer, scriptAnswerCall{id: id, body: answer})
	if n.onAnswerHook != nil {
		return n.onAnswerHook(id, answer)
	}
	return n.onAnswerErr
}

// makeAnswerCount reports how often MakeAnswer ran.
func (n *scriptNegotiator) makeAnswerCount() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.makeAnswer)
}

// onAnswerCount reports how often OnAnswer ran.
func (n *scriptNegotiator) onAnswerCount() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.onAnswer)
}

// onAnswerBody returns the recorded OnAnswer payload of call i.
func (n *scriptNegotiator) onAnswerBody(i int) useragent.Body {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.onAnswer[i].body
}
