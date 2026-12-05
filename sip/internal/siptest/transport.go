package siptest

import (
	"context"
	"sync"

	"github.com/ghettovoice/gosip/internal/errors"
	"github.com/ghettovoice/gosip/internal/util"
	"github.com/ghettovoice/gosip/sip"
)

// SendRequestCall describes an outbound request and its send options.
type SendRequestCall struct {
	Context context.Context //nolint:containedctx // Tests inspect the context propagated with each send.
	Request *sip.RequestEnvelope
	Options sip.SendRequestOptions
}

// RecordingClientTransport records outbound request sends without network I/O.
type RecordingClientTransport struct {
	reliable bool
	calls    chan SendRequestCall

	mu        sync.Mutex
	hook      func(SendRequestCall, int) error
	sendCount int
}

// NewRecordingClientTransport creates a transport with the given reliability.
func NewRecordingClientTransport(reliable bool) *RecordingClientTransport {
	return &RecordingClientTransport{reliable: reliable, calls: make(chan SendRequestCall, 64)}
}

// Metadata reports the configured transport reliability.
func (tp *RecordingClientTransport) Metadata() sip.TransportMetadata {
	if tp == nil {
		return sip.TransportMetadata{}
	}
	var flags sip.TransportFlags
	flags.SetReliable(tp.reliable)
	return sip.TransportMetadata{Flags: flags}
}

// SentRequests delivers successful sends in a channel owned by the transport.
func (tp *RecordingClientTransport) SentRequests() <-chan SendRequestCall { return tp.calls }

// SetSendRequestHook sets a hook called before recording a send, with the
// zero-based attempt index. A nil hook clears it.
func (tp *RecordingClientTransport) SetSendRequestHook(hook func(SendRequestCall, int) error) {
	tp.mu.Lock()
	tp.hook = hook
	tp.mu.Unlock()
}

// SendRequest clones the envelope before invoking the hook and recording the send.
func (tp *RecordingClientTransport) SendRequest(ctx context.Context, req *sip.RequestEnvelope, opts ...sip.SendRequestOptions) error {
	var reqCopy *sip.RequestEnvelope
	if req != nil {
		reqCopy = req.Clone().(*sip.RequestEnvelope) //nolint:forcetypeassert // Cloning preserves the concrete envelope type.
	}
	call := SendRequestCall{
		Context: ctx,
		Request: reqCopy,
		Options: util.LastSliceElem(opts, sip.SendRequestOptions{}),
	}

	tp.mu.Lock()
	idx := tp.sendCount
	tp.sendCount++
	hook := tp.hook
	tp.mu.Unlock()

	if hook != nil {
		if err := hook(call, idx); err != nil {
			return errors.Wrap(err)
		}
	}
	tp.calls <- call
	return nil
}
