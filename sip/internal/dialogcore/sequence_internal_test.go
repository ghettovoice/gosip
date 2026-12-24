package dialogcore

import (
	"math"
	"slices"
	"sync"
	"testing"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/header"
)

// TestDialog_newReq_CSeqExhausted checks the arithmetic boundary: a
// dialog whose local counter sits at math.MaxUint32-1 yields one more
// request and then refuses without mutating the counter.
func TestDialog_newReq_CSeqExhausted(t *testing.T) {
	t.Parallel()

	uri := &sip.URI{Addr: sip.MakeHostAddr("example.test")}
	dlg := &Dialog{
		id:      ID{CallID: "cseq-overflow@example.test", LocalTag: "a", RemoteTag: "b"},
		loc:     header.NameAddr{URI: uri},
		rmt:     header.NameAddr{URI: uri},
		trgt:    uri,
		locCSeq: math.MaxUint32 - 1,
	}

	out, err := dlg.newReq(sip.RequestMethodBye)
	if err != nil {
		t.Fatalf("Dialog.newReq() error = %v, want nil", err)
	}
	if cseq, ok := out.Headers().CSeq(); !ok || cseq.SeqNum != math.MaxUint32 {
		t.Fatalf("request CSeq = %v, want %d", cseq, uint(math.MaxUint32))
	}
	if _, err := dlg.newReq(sip.RequestMethodBye); !errors.Is(err, ErrCSeqExhausted) {
		t.Fatalf("Dialog.newReq() at boundary error = %v, want %v", err, ErrCSeqExhausted)
	}
	if got, want := dlg.LocalCSeq(), uint(math.MaxUint32); got != want {
		t.Fatalf("Dialog.LocalCSeq() = %d, want %d (no mutation on exhaustion)", got, want)
	}
}

func seqInvite(t *testing.T) (*sip.Request, *sip.Response) {
	t.Helper()

	caller := &sip.URI{Addr: sip.MakeHostAddr("alice.example.test")}
	callee := &sip.URI{Addr: sip.MakeHostAddr("bob.example.test")}
	invite, err := sip.NewRequest(sip.RequestMethodInvite, callee, caller, callee, sip.RequestOptions{
		SeqNum: 42, Headers: make(sip.Headers).Set(header.Contact{{URI: caller}}),
	})
	if err != nil {
		t.Fatalf("sip.NewRequest(INVITE) error = %v, want nil", err)
	}
	res, err := invite.NewResponse(sip.ResponseStatusOK, sip.ResponseOptions{
		Headers: make(sip.Headers).Set(header.Contact{{URI: callee}}),
	})
	if err != nil {
		t.Fatalf("sip.Request.NewResponse() error = %v, want nil", err)
	}
	return invite, res
}

func TestDialog_Confirm_PreservesEarlyCSeq(t *testing.T) {
	t.Parallel()

	invite, final := seqInvite(t)
	early := *final
	early.Status = sip.ResponseStatusRinging
	dlg, err := NewUAC(&sip.Element{}, invite, &early)
	if err != nil {
		t.Fatalf("NewUAC(180) error = %v, want nil", err)
	}
	if _, err := dlg.newReq(sip.RequestMethodBye); err != nil {
		t.Fatalf("Dialog.newReq(BYE) on early error = %v, want nil", err)
	}
	if changed, err := dlg.Confirm(final); !changed || err != nil {
		t.Fatalf("Dialog.Confirm() = %t, %v, want true, nil", changed, err)
	}
	if got := dlg.LocalCSeq(); got != 43 {
		t.Errorf("Dialog.LocalCSeq() after confirmation = %d, want 43", got)
	}
}

// reqCSeqNum returns the envelope's CSeq number for assertions.
func reqCSeqNum(tb testing.TB, env *sip.RequestEnvelope) (*header.CSeq, uint) {
	tb.Helper()

	cseq, ok := env.Headers().CSeq()
	if !ok {
		tb.Fatal("request has no CSeq header")
	}
	return cseq, cseq.SeqNum
}

