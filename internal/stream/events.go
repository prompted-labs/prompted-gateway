package stream

// UpstreamError carries an upstream error's typed detail. The shared
// error-envelope seam (ErrorEnvelopeFunc) and envelope.Classify read it so a
// spec-valid Anthropic error object can be rendered without this package taking
// on envelope construction itself.
type UpstreamError struct {
	// Type is the upstream error type, preserved verbatim, never re-wrapped.
	Type string
	// Message is the upstream error message, preserved verbatim.
	Message string
}

// Error implements the error interface so an UpstreamError flows through the
// ErrorEnvelopeFunc seam as an ordinary error.
func (e *UpstreamError) Error() string {
	if e == nil {
		return ""
	}
	if e.Type != "" {
		return e.Type + ": " + e.Message
	}
	return e.Message
}
