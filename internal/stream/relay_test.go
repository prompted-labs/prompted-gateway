package stream_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/stream"
	"github.com/prompted-labs/prompted-gateway/internal/stream/streamtest"
)

// sseEvent is one parsed SSE event of a recorded body.
type sseEvent struct {
	Name string
	Data map[string]any
	Raw  string
}

func parseSSE(t *testing.T, body string) []sseEvent {
	t.Helper()
	var out []sseEvent
	sc := bufio.NewScanner(strings.NewReader(body))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	var name string
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			raw := strings.TrimPrefix(line, "data: ")
			var m map[string]any
			if err := json.Unmarshal([]byte(raw), &m); err != nil {
				t.Fatalf("bad SSE data %q: %v", raw, err)
			}
			out = append(out, sseEvent{Name: name, Data: m, Raw: raw})
		}
	}
	return out
}

func names(evs []sseEvent) []string {
	var out []string
	for _, e := range evs {
		out = append(out, e.Name)
	}
	return out
}

func has(evs []sseEvent, name string) bool {
	for _, e := range evs {
		if e.Name == name {
			return true
		}
	}
	return false
}

// safeRecorder is a recorder whose body can be read while the relay writes.
type safeRecorder struct {
	mu    sync.Mutex
	rec   *httptest.ResponseRecorder
	clock *streamtest.FakeClock // optional: records the (fake) time of each write
	times []time.Time
}

func newSafeRecorder(clk *streamtest.FakeClock) *safeRecorder {
	return &safeRecorder{rec: httptest.NewRecorder(), clock: clk}
}

func (w *safeRecorder) Header() http.Header { return w.rec.Header() }
func (w *safeRecorder) WriteHeader(c int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.rec.WriteHeader(c)
}
func (w *safeRecorder) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.rec.Flush()
}
func (w *safeRecorder) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.clock != nil {
		w.times = append(w.times, w.clock.Now())
	}
	return w.rec.Write(b)
}
func (w *safeRecorder) body() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.rec.Body.String()
}

func (w *safeRecorder) writeTimes() []time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]time.Time(nil), w.times...)
}

type typedErr struct{ msg, class string }

func (e *typedErr) Error() string             { return e.msg }
func (e *typedErr) ErrorClass() string        { return e.class }
func (e *typedErr) UpstreamErrorCode() string { return "" }

func staticOpen(events []stream.Event, final error) stream.OpenFunc {
	return func(ctx context.Context) (stream.Source, error) {
		return &stream.SliceSource{Events: events, Final: final}, nil
	}
}

func textTurn(text string) []stream.Event {
	return []stream.Event{
		{Type: stream.EvBlockStart, Block: stream.BlockText},
		{Type: stream.EvTextDelta, Text: text},
		{Type: stream.EvBlockStop},
		{Type: stream.EvUsage, Usage: stream.Usage{InputTokens: 7, InputReported: true, OutputTokens: 3, OutputReported: true, CacheReadInputTokens: 2, CacheReadInputReported: true}},
		{Type: stream.EvStop, StopReason: "end_turn"},
	}
}

func serve(t *testing.T, events []stream.Event, final error, opts ...stream.RelayOption) (stream.Result, []sseEvent, error) {
	t.Helper()
	rec := httptest.NewRecorder()
	r := stream.NewRelay(append([]stream.RelayOption{stream.WithRelayModel("alias-x"), stream.WithRelayMessageID("msg_1"), stream.WithRelayInputTokens(11)}, opts...)...)
	res, err := r.Serve(context.Background(), rec, staticOpen(events, final))
	return res, parseSSE(t, rec.Body.String()), err
}

