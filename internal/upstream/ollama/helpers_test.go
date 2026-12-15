package ollama

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/stream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// ---- SSE fixture builders (shapes verified on a real daemon) ----

func ev(name, data string) string { return "event: " + name + "\ndata: " + data + "\n\n" }

const (
	evMsgStart = `{"type":"message_start","message":{"id":"msg_x","type":"message","role":"assistant","model":"qwen3:4b","content":null,"usage":{"input_tokens":28769,"output_tokens":1}}}`
	evPing     = `{"type":"ping"}`
)

func msgStart() string { return ev("message_start", evMsgStart) }
func ping() string     { return ev("ping", evPing) }

func textStart(i int) string {
	return ev("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"text","text":""}}`, i))
}

func textDelta(i int, s string) string {
	return ev("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"text_delta","text":%q}}`, i, s))
}

func thinkStart(i int) string {
	return ev("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"thinking","thinking":""}}`, i))
}

func thinkDelta(i int, s string) string {
	return ev("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"thinking_delta","thinking":%q}}`, i, s))
}

func toolStart(i int, id, name string) string {
	return ev("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"tool_use","id":%q,"name":%q,"input":{}}}`, i, id, name))
}

func jsonDelta(i int, partial string) string {
	return ev("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"input_json_delta","partial_json":%q}}`, i, partial))
}

func blockStop(i int) string {
	return ev("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, i))
}

func msgDelta(stop string, usage string) string {
	st := "null"
	if stop != "" {
		st = fmt.Sprintf("%q", stop)
	}
	u := ""
	if usage != "" {
		u = `,"usage":` + usage
	}
	return ev("message_delta", fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":%s}%s}`, st, u))
}

func msgStop() string { return ev("message_stop", `{"type":"message_stop"}`) }

// okStream is the smallest complete stream: one text block and a clean end.
func okStream() string {
	return msgStart() + textStart(0) + textDelta(0, "hi") + blockStop(0) +
		msgDelta("end_turn", `{"input_tokens":7,"output_tokens":3}`) + msgStop()
}

// ---- stub servers and adapters ----

func sseHandler(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, body)
	}
}

// counted wraps h and counts requests.
func counted(n *atomic.Int64, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		h(w, r)
	}
}

func newStub(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	// The handler reads the request body first: the server only notices a client
	// disconnect (and cancels r.Context()) once the body has been consumed.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The native overlay reads are not the inference call: answer them with a
		// 404 (overlay unknown, the request passes through) so a test handler sees
		// the POST /v1/messages it was written for. Overlay behaviour is tested
		// against newDaemon.
		if strings.HasSuffix(r.URL.Path, pathTags) || strings.HasSuffix(r.URL.Path, pathPS) {
			http.NotFound(w, r)
			return
		}
		b, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(b))
		h(w, r)
	}))
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
	})
	return srv
}

func newAdapterAt(t *testing.T, rawBase string, mod func(*Config)) *Adapter {
	t.Helper()
	b, err := ParseBaseURL(rawBase)
	if err != nil {
		t.Fatalf("ParseBaseURL(%q): %v", rawBase, err)
	}
	cfg := Config{BaseURL: b, Version: "9.9.9-test"}
	if mod != nil {
		mod(&cfg)
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func newAdapter(t *testing.T, srv *httptest.Server, mod func(*Config)) *Adapter {
	t.Helper()
	return newAdapterAt(t, srv.URL, mod)
}

// simpleReq is a minimal canonical request on the upstream model "qwen3:4b".
func simpleReq() *upstream.Request {
	return &upstream.Request{
		RequestedModel: "claude-pgw-local",
		Route:          upstream.Route{Kind: upstream.KindOllama, Model: "qwen3:4b", Via: upstream.ViaAlias},
		MaxTokens:      64,
		Messages: []upstream.Message{{
			Role: upstream.RoleUser, Content: []upstream.Block{{Type: upstream.BlockText, Text: "hi"}},
		}},
		Stream: true,
	}
}

// drain reads src to its end, returning every event and the terminal error
// (nil when the end was io.EOF).
func drain(src stream.Source) ([]stream.Event, error) {
	var evs []stream.Event
	for {
		ev, err := src.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return evs, nil
			}
			return evs, err
		}
		evs = append(evs, ev)
		if len(evs) > 10000 {
			return evs, errors.New("test: runaway stream")
		}
	}
}

func openAndDrain(t *testing.T, a *Adapter) ([]stream.Event, error) {
	t.Helper()
	src, err := a.Open(context.Background(), simpleReq())
	if err != nil {
		return nil, err
	}
	defer src.Close()
	return drain(src)
}

func mustUpErr(t *testing.T, err error) *upstream.Error {
	t.Helper()
	ue, ok := upstream.AsError(err)
	if !ok {
		t.Fatalf("want *upstream.Error, got %T %v", err, err)
	}
	return ue
}

func types(evs []stream.Event) []stream.EventType {
	out := make([]stream.EventType, len(evs))
	for i, e := range evs {
		out[i] = e.Type
	}
	return out
}

func textOf(evs []stream.Event, typ stream.EventType) string {
	var sb strings.Builder
	for _, e := range evs {
		if e.Type == typ {
			sb.WriteString(e.Text)
		}
	}
	return sb.String()
}

func count(evs []stream.Event, typ stream.EventType) int {
	n := 0
	for _, e := range evs {
		if e.Type == typ {
			n++
		}
	}
	return n
}

// deadAddr returns a loopback host:port nothing listens on.
func deadAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

// leakCheck records the goroutine count and returns a func that fails the test
// when the count has not settled back to it within 3 s. Call it AFTER closing
// every server the test opened.
func leakCheck(t *testing.T) func() {
	t.Helper()
	base := runtime.NumGoroutine()
	return func() {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			if n := runtime.NumGoroutine(); n <= base {
				return
			}
			if time.Now().After(deadline) {
				buf := make([]byte, 1<<16)
				buf = buf[:runtime.Stack(buf, true)]
				t.Fatalf("goroutine leak: %d now vs %d before\n%s", runtime.NumGoroutine(), base, buf)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// resultOf runs f in a goroutine and returns a channel of its outcome.
type openResult struct {
	src stream.Source
	err error
}

func openAsync(a *Adapter, ctx context.Context, req *upstream.Request) <-chan openResult {
	ch := make(chan openResult, 1)
	go func() {
		s, err := a.Open(ctx, req)
		ch <- openResult{s, err}
	}()
	return ch
}

func settle() { time.Sleep(40 * time.Millisecond) }
