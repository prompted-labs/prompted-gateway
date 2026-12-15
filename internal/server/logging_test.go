package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/auth"
	"github.com/prompted-labs/prompted-gateway/internal/observability"
	"github.com/prompted-labs/prompted-gateway/internal/observability/obstest"
	"github.com/prompted-labs/prompted-gateway/internal/stream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// This file covers the request, upstream_call and batch_item
// records as the server produces them. The upstream is the neutral seam: a stub that yields neutral
// events or a typed error stands in for any adapter, so every outcome and error
// class the relay and the pipeline can record is reachable here, the idle-timeout
// and cap-hit cases included.

const lgBody = `{"model":"claude-sonnet-4-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`

// lgStreamBody is lgBody with stream:true.
var lgStreamBody = strings.Replace(lgBody, `"max_tokens"`, `"stream":true,"max_tokens"`, 1)

// lgQuote is s as a JSON string literal.
func lgQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// lgModelBody is a valid Messages body for the named model.
func lgModelBody(model string) string {
	return `{"model":` + lgQuote(model) + `,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
}

// lgServer is a server with a captured log, built on a stub upstream.
type lgServer struct {
	srv *Server
	h   http.Handler
	buf *syncBuffer
}

type lgOpt func(*Config)

func newLG(t *testing.T, up *stubUpstream, opts ...lgOpt) *lgServer {
	t.Helper()
	buf := &syncBuffer{}
	cfg := baseConfig(t, up)
	cfg.Logger = slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	for _, o := range opts {
		o(&cfg)
	}
	s := New(cfg)
	return &lgServer{srv: s, h: s.Handler(), buf: buf}
}

func (l *lgServer) do(method, path, body string, hdr map[string]string) *httptest.ResponseRecorder {
	return l.doCtx(context.Background(), method, path, body, hdr)
}

func (l *lgServer) doCtx(ctx context.Context, method, path, body string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
	if hdr == nil {
		hdr = map[string]string{"x-api-key": testAPIKey}
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	l.h.ServeHTTP(rec, req)
	return rec
}

func (l *lgServer) requests() []obstest.Record { return obstest.Events(l.buf.String(), "request") }

func (l *lgServer) only(t *testing.T, event string) obstest.Record {
	t.Helper()
	recs := obstest.Events(l.buf.String(), event)
	if len(recs) != 1 {
		t.Fatalf("got %d %s records, want 1\n%s", len(recs), event, l.buf.String())
	}
	return recs[0]
}

// okUpstream is a stub that answers every call with a complete text reply.
func okUpstream(t *testing.T, text string) *stubUpstream {
	t.Helper()
	return newStub(text)
}

// partialEvents is a stream that has started (a text block and one delta) and has
// not ended.
func partialEvents() []stream.Event {
	return []stream.Event{
		{Type: stream.EvBlockStart, Block: stream.BlockText},
		{Type: stream.EvTextDelta, Text: "Hi"},
	}
}

// hangingSource yields evs, then blocks until its context ends and returns the
// context's error (its cause, so a shutdown stays recognizable). started is closed
// once the source is blocked, which is the state a test waits on.
type hangingSource struct {
	ctx     context.Context
	evs     []stream.Event
	started chan struct{}
	once    sync.Once
	closed  chan struct{}
	i       int
}

func (h *hangingSource) Next() (stream.Event, error) {
	if h.i < len(h.evs) {
		ev := h.evs[h.i]
		h.i++
		return ev, nil
	}
	h.once.Do(func() { close(h.started) })
	select {
	case <-h.ctx.Done():
		return stream.Event{}, context.Cause(h.ctx)
	case <-h.closed:
		return stream.Event{}, io.EOF
	}
}

func (h *hangingSource) Close() error {
	select {
	case <-h.closed:
	default:
		close(h.closed)
	}
	return nil
}

// hangOpen is a stub behaviour for a stream that starts and does not end: a text
// block start and one delta, then it blocks until the call's context is cancelled.
func hangOpen(started chan struct{}) stubOpen {
	return func(ctx context.Context, _ *upstream.Request) (stream.Source, error) {
		return &hangingSource{ctx: ctx, evs: partialEvents(), started: started, closed: make(chan struct{})}, nil
	}
}

// firstText is the text of a request's first message block, which a stub uses to
// tell batch items apart.
func firstText(req *upstream.Request) string {
	if req == nil || len(req.Messages) == 0 || len(req.Messages[0].Content) == 0 {
		return ""
	}
	return req.Messages[0].Content[0].Text
}

// TestRequestKeySetOnEveryPath: the
// same key set on a clean non-streamed request, a streamed one, a 401, a 429, bad
// JSON, an unknown model, an oversize body and the health route.
func TestRequestKeySetOnEveryPath(t *testing.T) {
	zeros := io.LimitReader(zeroReader{}, maxMessagesBodyBytes+1)
	cases := []struct {
		name   string
		srv    func(*testing.T) *lgServer
		do     func(*lgServer) *httptest.ResponseRecorder
		status int
		class  string
	}{
		{"non-stream 200", func(t *testing.T) *lgServer { return newLG(t, okUpstream(t, "Hello")) },
			func(l *lgServer) *httptest.ResponseRecorder { return l.do("POST", "/v1/messages", lgBody, nil) }, 200, "none"},
		{"stream 200", func(t *testing.T) *lgServer { return newLG(t, okUpstream(t, "Hello")) },
			func(l *lgServer) *httptest.ResponseRecorder {
				return l.do("POST", "/v1/messages", strings.Replace(lgBody, `"max_tokens"`, `"stream":true,"max_tokens"`, 1), nil)
			}, 200, "none"},
		{"401 no credential", func(t *testing.T) *lgServer { return newLG(t, okUpstream(t, "x")) },
			func(l *lgServer) *httptest.ResponseRecorder {
				return l.do("POST", "/v1/messages", lgBody, map[string]string{})
			}, 401, "client_auth"},
		{"429 gateway limiter", func(t *testing.T) *lgServer {
			l := newLG(t, okUpstream(t, "x"), func(c *Config) { c.RequestsPerMinute = 1 })
			l.do("GET", "/healthz", "", map[string]string{}) // spends the one token
			l.buf.reset()
			return l
		}, func(l *lgServer) *httptest.ResponseRecorder { return l.do("GET", "/healthz", "", map[string]string{}) }, 429, "gateway_rate_limited"},
		{"bad JSON", func(t *testing.T) *lgServer { return newLG(t, okUpstream(t, "x")) },
			func(l *lgServer) *httptest.ResponseRecorder { return l.do("POST", "/v1/messages", `{not json`, nil) }, 400, "client_invalid"},
		{"unknown model", func(t *testing.T) *lgServer { return newLG(t, okUpstream(t, "x")) },
			func(l *lgServer) *httptest.ResponseRecorder {
				return l.do("POST", "/v1/messages", lgModelBody("not-a-claude-model"), nil)
			}, 404, "model_unknown"},
		{"oversize body", func(t *testing.T) *lgServer { return newLG(t, okUpstream(t, "x")) },
			func(l *lgServer) *httptest.ResponseRecorder {
				req := httptest.NewRequest("POST", "/v1/messages", zeros)
				req.Header.Set("x-api-key", testAPIKey)
				rec := httptest.NewRecorder()
				l.h.ServeHTTP(rec, req)
				return rec
			}, 413, "client_too_large"},
		{"health", func(t *testing.T) *lgServer { return newLG(t, nil) },
			func(l *lgServer) *httptest.ResponseRecorder { return l.do("GET", "/healthz", "", map[string]string{}) }, 200, "none"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := tc.srv(t)
			rec := tc.do(l)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.status, rec.Body.String())
			}
			r := l.only(t, "request")
			obstest.AssertKeys(t, r, obstest.RequestKeys, true)
			if r.Val("status") != strconv.Itoa(tc.status) || r.Val("error_class") != tc.class {
				t.Errorf("status=%s class=%s, want %d %s", r.Val("status"), r.Val("error_class"), tc.status, tc.class)
			}
			// The response header carries the id the record is stamped with.
			if got := r.Val(obstest.StampKey()); got == "" || got != rec.Header().Get("request-id") {
				t.Errorf("record id %q != request-id header %q", got, rec.Header().Get("request-id"))
			}
		})
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = ' '
	}
	return len(p), nil
}

func (s *syncBuffer) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.b.Reset()
}

// TestUsageFieldsAreIntegersAndHonest: tokens survive the redactor, unreported
// is -1 (never 0), and usage_reported_fields matches.
func TestUsageFieldsAreIntegersAndHonest(t *testing.T) {
	// Both counts reported by the upstream, non-streamed and streamed: the record
	// carries the upstream's own numbers and says so.
	for _, body := range []string{lgBody, lgStreamBody} {
		l := newLG(t, okUpstream(t, "Hello there"))
		l.do("POST", "/v1/messages", body, nil)
		r := l.only(t, "request")
		if strings.Contains(l.buf.String(), "<redacted>") {
			t.Fatalf("a field was redacted: %s", l.buf.String())
		}
		if r.Val("input_tokens") != "7" || r.Val("output_tokens") != "3" {
			t.Errorf("input_tokens=%s output_tokens=%s, want the upstream's 7 and 3", r.Val("input_tokens"), r.Val("output_tokens"))
		}
		if r.Val("cache_read_input_tokens") != "-1" || r.Val("reasoning_tokens") != "-1" {
			t.Errorf("unreported counts must be -1: cache=%s reasoning=%s", r.Val("cache_read_input_tokens"), r.Val("reasoning_tokens"))
		}
		if r.Val("usage_source") != "upstream" || r.Val("usage_reported_fields") != "input_tokens,output_tokens" {
			t.Errorf("usage_source=%s fields=%s", r.Val("usage_source"), r.Val("usage_reported_fields"))
		}
	}

	// An upstream that reports no usage at all: the input falls back to the gateway
	// estimate (a positive number, labelled as one) and the output stays unreported.
	noUsage := []stream.Event{
		{Type: stream.EvBlockStart, Block: stream.BlockText},
		{Type: stream.EvTextDelta, Text: "Hello there"},
		{Type: stream.EvBlockStop},
		{Type: stream.EvStop, StopReason: "end_turn"},
	}
	for _, body := range []string{lgBody, lgStreamBody} {
		l := newLG(t, stubOf(sliceOpen(noUsage, nil)))
		l.do("POST", "/v1/messages", body, nil)
		r := l.only(t, "request")
		in, _ := strconv.Atoi(r.Val("input_tokens"))
		if in <= 0 {
			t.Errorf("input_tokens=%d, want a positive gateway estimate", in)
		}
		if r.Val("output_tokens") != "-1" || r.Val("cache_read_input_tokens") != "-1" || r.Val("reasoning_tokens") != "-1" {
			t.Errorf("unreported counts must be -1: %v", r.Pairs)
		}
		// usage_reported_fields names the fields that carry a number; the source says
		// the number is an estimate.
		if r.Val("usage_source") != "estimate" || r.Val("usage_reported_fields") != "input_tokens" {
			t.Errorf("usage_source=%s fields=%q, want estimate and only the input estimate", r.Val("usage_source"), r.Val("usage_reported_fields"))
		}
	}

	// Only the output count reported: the source is mixed and the input is the
	// estimate.
	outOnly := []stream.Event{
		{Type: stream.EvBlockStart, Block: stream.BlockText},
		{Type: stream.EvTextDelta, Text: "Hello there"},
		{Type: stream.EvBlockStop},
		{Type: stream.EvUsage, Usage: stream.Usage{OutputTokens: 5, OutputReported: true}},
		{Type: stream.EvStop, StopReason: "end_turn"},
	}
	l := newLG(t, stubOf(sliceOpen(outOnly, nil)))
	l.do("POST", "/v1/messages", lgBody, nil)
	r := l.only(t, "request")
	if in, _ := strconv.Atoi(r.Val("input_tokens")); in <= 0 || r.Val("output_tokens") != "5" ||
		r.Val("usage_source") != "mixed" || r.Val("usage_reported_fields") != "input_tokens,output_tokens" {
		t.Errorf("output-only usage: %v", r.Pairs)
	}

	// A refusal before any upstream call reports nothing.
	l = newLG(t, okUpstream(t, "x"))
	l.do("POST", "/v1/messages", `{bad`, nil)
	r = l.only(t, "request")
	if r.Val("input_tokens") != "-1" || r.Val("usage_reported_fields") != "" || r.Val("usage_source") != "" {
		t.Errorf("a refused request reported usage: %v", r.Pairs)
	}
}

// TestOutcomeAndClassPerCase: a clean end, a refusal before any
// upstream call, every way a started stream can fail (a dropped upstream, an idle
// timeout, a cap hit, a truncated or unintelligible end), a client disconnect, a
// shutdown, and the failures of the Open call itself.
func TestOutcomeAndClassPerCase(t *testing.T) {
	t.Run("clean end, non-streamed and streamed", func(t *testing.T) {
		for _, body := range []string{lgBody, lgStreamBody} {
			l := newLG(t, okUpstream(t, "Hello"))
			l.do("POST", "/v1/messages", body, nil)
			r := l.only(t, "request")
			if r.Val("stream_outcome") != "complete" || r.Val("error_class") != "none" || r.Val("upstream_attempts") != "1" {
				t.Errorf("clean end: %v", r.Pairs)
			}
			c := l.only(t, "upstream_call")
			if c.Val("error_class") != "none" || c.Val("upstream_status") != "200" || c.Val("attempt") != "1" || c.Val("call_kind") != "inference" {
				t.Errorf("upstream_call on a clean end: %v", c.Pairs)
			}
		}
	})

	t.Run("refusal before any upstream call", func(t *testing.T) {
		up := stubOf(failOpen(upstream.MsgOllamaUnreachable, "localhost:11434"))
		l := newLG(t, up)
		l.do("POST", "/v1/messages", lgBody, map[string]string{})
		r := l.only(t, "request")
		if r.Val("stream_outcome") != "refused" || r.Val("error_class") != "client_auth" || up.Calls() != 0 {
			t.Errorf("refusal: %v calls=%d", r.Pairs, up.Calls())
		}
		if len(obstest.Events(l.buf.String(), "upstream_call")) != 0 {
			t.Error("a refusal before the upstream must write no upstream_call record")
		}
	})

	// A stream that started and then failed with a typed error: the response is a 200
	// that ends in an error event, and the outcome follows the class.
	t.Run("mid-stream failure per class", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			final   *upstream.Error
			outcome string
			class   string
		}{
			{"dropped upstream", upstream.NewError(upstream.MsgOllamaUnreachable, "localhost:11434"), "upstream_error", "upstream_unreachable"},
			{"idle timeout", upstream.NewError(upstream.MsgOllamaTimeout, "localhost:11434"), "timeout", "upstream_timeout"},
			{"cap hit", upstream.NewError(upstream.MsgStreamCap), "cap_exceeded", "cap_exceeded"},
			{"ended without its terminal event", upstream.NewError(upstream.MsgOllamaTruncated), "upstream_error", "upstream_truncated"},
			{"unintelligible end", upstream.NewError(upstream.MsgOllamaProtocol), "upstream_error", "upstream_protocol"},
			{"upstream server error", upstream.NewError(upstream.MsgOllama5xx), "upstream_error", "upstream_5xx"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				l := newLG(t, stubOf(sliceOpen(partialEvents(), tc.final)))
				rec := l.do("POST", "/v1/messages", lgStreamBody, nil)
				if rec.Code != 200 || !strings.Contains(rec.Body.String(), "event: error") {
					t.Fatalf("a failed stream must end in an error event on status 200: %d %s", rec.Code, rec.Body.String())
				}
				r := l.only(t, "request")
				if r.Val("status") != "200" || r.Val("stream_outcome") != tc.outcome || r.Val("error_class") != tc.class || r.Val("stream") != "true" {
					t.Errorf("%s: %v", tc.name, r.Pairs)
				}
				if c := l.only(t, "upstream_call"); c.Val("error_class") != tc.class {
					t.Errorf("upstream_call class = %s, want %s", c.Val("error_class"), tc.class)
				}
			})
		}
	})

	// A stream that ends with no terminal event and no error at all (a source that
	// just returns EOF) is the same truncation the relay enforces on its own.
	t.Run("silent end without a terminal event", func(t *testing.T) {
		l := newLG(t, stubOf(sliceOpen(partialEvents(), nil)))
		rec := l.do("POST", "/v1/messages", lgStreamBody, nil)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), "event: error") || strings.Contains(rec.Body.String(), "message_stop") {
			t.Fatalf("a silent end must be an error event with no message_stop: %d %s", rec.Code, rec.Body.String())
		}
		if r := l.only(t, "request"); r.Val("stream_outcome") != "upstream_error" || r.Val("error_class") != "upstream_truncated" {
			t.Errorf("silent end: %v", r.Pairs)
		}
	})

	t.Run("client disconnect", func(t *testing.T) {
		started := make(chan struct{})
		l := newLG(t, stubOf(hangOpen(started)))
		ctx, cancel := context.WithCancelCause(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			l.doCtx(ctx, "POST", "/v1/messages", lgStreamBody, nil)
		}()
		<-started
		cancel(context.Canceled)
		<-done
		r := l.only(t, "request")
		if r.Val("stream_outcome") != "client_disconnect" || r.Val("error_class") != "client_disconnect" {
			t.Errorf("client disconnect: %v", r.Pairs)
		}
		if c := l.only(t, "upstream_call"); c.Val("error_class") != "client_disconnect" {
			t.Errorf("upstream_call class = %s, want client_disconnect", c.Val("error_class"))
		}
	})

	t.Run("shutdown", func(t *testing.T) {
		base, shutdown := context.WithCancelCause(context.Background())
		started := make(chan struct{})
		l := newLG(t, stubOf(hangOpen(started)), func(c *Config) { c.BaseContext = base })
		done := make(chan struct{})
		go func() {
			defer close(done)
			// The request context derives from the base context, as it does under the
			// real http.Server, so a shutdown ends the request too.
			l.doCtx(base, "POST", "/v1/messages", lgStreamBody, nil)
		}()
		<-started
		shutdown(observability.ErrShutdown)
		<-done
		r := l.only(t, "request")
		if r.Val("stream_outcome") != "shutdown" || r.Val("error_class") != "shutdown" {
			t.Errorf("shutdown: %v", r.Pairs)
		}
		if c := l.only(t, "upstream_call"); c.Val("error_class") != "shutdown" {
			t.Errorf("upstream_call class = %s, want shutdown", c.Val("error_class"))
		}
	})

	// The failures of the Open call itself, before any byte is written: the typed
	// error's own status and class reach the client and both records, the outcome is
	// refused, and an adapter that reports no status leaves upstream_status unreported.
	//
	// Regression guard: every case here is sent-then-failed by
	// design. The stub returns a plain typed error that is NOT marked not sent, so
	// one inference request was handed to the upstream and the records say
	// upstream_attempts=1 with one upstream_call. The refusals made before any
	// hand-off (marked with upstream.MarkNotSent) are in attempts_test.go.
	t.Run("Open failures map to one class each", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			id     upstream.MessageID
			args   []string
			status int
			class  string
		}{
			{"upstream 4xx", upstream.MsgOllama4xx, nil, 400, "upstream_4xx"},
			{"model missing", upstream.MsgOllamaModelMissing, []string{"stub-model"}, 404, "upstream_4xx"},
			{"upstream 5xx", upstream.MsgOllama5xx, nil, 502, "upstream_5xx"},
			{"unreachable", upstream.MsgOllamaUnreachable, []string{"localhost:11434"}, 502, "upstream_unreachable"},
			{"timeout", upstream.MsgOllamaTimeout, []string{"localhost:11434"}, 504, "upstream_timeout"},
			{"unintelligible response", upstream.MsgOllamaProtocol, nil, 502, "upstream_protocol"},
			{"truncated", upstream.MsgOllamaTruncated, nil, 502, "upstream_truncated"},
			{"cap hit", upstream.MsgStreamCap, nil, 502, "cap_exceeded"},
		} {
			for _, body := range []string{lgBody, lgStreamBody} {
				l := newLG(t, stubOf(failOpen(tc.id, tc.args...)))
				rec := l.do("POST", "/v1/messages", body, nil)
				r := l.only(t, "request")
				c := l.only(t, "upstream_call")
				if rec.Code != tc.status || r.Val("status") != strconv.Itoa(tc.status) {
					t.Errorf("%s: status = %d (record %s), want %d", tc.name, rec.Code, r.Val("status"), tc.status)
				}
				if r.Val("error_class") != tc.class || c.Val("error_class") != tc.class {
					t.Errorf("%s: request class=%s call class=%s, want %s", tc.name, r.Val("error_class"), c.Val("error_class"), tc.class)
				}
				if c.Val("upstream_status") != "-1" {
					t.Errorf("%s: upstream_status = %s, want -1 (the Open call returned no status)", tc.name, c.Val("upstream_status"))
				}
				if r.Val("stream_outcome") != "refused" || r.Val("upstream_attempts") != "1" {
					t.Errorf("%s: outcome=%s attempts=%s", tc.name, r.Val("stream_outcome"), r.Val("upstream_attempts"))
				}
			}
		}
	})

	// An error that is not a typed one never shows its text: it is the fixed internal
	// answer, class internal.
	t.Run("untyped Open failure is internal", func(t *testing.T) {
		l := newLG(t, stubOf(func(context.Context, *upstream.Request) (stream.Source, error) {
			return nil, io.ErrUnexpectedEOF
		}))
		rec := l.do("POST", "/v1/messages", lgBody, nil)
		if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), io.ErrUnexpectedEOF.Error()) {
			t.Errorf("untyped failure: %d %s", rec.Code, rec.Body.String())
		}
		if got := l.only(t, "request").Val("error_class"); got != "internal" {
			t.Errorf("an untyped failure maps to %s, want internal", got)
		}
	})
}

// slowSource yields its events with gap of upstream latency before each one after
// the first. The delay is the stimulus the timing measures, not something a test
// waits on.
type slowSource struct {
	evs []stream.Event
	gap time.Duration
	i   int
}

func (s *slowSource) Next() (stream.Event, error) {
	if s.i >= len(s.evs) {
		return stream.Event{}, io.EOF
	}
	if s.i > 0 {
		time.Sleep(s.gap)
	}
	ev := s.evs[s.i]
	s.i++
	return ev, nil
}

func (s *slowSource) Close() error { return nil }

// TestRequestTimingOrder: with controlled delays the measures are in order and
// measured at the stated points.
func TestRequestTimingOrder(t *testing.T) {
	const gap = 30 * time.Millisecond
	// Open returns after gap (the upstream's first-byte latency; an adapter returns
	// only once the first substantive event is read ahead), then two more gaps pass
	// before the stream ends.
	l := newLG(t, stubOf(func(context.Context, *upstream.Request) (stream.Source, error) {
		time.Sleep(gap)
		return &slowSource{evs: textEvents("Hi"), gap: gap}, nil
	}))
	l.do("POST", "/v1/messages", lgStreamBody, nil)
	r := l.only(t, "request")
	num := func(k string) int64 { n, _ := strconv.ParseInt(r.Val(k), 10, 64); return n }
	fb, fs, dur := num("first_byte_ms"), num("first_substantive_ms"), num("duration_ms")
	ttfb, ud := num("upstream_ttfb_ms"), num("upstream_duration_ms")
	if !(fb <= fs && fs <= dur) {
		t.Errorf("first_byte_ms=%d first_substantive_ms=%d duration_ms=%d, want ordered", fb, fs, dur)
	}
	if !(ttfb <= ud && ud <= dur) {
		t.Errorf("upstream_ttfb_ms=%d upstream_duration_ms=%d duration_ms=%d, want ordered", ttfb, ud, dur)
	}
	if ttfb < 25 {
		t.Errorf("upstream_ttfb_ms = %d, want at least the controlled 30ms delay", ttfb)
	}
	if ud < ttfb+50 {
		t.Errorf("upstream_duration_ms = %d, want about four more 30ms gaps after ttfb %d", ud, ttfb)
	}
	// The commit write follows Open: first_byte cannot precede the upstream's latency.
	if fb < 25 {
		t.Errorf("first_byte_ms=%d should trail the upstream's 30ms first-byte latency", fb)
	}
	c := l.only(t, "upstream_call")
	if c.Val("upstream_ttfb_ms") != r.Val("upstream_ttfb_ms") || c.Val("upstream_duration_ms") != r.Val("upstream_duration_ms") {
		t.Errorf("the request record must carry the final attempt's timings: call %v request %v", c.Pairs, r.Pairs)
	}

	// Non-streamed: both client-side times are the body-write time, never -1.
	l = newLG(t, okUpstream(t, "Hi"))
	l.do("POST", "/v1/messages", lgBody, nil)
	r = l.only(t, "request")
	if r.Val("first_byte_ms") == "-1" || r.Val("first_byte_ms") != r.Val("first_substantive_ms") {
		t.Errorf("non-streamed first_byte_ms=%s first_substantive_ms=%s, want equal and not -1", r.Val("first_byte_ms"), r.Val("first_substantive_ms"))
	}
}

// TestRecordCountDoesNotGrowWithDeltas: a stream of N deltas writes one
// request record and one upstream_call per attempt, however large N is.
func TestRecordCountDoesNotGrowWithDeltas(t *testing.T) {
	for _, n := range []int{1, 5, 200} {
		evs := []stream.Event{{Type: stream.EvBlockStart, Block: stream.BlockText}}
		for i := 0; i < n; i++ {
			evs = append(evs, stream.Event{Type: stream.EvTextDelta, Text: "x"})
		}
		evs = append(evs,
			stream.Event{Type: stream.EvBlockStop},
			stream.Event{Type: stream.EvUsage, Usage: stream.Usage{InputTokens: 7, InputReported: true, OutputTokens: n, OutputReported: true}},
			stream.Event{Type: stream.EvStop, StopReason: "end_turn"})
		l := newLG(t, stubOf(sliceOpen(evs, nil)))
		l.do("POST", "/v1/messages", lgStreamBody, nil)
		r := l.only(t, "request")
		attempts, _ := strconv.Atoi(r.Val("upstream_attempts"))
		if got := len(obstest.Events(l.buf.String(), "upstream_call")); got != attempts || attempts != 1 {
			t.Errorf("N=%d: %d upstream_call records for upstream_attempts=%d", n, got, attempts)
		}
		if lines := strings.Count(l.buf.String(), "\n"); lines != 2 {
			t.Errorf("N=%d: %d log lines, want 2 (one request, one upstream_call)", n, lines)
		}
	}
}

// TestExactlyOneStampKey: every record the server writes, of every kind,
// carries the request id stamp exactly once, never as a second attribute.
func TestExactlyOneStampKey(t *testing.T) {
	l := newLG(t, okUpstream(t, "Hello"))
	l.do("POST", "/v1/messages", lgBody, nil)
	l.do("POST", "/v1/messages", lgModelBody("nope"), nil)    // unknown-name WARN
	l.do("POST", "/v1/messages", lgBody, map[string]string{}) // 401
	stamp := obstest.StampKey()
	kinds := map[string]bool{}
	for _, r := range obstest.Parse(l.buf.String()) {
		kinds[r.Val("event")] = true
		if n := r.Count(stamp); n != 1 {
			t.Errorf("%s record has the stamp key %q %d times: %v", r.Val("event"), stamp, n, r.Pairs)
		}
		if r.Count("request_id") > 1 || r.Count("correlation_id") > 1 {
			t.Errorf("%s record has a duplicate id key: %v", r.Val("event"), r.Pairs)
		}
	}
	for _, want := range []string{"request", "upstream_call", "warn_unknown_name"} {
		if !kinds[want] {
			t.Errorf("the run produced no %s record", want)
		}
	}
}

// panicWriter is a response writer whose Write panics when a chunk contains
// trigger: a failure in the handler goroutine after the stream has partly been
// written (a panic inside a source or an open call would run in the relay's own
// goroutine, which no handler recovery can reach).
type panicWriter struct {
	*httptest.ResponseRecorder
	trigger string
}

func (p *panicWriter) Write(b []byte) (int, error) {
	if bytes.Contains(b, []byte(p.trigger)) {
		panic("synthetic boom")
	}
	return p.ResponseRecorder.Write(b)
}

// TestPanicProducesOneRecordAndPropagates covers a handler panic before any
// header and one after a partial stream.
func TestPanicProducesOneRecordAndPropagates(t *testing.T) {
	run := func(l *lgServer, w http.ResponseWriter, body string) (panicked any) {
		defer func() { panicked = recover() }()
		req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(body))
		req.Header.Set("x-api-key", testAPIKey)
		l.h.ServeHTTP(w, req)
		return nil
	}
	t.Run("before any header", func(t *testing.T) {
		l := newLG(t, stubOf(func(context.Context, *upstream.Request) (stream.Source, error) { panic("synthetic boom") }))
		if run(l, httptest.NewRecorder(), lgBody) == nil {
			t.Fatal("the panic was swallowed")
		}
		r := l.only(t, "request")
		if r.Val("status") != "500" || r.Val("error_class") != "internal" || r.Val("level") != "ERROR" {
			t.Errorf("panic before header: %v", r.Pairs)
		}
		if strings.Contains(l.buf.String(), "synthetic boom") {
			t.Error("the panic value must not be logged")
		}
	})
	t.Run("after a partial stream", func(t *testing.T) {
		l := newLG(t, okUpstream(t, "Hello"))
		// The commit (200 and message_start) is written first; the panic comes on the
		// first content block.
		w := &panicWriter{ResponseRecorder: httptest.NewRecorder(), trigger: "event: content_block_start"}
		if run(l, w, lgStreamBody) == nil {
			t.Fatal("the panic was swallowed")
		}
		if !strings.Contains(w.Body.String(), "event: message_start") {
			t.Fatalf("the stream had not started when the panic hit: %q", w.Body.String())
		}
		r := l.only(t, "request")
		if r.Val("status") != "200" || r.Val("error_class") != "internal" || r.Val("stream") != "true" {
			t.Errorf("panic after partial stream: %v", r.Pairs)
		}
		if strings.Contains(l.buf.String(), "synthetic boom") {
			t.Error("the panic value must not be logged")
		}
	})
}

// TestAuthFieldsOnTheRequestRecord: the auth_mode, reject reason and class the gate
// chose reach the request record, and the failure limiter's 429 is its own class.
func TestAuthFieldsOnTheRequestRecord(t *testing.T) {
	mode2 := "sk-ant-" + "oat01-" + strings.Repeat("a", 50)
	type tc struct {
		name           string
		hdr            map[string]string
		host, remote   string
		status         int
		mode, reason   string
		class, loopbak string
	}
	cases := []tc{
		{"key accepted", map[string]string{"x-api-key": testAPIKey}, "", "", 200, "api_key", "", "none", "false"},
		{"no credential", map[string]string{}, "", "", 401, "none", "missing", "client_auth", "false"},
		{"unrecognized short token", map[string]string{"Authorization": bearerScheme + "short"}, "", "", 401, "unrecognized", "unrecognized", "client_auth", "false"},
		{"mode 2 accepted", map[string]string{"Authorization": bearerScheme + mode2}, "localhost:8080", "127.0.0.1:5555", 200, "mode2", "", "none", "true"},
		{"mode 2 refused by host", map[string]string{"Authorization": bearerScheme + mode2}, "rebind.example:8080", "127.0.0.1:5555", 401, "mode2", "mode2_host", "client_auth", "true"},
		{"mode 2 refused by origin", map[string]string{"Authorization": bearerScheme + mode2, "Origin": "http://localhost"}, "localhost:8080", "[::1]:5555", 401, "mode2", "mode2_origin", "client_auth", "true"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			l := newLG(t, okUpstream(t, "x"))
			req := httptest.NewRequest("GET", "/v1/models", nil)
			for k, v := range c.hdr {
				req.Header.Set(k, v)
			}
			if c.host != "" {
				req.Host = c.host
			}
			if c.remote != "" {
				req.RemoteAddr = c.remote
			}
			rec := httptest.NewRecorder()
			l.h.ServeHTTP(rec, req)
			r := l.only(t, "request")
			if rec.Code != c.status || r.Val("auth_mode") != c.mode || r.Val("auth_reject_reason") != c.reason ||
				r.Val("error_class") != c.class || r.Val("peer_loopback") != c.loopbak {
				t.Errorf("status=%d record %v", rec.Code, r.Pairs)
			}
			out := l.buf.String()
			if strings.Contains(out, mode2) || strings.Contains(out, testAPIKey) || strings.Contains(out, "short") {
				t.Errorf("a presented credential reached the log: %s", out)
			}
			if strings.Contains(out, "client auth failed") {
				t.Error("a per-request auth warning line must not be written")
			}
		})
	}

	t.Run("failure limiter 429", func(t *testing.T) {
		l := newLG(t, okUpstream(t, "x"), func(c *Config) {
			c.Gate = auth.NewGate([]string{testAPIKey}, auth.WithFailureLimiter(1, 0.0001))
		})
		var last *httptest.ResponseRecorder
		for i := 0; i < 3; i++ {
			last = l.do("GET", "/v1/models", "", map[string]string{})
		}
		if last.Code != 429 {
			t.Fatalf("status = %d, want 429", last.Code)
		}
		recs := l.requests()
		r := recs[len(recs)-1]
		if r.Val("error_class") != "gateway_rate_limited" || r.Val("error_type") != "rate_limit_error" || r.Val("auth_reject_reason") != "missing" {
			t.Errorf("limiter 429: %v", r.Pairs)
		}
	})
}

// TestRequestedModelIsBounded: a hostile model name is escaped and truncated in the
// record and never opens a new log line.
func TestRequestedModelIsBounded(t *testing.T) {
	l := newLG(t, okUpstream(t, "x"))
	hostile := "evil\nevent=request " + strings.Repeat("m", 300)
	l.do("POST", "/v1/messages", lgModelBody(hostile), nil)
	if n := len(l.requests()); n != 1 {
		t.Fatalf("a model name opened extra records: %d request records\n%s", n, l.buf.String())
	}
	if got := l.requests()[0].Val("requested_model"); len(got) != 128 || strings.ContainsAny(got, "\n\x1b") {
		t.Errorf("requested_model = %q (len %d), want 128 printable bytes", got, len(got))
	}
}

// TestUnknownNameWarnIsCapped drives the cap through the server: 64 distinct
// unknown names are WARNed, the 65th emits one cap record, and the request records
// carry the running count of suppressed 404s (-1 on every other request).
func TestUnknownNameWarnIsCapped(t *testing.T) {
	l := newLG(t, okUpstream(t, "x"))
	l.do("POST", "/v1/messages", lgBody, nil)
	if got := l.requests()[0].Val("unknown_names_untracked"); got != "-1" {
		t.Errorf("a request that is not an unknown-name 404 carries %s, want -1", got)
	}
	l.buf.reset()
	for i := 0; i < 70; i++ {
		l.do("POST", "/v1/messages", lgModelBody(fmt.Sprintf("unknown-%d", i)), nil)
	}
	if n := len(obstest.Events(l.buf.String(), "warn_unknown_name")); n != 64 {
		t.Errorf("got %d unknown-name WARNs, want 64", n)
	}
	if n := len(obstest.Events(l.buf.String(), "warn_unknown_name_cap")); n != 1 {
		t.Errorf("got %d cap records, want 1", n)
	}
	recs := l.requests()
	if recs[0].Val("unknown_names_untracked") != "0" || recs[63].Val("unknown_names_untracked") != "0" {
		t.Errorf("under the cap the count is 0, got %s and %s", recs[0].Val("unknown_names_untracked"), recs[63].Val("unknown_names_untracked"))
	}
	if recs[69].Val("unknown_names_untracked") != "6" {
		t.Errorf("after 70 names the suppressed count is 6, got %s", recs[69].Val("unknown_names_untracked"))
	}
	for _, r := range recs {
		if r.Val("error_class") != "model_unknown" || r.Val("status") != "404" {
			t.Fatalf("unknown model: %v", r.Pairs)
		}
	}
}

// TestShutdownBatchRecords: batch items stopped by a server shutdown end canceled
// with error_class=shutdown, and shutdown wins over a batch cancel.
func TestShutdownBatchRecords(t *testing.T) {
	base, shutdown := context.WithCancelCause(context.Background())
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	l := newLG(t, stubOf(func(ctx context.Context, _ *upstream.Request) (stream.Source, error) {
		entered <- struct{}{}
		<-release // the attempt ends only after both cancellations have happened
		return nil, ctx.Err()
	}), func(c *Config) { c.BaseContext = base })

	batch := `{"requests":[{"custom_id":"a","params":` + lgBody + `},{"custom_id":"b","params":` + lgBody + `}]}`
	rec := l.do("POST", "/v1/messages/batches", batch, nil)
	if rec.Code != 200 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	<-entered
	<-entered
	// Batch cancel first, then shutdown: the item records say shutdown.
	l.do("POST", "/v1/messages/batches/"+created.ID+"/cancel", "", nil)
	shutdown(observability.ErrShutdown)
	close(release)
	dctx, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	if err := l.srv.DrainBatches(dctx); err != nil {
		t.Fatalf("drain: %v", err)
	}
	items := obstest.Events(l.buf.String(), "batch_item")
	if len(items) != 2 {
		t.Fatalf("got %d batch_item records, want 2", len(items))
	}
	for _, it := range items {
		if it.Val("result_type") != "canceled" || it.Val("error_class") != "shutdown" || it.Val("upstream_attempts") != "1" {
			t.Errorf("item cancelled by shutdown: %v", it.Pairs)
		}
	}
	for _, c := range obstest.Events(l.buf.String(), "upstream_call") {
		if c.Val("error_class") != "shutdown" {
			t.Errorf("item attempt class = %s, want shutdown", c.Val("error_class"))
		}
	}
}

// TestBatchRecords: three items against
// a stub, where item 0 gets an upstream 4xx, item 1 succeeds and item 2 blocks until
// the batch is cancelled. The cancel is sent only after items 0 and 1 are terminal.
func TestBatchRecords(t *testing.T) {
	blocked := make(chan struct{})
	l := newLG(t, stubOf(func(ctx context.Context, req *upstream.Request) (stream.Source, error) {
		switch firstText(req) {
		case "item-bad":
			return nil, upstream.NewError(upstream.MsgOllama4xx)
		case "item-block":
			close(blocked)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return &stream.SliceSource{Events: textEvents("fine")}, nil
	}))
	item := func(id, text string) string {
		return fmt.Sprintf(`{"custom_id":%q,"params":{"model":"claude-sonnet-4-5","max_tokens":16,"messages":[{"role":"user","content":%q}]}}`, id, text)
	}
	body := `{"requests":[` + item("a", "item-bad") + `,` + item("b", "item-ok") + `,` + item("c", "item-block") + `]}`

	create := l.do("POST", "/v1/messages/batches", body, nil)
	if create.Code != 200 {
		t.Fatalf("create: %d %s", create.Code, create.Body.String())
	}
	var b struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(create.Body.Bytes(), &b)
	createdReqID := create.Header().Get("request-id")
	<-blocked
	// Items run concurrently, so item c can block before a and b have even started,
	// and a batch cancel resolves an unstarted item as canceled with no attempt.
	// Cancel only once a and b are terminal, so the test pins the outcomes it
	// means to: errored, succeeded, and the cancel stopping the one item in flight.
	waitBatchTerminal(t, l.h, b.ID, 1, 1)
	if c := l.do("POST", "/v1/messages/batches/"+b.ID+"/cancel", "", nil); c.Code != 200 {
		t.Fatalf("cancel: %d", c.Code)
	}
	waitBatchEnded(t, l.h, b.ID)

	// One request record per batch API call, none from an item.
	reqs := l.requests()
	if len(reqs) < 2 {
		t.Fatalf("got %d request records", len(reqs))
	}
	creates, cancels := 0, 0
	for _, r := range reqs {
		if r.Val("path") == "/v1/messages" {
			t.Errorf("an item wrote a request record: %v", r.Pairs)
		}
		switch {
		case r.Val("method") == "POST" && r.Val("path") == "/v1/messages/batches":
			creates++
			// The creating call carries no item usage: the items' tokens are on their
			// own batch_item records.
			if r.Val("batch_id") != b.ID || r.Val("input_tokens") != "-1" || r.Val("output_tokens") != "-1" ||
				r.Val("usage_source") != "" || r.Val("upstream_attempts") != "0" {
				t.Errorf("create record: %v", r.Pairs)
			}
			if r.Val(obstest.StampKey()) != createdReqID {
				t.Errorf("create record id %q != header %q", r.Val(obstest.StampKey()), createdReqID)
			}
		case r.Val("method") == "POST" && r.Val("path") == "/v1/messages/batches/"+b.ID+"/cancel":
			cancels++
		case r.Val("method") == "GET" && r.Val("path") == "/v1/messages/batches/"+b.ID:
			// A poll of the retrieve route (the count of polls depends on timing).
		default:
			t.Errorf("a request record that is no batch API call: %v", r.Pairs)
		}
	}
	if creates != 1 || cancels != 1 {
		t.Errorf("got %d create and %d cancel request records, want 1 and 1", creates, cancels)
	}

	// Exactly three batch_item records, indices 0, 1, 2.
	items := obstest.Events(l.buf.String(), "batch_item")
	if len(items) != 3 {
		t.Fatalf("got %d batch_item records, want 3\n%s", len(items), l.buf.String())
	}
	byIdx := map[string]obstest.Record{}
	for _, it := range items {
		obstest.AssertKeys(t, it, obstest.BatchItemKeys, true)
		byIdx[it.Val("batch_item_index")] = it
		if it.Val("batch_id") != b.ID || it.Val(obstest.StampKey()) != createdReqID {
			t.Errorf("item carries batch_id=%s id=%s, want %s and %s", it.Val("batch_id"), it.Val(obstest.StampKey()), b.ID, createdReqID)
		}
	}
	want := map[string][3]string{
		"0": {"errored", "upstream_4xx", "1"},
		"1": {"succeeded", "none", "1"},
		"2": {"canceled", "batch_canceled", "1"},
	}
	for idx, w := range want {
		it, ok := byIdx[idx]
		if !ok {
			t.Fatalf("no record for item %s", idx)
		}
		if it.Val("result_type") != w[0] || it.Val("error_class") != w[1] || it.Val("upstream_attempts") != w[2] {
			t.Errorf("item %s: %v, want result=%s class=%s attempts=%s", idx, it.Pairs, w[0], w[1], w[2])
		}
	}
	if byIdx["1"].Val("input_tokens") == "-1" || byIdx["1"].Val("usage_reported_fields") == "" {
		t.Errorf("a succeeded item carries its own usage: %v", byIdx["1"].Pairs)
	}

	// Item upstream_call records carry the batch id and index; the blocked attempt
	// was cancelled by the batch cancel.
	calls := obstest.Events(l.buf.String(), "upstream_call")
	if len(calls) != 3 {
		t.Fatalf("got %d upstream_call records, want 3", len(calls))
	}
	classByIdx := map[string]string{}
	for _, c := range calls {
		obstest.AssertKeys(t, c, obstest.UpstreamCallKeys, true)
		if c.Val("batch_id") != b.ID || c.Val(obstest.StampKey()) != createdReqID {
			t.Errorf("item upstream_call: %v", c.Pairs)
		}
		classByIdx[c.Val("batch_item_index")] = c.Val("error_class")
	}
	if classByIdx["0"] != "upstream_4xx" || classByIdx["1"] != "none" || classByIdx["2"] != "batch_canceled" {
		t.Errorf("upstream_call classes by index: %v", classByIdx)
	}
}
