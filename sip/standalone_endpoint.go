package sip

// StandaloneEndpoint marks an endpoint that owns its own lifecycle. Embed it
// in an endpoint type to prevent [Element.UseComponent] from mounting it.
// The zero value is ready to use.
type StandaloneEndpoint struct{}

func (StandaloneEndpoint) isStandaloneEndpoint() {}

type standaloneEndpoint interface {
	isStandaloneEndpoint()
}

// IsStandaloneEndpoint reports whether v carries the [StandaloneEndpoint] marker.
func IsStandaloneEndpoint(v any) bool {
	_, ok := v.(standaloneEndpoint)
	return ok
}