func TestRelayTextTurnShape(t *testing.T) {
	res, evs, err := serve(t, textTurn("hello"), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"message_start", "content_block_start", "content_block_delta", "content_block_stop", "message_delta", "message_stop"}
	got := names(evs)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("event names = %v, want %v", got, want)
	}
	ms := evs[0].Data["message"].(map[string]any)
	if ms["model"] != "alias-x" || ms["id"] != "msg_1" {
		t.Fatalf("message_start = %v", ms)
	}
	if ms["usage"].(map[string]any)["input_tokens"].(float64) != 11 {
		t.Fatalf("message_start must carry the gateway estimate, got %v", ms["usage"])
	}
	// The final message_delta carries upstream counts.
	u := evs[4].Data["usage"].(map[string]any)
	if u["input_tokens"].(float64) != 7 || u["output_tokens"].(float64) != 3 || u["cache_read_input_tokens"].(float64) != 2 {
		t.Fatalf("message_delta usage = %v", u)
	}
	if evs[4].Data["delta"].(map[string]any)["stop_reason"] != "end_turn" {
		t.Fatalf("stop_reason = %v", evs[4].Data["delta"])
	}
	if res.Outcome != stream.OutcomeComplete || !res.Committed || res.StopReason != "end_turn" {
		t.Fatalf("result = %+v", res)
	}
	if res.FirstByteMS < 0 || res.FirstSubstantiveMS < res.FirstByteMS || res.DurationMS < res.FirstSubstantiveMS {
		t.Fatalf("timing ordering broken: %+v", res)
	}
}

// Indices are contiguous from 0 in arrival order and blocks never
// interleave; the relay never trusts an upstream index (there is none).
func TestRelayIndicesContiguousNoInterleave(t *testing.T) {
	events := []stream.Event{
		{Type: stream.EvBlockStart, Block: stream.BlockThinking},
		{Type: stream.EvThinkingDelta, Text: "a", TextSource: stream.TextRaw},
		{Type: stream.EvBlockStop},
		{Type: stream.EvBlockStart, Block: stream.BlockText},
		{Type: stream.EvTextDelta, Text: "b"},
		{Type: stream.EvBlockStop},
		{Type: stream.EvBlockStart, Block: stream.BlockToolUse, ToolID: "call_1", ToolName: "t"},
		{Type: stream.EvToolInputDelta, Text: `{"x":`},
		{Type: stream.EvToolInputDelta, Text: `1}`},
		{Type: stream.EvBlockStop},
		{Type: stream.EvStop, StopReason: "tool_use"},
	}
	res, evs, err := serve(t, events, nil)
	if err != nil {
		t.Fatal(err)
	}
	var starts, stops []int
	open := -1
	for _, e := range evs {
		idx := -1
		if v, ok := e.Data["index"].(float64); ok {
			idx = int(v)
		}
		switch e.Name {
		case "content_block_start":
			if open != -1 {
				t.Fatalf("block %d started while %d open (interleave)", idx, open)
			}
			open = idx
			starts = append(starts, idx)
		case "content_block_delta":
			if idx != open {
				t.Fatalf("delta for index %d while %d open", idx, open)
			}
		case "content_block_stop":
			if idx != open {
				t.Fatalf("stop for index %d while %d open", idx, open)
			}
			open = -1
			stops = append(stops, idx)
		}
	}
	for i, s := range starts {
		if s != i {
			t.Fatalf("indices not contiguous from 0: %v", starts)
		}
	}
	if len(stops) != 3 || res.ToolCalls != 1 || res.ThinkingBlocks != 1 {
		t.Fatalf("stops=%v result=%+v", stops, res)
	}
	// The interleave case: a second BlockStart while one is open is a protocol
	// error, not a silently reordered stream.
	bad := []stream.Event{
		{Type: stream.EvBlockStart, Block: stream.BlockText},
		{Type: stream.EvBlockStart, Block: stream.BlockText},
		{Type: stream.EvStop, StopReason: "end_turn"},
	}
	res, evs, _ = serve(t, bad, nil)
	if has(evs, "message_stop") || !has(evs, "error") || res.ErrorClass != "upstream_protocol" {
		t.Fatalf("interleave must end in a protocol error without message_stop: %v %+v", names(evs), res)
	}
}

