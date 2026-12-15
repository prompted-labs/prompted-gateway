package auth

import (
	"crypto/subtle"
	"net/http"
	"strings"
)

// Environment variable read for Mode-1 operator secrets. Comma-separated so a
// deployer can issue one key per developer; a single value is also valid.
// This is the gateway's OWN client credential and is completely decoupled from
// any upstream credential.
const EnvAPIKeys = "GATEWAY_API_KEYS"

// minOpaqueTokenLen is the shortest length the Mode-2 fallback shape-check will
// accept as a "well-formed opaque bearer string of plausible length".
// It is a shape threshold, not a security boundary — see looksLikeOAuth.
const minOpaqueTokenLen = 40

// oauthPrefix is the primary (open-list) Mode-2 structural heuristic. This
// prefix is third-party-sourced and NOT authoritative, so the classifier
// must not hard-depend on it: looksLikeOAuth also accepts any opaque bearer of
// plausible length as a Mode-2 candidate.
const oauthPrefix = "sk-ant-oat"

// Gate is the client-facing Authenticator. It classifies each request as Mode 1
// (operator API key, constant-time compared) or Mode 2 (bearer-token
// passthrough, structural shape check). It holds only the gateway's own client
// secrets; it never sees, stores, or forwards an upstream credential, and the
// client credential it inspects dies at this boundary.
//
// Honest security posture: Mode 2 is a STRUCTURAL SHAPE-CHECK, not
// authentication. A forged string of the right shape is accepted. Its real
// boundary is "unauthenticated with a shape check". Mode 1 is a real secret
// comparison.
type Gate struct {
	// apiKeys are the operator's configured Mode-1 secrets, pre-decoded to bytes
	// for constant-time comparison. Empty => Mode 1 is disabled (no key configured).
	apiKeys [][]byte
	// oauthShape reports whether a bearer value structurally resembles a
	// Claude-Code OAuth/subscription token. Injectable for tests; defaults to
	// looksLikeOAuth.
	oauthShape func(string) bool
	// mode2Off is empty while Mode 2 is enabled and otherwise the reason
	// Mode 2 is disabled. Set once at startup from the exposure policy.
	mode2Off Mode2OffReason
	// originFallback is the Origin fallback switch; production code uses the
	// originFallbackEnabled constant, tests set it through an unexported option.
	originFallback bool
	// failureLimiter, when non-nil, replaces the default per-source limiter.
	failureLimiter *failureLimiter
}

// GateOption customizes a Gate.
type GateOption func(*Gate)

// WithOAuthShape overrides the Mode-2 structural heuristic (default looksLikeOAuth).
func WithOAuthShape(f func(string) bool) GateOption {
	return func(g *Gate) { g.oauthShape = f }
}

// WithMode2Disabled switches Mode 2 off for the life of the gate. A Mode
// 2 shaped bearer is then refused with reason mode2_disabled. reason must not be
// Mode2OffNone.
func WithMode2Disabled(reason Mode2OffReason) GateOption {
	return func(g *Gate) { g.mode2Off = reason }
}

// WithFailureLimiter replaces the default per-source failed-attempt limiter
// (burst 5, one token per 10 s) with one of the given capacity and refill rate.
// Tests that probe many refusals from one source use it to avoid the 429.
func WithFailureLimiter(burst, refillPerSec float64) GateOption {
	return func(g *Gate) {
		g.failureLimiter = newFailureLimiter(withLimiterParams(burst, refillPerSec))
	}
}

// NewGate builds a Gate from an explicit set of Mode-1 operator keys. Blank
// entries are dropped. An empty result disables Mode 1 (Mode 2 remains active).
func NewGate(apiKeys []string, opts ...GateOption) *Gate {
	g := &Gate{oauthShape: looksLikeOAuth, originFallback: originFallbackEnabled}
	for _, k := range apiKeys {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		g.apiKeys = append(g.apiKeys, []byte(k))
	}
	for _, o := range opts {
		o(g)
	}
	return g
}

// NewGateFromEnv builds a Gate whose Mode-1 keys come from GATEWAY_API_KEYS
// (comma-separated). Missing/blank => Mode 1 disabled. No secret value is logged.
func NewGateFromEnv(opts ...GateOption) *Gate {
	return NewGate(KeysFromEnv(), opts...)
}

