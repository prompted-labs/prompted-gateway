package observability_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/observability"
	"github.com/prompted-labs/prompted-gateway/internal/observability/obstest"
)

// newLogger returns a logger writing the real stack (text handler behind the
// redactor) into buf, so a test sees exactly what an operator would.
func newLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(observability.NewRedactingHandler(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
}

func reqCtx(id string) context.Context {
	return observability.WithCorrelationID(context.Background(), id)
}

func endRequest(acc *observability.Accumulator, ctx context.Context, logger *slog.Logger, write func(*observability.ResponseRecorder), panicked bool) {
	rec := observability.NewResponseRecorder(httptest.NewRecorder(), acc.Start())
	if write != nil {
		write(rec)
	}
	acc.EndRequest(ctx, logger, rec, panicked)
}

func TestEnumsAreClosedAndCounted(t *testing.T) {
	if got := len(observability.ErrorClasses()); got != 27 {
		t.Errorf("error_class enum has %d values, want 27", got)
	}
	if got := len(observability.StreamOutcomes()); got != 7 {
		t.Errorf("stream_outcome enum has %d values, want 7", got)
	}
	seen := map[observability.ErrorClass]bool{}
	for _, c := range observability.ErrorClasses() {
		if seen[c] || c == "" {
			t.Errorf("error class %q is duplicated or empty", c)
		}
		seen[c] = true
	}
}

// TestRequestRecordDefaultsAndKeySet checks the request half of the key set and the
// shape for a request that learned nothing: every key is present, every
// unreported integer is -1, and the class is none.
func TestRequestRecordDefaultsAndKeySet(t *testing.T) {
	var buf bytes.Buffer
	acc := observability.NewAccumulator(time.Now())
	ctx := observability.WithAccumulator(reqCtx("req_golden"), acc)
	acc.SetRequest("GET", "/healthz", true)
	endRequest(acc, ctx, newLogger(&buf), func(r *observability.ResponseRecorder) { _, _ = r.Write([]byte("ok")) }, false)

	recs := obstest.Events(buf.String(), "request")
	if len(recs) != 1 {
		t.Fatalf("got %d request records, want 1", len(recs))
	}
	r := recs[0]
	obstest.AssertKeys(t, r, obstest.RequestKeys, true)
	for k, want := range map[string]string{
		"method": "GET", "path": "/healthz", "status": "200", "error_class": "none", "stream_outcome": "complete",
		"upstream_attempts": "0", "upstream_status": "-1", "upstream_ttfb_ms": "-1", "upstream_duration_ms": "-1",
		"input_tokens": "-1", "output_tokens": "-1", "cache_read_input_tokens": "-1", "reasoning_tokens": "-1",
		"usage_reported_fields": "", "unknown_names_untracked": "-1", "peer_loopback": "true", "error_type": "",
		"auth_mode": "", "stream": "false", "batch_id": "", "ollama_truncation_suspected": "false",
	} {
		if got := r.Val(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if r.Val(obstest.StampKey()) != "req_golden" {
		t.Errorf("record lacks the stamped request id: %v", r.Pairs)
	}
}

// TestStatusDerivesErrorTypeAndClass: a response with an error status and no layer
// that named a cause still gets the default class of that status, never `none`.
func TestStatusDerivesErrorTypeAndClass(t *testing.T) {
	for status, want := range map[int][2]string{
		400: {"invalid_request_error", "client_invalid"},
		401: {"authentication_error", "client_auth"},
		403: {"permission_error", "route_forbidden"},
		404: {"not_found_error", "client_invalid"},
		413: {"request_too_large", "client_too_large"},
		429: {"rate_limit_error", "gateway_rate_limited"},
		500: {"api_error", "internal"},
		529: {"overloaded_error", "upstream_5xx"},
	} {
		var buf bytes.Buffer
		acc := observability.NewAccumulator(time.Now())
		endRequest(acc, reqCtx("req_s"), newLogger(&buf), func(r *observability.ResponseRecorder) {
			r.WriteHeader(status)
		}, false)
		r := obstest.Events(buf.String(), "request")[0]
		if r.Val("status") != strconv.Itoa(status) || r.Val("error_type") != want[0] || r.Val("error_class") != want[1] {
			t.Errorf("status %d: got type=%q class=%q, want %q %q", status, r.Val("error_type"), r.Val("error_class"), want[0], want[1])
		}
		if r.Val("stream_outcome") != "refused" {
			t.Errorf("status %d: stream_outcome = %q, want refused", status, r.Val("stream_outcome"))
		}
	}
}

// TestExplicitClassWinsOverStatus: a layer that named the cause keeps it, and an
// in-stream error keeps status 200.
func TestExplicitClassWinsOverStatus(t *testing.T) {
	var buf bytes.Buffer
	acc := observability.NewAccumulator(time.Now())
	acc.SetError("not_found_error", observability.ClassModelUnknown)
	endRequest(acc, reqCtx("req_c"), newLogger(&buf), func(r *observability.ResponseRecorder) { r.WriteHeader(404) }, false)
	if got := obstest.Events(buf.String(), "request")[0].Val("error_class"); got != "model_unknown" {
		t.Errorf("error_class = %q, want model_unknown", got)
	}

	buf.Reset()
	acc = observability.NewAccumulator(time.Now())
	acc.SetStream(true)
	acc.SetStreamOutcome(observability.OutcomeUpstreamError)
	acc.SetError("", observability.ClassUpstreamUnreachable)
	endRequest(acc, reqCtx("req_c"), newLogger(&buf), func(r *observability.ResponseRecorder) { _, _ = r.Write([]byte("x")) }, false)
	r := obstest.Events(buf.String(), "request")[0]
	if r.Val("status") != "200" || r.Val("error_class") != "upstream_unreachable" || r.Val("stream_outcome") != "upstream_error" {
		t.Errorf("in-stream error: status=%s class=%s outcome=%s", r.Val("status"), r.Val("error_class"), r.Val("stream_outcome"))
	}
}

// TestPanicRecordedOnce checks the record half of panic handling: before any header the status is
// 500, after a partial stream the written status is kept, both are internal and
// ERROR level, and each emits exactly one record.
func TestPanicRecordedOnce(t *testing.T) {
	var buf bytes.Buffer
	acc := observability.NewAccumulator(time.Now())
	endRequest(acc, reqCtx("req_p1"), newLogger(&buf), nil, true)
	recs := obstest.Events(buf.String(), "request")
	if len(recs) != 1 {
		t.Fatalf("got %d records, want 1", len(recs))
	}
	r := recs[0]
	if r.Val("status") != "500" || r.Val("error_class") != "internal" || r.Val("level") != "ERROR" {
		t.Errorf("panic before header: status=%s class=%s level=%s", r.Val("status"), r.Val("error_class"), r.Val("level"))
	}

	buf.Reset()
	acc = observability.NewAccumulator(time.Now())
	acc.SetStream(true)
	endRequest(acc, reqCtx("req_p2"), newLogger(&buf), func(rec *observability.ResponseRecorder) {
		rec.WriteHeader(200)
		_, _ = rec.Write([]byte("event: message_start\n\n"))
	}, true)
	r = obstest.Events(buf.String(), "request")[0]
	if r.Val("status") != "200" || r.Val("error_class") != "internal" || r.Val("stream_outcome") != "upstream_error" {
		t.Errorf("panic after partial stream: status=%s class=%s outcome=%s", r.Val("status"), r.Val("error_class"), r.Val("stream_outcome"))
	}
}

// TestTokenFieldsSurviveRedaction checks that integers pass the redactor (which
// fully redacts string values under a key containing "token"), -1 marks unreported,
// and usage_reported_fields names exactly the reported ones.
func TestTokenFieldsSurviveRedaction(t *testing.T) {
	var buf bytes.Buffer
	acc := observability.NewAccumulator(time.Now())
	acc.SetUsage(1234, 56, observability.NotReported, observability.NotReported, observability.UsageMixed)
	endRequest(acc, reqCtx("req_t"), newLogger(&buf), func(r *observability.ResponseRecorder) { _, _ = r.Write([]byte("x")) }, false)
	out := buf.String()
	if strings.Contains(out, "<redacted>") {
		t.Fatalf("a token field was redacted: %s", out)
	}
	r := obstest.Events(out, "request")[0]
	for k, want := range map[string]string{
		"input_tokens": "1234", "output_tokens": "56", "cache_read_input_tokens": "-1", "reasoning_tokens": "-1",
		"usage_source": "mixed", "usage_reported_fields": "input_tokens,output_tokens",
	} {
		if r.Val(k) != want {
			t.Errorf("%s = %q, want %q", k, r.Val(k), want)
		}
	}
}

// TestUpstreamIDsAreBoundedInTheRecord is the record half of the id bounds: an over-long or
// off-charset id reaches the log as the sentinel with no raw byte.
func TestUpstreamIDsAreBoundedInTheRecord(t *testing.T) {
	var buf bytes.Buffer
	acc := observability.NewAccumulator(time.Now())
	acc.SetUpstreamResponseID("resp_\x1b[31mINJECT")
	acc.SetUpstreamReasoningContext(strings.Repeat("c", 65))
	endRequest(acc, reqCtx("req_b"), newLogger(&buf), nil, false)
	out := buf.String()
	r := obstest.Events(out, "request")[0]
	if r.Val("upstream_response_id") != observability.InvalidSentinel || r.Val("upstream_reasoning_context") != observability.InvalidSentinel {
		t.Errorf("ids = %q and %q, want the sentinel", r.Val("upstream_response_id"), r.Val("upstream_reasoning_context"))
	}
	if strings.Contains(out, "INJECT") || strings.Contains(out, "\x1b") {
		t.Errorf("a raw byte of the rejected id reached the log: %q", out)
	}
}

// TestBatchItemRecord is the batch half of the key-set check: the key set, the reserved
// `expired`, an item cancelled before it started, and the item class fallback.
func TestBatchItemRecord(t *testing.T) {
	var buf bytes.Buffer
	logger := newLogger(&buf)
	ctx := observability.WithBatch(reqCtx("req_create"), "msgbatch_1", 2)

	acc := observability.NewAccumulator(time.Now())
	acc.SetRequestedModel("claude-sonnet-4-5")
	acc.SetUsage(10, 5, -1, -1, observability.UsageEstimate)
	acc.EmitBatchItem(ctx, logger, observability.ItemEnd{BatchID: "msgbatch_1", Index: 2, ResultType: observability.ResultSucceeded, Duration: 7 * time.Millisecond})

	skipped := observability.NewAccumulator(time.Now())
	skipped.EmitBatchItem(ctx, logger, observability.ItemEnd{BatchID: "msgbatch_1", Index: 3, ResultType: observability.ResultCanceled, Class: observability.ClassBatchCanceled})

	errored := observability.NewAccumulator(time.Now())
	errored.EmitBatchItem(ctx, logger, observability.ItemEnd{BatchID: "msgbatch_1", Index: 4, ResultType: observability.ResultErrored, ErrorType: "invalid_request_error"})

	recs := obstest.Events(buf.String(), "batch_item")
	if len(recs) != 3 {
		t.Fatalf("got %d batch_item records, want 3", len(recs))
	}
	for _, r := range recs {
		obstest.AssertKeys(t, r, obstest.BatchItemKeys, true)
		if r.Val("result_type") == "expired" {
			t.Error("no batch_item record may carry result_type expired")
		}
		if r.Val(obstest.StampKey()) != "req_create" {
			t.Errorf("item record lacks the creating request id: %v", r.Pairs)
		}
	}
	if recs[0].Val("error_class") != "none" || recs[0].Val("usage_reported_fields") != "input_tokens,output_tokens" || recs[0].Val("duration_ms") != "7" {
		t.Errorf("succeeded item: %v", recs[0].Pairs)
	}
	if recs[1].Val("error_class") != "batch_canceled" || recs[1].Val("upstream_attempts") != "0" || recs[1].Val("result_type") != "canceled" {
		t.Errorf("item cancelled before it started: %v", recs[1].Pairs)
	}
	if recs[2].Val("error_class") != "client_invalid" || recs[2].Val("error_type") != "invalid_request_error" {
		t.Errorf("errored item without a named cause: %v", recs[2].Pairs)
	}
}

// TestUpstreamCallRecordAndCounting checks the counting and overlay
// rules: only inference calls count toward upstream_attempts, overlay records carry
// no request attempt, and the final attempt's status and timings reach the request.
func TestUpstreamCallRecordAndCounting(t *testing.T) {
	var buf bytes.Buffer
	logger := newLogger(&buf)
	acc := observability.NewAccumulator(time.Now())
	ctx := observability.WithAccumulator(reqCtx("req_u"), acc)

	observability.EmitUpstreamCall(ctx, logger, observability.UpstreamCall{
		Kind: observability.CallPS, RouteUpstream: "ollama", Status: 200, TTFBMs: 1, DurationMs: 2,
	})
	if acc.UpstreamAttempts() != 0 {
		t.Fatal("an overlay (ps) call must not count as an attempt")
	}
	observability.EmitUpstreamCall(ctx, logger, observability.UpstreamCall{
		RouteUpstream: "ollama", RouteModel: "m", UpstreamProtocol: observability.ProtocolAnthropicMessages,
		Status: 503, TTFBMs: -1, DurationMs: 4, Class: observability.ClassUpstream5xx, ErrorCode: "overloaded",
	})
	observability.EmitUpstreamCall(ctx, logger, observability.UpstreamCall{
		RouteUpstream: "ollama", RouteModel: "m", UpstreamProtocol: observability.ProtocolAnthropicMessages,
		Status: 200, TTFBMs: 5, DurationMs: 9, ResponseID: "msg_01", ErrorCode: "Bad Code",
	})
	if acc.UpstreamAttempts() != 2 {
		t.Fatalf("upstream_attempts = %d, want 2", acc.UpstreamAttempts())
	}

	calls := obstest.Events(buf.String(), "upstream_call")
	if len(calls) != 3 {
		t.Fatalf("got %d upstream_call records, want 3", len(calls))
	}
	for _, c := range calls {
		obstest.AssertKeys(t, c, obstest.UpstreamCallKeys, true)
		if c.Val("batch_id") != "" || c.Val("batch_item_index") != "-1" {
			t.Errorf("outside a batch the record carries batch_id=%q index=%q, want empty and -1", c.Val("batch_id"), c.Val("batch_item_index"))
		}
	}
	if calls[0].Val("call_kind") != "ps" || calls[1].Val("attempt") != "1" || calls[2].Val("attempt") != "2" {
		t.Errorf("kinds/attempts: %s %s %s", calls[0].Val("call_kind"), calls[1].Val("attempt"), calls[2].Val("attempt"))
	}
	if calls[1].Val("error_class") != "upstream_5xx" || calls[1].Val("upstream_error_code") != "overloaded" {
		t.Errorf("failed attempt: %v", calls[1].Pairs)
	}
	if calls[2].Val("error_class") != "none" || calls[2].Val("upstream_error_code") != "" || calls[2].Val("upstream_response_id") != "msg_01" {
		t.Errorf("final attempt (code outside the charset must be empty): %v", calls[2].Pairs)
	}

	endRequest(acc, ctx, logger, func(r *observability.ResponseRecorder) { _, _ = r.Write([]byte("x")) }, false)
	req := obstest.Events(buf.String(), "request")[0]
	if req.Val("upstream_attempts") != "2" || req.Val("upstream_status") != "200" || req.Val("upstream_ttfb_ms") != "5" ||
		req.Val("upstream_duration_ms") != "9" || req.Val("upstream_response_id") != "msg_01" || req.Val("upstream_protocol") != "anthropic_messages" {
		t.Errorf("request record must carry the final attempt: %v", req.Pairs)
	}
}

// TestUpstreamCallInBatchCarriesIDs checks that upstream records carry the batch id and item index.
func TestUpstreamCallInBatchCarriesIDs(t *testing.T) {
	var buf bytes.Buffer
	ctx := observability.WithBatch(reqCtx("req_create"), "msgbatch_9", 1)
	observability.EmitUpstreamCall(ctx, newLogger(&buf), observability.UpstreamCall{Status: 200, TTFBMs: 1, DurationMs: 1})
	c := obstest.Events(buf.String(), "upstream_call")[0]
	if c.Val("batch_id") != "msgbatch_9" || c.Val("batch_item_index") != "1" || c.Val(obstest.StampKey()) != "req_create" {
		t.Errorf("batch item upstream_call: %v", c.Pairs)
	}
}

func TestUpstreamTimerStampsFirstByteAndEnd(t *testing.T) {
	timer := observability.StartUpstream()
	done := 0
	pr, pw := io.Pipe()
	body := timer.WrapBody(pr, func() { done++ })
	go func() {
		time.Sleep(15 * time.Millisecond)
		_, _ = pw.Write([]byte("abc"))
		time.Sleep(15 * time.Millisecond)
		_ = pw.Close()
	}()
	if _, err := io.ReadAll(body); err != nil {
		t.Fatal(err)
	}
	_ = body.Close()
	if timer.TTFBMs() < 10 || timer.DurationMs() < timer.TTFBMs()+10 {
		t.Errorf("ttfb=%d duration=%d, want ttfb >= 10 and duration >= ttfb+10", timer.TTFBMs(), timer.DurationMs())
	}
	if done != 1 {
		t.Errorf("onDone ran %d times, want exactly once", done)
	}
	if timer.ReadErr() != nil {
		t.Errorf("a clean EOF is not a read error: %v", timer.ReadErr())
	}

	t2 := observability.StartUpstream()
	b2 := t2.WrapBody(io.NopCloser(&errReader{}), nil)
	_, _ = io.ReadAll(b2)
	if t2.ReadErr() == nil || t2.TTFBMs() != observability.NotReported {
		t.Errorf("a failing body: readErr=%v ttfb=%d, want an error and -1", t2.ReadErr(), t2.TTFBMs())
	}
}

type errReader struct{}

func (*errReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestCancelClass(t *testing.T) {
	if _, ok := observability.CancelClass(context.Background()); ok {
		t.Error("a live context is not cancelled")
	}
	cause := func(c error) context.Context {
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(c)
		return ctx
	}
	for name, tc := range map[string]struct {
		ctx  context.Context
		want observability.ErrorClass
	}{
		"client disconnect": {cause(context.Canceled), observability.ClassClientDisconnect},
		"shutdown":          {cause(observability.ErrShutdown), observability.ClassShutdown},
		"batch cancel":      {cause(observability.ErrBatchCanceled), observability.ClassBatchCanceled},
	} {
		if got, ok := observability.CancelClass(tc.ctx); !ok || got != tc.want {
			t.Errorf("%s: got %q ok=%v, want %q", name, got, ok, tc.want)
		}
	}
	// Shutdown is checked first: a batch cancel that came earlier does not
	// hide a shutdown that followed.
	base, stop := context.WithCancelCause(context.Background())
	batchCtx, cancelBatch := context.WithCancelCause(base)
	ctx := observability.WithServerBase(batchCtx, base)
	cancelBatch(observability.ErrBatchCanceled)
	if got, _ := observability.CancelClass(ctx); got != observability.ClassBatchCanceled {
		t.Errorf("batch cancel alone: %q", got)
	}
	stop(observability.ErrShutdown)
	if got, _ := observability.CancelClass(ctx); got != observability.ClassShutdown {
		t.Errorf("shutdown after a batch cancel: %q, want shutdown", got)
	}
	// A request context derived from the base context reports the base's cause.
	child, cancelChild := context.WithCancel(base)
	defer cancelChild()
	if got, ok := observability.CancelClass(child); !ok || got != observability.ClassShutdown {
		t.Errorf("request context under a cancelled base: %q ok=%v", got, ok)
	}
}

func TestOutcomeForClass(t *testing.T) {
	for c, want := range map[observability.ErrorClass]observability.StreamOutcome{
		observability.ClassShutdown:         observability.OutcomeShutdown,
		observability.ClassClientDisconnect: observability.OutcomeClientDisconnect,
		observability.ClassUpstreamTimeout:  observability.OutcomeTimeout,
	} {
		if got := observability.OutcomeForClass(c); got != want {
			t.Errorf("OutcomeForClass(%q) = %q, want %q", c, got, want)
		}
	}
}

// TestUnknownNamesCap checks the cap: the first 64 distinct names are WARNed once each,
// the 65th emits one cap record, later names are not WARNed, and the suppressed
// 404s are counted for the request record.
func TestUnknownNamesCap(t *testing.T) {
	var buf bytes.Buffer
	logger := newLogger(&buf)
	u := observability.NewUnknownNames()
	ctx := reqCtx("req_n")
	name := func(i int) string { return "name-" + strconv.Itoa(i) }

	for i := 0; i < 64; i++ {
		if got := u.Note(ctx, logger, name(i), "/tmp/aliases.json"); got != 0 {
			t.Fatalf("name %d: untracked = %d, want 0 under the cap", i, got)
		}
	}
	if got := u.Note(ctx, logger, name(3), "/tmp/aliases.json"); got != 0 {
		t.Errorf("a repeated tracked name must not count, got %d", got)
	}
	if n := len(obstest.Events(buf.String(), "warn_unknown_name")); n != 64 {
		t.Fatalf("got %d warn_unknown_name records, want 64", n)
	}
	if got := u.Note(ctx, logger, name(64), ""); got != 1 {
		t.Errorf("65th distinct name: untracked = %d, want 1", got)
	}
	if got := u.Note(ctx, logger, name(65), ""); got != 2 {
		t.Errorf("66th distinct name: untracked = %d, want 2", got)
	}
	if got := u.Note(ctx, logger, name(64), ""); got != 3 {
		t.Errorf("a repeat of an over-cap name still counts, got %d", got)
	}
	if n := len(obstest.Events(buf.String(), "warn_unknown_name")); n != 64 {
		t.Errorf("no further WARN after the cap, got %d records", n)
	}
	if n := len(obstest.Events(buf.String(), "warn_unknown_name_cap")); n != 1 {
		t.Errorf("got %d cap records, want exactly 1", n)
	}
	first := obstest.Events(buf.String(), "warn_unknown_name")[0]
	if first.Val("level") != "WARN" || first.Val("requested_model") != "name-0" || first.Val("alias_file") != "/tmp/aliases.json" {
		t.Errorf("first WARN: %v", first.Pairs)
	}
}

func TestUnknownNamesConcurrent(t *testing.T) {
	u := observability.NewUnknownNames()
	var wg sync.WaitGroup
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&lockedWriter{w: &buf}, nil))
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				u.Note(context.Background(), logger, "n-"+strconv.Itoa(g*50+i), "")
			}
		}(g)
	}
	wg.Wait()
	if n := len(obstest.Events(buf.String(), "warn_unknown_name")); n != 64 {
		t.Errorf("got %d WARNs under concurrency, want exactly the cap of 64", n)
	}
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// TestRecorderSurvivesResponseController keeps the recorder honest end to end:
// a ResponseController built on the recorder reaches the writer underneath.
func TestRecorderSurvivesResponseController(t *testing.T) {
	rr := httptest.NewRecorder()
	rec := observability.NewResponseRecorder(rr, time.Now())
	if err := http.NewResponseController(rec).Flush(); err != nil {
		t.Fatalf("Flush through the recorder: %v", err)
	}
}