// No block kind is emitted without a BlockStart.
func TestRelayNeverInventsBlocks(t *testing.T) {
	cases := map[string][]stream.Event{
		"text delta with no block":    {{Type: stream.EvTextDelta, Text: "x"}, {Type: stream.EvStop, StopReason: "end_turn"}},
		"thinking delta in text":      {{Type: stream.EvBlockStart, Block: stream.BlockText}, {Type: stream.EvThinkingDelta, Text: "x"}},
		"tool delta in text":          {{Type: stream.EvBlockStart, Block: stream.BlockText}, {Type: stream.EvToolInputDelta, Text: "{}"}},
		"stop with an open block":     {{Type: stream.EvBlockStart, Block: stream.BlockText}, {Type: stream.EvStop, StopReason: "end_turn"}},
		"block stop with none open":   {{Type: stream.EvBlockStop}, {Type: stream.EvStop, StopReason: "end_turn"}},
		"tool block without an id":    {{Type: stream.EvBlockStart, Block: stream.BlockToolUse, ToolName: "t"}},
		"material on a text block":    {{Type: stream.EvBlockStart, Block: stream.BlockText}, {Type: stream.EvReasoningMaterial, Material: stream.SealedMaterial("m")}},
		"redacted block no material":  {{Type: stream.EvBlockStart, Block: stream.BlockRedactedThinking}},
		"thinking delta after sealed": {{Type: stream.EvBlockStart, Block: stream.BlockThinking}, {Type: stream.EvReasoningMaterial, Material: stream.SealedMaterial("m")}, {Type: stream.EvThinkingDelta, Text: "late"}},
		"invalid event":               {{Type: stream.EvInvalid}},
	}
	for name, events := range cases {
		t.Run(name, func(t *testing.T) {
			res, evs, _ := serve(t, events, nil)
			if has(evs, "message_stop") {
				t.Fatalf("message_stop written: %v", names(evs))
			}
			if !has(evs, "error") || res.Outcome != stream.OutcomeUpstreamError || res.ErrorClass != "upstream_protocol" {
				t.Fatalf("want in-stream protocol error, got %v %+v", names(evs), res)
			}
		})
	}
}

// EOF without a terminal event never yields message_stop.
func TestRelayEOFWithoutStopNeverClean(t *testing.T) {
	events := []stream.Event{
		{Type: stream.EvBlockStart, Block: stream.BlockText},
		{Type: stream.EvTextDelta, Text: "partial"},
	}
	res, evs, err := serve(t, events, nil)
	if err != nil {
		t.Fatal(err)
	}
	if has(evs, "message_stop") || has(evs, "message_delta") {
		t.Fatalf("clean close synthesized after truncation: %v", names(evs))
	}
	last := evs[len(evs)-1]
	if last.Name != "error" {
		t.Fatalf("want a trailing error event, got %v", names(evs))
	}
	if res.ErrorClass != "upstream_truncated" || res.Outcome != stream.OutcomeUpstreamError {
		t.Fatalf("result = %+v", res)
	}
	// A typed error from the source is rendered, and a raw Go error is not.
	_, evs, _ = serve(t, nil, &typedErr{"closed message", "upstream_timeout"})
	if !strings.Contains(evs[len(evs)-1].Raw, "closed message") {
		t.Fatalf("typed error not rendered: %s", evs[len(evs)-1].Raw)
	}
	res, evs, _ = serve(t, nil, errors.New("dial tcp 10.0.0.1: SENTINEL-RAW"))
	if strings.Contains(evs[len(evs)-1].Raw, "SENTINEL-RAW") || res.ErrorClass != "internal" {
		t.Fatalf("raw Go error reached the client: %s %+v", evs[len(evs)-1].Raw, res)
	}
}

