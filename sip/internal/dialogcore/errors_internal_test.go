package dialogcore

import (
	"math"
	"testing"

	"github.com/ghettovoice/gosip/internal/errors"
)

// TestCSeqExhausted covers the genuine local-sequence exhaustion path:
// a dialog at the CSeq ceiling reports the named sentinel, classified
// for the dialog domain, through wrapping and joining. The condition
// cannot be reached through a public flow without a dialog already
// holding math.MaxUint32 sequence numbers.
func TestCSeqExhausted(t *testing.T) {
	t.Parallel()

	dlg := &Dialog{locCSeq: math.MaxUint32}
	dlg.mu.Lock()
	_, err := dlg.nextLocCSeqLocked()
	dlg.mu.Unlock()
	if err == nil {
		t.Fatal("nextLocCSeqLocked() error = nil, want the CSeq exhaustion error")
	}

	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "bare", err: err},
		{name: "wrapped", err: errors.Wrap(err)},
		{name: "joined", err: errors.Join(err, errors.New("unrelated"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if !errors.Is(tc.err, ErrCSeqExhausted) {
				t.Fatalf("error = %v, want %v", tc.err, ErrCSeqExhausted)
			}
			if !errors.Is(tc.err, ErrClass) {
				t.Fatalf("error = %v, want class %v", tc.err, ErrClass)
			}
		})
	}
}
