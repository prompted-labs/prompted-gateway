// Package observability owns structured logging (slog), per-request correlation
// IDs threaded through the request path, timing / first-byte observability, and
// redaction-by-default so no credential material reaches any log level. It is the
// single place logging policy is defined.
//
// Redaction: RedactingHandler wraps whatever slog.Handler a
// caller supplies (server.New applies this centrally, so every logger the
// gateway constructs is wrapped) and scrubs credential-shaped attributes and
// message text before they reach the underlying sink — both by attribute-key
// convention (authorization/token/secret/apikey/... substrings) and by
// value shape (Bearer-prefixed tokens, JWT-shaped eyJ... strings, Anthropic
// OAuth sk-ant-oat... tokens, and JSON access_token/refresh_token fields). This
// is defense-in-depth layered on top of each credential holder's own
// String()/GoString() redaction, not a replacement for it.
//
// Correlation IDs: WithCorrelationID/CorrelationID thread a per-request id
// through context.Context (server/middleware.go's withCommon sets it from the
// request id); RedactingHandler.Handle stamps it onto every log record
// automatically so no call site needs to attach it by hand.
//
// Timing: ResponseRecorder wraps an http.ResponseWriter to capture the response
// status, the time of the first byte written and the time of the first
// substantive event, on the monotonic clock; it exposes the writer underneath
// through Unwrap. UpstreamTimer takes the upstream timings (time to first body
// byte, duration) around one attempt.
//
// Records: every record carries `event`,
// which is also the slog message, and `log_schema`; the `request_id` is stamped
// by the redacting handler from the context and is never passed as an attribute.
// Accumulator collects the fields of one request, or of one batch item, from the
// layers that learn them and emits the `request` record exactly once; the
// `upstream_call` and `batch_item` records and the capped unknown-name WARN
// (UnknownNames) live beside it. schema.go holds the closed enums (error_class,
// stream_outcome, call_kind, result_type) and the event names; sanitize.go holds
// the one sanitizer for upstream-chosen ids and the bounds on logged client text.
package observability
