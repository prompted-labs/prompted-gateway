package observability

// This file is the single home of the gateway's log vocabulary. Every record carries `event`, which also
// is the slog message, and `log_schema`.

// LogSchema is the `log_schema` value carried by every gateway record. Nothing has
// shipped under an earlier schema.
const LogSchema = 1

// Event names. No other `event` value may be added without a matching change to the log schema.
const (
	EventRequest             = "request"
	EventUpstreamCall        = "upstream_call"
	EventBatchItem           = "batch_item"
	EventStartupInventory    = "startup_inventory"
	EventStartupRefused      = "startup_refused"
	EventShutdownStarted     = "shutdown_started"
	EventShutdownFailed      = "shutdown_failed"
	EventPanicRecovered      = "panic_recovered"
	EventWarnExposure        = "warn_exposure"
	EventInfoMode2Off        = "info_mode2_off"
	EventWarnEgress          = "warn_egress"
	EventWarnUnknownName     = "warn_unknown_name"
	EventWarnUnknownNameCap  = "warn_unknown_name_cap"
	EventWarnTruncation      = "warn_truncation_suspected"
	EventWarnAccountChanged  = "warn_account_changed"
	EventWarnOllamaUnreached = "warn_ollama_unreachable"
	EventWarnUnknownEffort   = "warn_unknown_effort"
)

// ErrorClass is the closed `error_class` enum. Every
// upstream error maps to exactly one class.
type ErrorClass string

// The 27 error classes.
const (
	ClassNone                ErrorClass = "none"
	ClassClientInvalid       ErrorClass = "client_invalid"
	ClassClientTooLarge      ErrorClass = "client_too_large"
	ClassClientAuth          ErrorClass = "client_auth"
	ClassRouteForbidden      ErrorClass = "route_forbidden"
	ClassModelUnknown        ErrorClass = "model_unknown"
	ClassModelNameInvalid    ErrorClass = "model_name_invalid"
	ClassGatewayRateLimited  ErrorClass = "gateway_rate_limited"
	ClassCapabilityRefused   ErrorClass = "capability_refused"
	ClassPromptTooLong       ErrorClass = "prompt_too_long"
	ClassReasoningRejected   ErrorClass = "reasoning_rejected"
	ClassStoreExpired        ErrorClass = "store_expired"
	ClassStoreInvalid        ErrorClass = "store_invalid"
	ClassUpstreamForbidden   ErrorClass = "upstream_forbidden"
	ClassUpstreamUsageLimit  ErrorClass = "upstream_usage_limit"
	ClassUpstreamRateLimited ErrorClass = "upstream_rate_limited"
	ClassUpstream4xx         ErrorClass = "upstream_4xx"
	ClassUpstream5xx         ErrorClass = "upstream_5xx"
	ClassUpstreamUnreachable ErrorClass = "upstream_unreachable"
	ClassUpstreamTimeout     ErrorClass = "upstream_timeout"
	ClassUpstreamTruncated   ErrorClass = "upstream_truncated"
	ClassUpstreamProtocol    ErrorClass = "upstream_protocol"
	ClassCapExceeded         ErrorClass = "cap_exceeded"
	ClassClientDisconnect    ErrorClass = "client_disconnect"
	ClassBatchCanceled       ErrorClass = "batch_canceled"
	ClassShutdown            ErrorClass = "shutdown"
	ClassInternal            ErrorClass = "internal"
)

// ErrorClasses returns the closed enum in declaration order.
func ErrorClasses() []ErrorClass {
	return []ErrorClass{
		ClassNone, ClassClientInvalid, ClassClientTooLarge, ClassClientAuth,
		ClassRouteForbidden, ClassModelUnknown, ClassModelNameInvalid,
		ClassGatewayRateLimited, ClassCapabilityRefused, ClassPromptTooLong,
		ClassReasoningRejected, ClassStoreExpired, ClassStoreInvalid,
		ClassUpstreamForbidden, ClassUpstreamUsageLimit, ClassUpstreamRateLimited,
		ClassUpstream4xx, ClassUpstream5xx, ClassUpstreamUnreachable,
		ClassUpstreamTimeout, ClassUpstreamTruncated, ClassUpstreamProtocol,
		ClassCapExceeded, ClassClientDisconnect, ClassBatchCanceled,
		ClassShutdown, ClassInternal,
	}
}

// StreamOutcome is the closed `stream_outcome` enum. It applies to streamed and
// non-streamed responses alike; the `stream` field says which.
type StreamOutcome string

// The seven stream outcomes.
const (
	OutcomeComplete         StreamOutcome = "complete"
	OutcomeRefused          StreamOutcome = "refused"
	OutcomeUpstreamError    StreamOutcome = "upstream_error"
	OutcomeClientDisconnect StreamOutcome = "client_disconnect"
	OutcomeTimeout          StreamOutcome = "timeout"
	OutcomeCapExceeded      StreamOutcome = "cap_exceeded"
	OutcomeShutdown         StreamOutcome = "shutdown"
)

// StreamOutcomes returns the closed enum in declaration order.
func StreamOutcomes() []StreamOutcome {
	return []StreamOutcome{
		OutcomeComplete, OutcomeRefused, OutcomeUpstreamError,
		OutcomeClientDisconnect, OutcomeTimeout, OutcomeCapExceeded, OutcomeShutdown,
	}
}

// CallKind is the `call_kind` of an upstream_call record.
type CallKind string

// The three call kinds. Only inference calls count toward `upstream_attempts`.
const (
	CallInference CallKind = "inference"
	CallTags      CallKind = "tags"
	CallPS        CallKind = "ps"
)

// The `result_type` values a batch_item record may carry. `expired` is
// reserved and has no producer: no batch_item record may carry it.
const (
	ResultSucceeded = "succeeded"
	ResultErrored   = "errored"
	ResultCanceled  = "canceled"
)

// The `upstream_protocol` values. Empty means no upstream was
// chosen.
const (
	ProtocolAnthropicMessages = "anthropic_messages"
	ProtocolResponses         = "responses"
)

// The `usage_source` values.
const (
	UsageUpstream = "upstream"
	UsageEstimate = "estimate"
	UsageMixed    = "mixed"
)

// NotReported is the value of every integer field that has no value to report: a
// token count the upstream did not give, an upstream status when there was no
// attempt, a timing that was never taken.
const NotReported = -1