// Authenticate classifies and verifies r. It implements Authenticator. The
// returned Result carries only the classification (mode + authenticated) and
// NEVER the presented credential value — that is the type-level half of the
// isolation guarantee: downstream code cannot obtain the client
// token from the auth layer, so it cannot forward it to an upstream.
func (g *Gate) Authenticate(r *http.Request) (Result, error) {
	apiKeyHeader := strings.TrimSpace(r.Header.Get("x-api-key"))
	bearer := parseBearer(r.Header.Get("Authorization"))

	// No credential presented at all. A non-bearer Authorization scheme counts
	// as no credential.
	if apiKeyHeader == "" && bearer == "" {
		return Result{Mode: ModeUnknown, RejectReason: ReasonMissing}, nil
	}

	// Mode 1: real, constant-time secret comparison. Both header forms are
	// accepted uniformly. A matched key authenticates whatever the
	// Host or Origin, which is what lets the opt-in LAN deployment work.
	if g.matchAPIKey(apiKeyHeader, bearer) {
		return Result{Mode: ModeAPIKey, Authenticated: true}, nil
	}

	// A credential was presented but is neither a key nor Mode 2 shaped: a failed
	// classification (the rate-limit control in the middleware fires on it).
	if bearer == "" || !g.oauthShape(bearer) {
		return Result{Mode: ModeUnknown, RejectReason: ReasonUnrecognized}, nil
	}

	// Mode 2: a bearer-token passthrough request. The shape check alone is not
	// authentication, so it is accepted only when Mode 2 is enabled and the Origin,
	// forwarded-header and Host checks all pass. First failure wins, in that order.
	refuse := func(reason RejectReason) (Result, error) {
		return Result{Mode: ModeOAuthPassthrough, RejectReason: reason}, nil
	}
	switch {
	case g.mode2Off != "": // Mode 2 disabled
		return refuse(ReasonMode2Disabled)
	case originRefused(r.Header, g.originFallback): // Origin check
		return refuse(ReasonMode2Origin)
	case hasProxyHeader(r.Header): // forwarded-header check
		return refuse(ReasonMode2ProxyHeader)
	case !hostAllowed(r.Host): // Host check
		return refuse(ReasonMode2Host)
	}
	return Result{Mode: ModeOAuthPassthrough, Authenticated: true}, nil
}

// matchAPIKey reports whether any presented header value constant-time-equals any
// configured operator secret. It ORs every comparison without an early return so
// timing does not reveal which header or which key matched. Empty presented
// values and an empty key set both yield no match.
func (g *Gate) matchAPIKey(apiKeyHeader, bearer string) bool {
	if len(g.apiKeys) == 0 {
		return false
	}
	var matched int
	for _, presented := range []string{apiKeyHeader, bearer} {
		if presented == "" {
			continue
		}
		pb := []byte(presented)
		for _, k := range g.apiKeys {
			matched |= subtle.ConstantTimeCompare(pb, k)
		}
	}
	return matched == 1
}

// parseBearer extracts the token from an "Authorization: Bearer <token>" header,
// case-insensitively on the scheme. Returns "" when the header is absent or not
// a Bearer credential.
func parseBearer(header string) string {
	header = strings.TrimSpace(header)
	const scheme = "bearer "
	if len(header) < len(scheme) || !strings.EqualFold(header[:len(scheme)], scheme) {
		return ""
	}
	return strings.TrimSpace(header[len(scheme):])
}

// looksLikeOAuth is the default Mode-2 structural heuristic.
// It is an OPEN-LIST shape check, not authentication: it accepts the documented
// (but non-authoritative) oauthPrefix, and otherwise ANY opaque bearer string of
// plausible length. This deliberately accepts a well-shaped forged string — the
// disclosed weakness of the shape check. It never inspects the token's
// meaning and never logs it.
func looksLikeOAuth(token string) bool {
	t := strings.TrimSpace(token)
	if strings.HasPrefix(t, oauthPrefix) {
		return true
	}
	if len(t) < minOpaqueTokenLen {
		return false
	}
	for _, r := range t {
		if !isOpaqueTokenChar(r) {
			return false
		}
	}
	return true
}

// isOpaqueTokenChar reports whether r is part of the opaque-bearer charset
// (alphanumerics plus the URL-safe/token separators - _ .).
func isOpaqueTokenChar(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return true
	case r == '-', r == '_', r == '.':
		return true
	default:
		return false
	}
}