// redacted_thinking carries data in content_block_start; signature_delta
// follows the last thinking_delta and precedes content_block_stop; multi-part
// summaries give one block per part with the seal on the last.
func TestRelayReasoningWire(t *testing.T) {
	events := []stream.Event{
		{Type: stream.EvBlockStart, Block: stream.BlockThinking},
		{Type: stream.EvThinkingDelta, Text: "part one", TextSource: stream.TextUpstreamSummary},
		{Type: stream.EvBlockStop},
		{Type: stream.EvBlockStart, Block: stream.BlockThinking},
		{Type: stream.EvThinkingDelta, Text: "part ", TextSource: stream.TextUpstreamSummary},
		{Type: stream.EvThinkingDelta, Text: "two", TextSource: stream.TextUpstreamSummary},
		{Type: stream.EvReasoningMaterial, Material: stream.SealedMaterial("pgw1.test.AAAA")},
		{Type: stream.EvBlockStop},
		{Type: stream.EvBlockStart, Block: stream.BlockRedactedThinking, Material: stream.SealedMaterial("pgw1.test.BBBB")},
		{Type: stream.EvBlockStop},
		{Type: stream.EvStop, StopReason: "end_turn"},
	}
	res, evs, err := serve(t, events, nil)
	if err != nil {
		t.Fatal(err)
	}
	var seq []string
	for _, e := range evs {
		switch e.Name {
		case "content_block_start":
			cb := e.Data["content_block"].(map[string]any)
			s := "start:" + cb["type"].(string)
			if cb["type"] == "redacted_thinking" {
				s += ":" + cb["data"].(string)
			}
			if cb["type"] == "thinking" {
				if _, has := cb["signature"]; has {
					t.Fatal("thinking block start must carry no signature field")
				}
			}
			seq = append(seq, s)
		case "content_block_delta":
			d := e.Data["delta"].(map[string]any)
			seq = append(seq, d["type"].(string))
		case "content_block_stop":
			seq = append(seq, "stop")
		}
	}
	want := "start:thinking,thinking_delta,stop," +
		"start:thinking,thinking_delta,thinking_delta,signature_delta,stop," +
		"start:redacted_thinking:pgw1.test.BBBB,stop"
	if strings.Join(seq, ",") != want {
		t.Fatalf("wire sequence\n got %s\nwant %s", strings.Join(seq, ","), want)
	}
	if res.ThinkingBlocks != 3 || res.SealedBlocks != 2 {
		t.Fatalf("counts = %+v", res)
	}
}

// A failure before the first substantive event is an HTTP error status:
// the relay writes nothing and hands the error back.
func TestRelayPreCommitFailureWritesNothing(t *testing.T) {
	rec := httptest.NewRecorder()
	failure := &typedErr{"Ollama has no model m", "upstream_4xx"}
	r := stream.NewRelay()
	res, err := r.Serve(context.Background(), rec, func(ctx context.Context) (stream.Source, error) { return nil, failure })
	if !errors.Is(err, failure) {
		t.Fatalf("err = %v", err)
	}
	if rec.Body.Len() != 0 || rec.Code != 200 || len(rec.Header()) != 0 {
		t.Fatalf("relay wrote on a pre-commit failure: code=%d body=%q headers=%v", rec.Code, rec.Body.String(), rec.Header())
	}
	if res.Committed || res.Outcome != stream.OutcomeRefused || res.ErrorClass != "upstream_4xx" {
		t.Fatalf("result = %+v", res)
	}
}

type noFlush struct{ http.ResponseWriter }

func TestRelayRefusesNonFlushableBeforeOpening(t *testing.T) {
	opened := false
	r := stream.NewRelay()
	_, err := r.Serve(context.Background(), noFlush{httptest.NewRecorder()}, func(context.Context) (stream.Source, error) {
		opened = true
		return nil, io.EOF
	})
	if !errors.Is(err, stream.ErrNotFlushable) || opened {
		t.Fatalf("err=%v opened=%v", err, opened)
	}
}

// chanSource is a Source whose events the test releases by hand.
type chanSource struct {
	ch     chan stream.Event
	cancel chan struct{}
	once   sync.Once
	closed chan struct{}
}

func newChanSource() *chanSource {
	return &chanSource{ch: make(chan stream.Event, 16), closed: make(chan struct{})}
}

