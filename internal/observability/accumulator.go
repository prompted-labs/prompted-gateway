package observability

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Accumulator collects the fields of one front-door request, or of one batch item,
// as inner layers learn them (auth, resolve, adapter, synthesizer). The owner
// emits it exactly once, from a deferred function, after the handler returns.
// It is safe for concurrent use. Every method is a no-op on a nil
// receiver, so a layer that runs without an accumulator (a unit test, a startup
// path) needs no check.
//
// The `request_id` is deliberately not a field: the redacting handler stamps it
// from the context, and a second copy would be a duplicate key.
type Accumulator struct {
	mu    sync.Mutex
	start time.Time
	f     fields
}

type fields struct {
	method, path string
	status       int
	stream       bool

	requestedModel                                   string
	routeUpstream, routeModel, routeVia, routeEgress string
	upstreamProtocol                                 string

	authMode, authRejectReason string
	peerLoopback               bool
	forbidReason               string

	errorType     string
	errorClass    ErrorClass
	streamOutcome StreamOutcome

	upstreamAttempts   int
	upstreamStatus     int
	upstreamTTFBMs     int64
	upstreamDurationMs int64

	inputTokens, outputTokens, cacheReadTokens, reasoningTokens int
	usageSource                                                 string

	thinkingBlocks, sealedBlocks, sealsDropped, toolCalls int

	upstreamResponseID, upstreamReasoningContext string
	batchID                                      string
	truncationSuspected                          bool
	unknownNamesUntracked                        int
}

// NewAccumulator starts an accumulator whose clock begins at start. Every integer
// that may be unreported begins at NotReported (-1); `error_class` begins `none`.
func NewAccumulator(start time.Time) *Accumulator {
	return &Accumulator{start: start, f: fields{
		status:                NotReported,
		errorClass:            ClassNone,
		upstreamStatus:        NotReported,
		upstreamTTFBMs:        NotReported,
		upstreamDurationMs:    NotReported,
		inputTokens:           NotReported,
		outputTokens:          NotReported,
		cacheReadTokens:       NotReported,
		reasoningTokens:       NotReported,
		unknownNamesUntracked: NotReported,
	}}
}

// Start returns the time the accumulator's clock began.
func (a *Accumulator) Start() time.Time {
	if a == nil {
		return time.Time{}
	}
	return a.start
}

// SetRequest records the method and path (bounded to printable ASCII) and whether
// the peer address was a loopback address.
func (a *Accumulator) SetRequest(method, path string, peerLoopback bool) {
	a.with(func(f *fields) {
		f.method = printable(method, maxMethodBytes)
		f.path = printable(path, maxPathBytes)
		f.peerLoopback = peerLoopback
	})
}

// SetStream records that the response is delivered as a stream.
func (a *Accumulator) SetStream(v bool) { a.with(func(f *fields) { f.stream = v }) }

// SetRequestedModel records the client-chosen model name, bounded for logging.
func (a *Accumulator) SetRequestedModel(s string) {
	a.with(func(f *fields) { f.requestedModel = SanitizeRequestedModel(s) })
}

// SetRoute records the resolved route. Empty values mean not resolved.
func (a *Accumulator) SetRoute(upstream, model, via, egress string) {
	a.with(func(f *fields) {
		f.routeUpstream, f.routeModel, f.routeVia, f.routeEgress = upstream, model, via, egress
	})
}

// SetUpstreamProtocol records the protocol of the chosen upstream.
func (a *Accumulator) SetUpstreamProtocol(p string) {
	a.with(func(f *fields) { f.upstreamProtocol = p })
}

// SetAuth records the `auth_mode` and `auth_reject_reason` enums.
func (a *Accumulator) SetAuth(mode, rejectReason string) {
	a.with(func(f *fields) { f.authMode, f.authRejectReason = mode, rejectReason })
}

// SetForbidReason records the ChatGPT route authorization refusal enum.
func (a *Accumulator) SetForbidReason(r string) { a.with(func(f *fields) { f.forbidReason = r }) }

// SetError records the Anthropic error type and the gateway's `error_class`. An
// empty class leaves the current class untouched.
func (a *Accumulator) SetError(errType string, class ErrorClass) {
	a.with(func(f *fields) {
		if errType != "" {
			f.errorType = errType
		}
		if class != "" {
			f.errorClass = class
		}
	})
}

// SetStreamOutcome records how the response ended.
func (a *Accumulator) SetStreamOutcome(o StreamOutcome) {
	a.with(func(f *fields) { f.streamOutcome = o })
}

