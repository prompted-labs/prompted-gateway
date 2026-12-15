package server

import (
	"crypto/rand"
	"encoding/hex"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/auth"
	"github.com/prompted-labs/prompted-gateway/internal/envelope"
	"github.com/prompted-labs/prompted-gateway/internal/observability"
)

// supportedAnthropicVersion is the only documented anthropic-version value.
// Anthropic's versioning policy is additive, so an unrecognized value is
// rejected with a real 400 while the documented value is always accepted.
const supportedAnthropicVersion = "2023-06-01"

// requestIDHeader / anthropic-ratelimit header names. These are the
// exact wire header names Claude Code and the SDKs read.
const (
	headerRequestID = "request-id"

	headerRateLimitReqLimit     = "anthropic-ratelimit-requests-limit"
	headerRateLimitReqRemaining = "anthropic-ratelimit-requests-remaining"
	headerRateLimitReqReset     = "anthropic-ratelimit-requests-reset"
	headerRetryAfter            = "retry-after"

	headerAnthropicVersion = "anthropic-version"
	headerAnthropicBeta    = "anthropic-beta"
)

// newRequestID synthesizes an honest per-request correlation id. It is
// gateway-authored (crypto/rand hex), matching the `req_` shape clients parse,
// and never a fabricated claim that Anthropic issued it.
func newRequestID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "req_0000000000000000"
	}
	return "req_" + hex.EncodeToString(b)
}

// withCommon is the shared header-construction + rate-limit + observability
// middleware applied to EVERY route. It runs OUTERMOST so its headers are
// present on every response — success, auth failure, or rate-limit rejection
// alike:
//
//   - Request id: mints a request-id, sets the request-id response header, and threads
//     the id into the request context (observability.CorrelationID) so downstream
//     logging correlates.
//   - Rate limit: consumes one token from the real rate limiter (the shared bucket, or the
//     count_tokens bucket for that one route, chosen by method and path before
//     auth) and sets the
//     anthropic-ratelimit-* headers from the ACTUAL bucket state; on exhaustion it
//     answers a real 429 through the shared envelope with retry-after.
//   - Logging contract: places a per-request accumulator in the
//     context, wraps the response in an observability.ResponseRecorder, and emits
//     the `request` record exactly once from a deferred function, whichever path
//     the request took and even when the handler panics. A panic is recorded
//     (`error_class=internal`) and then re-raised so net/http handles it as before.
func (s *Server) withCommon(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		reqID := s.newRequestID()
		w.Header().Set(headerRequestID, reqID)
		ctx := observability.WithCorrelationID(r.Context(), reqID)
		acc := observability.NewAccumulator(start)
		acc.SetRequest(r.Method, r.URL.Path, peerIsLoopback(r.RemoteAddr))
		ctx = observability.WithAccumulator(ctx, acc)
		r = r.WithContext(ctx)
		rec := observability.NewResponseRecorder(w, start)

		defer func() {
			p := recover()
			acc.EndRequest(ctx, s.logger, rec, p != nil)
			if p != nil {
				panic(p)
			}
		}()

		st := s.bucketFor(r).take()
		if !st.Disabled {
			w.Header().Set(headerRateLimitReqLimit, strconv.Itoa(st.Limit))
			w.Header().Set(headerRateLimitReqRemaining, strconv.Itoa(st.Remaining))
			w.Header().Set(headerRateLimitReqReset, strconv.Itoa(st.ResetSeconds))
			if !st.Allowed {
				w.Header().Set(headerRetryAfter, strconv.Itoa(st.RetryAfterSeconds))
				// Real 429 through the shared Anthropic error envelope .
				acc.SetError(string(envelope.ErrorRateLimit), observability.ClassGatewayRateLimited)
				envelope.WriteError(rec, envelope.ErrorRateLimit,
					"rate limit exceeded; retry after the indicated interval")
				return
			}
		}

		next.ServeHTTP(rec, r)
	})
}

