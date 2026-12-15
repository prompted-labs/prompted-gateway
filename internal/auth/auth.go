package auth

import "net/http"

// Mode identifies which client-facing auth scheme classified a request.
type Mode int

const (
	// ModeUnknown means no scheme matched (request is unauthenticated).
	ModeUnknown Mode = iota
	// ModeAPIKey is Mode 1: x-api-key / Authorization Bearer vs an operator secret.
	ModeAPIKey
	// ModeOAuthPassthrough is Mode 2: bearer-token passthrough, a structural shape check.
	ModeOAuthPassthrough
)

// Result is the outcome of classifying and verifying an inbound request. It
// carries only the classification and a fixed-enum rejection reason, never the
// presented credential (TestResultCarriesNoCredential).
type Result struct {
	Mode          Mode
	Authenticated bool
	// RejectReason is ReasonNone for an accepted request and otherwise the
	// `auth_reject_reason` enum value.
	RejectReason RejectReason
}

// AuthMode returns the `auth_mode` log enum for the result :
// "api_key" when a configured key matched, "mode2" when a Mode 2 shaped bearer
// was presented (accepted or refused by a mode2_* reason), "unrecognized" when a
// credential was presented that is neither, and "none" when there was none.
func (r Result) AuthMode() string {
	switch {
	case r.Mode == ModeAPIKey:
		return "api_key"
	case r.Mode == ModeOAuthPassthrough:
		return "mode2"
	case r.RejectReason == ReasonUnrecognized:
		return "unrecognized"
	default:
		return "none"
	}
}

// Authenticator classifies and verifies a client-facing request. Implementations
// must never forward the presented client credential to the upstream.
type Authenticator interface {
	Authenticate(r *http.Request) (Result, error)
}