// SetUsage records the four token counts (NotReported when the upstream did not
// give one) and the usage source (`upstream`, `estimate` or `mixed`).
func (a *Accumulator) SetUsage(input, output, cacheRead, reasoning int, source string) {
	a.with(func(f *fields) {
		f.inputTokens, f.outputTokens, f.cacheReadTokens, f.reasoningTokens = input, output, cacheRead, reasoning
		f.usageSource = source
	})
}

// SetReasoningEvidence records the reasoning counters.
func (a *Accumulator) SetReasoningEvidence(thinking, sealed, sealsDropped, toolCalls int) {
	a.with(func(f *fields) {
		f.thinkingBlocks, f.sealedBlocks, f.sealsDropped, f.toolCalls = thinking, sealed, sealsDropped, toolCalls
	})
}

// SetUpstreamResponseID records the upstream's own response id through the one
// upstream-id sanitizer.
func (a *Accumulator) SetUpstreamResponseID(raw string) {
	a.with(func(f *fields) { f.upstreamResponseID = SanitizeUpstreamID(raw, MaxUpstreamResponseIDBytes) })
}

// SetUpstreamReasoningContext records the upstream's reasoning-context id through
// the one upstream-id sanitizer.
func (a *Accumulator) SetUpstreamReasoningContext(raw string) {
	a.with(func(f *fields) {
		f.upstreamReasoningContext = SanitizeUpstreamID(raw, MaxUpstreamReasoningContextBytes)
	})
}

// SetBatchID records the created or addressed batch on a batch API request.
func (a *Accumulator) SetBatchID(id string) {
	a.with(func(f *fields) { f.batchID = printable(id, 64) })
}

// SetTruncationSuspected records the Ollama truncation detector's verdict.
func (a *Accumulator) SetTruncationSuspected(v bool) {
	a.with(func(f *fields) { f.truncationSuspected = v })
}

// SetUnknownNamesUntracked records the running count of unknown-name 404s whose
// WARN the cap suppressed.
func (a *Accumulator) SetUnknownNamesUntracked(n int) {
	a.with(func(f *fields) { f.unknownNamesUntracked = n })
}