// countTokensPath is the one route with its own rate bucket.
const countTokensPath = "/v1/messages/count_tokens"

// bucketFor picks the rate bucket by method and path alone, before authentication
// and before any body is read. The query string is not part of the path, so
// `?beta=true` and any other query select the same bucket and are never logged.
func (s *Server) bucketFor(r *http.Request) *tokenBucket {
	if r.Method == http.MethodPost && r.URL.Path == countTokensPath {
		return s.countLimiter
	}
	return s.limiter
}

// peerIsLoopback reports whether the connection's peer address is a loopback IP
// (`peer_loopback` on the request record). An IPv4-mapped IPv6 address is judged by
// the IPv4 it maps. An unparseable address is not loopback.
func peerIsLoopback(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return ip.Unmap().IsLoopback()
}

// withAuth mounts the client-facing auth gate in front of next, routing
// every auth failure through the shared Anthropic error envelope. This is
// the wiring that makes both the gate and the envelope live end-to-end on
// the protected routes: an unauthenticated request now returns a spec-valid
// Anthropic authentication_error (401) — not a plain-text body.
//
// Both credential header forms are accepted uniformly (dual-auth): the
// gate's Authenticate matches x-api-key AND Authorization: Bearer, so model discovery
// works with either form.
//
// The classification reaches the request record here: an accepted request records
// its `auth_mode`, a refused one records the mode, the reject reason and the error
// class the gate chose (a failure-limiter 429 is `gateway_rate_limited`). The
// gate itself logs nothing.
func (s *Server) withAuth(next http.Handler) http.Handler {
	accepted := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if res, ok := auth.ResultFromContext(r.Context()); ok {
			observability.AccumulatorFrom(r.Context()).SetAuth(res.AuthMode(), string(res.RejectReason))
		}
		// Client-token isolation: the client's credentials are
		// classified and then dropped, so nothing downstream of auth can forward
		// them. auth.Result stays credential-free.
		r = r.Clone(r.Context())
		auth.StripClientCredentials(r.Header)
		next.ServeHTTP(w, r)
	})
	return s.gate.Middleware(accepted, auth.MiddlewareOptions{
		Logger:     s.logger,
		WriteError: envelopeAuthErrorWriter,
		OnReject: func(r *http.Request, rej auth.Rejection) {
			acc := observability.AccumulatorFrom(r.Context())
			acc.SetAuth(rej.AuthMode, string(rej.Reason))
			acc.SetError(rej.ErrType, observability.ErrorClass(rej.ErrorClass))
		},
	})
}

// envelopeAuthErrorWriter adapts the auth package's ErrorWriter seam onto the
// shared envelope constructor. The auth layer's error-type strings
// ("authentication_error", "rate_limit_error") are exactly the envelope taxonomy
// wire values, so they map directly; envelope.WriteError derives the correct HTTP
// status from the taxonomy type. This is the single line that makes the auth
// failures emit the spec-valid envelope.
func envelopeAuthErrorWriter(w http.ResponseWriter, _ int, errType, message string) {
	envelope.WriteError(w, envelope.ErrorType(errType), message)
}

// validateAnthropicVersion enforces the version check on the inference routes. A present but
// unrecognized anthropic-version is rejected with a real invalid_request_error
// (400) through the shared envelope; the documented value is accepted; an absent
// header is tolerated (defaulted) because Claude Code always sends it and
// rejecting its absence would break otherwise-valid non-SDK clients. It returns
// false and has already written the response when the request must be rejected.
func validateAnthropicVersion(w http.ResponseWriter, r *http.Request) bool {
	v := r.Header.Get(headerAnthropicVersion)
	if v == "" || v == supportedAnthropicVersion {
		return true
	}
	envelope.WriteValidationError(w,
		"unsupported anthropic-version: "+v+" (supported: "+supportedAnthropicVersion+")")
	return false
}
