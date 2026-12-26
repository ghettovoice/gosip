// Package elemcore coordinates internal SIP element startup state.
package elemcore

import "context"

type activationKey struct{}

// WithActivation returns a context carrying the startup activation signal.
func WithActivation(ctx context.Context, ready <-chan struct{}) context.Context {
	return context.WithValue(ctx, activationKey{}, ready)
}

// WaitForActivation reports whether managed work may start.
// With no activation signal, it preserves ordinary Element startup.
func WaitForActivation(ctx context.Context) bool {
	ready, _ := ctx.Value(activationKey{}).(<-chan struct{})
	if ready == nil {
		return true
	}
	select {
	case <-ready:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}