// ErrorClass returns the current error class, for a caller that needs to read what
// an inner layer decided.
func (a *Accumulator) ErrorClass() ErrorClass {
	if a == nil {
		return ClassNone
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.f.errorClass
}

// UpstreamAttempts returns the number of inference attempts recorded so far.
func (a *Accumulator) UpstreamAttempts() int {
	if a == nil {
		return 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.f.upstreamAttempts
}

func (a *Accumulator) with(fn func(*fields)) {
	if a == nil {
		return
	}
	a.mu.Lock()
	fn(&a.f)
	a.mu.Unlock()
}

// noteUpstream folds one inference attempt into the request: the attempt counter,
// and the status, timings and response id of the final attempt so far.
func (a *Accumulator) noteUpstream(c UpstreamCall) int {
	if a == nil {
		return c.Attempt
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if c.Attempt <= 0 {
		c.Attempt = a.f.upstreamAttempts + 1
	}
	a.f.upstreamAttempts = c.Attempt
	a.f.upstreamStatus = c.Status
	a.f.upstreamTTFBMs = c.TTFBMs
	a.f.upstreamDurationMs = c.DurationMs
	if c.ResponseID != "" {
		a.f.upstreamResponseID = SanitizeUpstreamID(c.ResponseID, MaxUpstreamResponseIDBytes)
	}
	if a.f.upstreamProtocol == "" {
		a.f.upstreamProtocol = c.UpstreamProtocol
	}
	return c.Attempt
}

// statusClass maps an HTTP status the gateway answered to the Anthropic error type
// and `error_class` of its default cause. It is the inverse of envelope's status
// table; a layer whose cause differs sets the class itself.
func statusClass(status int) (string, ErrorClass) {
	switch {
	case status == http.StatusUnauthorized:
		return "authentication_error", ClassClientAuth
	case status == http.StatusForbidden:
		return "permission_error", ClassRouteForbidden
	case status == http.StatusNotFound:
		return "not_found_error", ClassClientInvalid
	case status == http.StatusRequestEntityTooLarge:
		return "request_too_large", ClassClientTooLarge
	case status == http.StatusTooManyRequests:
		return "rate_limit_error", ClassGatewayRateLimited
	case status == 529:
		return "overloaded_error", ClassUpstream5xx
	case status >= 500:
		return "api_error", ClassInternal
	default:
		return "invalid_request_error", ClassClientInvalid
	}
}

// EndRequest emits the request record exactly once. The front-door middleware
// calls it from a deferred function after the handler returns; panicked is true
// when the handler panicked, in which case the record carries `error_class=internal`
// and the middleware re-raises the panic afterwards.
func (a *Accumulator) EndRequest(ctx context.Context, logger *slog.Logger, rec *ResponseRecorder, panicked bool) {
	if a == nil || logger == nil {
		return
	}
	a.mu.Lock()
	f := a.f
	a.mu.Unlock()

	switch {
	case panicked && !rec.WroteHeader():
		f.status = http.StatusInternalServerError
	default:
		f.status = rec.Status()
	}
	if panicked {
		f.errorClass = ClassInternal
		if f.errorType == "" {
			f.errorType = "api_error"
		}
	}
	if f.status >= 400 && (f.errorClass == ClassNone || f.errorClass == "") {
		t, c := statusClass(f.status)
		f.errorClass = c
		if f.errorType == "" {
			f.errorType = t
		}
	}
	if f.status >= 400 && f.errorType == "" {
		f.errorType, _ = statusClass(f.status)
	}
	if f.streamOutcome == "" {
		switch {
		case panicked && rec.WroteHeader() && f.status < 400:
			f.streamOutcome = OutcomeUpstreamError
		case f.status >= 400:
			f.streamOutcome = OutcomeRefused
		default:
			f.streamOutcome = OutcomeComplete
		}
	}
	dur := time.Since(a.start).Milliseconds()
	level := slog.LevelInfo
	if f.errorClass == ClassInternal {
		level = slog.LevelError
	}
	attrs := []slog.Attr{
		slog.String("event", EventRequest),
		slog.Int("log_schema", LogSchema),
		slog.String("method", f.method),
		slog.String("path", f.path),
		slog.Int("status", f.status),
		slog.Bool("stream", f.stream),
		slog.String("requested_model", f.requestedModel),
		slog.String("route_upstream", f.routeUpstream),
		slog.String("route_model", f.routeModel),
		slog.String("route_via", f.routeVia),
		slog.String("route_egress", f.routeEgress),
		slog.String("upstream_protocol", f.upstreamProtocol),
		slog.String("auth_mode", f.authMode),
		slog.String("auth_reject_reason", f.authRejectReason),
		slog.Bool("peer_loopback", f.peerLoopback),
		slog.String("forbid_reason", f.forbidReason),
		slog.String("error_type", f.errorType),
		slog.String("error_class", string(f.errorClass)),
		slog.String("stream_outcome", string(f.streamOutcome)),
		slog.Int64("duration_ms", dur),
		slog.Int64("first_byte_ms", rec.FirstByteMs()),
		slog.Int64("first_substantive_ms", rec.FirstSubstantiveMs()),
		slog.Int("upstream_attempts", f.upstreamAttempts),
		slog.Int("upstream_status", f.upstreamStatus),
		slog.Int64("upstream_ttfb_ms", f.upstreamTTFBMs),
		slog.Int64("upstream_duration_ms", f.upstreamDurationMs),
	}
	attrs = append(attrs, f.usageAttrs()...)
	attrs = append(attrs,
		slog.Int("thinking_blocks", f.thinkingBlocks),
		slog.Int("sealed_blocks", f.sealedBlocks),
		slog.Int("seals_dropped", f.sealsDropped),
		slog.Int("tool_calls", f.toolCalls),
		slog.String("upstream_response_id", f.upstreamResponseID),
		slog.String("upstream_reasoning_context", f.upstreamReasoningContext),
		slog.String("batch_id", f.batchID),
		slog.Bool("ollama_truncation_suspected", f.truncationSuspected),
		slog.Int("unknown_names_untracked", f.unknownNamesUntracked),
	)
	logger.LogAttrs(ctx, level, EventRequest, attrs...)
}

// usageAttrs renders the four token fields as integers, so the redactor (which
// fully redacts string values under a key containing "token") leaves them alone,
// then `usage_source` and the derived `usage_reported_fields`.
func (f fields) usageAttrs() []slog.Attr {
	var reported []string
	for _, p := range []struct {
		name string
		v    int
	}{
		{"input_tokens", f.inputTokens},
		{"output_tokens", f.outputTokens},
		{"cache_read_input_tokens", f.cacheReadTokens},
		{"reasoning_tokens", f.reasoningTokens},
	} {
		if p.v != NotReported {
			reported = append(reported, p.name)
		}
	}
	return []slog.Attr{
		slog.Int("input_tokens", f.inputTokens),
		slog.Int("output_tokens", f.outputTokens),
		slog.Int("cache_read_input_tokens", f.cacheReadTokens),
		slog.Int("reasoning_tokens", f.reasoningTokens),
		slog.String("usage_source", f.usageSource),
		slog.String("usage_reported_fields", strings.Join(reported, ",")),
	}
}

// ItemEnd is how a batch item ended, as the item runner knows it.
type ItemEnd struct {
	BatchID    string
	Index      int
	ResultType string
	// ErrorType is the Anthropic error type of an errored item; empty otherwise.
	ErrorType string
	// Class overrides the accumulator's class when set (a canceled item, a panic).
	Class ErrorClass
	// Duration is the item's wall time.
	Duration time.Duration
}

// EmitBatchItem emits the `batch_item` record, exactly once per item. The
// accumulator is the item's private one; it never shares fields with the creating
// request. The `request_id` stamp comes from ctx.
func (a *Accumulator) EmitBatchItem(ctx context.Context, logger *slog.Logger, end ItemEnd) {
	if a == nil || logger == nil {
		return
	}
	a.mu.Lock()
	f := a.f
	a.mu.Unlock()

	if end.Class != "" {
		f.errorClass = end.Class
	}
	if end.ResultType == ResultSucceeded {
		f.errorClass = ClassNone
	}
	if end.ResultType != ResultSucceeded && (f.errorClass == ClassNone || f.errorClass == "") {
		f.errorClass = errorTypeClass(end.ErrorType)
	}
	if end.ErrorType != "" {
		f.errorType = end.ErrorType
	}
	level := slog.LevelInfo
	if f.errorClass == ClassInternal {
		level = slog.LevelError
	}
	attrs := []slog.Attr{
		slog.String("event", EventBatchItem),
		slog.Int("log_schema", LogSchema),
		slog.String("batch_id", printable(end.BatchID, 64)),
		slog.Int("batch_item_index", end.Index),
		slog.String("requested_model", f.requestedModel),
		slog.String("route_upstream", f.routeUpstream),
		slog.String("route_model", f.routeModel),
		slog.String("route_via", f.routeVia),
		slog.String("route_egress", f.routeEgress),
		slog.String("upstream_protocol", f.upstreamProtocol),
		slog.String("result_type", end.ResultType),
		slog.String("error_type", f.errorType),
		slog.String("error_class", string(f.errorClass)),
		slog.String("forbid_reason", f.forbidReason),
		slog.Int("upstream_attempts", f.upstreamAttempts),
		slog.Int("upstream_status", f.upstreamStatus),
		slog.Int64("upstream_ttfb_ms", f.upstreamTTFBMs),
		slog.Int64("upstream_duration_ms", f.upstreamDurationMs),
		slog.Int64("duration_ms", end.Duration.Milliseconds()),
	}
	attrs = append(attrs, f.usageAttrs()...)
	attrs = append(attrs,
		slog.Int("thinking_blocks", f.thinkingBlocks),
		slog.Int("sealed_blocks", f.sealedBlocks),
		slog.Int("seals_dropped", f.sealsDropped),
		slog.Int("tool_calls", f.toolCalls),
		slog.Bool("ollama_truncation_suspected", f.truncationSuspected),
	)
	logger.LogAttrs(ctx, level, EventBatchItem, attrs...)
}

// errorTypeClass is the fallback class for an errored batch item whose pipeline
// did not name one: the default cause of the Anthropic error type.
func errorTypeClass(errType string) ErrorClass {
	switch errType {
	case "authentication_error":
		return ClassClientAuth
	case "permission_error":
		return ClassRouteForbidden
	case "request_too_large":
		return ClassClientTooLarge
	case "rate_limit_error":
		return ClassGatewayRateLimited
	case "overloaded_error":
		return ClassUpstream5xx
	case "invalid_request_error", "not_found_error":
		return ClassClientInvalid
	default:
		return ClassInternal
	}
}

// EmitPanicRecovered writes the `panic_recovered` ERROR record for a recovered
// batch item goroutine. It carries the Go type name of the panic value and
// never the value itself, which could hold request content.
func EmitPanicRecovered(ctx context.Context, logger *slog.Logger, v any) {
	if logger == nil {
		return
	}
	logger.LogAttrs(ctx, slog.LevelError, EventPanicRecovered,
		slog.String("event", EventPanicRecovered),
		slog.Int("log_schema", LogSchema),
		slog.String("error_type", printable(fmt.Sprintf("%T", v), 128)),
	)
}
