package envelope

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/prompted-labs/prompted-gateway/internal/stream"
)

// ErrorType enumerates the Anthropic error object's `error.type` values that
// every gateway error path maps onto. Every error the gateway sends is one of
// these inside the Anthropic envelope; none is ever a framework or Go default
// JSON shape. In particular, a request-validation failure must not bypass the
// envelope.
//
// The taxonomy may expand over time per Anthropic's versioning policy; clients
// must not treat an unrecognized value as a fatal parse failure, so callers
// on the read side should tolerate additions.
type ErrorType string

// The Anthropic error taxonomy this gateway emits, each paired with its HTTP
// status via HTTPStatus. Values are the exact wire strings.
const (
	ErrorInvalidRequest  ErrorType = "invalid_request_error" // 400
	ErrorAuthentication  ErrorType = "authentication_error"  // 401
	ErrorPermission      ErrorType = "permission_error"      // 403
	ErrorNotFound        ErrorType = "not_found_error"       // 404
	ErrorRequestTooLarge ErrorType = "request_too_large"     // 413
	ErrorRateLimit       ErrorType = "rate_limit_error"      // 429
	ErrorAPI             ErrorType = "api_error"             // 500
	ErrorOverloaded      ErrorType = "overloaded_error"      // 529
)

// HTTPStatus returns the HTTP status code Anthropic pairs with this error type.
// An unrecognized type conservatively maps to 500 so an internal
// mis-classification never leaks a success status.
func (t ErrorType) HTTPStatus() int {
	switch t {
	case ErrorInvalidRequest:
		return http.StatusBadRequest // 400
	case ErrorAuthentication:
		return http.StatusUnauthorized // 401
	case ErrorPermission:
		return http.StatusForbidden // 403
	case ErrorNotFound:
		return http.StatusNotFound // 404
	case ErrorRequestTooLarge:
		return http.StatusRequestEntityTooLarge // 413
	case ErrorRateLimit:
		return http.StatusTooManyRequests // 429
	case ErrorOverloaded:
		return 529 // no net/http constant; Anthropic's documented overloaded status
	case ErrorAPI:
		return http.StatusInternalServerError // 500
	default:
		return http.StatusInternalServerError // 500
	}
}

// valid reports whether t is one of the taxonomy values this gateway emits. It
// gates whether an upstream-supplied type string can be trusted as-is or must be
// normalized to api_error.
func (t ErrorType) valid() bool {
	switch t {
	case ErrorInvalidRequest, ErrorAuthentication, ErrorPermission,
		ErrorNotFound, ErrorRequestTooLarge, ErrorRateLimit,
		ErrorAPI, ErrorOverloaded:
		return true
	default:
		return false
	}
}

// ErrorObject is the Anthropic-shaped error body. Every gateway error path
// constructs one through this package (see NewError / WriteError / the streaming
// seam StreamErrorEnvelope) so the wire shape is uniform across routes and the
// stream. RequestID carries the optional per-request correlation id;
// it is omitted when empty.
type ErrorObject struct {
	Type      string `json:"type"` // always "error"
	Error     Detail `json:"error"`
	RequestID string `json:"request_id,omitempty"`
}

// Detail is the nested error detail carrying the typed error and its message.
// Message is preserved verbatim from the underlying cause — never re-worded or
// re-wrapped — because Claude Code's automatic retry logic matches on the exact
// upstream wording; re-wording silently converts a recoverable
// rejection into a hard session break.
type Detail struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// APIError is the envelope's own typed error. Any gateway layer that has already
// classified a failure into the Anthropic taxonomy wraps it as an *APIError so
// the shared constructors — HTTP (WriteError) and streaming (StreamErrorEnvelope)
// — render it identically. Message is preserved verbatim.
type APIError struct {
	ErrType ErrorType
	Message string
}

