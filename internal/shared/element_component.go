package shared

// StandaloneEndpoint marks an endpoint that owns its own lifecycle.
type StandaloneEndpoint struct{}

func (StandaloneEndpoint) standaloneEndpoint() {}

// IsStandaloneEndpoint reports whether v owns its own endpoint lifecycle.
func IsStandaloneEndpoint(v any) bool {
	_, ok := v.(interface{ standaloneEndpoint() })
	return ok
}
