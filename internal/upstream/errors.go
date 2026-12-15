package upstream

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"

	"github.com/prompted-labs/prompted-gateway/internal/envelope"
)

// ErrorClass is the closed error_class enum of the request and upstream_call
// records. Every error the seam produces carries exactly
// one. The observability package owns the logged enum; these are the producers'
// constants, spelled identically.
type ErrorClass string

// The closed error_class values.
const (
	ClassNone               ErrorClass = "none"
	ClassClientInvalid      ErrorClass = "client_invalid"
	ClassClientTooLarge     ErrorClass = "client_too_large"
	ClassClientAuth         ErrorClass = "client_auth"
	ClassRouteForbidden     ErrorClass = "route_forbidden"
	ClassModelUnknown       ErrorClass = "model_unknown"
	ClassModelNameInvalid   ErrorClass = "model_name_invalid"
	ClassGatewayRateLimited ErrorClass = "gateway_rate_limited"
	ClassCapabilityRefused  ErrorClass = "capability_refused"
	ClassPromptTooLong      ErrorClass = "prompt_too_long"
	ClassReasoningRejected  ErrorClass = "reasoning_rejected"
	ClassStoreExpired       ErrorClass = "store_expired"
	ClassStoreInvalid       ErrorClass = "store_invalid"
	ClassUpstreamForbidden  ErrorClass = "upstream_forbidden"
	ClassUpstreamUsageLimit ErrorClass = "upstream_usage_limit"
	ClassUpstreamRateLimit  ErrorClass = "upstream_rate_limited"
	ClassUpstream4xx        ErrorClass = "upstream_4xx"
	ClassUpstream5xx        ErrorClass = "upstream_5xx"
	ClassUpstreamUnreach    ErrorClass = "upstream_unreachable"
	ClassUpstreamTimeout    ErrorClass = "upstream_timeout"
	ClassUpstreamTruncated  ErrorClass = "upstream_truncated"
	ClassCapExceeded        ErrorClass = "cap_exceeded"
	ClassUpstreamProtocol   ErrorClass = "upstream_protocol"
	ClassClientDisconnect   ErrorClass = "client_disconnect"
	ClassBatchCanceled      ErrorClass = "batch_canceled"
	ClassShutdown           ErrorClass = "shutdown"
	ClassInternal           ErrorClass = "internal"
)

// Error is the one typed error of the seam. Its client-visible Msg comes only
// from the closed table (messages.go); constructors are the only way to build
// one, so no upstream text, request value or Go error string can reach a client
// through it.
type Error struct {
	// Type is the Anthropic taxonomy type.
	Type envelope.ErrorType
	// Status is the HTTP status to use when the error occurs before commit. It
	// may differ from Type.HTTPStatus() (api_error is 502 or 504 here).
	Status int
	Class  ErrorClass
	// Msg is the closed-table message with its fixed arguments interpolated.
	Msg string
	// Code is the charset-limited structured upstream code, or "".
	Code string
	// NoRetry sets x-should-retry: false.
	NoRetry bool
	// RetryAfterSeconds sets retry-after when greater than zero.
	RetryAfterSeconds int
	// NotSent marks a refusal raised before any request was handed to the
	// transport round trip (attempt accounting, attempts.go).
	NotSent bool
	id      MessageID
}

// Error implements error. It returns the closed-table message only.
func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	return e.Msg
}

// ErrorClass implements stream.TypedError.
func (e *Error) ErrorClass() string { return string(e.Class) }

// UpstreamErrorCode implements stream.TypedError.
func (e *Error) UpstreamErrorCode() string { return e.Code }

// MessageID reports which closed-table row produced e.
func (e *Error) MessageID() MessageID { return e.id }

// Unwrap exposes the shared-envelope form so envelope.Classify and therefore
// envelope.StreamErrorEnvelope render this error with its taxonomy type and
// verbatim message.
func (e *Error) Unwrap() error {
	return envelope.NewAPIError(e.Type, e.Msg)
}

// WithCode records the structured upstream error code when it passes the
// charset rule; otherwise the code stays "". Upstream message text is never
// accepted here.
func (e *Error) WithCode(code string) *Error {
	e.Code = SafeCode(code)
	return e
}

// WithRetryAfter sets an integer retry-after in seconds.
func (e *Error) WithRetryAfter(seconds int) *Error {
	if seconds > 0 {
		e.RetryAfterSeconds = seconds
	}
	return e
}

// AsError returns the *Error inside err, if any.
func AsError(err error) (*Error, bool) {
	var ue *Error
	if errors.As(err, &ue) && ue != nil {
		return ue, true
	}
	return nil, false
}

var safeCodeRe = regexp.MustCompile(`^[a-z0-9_.-]{1,64}$`)

// SafeCode returns code when it matches ^[a-z0-9_.-]{1,64}$ (the charset rule), else "".
func SafeCode(code string) string {
	if safeCodeRe.MatchString(code) {
		return code
	}
	return ""
}

// WriteHTTP writes e as the shared-envelope HTTP error (no SSE body): status,
// content type, the retry headers, and the body. It is the
// pre-commit failure path. The Request-Id response header, when already
// set by the outermost middleware, is echoed in the body like envelope.WriteError.
func WriteHTTP(w http.ResponseWriter, e *Error) {
	obj := envelope.NewError(e.Type, e.Msg)
	obj.RequestID = w.Header().Get("Request-Id")
	body, err := json.Marshal(obj)
	status := e.Status
	if status == 0 {
		status = e.Type.HTTPStatus()
	}
	if err != nil {
		body = []byte(`{"type":"error","error":{"type":"api_error","message":"error serialization failed"}}`)
		status = http.StatusInternalServerError
	}
	h := w.Header()
	h.Set("Content-Type", "application/json")
	if e.NoRetry {
		h.Set("x-should-retry", "false")
	}
	if e.RetryAfterSeconds > 0 {
		h.Set("retry-after", strconv.Itoa(e.RetryAfterSeconds))
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