// Error implements the error interface. It returns the verbatim message (not a
// "type: message" composite) so that any caller reading err.Error() sees exactly
// the wording that will reach the client.
func (e *APIError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// NewAPIError builds a classified *APIError carrying a taxonomy type and a
// verbatim message.
func NewAPIError(t ErrorType, message string) *APIError {
	return &APIError{ErrType: t, Message: message}
}

// NewError builds the Anthropic error object for a taxonomy type and a verbatim
// message. It is the single object-construction funnel; WriteError and
// StreamErrorEnvelope both route through it so HTTP and streaming errors share
// one shape.
func NewError(t ErrorType, message string) ErrorObject {
	return ErrorObject{
		Type:  "error",
		Error: Detail{Type: string(t), Message: message},
	}
}

// WriteError is the shared HTTP error funnel: every non-streaming error path
// calls it so the response body is always a spec-valid Anthropic error object at
// the taxonomy's correct status. It sets the JSON content type, writes the status
// from t.HTTPStatus(), and marshals the envelope. The message is preserved
// verbatim.
func WriteError(w http.ResponseWriter, t ErrorType, message string) {
	writeError(w, NewError(t, message), t.HTTPStatus())
}

// WriteValidationError writes a request-body validation failure as an Anthropic
// error. A naive framework would answer such a failure with an HTTP 422 and a
// non-Anthropic JSON body; here it is normalized to a spec-valid Anthropic
// invalid_request_error at HTTP 400, with the underlying validation message
// preserved verbatim. Validation paths MUST call this instead of returning a
// framework or Go default 422 shape.
func WriteValidationError(w http.ResponseWriter, message string) {
	WriteError(w, ErrorInvalidRequest, message)
}

// WriteErrorErr classifies an arbitrary Go error via Classify and writes the
// resulting Anthropic error object at the classified type's status. Use it when a
// handler holds an opaque error and wants the shared, correctly-typed envelope.
func WriteErrorErr(w http.ResponseWriter, cause error) {
	t, msg := Classify(cause)
	WriteError(w, t, msg)
}

// writeError marshals obj and writes it with the given status. On the (practically
// impossible) marshal failure it falls back to a static, spec-shaped api_error so
// the client never receives a non-envelope body.
//
// If obj carries no explicit RequestID, it is backfilled from the
// Request-Id response header that the outermost middleware (server.withCommon)
// already set on this same ResponseWriter before the handler chain ran, so every
// error body echoes the correlation id its header advertises. http.Header.Get is
// canonicalizing/case-insensitive, so the stored header case is immaterial. When
// no such header is present the id stays empty and is omitted (omitempty),
// preserving today's shape exactly.
func writeError(w http.ResponseWriter, obj ErrorObject, status int) {
	if obj.RequestID == "" {
		obj.RequestID = w.Header().Get("Request-Id")
	}
	body, err := json.Marshal(obj)
	if err != nil {
		body = []byte(`{"type":"error","error":{"type":"api_error","message":"error serialization failed"}}`)
		status = http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// Classify maps an arbitrary cause onto a taxonomy type and a verbatim message.
// It preserves message wording exactly:
//   - an *APIError contributes its own taxonomy type and message;
//   - a stream.UpstreamError contributes its verbatim Message, with its upstream
//     type header trusted only if it is already a valid Anthropic taxonomy value
//     (otherwise api_error — the upstream-type→taxonomy semantic mapping is the
//     upstream bridge's job, not this envelope's);
//   - any other error contributes api_error with its Error() string verbatim.
func Classify(cause error) (ErrorType, string) {
	if cause == nil {
		return ErrorAPI, ""
	}
	var apiErr *APIError
	if errors.As(cause, &apiErr) && apiErr != nil {
		t := apiErr.ErrType
		if !t.valid() {
			t = ErrorAPI
		}
		return t, apiErr.Message
	}
	var upstream *stream.UpstreamError
	if errors.As(cause, &upstream) && upstream != nil {
		t := ErrorType(upstream.Type)
		if !t.valid() {
			t = ErrorAPI
		}
		return t, upstream.Message
	}
	return ErrorAPI, cause.Error()
}

// StreamErrorEnvelope renders the `data:` JSON body of an Anthropic `event: error`
// SSE event from a stream-terminating error. Its signature matches the streaming
// core's ErrorEnvelopeFunc seam, so composition wires it in with
// stream.WithRelayErrorEnvelope(envelope.StreamErrorEnvelope): every terminal stream
// error is then rendered by this same shared envelope, byte-identical to the HTTP
// error body for the same cause. The message is preserved verbatim.
//
// It never returns nil: on the impossible marshal failure it emits a static,
// spec-shaped api_error so the termination state machine never closes silently.
func StreamErrorEnvelope(cause error) []byte {
	t, msg := Classify(cause)
	body, err := json.Marshal(NewError(t, msg))
	if err != nil {
		return []byte(`{"type":"error","error":{"type":"api_error","message":"stream error"}}`)
	}
	return body
}