func TestDialog_newReq_LocalCSeq(t *testing.T) {
	t.Parallel()

	invite, res200B := seqInvite(t)

	uac, err := NewUAC(&sip.Element{}, invite, res200B)
	if err != nil {
		t.Fatalf("NewUAC() error = %v, want nil", err)
	}
	uas, err := NewUAS(&sip.Element{}, invite, res200B)
	if err != nil {
		t.Fatalf("NewUAS() error = %v, want nil", err)
	}

	// The UAC's local counter seeds from the sent INVITE; the remote side
	// is unset until the first inbound request.
	if got, want := uac.LocalCSeq(), uint(42); got != want {
		t.Fatalf("uac Dialog.LocalCSeq() = %d, want %d", got, want)
	}
	if got := uac.RemoteCSeq(); got != 0 {
		t.Fatalf("uac Dialog.RemoteCSeq() = %d, want 0 (unset)", got)
	}
	out, err := uac.newReq(sip.RequestMethodBye)
	if err != nil {
		t.Fatalf("Dialog.newReq(BYE) on uac error = %v, want nil", err)
	}
	cseq, seq := reqCSeqNum(t, out)
	if seq != 43 || cseq.Method != sip.RequestMethodBye {
		t.Errorf("uac first request CSeq = %d %v, want 43 BYE", seq, cseq.Method)
	}

	// The UAS holds the INVITE number as its remote baseline but numbers
	// its own requests from 1, independently.
	if got := uas.LocalCSeq(); got != 0 {
		t.Fatalf("uas Dialog.LocalCSeq() = %d, want 0 (unset)", got)
	}
	if got, want := uas.RemoteCSeq(), uint(42); got != want {
		t.Fatalf("uas Dialog.RemoteCSeq() = %d, want %d", got, want)
	}
	for want := uint(1); want <= 2; want++ {
		out, err := uas.newReq(sip.RequestMethodBye)
		if err != nil {
			t.Fatalf("Dialog.newReq(BYE) on uas error = %v, want nil", err)
		}
		if cseq, seq := reqCSeqNum(t, out); seq != want || cseq.Method != sip.RequestMethodBye {
			t.Errorf("uas request CSeq = %d %v, want %d BYE", seq, cseq.Method, want)
		}
	}

	// Failed and refused builds consume no number.
	if _, err := uac.newReq(sip.RequestMethodBye, RequestOptions{Body: []byte("x")}); !errors.Is(err, ErrInvalidMessage) {
		t.Errorf("Dialog.newReq(body w/o Content-Type) on uac error = %v, want %v", err, ErrInvalidMessage)
	}
	if _, err := uac.newReq(sip.RequestMethodAck); !errors.Is(err, ErrUnsupportedMethod) {
		t.Errorf("Dialog.newReq(ACK) on uac error = %v, want %v", err, ErrUnsupportedMethod)
	}
	if got := uac.LocalCSeq(); got != 43 {
		t.Errorf("uac Dialog.LocalCSeq() = %d, want 43 (refused builds consume nothing)", got)
	}
	if err := uac.Terminate(t.Context(), nil); err != nil {
		t.Fatalf("Dialog.Terminate() on uac error = %v, want nil", err)
	}
	if _, err := uac.newReq(sip.RequestMethodBye); !errors.Is(err, ErrTerminated) {
		t.Errorf("Dialog.newReq() on terminated dialog error = %v, want %v", err, ErrTerminated)
	}
	if got := uac.LocalCSeq(); got != 43 {
		t.Errorf("uac Dialog.LocalCSeq() after termination = %d, want 43", got)
	}
}

func TestDialog_newReq_ConcurrentCSeq(t *testing.T) {
	t.Parallel()

	invite, res := seqInvite(t)
	dlg, err := NewUAC(&sip.Element{}, invite, res)
	if err != nil {
		t.Fatalf("NewUAC() error = %v, want nil", err)
	}

	const n = 16
	methods := []sip.RequestMethod{
		sip.RequestMethodBye,
		sip.RequestMethodInfo,
		sip.RequestMethodOptions,
		sip.RequestMethodMessage,
	}
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		envs []*sip.RequestEnvelope
	)
	for i := range n {
		wg.Go(func() {
			env, err := dlg.newReq(methods[i%len(methods)])
			if err != nil {
				t.Errorf("Dialog.newReq(%v) error = %v, want nil", methods[i%len(methods)], err)
				return
			}
			mu.Lock()
			envs = append(envs, env)
			mu.Unlock()
		})
	}
	wg.Wait()

	if len(envs) != n {
		t.Fatalf("built %d requests, want %d", len(envs), n)
	}
	nums := make([]uint, 0, len(envs))
	for _, env := range envs {
		cseq, seq := reqCSeqNum(t, env)
		if cseq.Method != env.Method() {
			t.Errorf("CSeq method = %v, want request method %v", cseq.Method, env.Method())
		}
		nums = append(nums, seq)
	}
	slices.Sort(nums)
	for i, seq := range nums {
		if want := 43 + uint(i); seq != want {
			t.Fatalf("sorted CSeq numbers = %v, want consecutive 43..58", nums)
		}
	}
}
