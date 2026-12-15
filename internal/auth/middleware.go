package auth

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
)

// resultKey is the unexported context key under which an authenticated request's
// Result is carried to downstream handlers. A private type avoids collisions.
type resultKey struct{}

// ResultFromContext returns the auth Result stored by the middleware for an
// authenticated request. Downstream handlers (e.g. the upstream bridge) read
// this to confirm the request is authenticated and which mode classified it.
//
// The Result deliberately carries NO credential value: this is the seam that
// enforces the client-credential boundary at the type level — downstream code cannot recover
// the client's presented token from the auth layer, so it cannot forward it to
// an upstream. Each upstream adapter authenticates with the gateway's OWN
// credential (or none, for a local daemon), never the client's.
func ResultFromContext(ctx context.Context) (Result, bool) {
	v, ok := ctx.Value(resultKey{}).(Result)
	return v, ok
}

// ErrorWriter emits a typed error response. It is the seam through which the
// shared Anthropic error-envelope constructor replaces this package's default
// writer: every auth failure funnels through it.
type ErrorWriter func(w http.ResponseWriter, status int, errType, message string)

// Rejection describes one refused request. It carries only fixed enums and the
// fixed message, never a request value.
type Rejection struct {
	// Status is the HTTP status written (401, or 429 when the source is limited).
	Status int
	// ErrType is the Anthropic error type written.
	ErrType string
	// ErrorClass is the `error_class` log value: "client_auth", or
	// "gateway_rate_limited" when the failure limiter answered.
	ErrorClass string
	// Reason is the `auth_reject_reason` value (the reason the credential failed,
	// also when the limiter answered 429).
	Reason RejectReason
	// AuthMode is the `auth_mode` log value.
	AuthMode string
	// Message is the client-visible text.
	Message string
}

// MiddlewareOptions configures the auth middleware.
type MiddlewareOptions struct {
	// Logger is not used: the middleware logs nothing itself, and a per-request
	// authentication warning is not written. A refusal is reported through
	// OnReject so the request record can carry it.
	Logger *slog.Logger
	// WriteError emits typed errors. nil => writePlaceholderError, a plain
	// Anthropic-shaped body; the server injects the shared envelope writer.
	WriteError ErrorWriter
	// Limiter throttles failed attempts. nil => the gate's limiter, else a
	// default failureLimiter.
	Limiter *failureLimiter
	// OnReject, when non-nil, is called once per refused request, before the
	// response is written, with the refusal's enums. It is the seam the request
	// record uses for `auth_mode`, `auth_reject_reason` and `error_class`.
	OnReject func(r *http.Request, rej Rejection)
}

// Middleware returns an http middleware that enforces the client-facing auth gate
// in front of the wrapped handler. On success it stores the Result in the request
// context (ResultFromContext), strips the inbound credential headers from the
// request passed downstream, and calls next. On failure it answers a typed 401
// (or 429 when the source is rate-limited), applies the rate-limit control on
// failed classifications, and never calls next. Every 401 carries
// `x-should-retry: false` and one fixed sentence per rejection reason.
//
// The presented client credential is used only to classify the request; it is
// never propagated to next's context, logged, or persisted. After
// classification the downstream request has no Authorization and no x-api-key
// header, so no later layer can forward it.
func (g *Gate) Middleware(next http.Handler, opts MiddlewareOptions) http.Handler {
	writeErr := opts.WriteError
	if writeErr == nil {
		writeErr = writePlaceholderError
	}
	limiter := opts.Limiter
	if limiter == nil {
		limiter = g.failureLimiter
	}
	if limiter == nil {
		limiter = newFailureLimiter()
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		res, err := g.Authenticate(r)
		if err == nil && res.Authenticated {
			ctx := context.WithValue(r.Context(), resultKey{}, res)
			down := r.WithContext(ctx)
			down.Header = r.Header.Clone()
			StripClientCredentials(down.Header)
			next.ServeHTTP(w, down)
			return
		}
		if err != nil || res.RejectReason == ReasonNone {
			res = Result{Mode: ModeUnknown, RejectReason: ReasonMissing}
		}

		// Failure path. A credential that was presented but failed classification
		// is a Mode-2 shape guess, which the failed-attempt limiter slows down;
		// missing credentials are throttled too so the control is uniform.
		limited := limiter.recordFailure(clientKey(r))

		rej := Rejection{
			Status:     http.StatusUnauthorized,
			ErrType:    "authentication_error",
			ErrorClass: ErrorClassClientAuth,
			Reason:     res.RejectReason,
			AuthMode:   res.AuthMode(),
			Message:    res.RejectReason.Message(),
		}
		if limited {
			rej.Status = http.StatusTooManyRequests
			rej.ErrType = "rate_limit_error"
			rej.ErrorClass = "gateway_rate_limited"
			rej.Message = "too many failed authentication attempts"
		} else {
			SetNoRetry(w.Header())
		}
		if opts.OnReject != nil {
			opts.OnReject(r, rej)
		}
		writeErr(w, rej.Status, rej.ErrType, rej.Message)
	})
}

// StripClientCredentials deletes the client's inbound credential headers
// (Authorization and x-api-key) from h. It is the single post-classification
// strip: auth.Middleware and the server's withAuth both
// call it, so the two header names are spelled in exactly one place. It is
// delete-only by design: no return value, no read of the values, no logging. A
// nil header is a no-op.
func StripClientCredentials(h http.Header) {
	h.Del("Authorization")
	h.Del("x-api-key")
}

// clientKey derives the rate-limit key from the request's source. It uses the
// connection's IP (host portion of RemoteAddr) so a single client cannot dodge
// the limiter by varying its ephemeral port. It never keys on any credential.
func clientKey(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || host == "" {
		return r.RemoteAddr
	}
	return host
}

// writePlaceholderError is the default typed error responder, used only when no
// writer is injected. It writes a minimal Anthropic-shaped body (type=error,
// error.type, error.message) at the given status. The server injects the shared
// error-envelope writer through MiddlewareOptions.WriteError so 401 and 429 emit
// spec-valid Anthropic error objects. Do not build new error bodies on top of
// this; route them through the envelope seam instead.
func writePlaceholderError(w http.ResponseWriter, status int, errType, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type": "error",
		"error": map[string]string{
			"type":    errType,
			"message": message,
		},
	})
}