func (c *chanSource) Next() (stream.Event, error) {
	select {
	case ev := <-c.ch:
		return ev, nil
	case <-c.closed:
		return stream.Event{}, errors.New("closed")
	}
}

func (c *chanSource) Close() error { c.once.Do(func() { close(c.closed) }); return nil }

// Streamed: with the deadline at 5 s, a 7 s pre-substantive silence
// commits at 5 s (200 + message_start), and during 20 s of post-commit silence
// the client gets at least two pings with no gap above 8 s.
func TestRelayCommitDeadlineAndPings(t *testing.T) {
	clk := streamtest.NewFakeClock()
	rec := newSafeRecorder(clk)
	release := make(chan stream.Source)
	r := stream.NewRelay(stream.WithRelayClock(clk), stream.WithCommitDeadline(5*time.Second), stream.WithRelayModel("m"), stream.WithRelayMessageID("msg_1"))
	type out struct {
		res stream.Result
		err error
	}
	done := make(chan out, 1)
	go func() {
		res, err := r.Serve(context.Background(), rec, func(ctx context.Context) (stream.Source, error) {
			select {
			case s := <-release:
				return s, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
		done <- out{res, err}
	}()
	if !clk.BlockUntilArmed(1) {
		t.Fatal("commit timer never armed")
	}
	clk.Advance(4900 * time.Millisecond)
	if rec.body() != "" {
		t.Fatalf("wrote before the deadline: %q", rec.body())
	}
	clk.Advance(200 * time.Millisecond) // 5.1 s
	waitFor(t, func() bool { return strings.Contains(rec.body(), "message_start") })
	committedAt := rec.writeTimes()[0]
	if d := committedAt.Sub(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)); d != 5*time.Second {
		t.Fatalf("committed at %v, want 5s", d)
	}
	// 7 s after start, still silent upstream: only message_start so far.
	clk.Advance(1900 * time.Millisecond)
	// Now 20 s of post-commit silence.
	clk.BlockUntilArmed(1)
	clk.Advance(20 * time.Second)
	evs := parseSSE(t, rec.body())
	pings := 0
	for _, e := range evs {
		if e.Name == "ping" {
			pings++
		}
	}
	if pings < 2 {
		t.Fatalf("pings = %d, want >= 2 in 20 s of silence", pings)
	}
	times := rec.writeTimes()
	for i := 1; i < len(times); i++ {
		if gap := times[i].Sub(times[i-1]); gap > 8*time.Second {
			t.Fatalf("gap between client writes %v exceeds 8s", gap)
		}
	}
	// The upstream finally opens; the stream completes after commit.
	src := &stream.SliceSource{Events: textTurn("late")}
	release <- src
	got := <-done
	if got.err != nil || got.res.Outcome != stream.OutcomeComplete {
		t.Fatalf("result = %+v err=%v", got.res, got.err)
	}
	final := parseSSE(t, rec.body())
	if !has(final, "message_stop") || names(final)[0] != "message_start" {
		t.Fatalf("events = %v", names(final))
	}
}

// No deadline (the non-streamed equivalent has no Relay at all): a relay
// with the deadline disabled does not commit on silence.
func TestRelayWithoutDeadlineDoesNotCommit(t *testing.T) {
	clk := streamtest.NewFakeClock()
	rec := newSafeRecorder(nil)
	release := make(chan stream.Source)
	r := stream.NewRelay(stream.WithRelayClock(clk))
	go func() {
		_, _ = r.Serve(context.Background(), rec, func(ctx context.Context) (stream.Source, error) {
			select {
			case s := <-release:
				return s, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
	}()
	time.Sleep(20 * time.Millisecond)
	clk.Advance(60 * time.Second)
	time.Sleep(20 * time.Millisecond)
	if rec.body() != "" {
		t.Fatalf("committed with no deadline: %q", rec.body())
	}
	release <- &stream.SliceSource{Events: textTurn("x")}
}

// An open that fails AFTER the deadline committed is an in-stream error with no
// message_stop.
func TestRelayOpenFailureAfterCommitIsInStreamError(t *testing.T) {
	clk := streamtest.NewFakeClock()
	rec := newSafeRecorder(nil)
	fail := make(chan error)
	r := stream.NewRelay(stream.WithRelayClock(clk), stream.WithCommitDeadline(5*time.Second))
	done := make(chan stream.Result, 1)
	go func() {
		res, err := r.Serve(context.Background(), rec, func(ctx context.Context) (stream.Source, error) {
			return nil, <-fail
		})
		if err != nil {
			t.Errorf("handled in-stream failure must not return an error: %v", err)
		}
		done <- res
	}()
	clk.BlockUntilArmed(1)
	clk.Advance(5 * time.Second)
	waitFor(t, func() bool { return strings.Contains(rec.body(), "message_start") })
	fail <- &typedErr{"closed timeout message", "upstream_timeout"}
	res := <-done
	evs := parseSSE(t, rec.body())
	if has(evs, "message_stop") || !has(evs, "error") {
		t.Fatalf("events = %v", names(evs))
	}
	if res.Outcome != stream.OutcomeTimeout || !res.Committed {
		t.Fatalf("result = %+v", res)
	}
}

// Relay side: a client disconnect cancels the open and the source.
func TestRelayClientDisconnectCancelsUpstream(t *testing.T) {
	rec := newSafeRecorder(nil)
	src := newChanSource()
	ctx, cancel := context.WithCancel(context.Background())
	opened := make(chan context.Context, 1)
	r := stream.NewRelay()
	type out struct {
		res stream.Result
		err error
	}
	done := make(chan out, 1)
	go func() {
		res, err := r.Serve(ctx, rec, func(c context.Context) (stream.Source, error) {
			opened <- c
			return src, nil
		})
		done <- out{res, err}
	}()
	upCtx := <-opened
	waitFor(t, func() bool { return strings.Contains(rec.body(), "message_start") })
	start := time.Now()
	cancel()
	got := <-done
	if time.Since(start) > time.Second {
		t.Fatalf("disconnect took %v", time.Since(start))
	}
	if upCtx.Err() == nil {
		t.Fatal("upstream context was not cancelled")
	}
	select {
	case <-src.closed:
	default:
		t.Fatal("source was not closed")
	}
	if got.res.Outcome != stream.OutcomeClientDisconnect || got.res.ErrorClass != "client_disconnect" || !errors.Is(got.err, context.Canceled) {
		t.Fatalf("result = %+v err=%v", got.res, got.err)
	}
	// Server shutdown wins over disconnect when the base context is cancelled.
	base, stop := context.WithCancel(context.Background())
	rc, cancel2 := context.WithCancel(base)
	r2 := stream.NewRelay(stream.WithShutdownContext(base))
	src2 := newChanSource()
	done2 := make(chan stream.Result, 1)
	go func() {
		res, _ := r2.Serve(rc, newSafeRecorder(nil), func(context.Context) (stream.Source, error) { return src2, nil })
		done2 <- res
	}()
	time.Sleep(20 * time.Millisecond)
	stop()
	cancel2()
	if res := <-done2; res.Outcome != stream.OutcomeShutdown || res.ErrorClass != "shutdown" {
		t.Fatalf("shutdown result = %+v", res)
	}
}

func TestParseCommitDeadline(t *testing.T) {
	ok := map[string]time.Duration{"": 45 * time.Second, "5": 5 * time.Second, "45": 45 * time.Second, "240": 240 * time.Second}
	for in, want := range ok {
		if got, err := stream.ParseCommitDeadline(in); err != nil || got != want {
			t.Errorf("ParseCommitDeadline(%q) = %v, %v", in, got, err)
		}
	}
	for _, in := range []string{"4", "241", "0", "-1", "abc", "4.5", " 45", "45s"} {
		if _, err := stream.ParseCommitDeadline(in); err == nil {
			t.Errorf("ParseCommitDeadline(%q) accepted", in)
		}
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("condition not reached")
}
