package ollama

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/envelope"
	"github.com/prompted-labs/prompted-gateway/internal/stream"
	"github.com/prompted-labs/prompted-gateway/internal/stream/streamtest"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

const sentinel = "SENTINEL-4f9a-upstream-text"

func TestThinkingOffDropsUpstreamThinkingBlock(t *testing.T) {
	// Shape of a qwen3-style stream: thinking, text, tool_use.
	body := msgStart() +
		thinkStart(0) + thinkDelta(0, "let me ") + thinkDelta(0, "think") + blockStop(0) +
		textStart(1) + textDelta(1, "Hello ") + textDelta(1, "world") + blockStop(1) +
		toolStart(2, "call_ab12cd34", "get_time") + jsonDelta(2, `{"tz":"UTC"}`) + blockStop(2) +
		msgDelta("tool_use", `{"input_tokens":20,"output_tokens":55,"cache_read_input_tokens":11}`) + msgStop()
	srv := newStub(t, sseHandler(body))
	a := newAdapter(t, srv, nil) // the request carries no thinking config
	evs, err := openAndDrain(t, a)
	if err != nil {
		t.Fatal(err)
	}
	want := []stream.EventType{
		stream.EvBlockStart, stream.EvTextDelta, stream.EvTextDelta, stream.EvBlockStop,
		stream.EvBlockStart, stream.EvToolInputDelta, stream.EvBlockStop,
		stream.EvUsage, stream.EvStop,
	}
	got := types(evs)
	if len(got) != len(want) {
		t.Fatalf("events %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("events %v, want %v", got, want)
		}
	}
	for _, e := range evs {
		if e.Type == stream.EvThinkingDelta || (e.Type == stream.EvBlockStart && e.Block == stream.BlockThinking) {
			t.Fatalf("a thinking event reached the client side: %+v", e)
		}
		if strings.Contains(e.Text, "think") {
			t.Fatalf("thinking text leaked: %+v", e)
		}
	}
	if textOf(evs, stream.EvTextDelta) != "Hello world" {
		t.Errorf("text %q", textOf(evs, stream.EvTextDelta))
	}
	tool := evs[4]
	if tool.ToolID != "call_ab12cd34" || tool.ToolName != "get_time" || evs[5].Text != `{"tz":"UTC"}` {
		t.Errorf("tool %+v %+v", tool, evs[5])
	}
	u := evs[7].Usage
	if u.InputTokens != 20 || u.OutputTokens != 55 || u.CacheReadInputTokens != 11 ||
		!u.InputReported || !u.OutputReported || !u.CacheReadInputReported {
		t.Errorf("usage altered: %+v", u)
	}
	if evs[8].StopReason != "tool_use" {
		t.Errorf("stop %q", evs[8].StopReason)
	}
}

func TestBaseURLAndHeaders(t *testing.T) {
	t.Run("ParseBaseURL accepts", func(t *testing.T) {
		for _, tc := range []struct{ in, hostPort, str, msgURL string }{
			{"", "127.0.0.1:11434", "http://127.0.0.1:11434", "http://127.0.0.1:11434/v1/messages"},
			{"  ", "127.0.0.1:11434", "http://127.0.0.1:11434", "http://127.0.0.1:11434/v1/messages"},
			{"http://localhost:11434/", "localhost:11434", "http://localhost:11434", "http://localhost:11434/v1/messages"},
			{"https://ollama.internal", "ollama.internal:443", "https://ollama.internal:443", "https://ollama.internal:443/v1/messages"},
			{"http://box", "box:80", "http://box:80", "http://box:80/v1/messages"},
			{"http://[::1]:11434", "[::1]:11434", "http://[::1]:11434", "http://[::1]:11434/v1/messages"},
			{"HTTP://Host:1/ollama/", "Host:1", "http://Host:1/ollama", "http://Host:1/ollama/v1/messages"},
			{"http://h:2/a/b//", "h:2", "http://h:2/a/b", "http://h:2/a/b/v1/messages"},
		} {
			b, err := ParseBaseURL(tc.in)
			if err != nil {
				t.Errorf("%q: %v", tc.in, err)
				continue
			}
			if b.HostPort() != tc.hostPort || b.String() != tc.str || b.MessagesURL() != tc.msgURL {
				t.Errorf("%q: hostport=%q string=%q url=%q", tc.in, b.HostPort(), b.String(), b.MessagesURL())
			}
			if strings.HasSuffix(b.MessagesURL(), "/") {
				t.Errorf("%q: trailing slash in %q", tc.in, b.MessagesURL())
			}
		}
	})

	t.Run("ParseBaseURL refuses and never echoes", func(t *testing.T) {
		secrets := []string{"s3cr3t-pass", "s3cr3t-key", "s3cr3t-frag"}
		for _, tc := range []string{
			"http://user:" + secrets[0] + "@127.0.0.1:11434",
			"http://" + secrets[0] + "@127.0.0.1:11434",
			"http://@127.0.0.1:11434",
			"http://127.0.0.1:11434?key=" + secrets[1],
			"http://127.0.0.1:11434/?",
			"http://127.0.0.1:11434/v1?x=1",
			"http://127.0.0.1:11434#" + secrets[2],
			"http://127.0.0.1:11434/#",
			"ftp://127.0.0.1:11434",
			"localhost:11434",
			"127.0.0.1:11434",
			"http://",
			"http:///path",
			"http://127.0.0.1:0",
			"http://127.0.0.1:99999",
			"http://127.0.0.1:abc",
			"://nope",
			"http://exa mple.com",
		} {
			_, err := ParseBaseURL(tc)
			if err == nil {
				t.Errorf("%q accepted", tc)
				continue
			}
			for _, s := range secrets {
				if strings.Contains(err.Error(), s) {
					t.Errorf("%q: error echoes %q: %v", tc, s, err)
				}
			}
			if strings.Contains(err.Error(), "127.0.0.1") {
				t.Errorf("%q: error echoes the address: %v", tc, err)
			}
		}
	})

	t.Run("request path is exactly /v1/messages, with and without a base path", func(t *testing.T) {
		var mu sync.Mutex
		var paths []string
		srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			paths = append(paths, r.Method+" "+r.URL.RequestURI())
			mu.Unlock()
			sseHandler(okStream())(w, r)
		})
		for _, base := range []string{srv.URL, srv.URL + "/", srv.URL + "/ollama/"} {
			a := newAdapterAt(t, base, nil)
			if _, err := openAndDrain(t, a); err != nil {
				t.Fatal(err)
			}
		}
		want := []string{"POST /v1/messages", "POST /v1/messages", "POST /ollama/v1/messages"}
		mu.Lock()
		defer mu.Unlock()
		for i := range want {
			if paths[i] != want[i] {
				t.Errorf("path %d = %q, want %q", i, paths[i], want[i])
			}
		}
	})

	t.Run("redirects are refused: a 307 is a protocol error and nothing is followed", func(t *testing.T) {
		var hits atomic.Int64
		srv := newStub(t, counted(&hits, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/v1/messages", http.StatusTemporaryRedirect)
		}))
		a := newAdapter(t, srv, nil)
		_, err := a.Open(context.Background(), simpleReq())
		ue := mustUpErr(t, err)
		if ue.MessageID() != upstream.MsgOllamaProtocol || ue.Class != upstream.ClassUpstreamProtocol {
			t.Fatalf("got %q %q", ue.MessageID(), ue.Class)
		}
		if n := hits.Load(); n != 1 {
			t.Fatalf("daemon saw %d requests; a redirect was followed", n)
		}
	})

	t.Run("static header set, nothing from a client, no credential", func(t *testing.T) {
		var mu sync.Mutex
		var got http.Header
		srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			got = r.Header.Clone()
			mu.Unlock()
			sseHandler(okStream())(w, r)
		})
		a := newAdapter(t, srv, nil)
		req := simpleReq()
		req.RequestID = "req_secret_correlation"
		if _, err := a.Open(context.Background(), req); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		var keys []string
		for k := range got {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		// Content-Length is the transport's framing of the body; Connection is
		// the hop-by-hop header of the one-connection-per-call transport.
		want := []string{"Accept", "Anthropic-Version", "Connection", "Content-Length", "Content-Type", "User-Agent"}
		if strings.Join(keys, ",") != strings.Join(want, ",") {
			t.Fatalf("header set %v, want %v", keys, want)
		}
		for k, v := range map[string]string{
			"Content-Type": "application/json", "Accept": "text/event-stream",
			"User-Agent": "prompted-gateway/9.9.9-test", "Anthropic-Version": "2023-06-01",
		} {
			if got.Get(k) != v {
				t.Errorf("%s = %q, want %q", k, got.Get(k), v)
			}
		}
		if got.Get("Authorization") != "" || got.Get("X-Api-Key") != "" || got.Get("Anthropic-Beta") != "" {
			t.Errorf("credential or client header present: %v", got)
		}
	})

	t.Run("messages echo only host:port", func(t *testing.T) {
		addr := deadAddr(t)
		a := newAdapterAt(t, "http://"+addr+"/some/base/", nil)
		_, err := a.Open(context.Background(), simpleReq())
		ue := mustUpErr(t, err)
		if ue.MessageID() != upstream.MsgOllamaUnreachable || !strings.Contains(ue.Msg, addr) {
			t.Fatalf("got %q %q", ue.MessageID(), ue.Msg)
		}
		for _, bad := range []string{"http://", "/some/base", "dial", "connection refused", "tcp"} {
			if strings.Contains(ue.Msg, bad) {
				t.Errorf("message echoes %q: %s", bad, ue.Msg)
			}
		}
		if a.HostPort() != addr {
			t.Errorf("HostPort %q", a.HostPort())
		}
	})

	t.Run("a sentinel in an upstream error body never reaches an error", func(t *testing.T) {
		for _, status := range []int{400, 401, 404, 429, 500, 503} {
			srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"`+sentinel+`"}}`)
			})
			a := newAdapter(t, srv, nil)
			_, err := a.Open(context.Background(), simpleReq())
			ue := mustUpErr(t, err)
			for _, s := range []string{ue.Msg, ue.Error(), ue.Code, string(ue.Type)} {
				if strings.Contains(s, sentinel) {
					t.Fatalf("status %d: sentinel in %q", status, s)
				}
			}
			if ue.Unwrap().Error() != ue.Msg {
				t.Errorf("status %d: unwrap differs", status)
			}
		}
		// The same sentinel inside a 200 SSE error event, and in-stream.
		for _, prefix := range []string{"", msgStart() + textStart(0) + textDelta(0, "partial")} {
			body := prefix + ev("error", `{"type":"error","error":{"type":"api_error","message":"`+sentinel+`"}}`)
			srv := newStub(t, sseHandler(body))
			a := newAdapter(t, srv, nil)
			_, err := openAndDrain(t, a)
			ue := mustUpErr(t, err)
			if strings.Contains(ue.Msg, sentinel) || strings.Contains(ue.Code, sentinel) {
				t.Fatalf("sentinel in %+v", ue)
			}
		}
	})
}

func TestOllamaTruncationNeverClean(t *testing.T) {
	assertNoStop := func(t *testing.T, evs []stream.Event) {
		t.Helper()
		for _, e := range evs {
			if e.Type == stream.EvStop {
				t.Fatalf("a terminal EvStop was synthesized: %+v", e)
			}
		}
	}
	t.Run("EOF with no message_stop after commit", func(t *testing.T) {
		srv := newStub(t, sseHandler(msgStart()+textStart(0)+textDelta(0, "partial")+blockStop(0)+
			msgDelta("end_turn", `{"input_tokens":1,"output_tokens":1}`)))
		a := newAdapter(t, srv, nil)
		evs, err := openAndDrain(t, a)
		ue := mustUpErr(t, err)
		if ue.MessageID() != upstream.MsgOllamaTruncated || ue.Class != upstream.ClassUpstreamTruncated {
			t.Fatalf("got %q %q", ue.MessageID(), ue.Class)
		}
		assertNoStop(t, evs)
		if textOf(evs, stream.EvTextDelta) != "partial" {
			t.Errorf("events before the error were lost: %v", evs)
		}
	})
	t.Run("EOF before any substantive event is an Open error", func(t *testing.T) {
		srv := newStub(t, sseHandler(msgStart()+ping()))
		a := newAdapter(t, srv, nil)
		_, err := a.Open(context.Background(), simpleReq())
		if ue := mustUpErr(t, err); ue.MessageID() != upstream.MsgOllamaTruncated {
			t.Fatalf("got %q", ue.MessageID())
		}
	})
	t.Run("message_stop with no stop reason", func(t *testing.T) {
		for name, body := range map[string]string{
			"no message_delta":   msgStart() + textStart(0) + textDelta(0, "x") + blockStop(0) + msgStop(),
			"null stop reason":   msgStart() + textStart(0) + textDelta(0, "x") + blockStop(0) + msgDelta("", `{"output_tokens":1}`) + msgStop(),
			"nothing but a stop": msgStart() + msgStop(),
		} {
			t.Run(name, func(t *testing.T) {
				srv := newStub(t, sseHandler(body))
				a := newAdapter(t, srv, nil)
				src, err := a.Open(context.Background(), simpleReq())
				var evs []stream.Event
				if err == nil {
					defer src.Close()
					evs, err = drain(src)
				}
				ue := mustUpErr(t, err)
				if ue.MessageID() != upstream.MsgOllamaProtocol || ue.Class != upstream.ClassUpstreamProtocol {
					t.Fatalf("got %q %q", ue.MessageID(), ue.Class)
				}
				assertNoStop(t, evs)
			})
		}
	})
	t.Run("dropped connection mid-stream", func(t *testing.T) {
		srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = io.WriteString(w, msgStart()+textStart(0)+textDelta(0, "cut off"))
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		})
		a := newAdapter(t, srv, nil)
		evs, err := openAndDrain(t, a)
		ue := mustUpErr(t, err)
		if ue.MessageID() != upstream.MsgOllamaTruncated || ue.Class != upstream.ClassUpstreamTruncated {
			t.Fatalf("got %q %q", ue.MessageID(), ue.Class)
		}
		assertNoStop(t, evs)
	})
	t.Run("the error is sticky and never turns into EOF", func(t *testing.T) {
		srv := newStub(t, sseHandler(msgStart()+textStart(0)+textDelta(0, "p")))
		a := newAdapter(t, srv, nil)
		src, err := a.Open(context.Background(), simpleReq())
		if err != nil {
			t.Fatal(err)
		}
		defer src.Close()
		_, first := drain(src)
		for i := 0; i < 3; i++ {
			if _, e := src.Next(); e == nil || errors.Is(e, io.EOF) {
				t.Fatalf("Next after the end: %v", e)
			}
		}
		if first == nil {
			t.Fatal("no error")
		}
	})
}

func TestOllamaEarlyFailureIsHTTPError(t *testing.T) {
	type want struct {
		id     upstream.MessageID
		status int
		typ    envelope.ErrorType
		class  upstream.ErrorClass
	}
	cases := []struct {
		name    string
		handler http.HandlerFunc
		want    want
	}{
		{"404 model missing", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(404)
			_, _ = io.WriteString(w, sentinel)
		}, want{upstream.MsgOllamaModelMissing, 404, envelope.ErrorNotFound, upstream.ClassUpstream4xx}},
		{"400 other 4xx", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(400) },
			want{upstream.MsgOllama4xx, 400, envelope.ErrorInvalidRequest, upstream.ClassUpstream4xx}},
		{"429 is an other-4xx row", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(429) },
			want{upstream.MsgOllama4xx, 400, envelope.ErrorInvalidRequest, upstream.ClassUpstream4xx}},
		{"503 5xx", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) },
			want{upstream.MsgOllama5xx, 502, envelope.ErrorAPI, upstream.ClassUpstream5xx}},
		{"200 JSON, not SSE", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"x"}`)
		}, want{upstream.MsgOllamaProtocol, 502, envelope.ErrorAPI, upstream.ClassUpstreamProtocol}},
		{"200 SSE error event, invalid_request_error", sseHandler(msgStart() +
			ev("error", `{"type":"error","error":{"type":"invalid_request_error","message":"`+sentinel+`"}}`)),
			want{upstream.MsgOllama4xx, 400, envelope.ErrorInvalidRequest, upstream.ClassUpstream4xx}},
		{"200 SSE error event, other type", sseHandler(ev("error", `{"type":"error","error":{"type":"overloaded_error","message":"x"}}`)),
			want{upstream.MsgOllama5xx, 502, envelope.ErrorAPI, upstream.ClassUpstream5xx}},
		{"200 SSE error event with no error object", sseHandler(ev("error", `{"type":"error"}`)),
			want{upstream.MsgOllama5xx, 502, envelope.ErrorAPI, upstream.ClassUpstream5xx}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int64
			srv := newStub(t, counted(&hits, tc.handler))
			a := newAdapter(t, srv, nil)
			src, err := a.Open(context.Background(), simpleReq())
			if err == nil {
				src.Close()
				t.Fatal("Open succeeded; an early failure must be an HTTP error")
			}
			ue := mustUpErr(t, err)
			if ue.MessageID() != tc.want.id || ue.Status != tc.want.status || ue.Type != tc.want.typ || ue.Class != tc.want.class {
				t.Fatalf("got id=%q status=%d type=%q class=%q; want %+v", ue.MessageID(), ue.Status, ue.Type, ue.Class, tc.want)
			}
			if strings.Contains(ue.Msg, sentinel) {
				t.Fatal("upstream text in message")
			}
			if hits.Load() != 1 {
				t.Errorf("%d requests", hits.Load())
			}
		})
	}
	t.Run("404 names the upstream model", func(t *testing.T) {
		srv := newStub(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) })
		a := newAdapter(t, srv, nil)
		_, err := a.Open(context.Background(), simpleReq())
		if ue := mustUpErr(t, err); !strings.Contains(ue.Msg, "qwen3:4b") || !ue.NoRetry {
			t.Fatalf("%+v", ue)
		}
	})
	t.Run("connection refused is unreachable", func(t *testing.T) {
		addr := deadAddr(t)
		a := newAdapterAt(t, "http://"+addr, nil)
		_, err := a.Open(context.Background(), simpleReq())
		ue := mustUpErr(t, err)
		if ue.MessageID() != upstream.MsgOllamaUnreachable || ue.Status != 502 || ue.Class != upstream.ClassUpstreamUnreach {
			t.Fatalf("%+v", ue)
		}
	})
	t.Run("unresolvable host is unreachable", func(t *testing.T) {
		// This case asks for a reserved name on purpose; the refusing resolver of
		// TestMain answers it. Its own lookups are taken back out of the count the
		// whole-run check reads, so only an unexpected lookup elsewhere fails the run.
		before := nameLookups.Load()
		a := newAdapterAt(t, "http://no-such-host.invalid:11434", nil)
		_, err := a.Open(context.Background(), simpleReq())
		made := nameLookups.Load() - before
		nameLookups.Add(-made)
		if made == 0 {
			t.Error("the unresolvable host did not go through the refusing resolver")
		}
		if ue := mustUpErr(t, err); ue.MessageID() != upstream.MsgOllamaUnreachable {
			t.Fatalf("%+v", ue)
		}
		if upstream.IsNotSent(err) {
			t.Error("a dial that failed after the hand-off is a sent attempt, not a not-sent refusal")
		}
	})
	t.Run("a failure after the first prelude events but before substance is still an Open error", func(t *testing.T) {
		srv := newStub(t, sseHandler(msgStart()+ping()+ev("error", `{"type":"error","error":{"type":"api_error"}}`)))
		a := newAdapter(t, srv, nil)
		_, err := a.Open(context.Background(), simpleReq())
		if ue := mustUpErr(t, err); ue.MessageID() != upstream.MsgOllama5xx {
			t.Fatalf("%+v", ue)
		}
	})
	t.Run("a failure after commit is an in-stream error, not an Open error", func(t *testing.T) {
		srv := newStub(t, sseHandler(msgStart()+textStart(0)+textDelta(0, "ok")+
			ev("error", `{"type":"error","error":{"type":"api_error"}}`)))
		a := newAdapter(t, srv, nil)
		src, err := a.Open(context.Background(), simpleReq())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer src.Close()
		evs, err := drain(src)
		if ue := mustUpErr(t, err); ue.MessageID() != upstream.MsgOllama5xx || len(evs) == 0 {
			t.Fatalf("%v %v", ue, evs)
		}
	})
}

func TestOllamaCancelWithinOneSecond(t *testing.T) {
	check := leakCheck(t)
	t.Run("cancel mid-stream", func(t *testing.T) {
		stubSaw := make(chan struct{})
		srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = io.WriteString(w, msgStart()+textStart(0)+textDelta(0, "streaming"))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			close(stubSaw)
		})
		a := newAdapter(t, srv, nil)
		ctx, cancel := context.WithCancel(context.Background())
		src, err := a.Open(ctx, simpleReq())
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ { // BlockStart, TextDelta from the read-ahead
			if _, err := src.Next(); err != nil {
				t.Fatal(err)
			}
		}
		res := make(chan error, 1)
		go func() { _, err := src.Next(); res <- err }()
		time.Sleep(50 * time.Millisecond)
		start := time.Now()
		cancel()
		select {
		case err := <-res:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Next error %v, want context.Canceled", err)
			}
			if d := time.Since(start); d > time.Second {
				t.Fatalf("Next took %v", d)
			}
		case <-time.After(time.Second):
			t.Fatal("Next did not unblock within 1 s of cancel")
		}
		select {
		case <-stubSaw:
		case <-time.After(time.Second):
			t.Fatal("the daemon never saw the request cancelled")
		}
		_ = src.Close()
		_ = src.Close() // idempotent
	})
	t.Run("cancel while the daemon is still evaluating the prompt", func(t *testing.T) {
		stubSaw := make(chan struct{})
		srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done() // no bytes at all, headers included
			close(stubSaw)
		})
		a := newAdapter(t, srv, nil)
		ctx, cancel := context.WithCancel(context.Background())
		ch := openAsync(a, ctx, simpleReq())
		time.Sleep(50 * time.Millisecond)
		cancel()
		select {
		case r := <-ch:
			if r.src != nil || !errors.Is(r.err, context.Canceled) {
				t.Fatalf("got %v %v", r.src, r.err)
			}
		case <-time.After(time.Second):
			t.Fatal("Open did not return within 1 s of cancel")
		}
		select {
		case <-stubSaw:
		case <-time.After(time.Second):
			t.Fatal("daemon never saw the cancel")
		}
	})
	t.Run("cancelled before Open", func(t *testing.T) {
		srv := newStub(t, sseHandler(okStream()))
		a := newAdapter(t, srv, nil)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := a.Open(ctx, simpleReq()); !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("Close unblocks a pending Next", func(t *testing.T) {
		srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = io.WriteString(w, msgStart()+textStart(0)+textDelta(0, "x"))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		})
		a := newAdapter(t, srv, nil)
		src, err := a.Open(context.Background(), simpleReq())
		if err != nil {
			t.Fatal(err)
		}
		_, _ = src.Next()
		_, _ = src.Next()
		res := make(chan error, 1)
		go func() { _, err := src.Next(); res <- err }()
		time.Sleep(50 * time.Millisecond)
		_ = src.Close()
		select {
		case err := <-res:
			if err == nil || errors.Is(err, io.EOF) {
				t.Fatalf("got %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("Close did not unblock Next")
		}
	})
	check()
}

func TestNoGoroutineLeaks(t *testing.T) {
	check := leakCheck(t)
	for name, h := range map[string]http.HandlerFunc{
		"clean":    sseHandler(okStream()),
		"404":      func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) },
		"truncate": sseHandler(msgStart() + textStart(0) + textDelta(0, "x")),
		"protocol": sseHandler(msgStart() + textStart(0) + textStart(0)),
	} {
		srv := newStub(t, h)
		a := newAdapter(t, srv, nil)
		for i := 0; i < 5; i++ {
			src, err := a.Open(context.Background(), simpleReq())
			if err == nil {
				_, _ = drain(src)
				_ = src.Close()
			}
		}
		srv.Close()
		_ = name
	}
	// Open and abandon (Close without draining).
	srv := newStub(t, sseHandler(okStream()))
	a := newAdapter(t, srv, nil)
	for i := 0; i < 5; i++ {
		src, err := a.Open(context.Background(), simpleReq())
		if err != nil {
			t.Fatal(err)
		}
		_ = src.Close()
	}
	srv.Close()
	check()
}

func TestOllamaStopReasons(t *testing.T) {
	for _, stop := range []string{"end_turn", "max_tokens", "tool_use", "stop_sequence"} {
		t.Run("pass through "+stop, func(t *testing.T) {
			srv := newStub(t, sseHandler(msgStart()+textStart(0)+textDelta(0, "x")+blockStop(0)+
				msgDelta(stop, `{"input_tokens":1,"output_tokens":2}`)+msgStop()))
			a := newAdapter(t, srv, nil)
			evs, err := openAndDrain(t, a)
			if err != nil {
				t.Fatal(err)
			}
			last := evs[len(evs)-1]
			if last.Type != stream.EvStop || last.StopReason != stop {
				t.Fatalf("last event %+v, want stop %q", last, stop)
			}
			if count(evs, stream.EvStop) != 1 {
				t.Fatal("more than one terminal event")
			}
		})
	}
	for _, tc := range []struct{ stop, code string }{
		{"refusal", "refusal"},
		{"pause_turn", "pause_turn"},
		{"STOP", ""},                  // charset rule: upper case is not a safe code
		{"made up value!", ""},        // not a safe code
		{strings.Repeat("a", 65), ""}, // over 64 characters
		{"", ""},                      // an empty stop reason is not a mapped value
	} {
		t.Run("unknown value "+tc.stop, func(t *testing.T) {
			delta := ev("message_delta", `{"type":"message_delta","delta":{"stop_reason":"`+tc.stop+`"},"usage":{"output_tokens":1}}`)
			srv := newStub(t, sseHandler(msgStart()+textStart(0)+textDelta(0, "x")+blockStop(0)+delta+msgStop()))
			a := newAdapter(t, srv, nil)
			evs, err := openAndDrain(t, a)
			ue := mustUpErr(t, err)
			if ue.MessageID() != upstream.MsgOllamaProtocol || ue.Class != upstream.ClassUpstreamProtocol || ue.Type != envelope.ErrorAPI {
				t.Fatalf("got %q %q %q", ue.MessageID(), ue.Class, ue.Type)
			}
			if ue.Code != tc.code {
				t.Errorf("code %q, want %q", ue.Code, tc.code)
			}
			if count(evs, stream.EvStop) != 0 {
				t.Error("an unmapped stop reason produced a terminal event")
			}
		})
	}
	t.Run("a later message_delta overrides the stop reason", func(t *testing.T) {
		srv := newStub(t, sseHandler(msgStart()+textStart(0)+textDelta(0, "x")+blockStop(0)+
			msgDelta("max_tokens", "")+msgDelta("end_turn", `{"output_tokens":4}`)+msgStop()))
		a := newAdapter(t, srv, nil)
		evs, err := openAndDrain(t, a)
		if err != nil || evs[len(evs)-1].StopReason != "end_turn" {
			t.Fatalf("%v %v", evs, err)
		}
	})
}

func TestOllamaBounds(t *testing.T) {
	t.Run("line cap before commit", func(t *testing.T) {
		srv := newStub(t, sseHandler(msgStart()+"event: x\ndata: "+strings.Repeat("a", 5000)+"\n\n"))
		a := newAdapter(t, srv, func(c *Config) { c.MaxLineBytes = 1024 })
		_, err := a.Open(context.Background(), simpleReq())
		ue := mustUpErr(t, err)
		if ue.MessageID() != upstream.MsgStreamCap || ue.Class != upstream.ClassCapExceeded {
			t.Fatalf("%+v", ue)
		}
	})
	t.Run("a line exactly at the cap passes, one over fails", func(t *testing.T) {
		mk := func(n int) string {
			return msgStart() + "event: weird\ndata: " + strings.Repeat("a", n-len("data: ")) + "\n\n" + okStreamBody()
		}
		for _, tc := range []struct {
			n  int
			ok bool
		}{{512, true}, {513, false}} {
			srv := newStub(t, sseHandler(mk(tc.n)))
			a := newAdapter(t, srv, func(c *Config) { c.MaxLineBytes = 512 })
			_, err := openAndDrain(t, a)
			if tc.ok != (err == nil) {
				t.Errorf("line of %d: err=%v", tc.n, err)
			}
		}
	})
	t.Run("event cap", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("event: weird\n")
		for i := 0; i < 20; i++ {
			sb.WriteString("data: " + strings.Repeat("b", 400) + "\n")
		}
		sb.WriteString("\n")
		srv := newStub(t, sseHandler(msgStart()+sb.String()))
		a := newAdapter(t, srv, func(c *Config) { c.MaxLineBytes = 1024; c.MaxEventBytes = 4096 })
		_, err := a.Open(context.Background(), simpleReq())
		if ue := mustUpErr(t, err); ue.MessageID() != upstream.MsgStreamCap {
			t.Fatalf("%+v", ue)
		}
	})
	t.Run("total stream cap is an in-stream error after commit", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString(msgStart() + textStart(0))
		for i := 0; i < 400; i++ {
			sb.WriteString(textDelta(0, strings.Repeat("c", 100)))
		}
		sb.WriteString(blockStop(0) + msgDelta("end_turn", `{"output_tokens":1}`) + msgStop())
		srv := newStub(t, sseHandler(sb.String()))
		a := newAdapter(t, srv, func(c *Config) { c.MaxStreamBytes = 8 << 10 })
		src, err := a.Open(context.Background(), simpleReq())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer src.Close()
		evs, err := drain(src)
		ue := mustUpErr(t, err)
		if ue.MessageID() != upstream.MsgStreamCap || ue.Class != upstream.ClassCapExceeded {
			t.Fatalf("%+v", ue)
		}
		if count(evs, stream.EvStop) != 0 || len(evs) == 0 {
			t.Fatalf("events %d, stop %d", len(evs), count(evs, stream.EvStop))
		}
	})
	t.Run("memory stays bounded at the caps", func(t *testing.T) {
		const maxLine, maxEvent, maxTotal = 1000, 5000, 100 << 10
		slack := int64(2*readBufSize + 16)
		for name, tc := range map[string]struct {
			pattern string
			limit   int64
			cfg     decoderCfg
			wantCap bool
		}{
			"endless line":   {"a", maxLine + slack, decoderCfg{maxLine: maxLine, maxEvent: maxEvent}, true},
			"endless event":  {"data: " + strings.Repeat("d", 100) + "\n", maxEvent + slack, decoderCfg{maxLine: maxLine, maxEvent: maxEvent}, true},
			"endless stream": {"event: ping\ndata: {}\n\n", maxTotal + slack, decoderCfg{maxLine: maxLine, maxEvent: maxEvent}, true},
		} {
			t.Run(name, func(t *testing.T) {
				lr := &loopReader{pattern: []byte(tc.pattern)}
				m := &meteredBody{rc: lr, max: maxTotal}
				d := newDecoder(m, newTestCall(), tc.cfg)
				_, err := d.Next()
				ue := mustUpErr(t, err)
				if ue.MessageID() != upstream.MsgStreamCap {
					t.Fatalf("%+v", ue)
				}
				if lr.n > tc.limit {
					t.Fatalf("read %d bytes before stopping; limit %d", lr.n, tc.limit)
				}
			})
		}
	})
}

func okStreamBody() string { return okStream()[len(msgStart()):] }

type loopReader struct {
	pattern []byte
	off     int
	n       int64
}

func (l *loopReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = l.pattern[l.off]
		l.off = (l.off + 1) % len(l.pattern)
	}
	l.n += int64(len(p))
	return len(p), nil
}
func (l *loopReader) Close() error { return nil }

func newTestCall() *call {
	ctx, cancel := context.WithCancelCause(context.Background())
	return &call{parent: context.Background(), ctx: ctx, cancel: cancel, hostPort: "h:1"}
}

func TestTimerSemantics(t *testing.T) {
	waitOpen := func(t *testing.T, ch <-chan openResult, d time.Duration) (openResult, bool) {
		t.Helper()
		select {
		case r := <-ch:
			return r, true
		case <-time.After(d):
			return openResult{}, false
		}
	}
	mustTimeout := func(t *testing.T, err error, hostPort string) {
		t.Helper()
		ue := mustUpErr(t, err)
		if ue.MessageID() != upstream.MsgOllamaTimeout || ue.Class != upstream.ClassUpstreamTimeout ||
			ue.Status != 504 || !strings.Contains(ue.Msg, hostPort) {
			t.Fatalf("%+v", ue)
		}
	}

	t.Run("silence: first-event fires at 300 s, idle is not running before the first byte", func(t *testing.T) {
		fc := streamtest.NewFakeClock()
		srv := newStub(t, func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
		a := newAdapter(t, srv, func(c *Config) { c.Clock = fc })
		ch := openAsync(a, context.Background(), simpleReq())
		if !fc.BlockUntilArmed(2) {
			t.Fatal("total and first-event timers never armed")
		}
		settle()
		if n := fc.Armed(); n != 2 {
			t.Fatalf("%d timers armed; want 2 (total and first-event, no idle)", n)
		}
		fc.Advance(299 * time.Second)
		if _, done := waitOpen(t, ch, 100*time.Millisecond); done {
			t.Fatal("Open returned before 300 s")
		}
		fc.Advance(2 * time.Second)
		r, done := waitOpen(t, ch, 2*time.Second)
		if !done {
			t.Fatal("Open did not return after 300 s")
		}
		mustTimeout(t, r.err, a.HostPort())
	})

	t.Run("ping-only for 130 s: first-event still running, idle not tripped", func(t *testing.T) {
		fc := streamtest.NewFakeClock()
		pings := make(chan struct{})
		srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			for {
				select {
				case <-pings:
					_, _ = io.WriteString(w, msgStart()+ping())
					w.(http.Flusher).Flush()
				case <-r.Context().Done():
					return
				}
			}
		})
		a := newAdapter(t, srv, func(c *Config) { c.Clock = fc })
		ch := openAsync(a, context.Background(), simpleReq())
		if !fc.BlockUntilArmed(2) {
			t.Fatal("timers never armed")
		}
		settle()
		if n := fc.Armed(); n != 2 {
			t.Fatalf("headers alone must not start the idle timer; %d armed", n)
		}
		pings <- struct{}{}
		if !fc.BlockUntilArmed(3) {
			t.Fatal("idle timer did not start on the first body byte")
		}
		for i := 0; i < 13; i++ {
			fc.Advance(10 * time.Second)
			if _, done := waitOpen(t, ch, 5*time.Millisecond); done {
				t.Fatalf("Open returned at %d s of pings", (i+1)*10)
			}
			pings <- struct{}{}
			settle()
		}
		if _, done := waitOpen(t, ch, 50*time.Millisecond); done {
			t.Fatal("Open returned during ping-only traffic")
		}
		if n := fc.Armed(); n != 3 {
			t.Fatalf("%d timers armed after 130 s of pings; want 3 (total, first-event, idle)", n)
		}
		// Then silence: the idle timer (120 s after the last ping) trips before
		// the first-event timer would (300 s).
		fc.Advance(121 * time.Second)
		r, done := waitOpen(t, ch, 2*time.Second)
		if !done {
			t.Fatal("idle timer never fired")
		}
		mustTimeout(t, r.err, a.HostPort())
	})

	t.Run("first substantive event stops the first-event timer; idle runs on raw bytes", func(t *testing.T) {
		fc := streamtest.NewFakeClock()
		release := make(chan struct{})
		srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = io.WriteString(w, msgStart()+ping())
			w.(http.Flusher).Flush()
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			_, _ = io.WriteString(w, textStart(0)+textDelta(0, "first"))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		})
		a := newAdapter(t, srv, func(c *Config) { c.Clock = fc })
		ch := openAsync(a, context.Background(), simpleReq())
		if !fc.BlockUntilArmed(3) {
			t.Fatal("total, first-event and idle timers never armed")
		}
		fc.Advance(100 * time.Second) // inside the 120 s idle window
		if _, done := waitOpen(t, ch, 50*time.Millisecond); done {
			t.Fatal("Open returned on prelude events")
		}
		close(release)
		r, done := waitOpen(t, ch, 2*time.Second)
		if !done || r.err != nil {
			t.Fatalf("Open: %v %v", done, r.err)
		}
		src := r.src
		defer src.Close()
		settle()
		if n := fc.Armed(); n != 2 {
			t.Fatalf("%d timers armed after the first substantive event; want 2 (first-event stopped)", n)
		}
		for i := 0; i < 2; i++ { // the read-ahead: BlockStart, TextDelta
			if _, err := src.Next(); err != nil {
				t.Fatal(err)
			}
		}
		res := make(chan error, 1)
		go func() { _, err := src.Next(); res <- err }()
		fc.Advance(119 * time.Second) // 119 s of raw silence: still alive
		select {
		case err := <-res:
			t.Fatalf("stream failed before 120 s of silence: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
		fc.Advance(2 * time.Second)
		select {
		case err := <-res:
			mustTimeout(t, err, a.HostPort())
		case <-time.After(2 * time.Second):
			t.Fatal("idle timeout never fired")
		}
	})

	t.Run("total timer ends a stream that keeps trickling", func(t *testing.T) {
		fc := streamtest.NewFakeClock()
		tick := make(chan struct{})
		srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = io.WriteString(w, msgStart()+textStart(0))
			w.(http.Flusher).Flush()
			for {
				select {
				case <-tick:
					_, _ = io.WriteString(w, textDelta(0, "."))
					w.(http.Flusher).Flush()
				case <-r.Context().Done():
					return
				}
			}
		})
		a := newAdapter(t, srv, func(c *Config) { c.Clock = fc })
		src, err := a.Open(context.Background(), simpleReq())
		if err != nil {
			t.Fatal(err)
		}
		defer src.Close()
		_, _ = src.Next() // BlockStart
		res := make(chan error, 1)
		go func() {
			for {
				if _, err := src.Next(); err != nil {
					res <- err
					return
				}
			}
		}()
		for i := 0; i < 20; i++ { // 20 x 100 s = 2000 s > 1800 s
			fc.Advance(100 * time.Second)
			select {
			case err := <-res:
				mustTimeout(t, err, a.HostPort())
				return
			case tick <- struct{}{}:
				settle()
			case <-time.After(100 * time.Millisecond):
			}
		}
		select {
		case err := <-res:
			mustTimeout(t, err, a.HostPort())
		case <-time.After(time.Second):
			t.Fatal("total timer never fired")
		}
	})
}

func TestCapabilitiesComplete(t *testing.T) {
	a := newAdapterAt(t, "", nil)
	cs := a.Capabilities("qwen3:4b")
	if miss := cs.Missing(); len(miss) != 0 {
		t.Fatalf("items not stated: %v", miss)
	}
	if cs.Kind != upstream.KindOllama || a.Kind() != upstream.KindOllama {
		t.Errorf("kind %v", cs.Kind)
	}
	if !cs.Enforce.StopSequences || cs.Enforce.MaxTokens {
		t.Errorf("enforce %+v", cs.Enforce)
	}
	if cs.Overlay != (upstream.Overlay{}) {
		t.Errorf("overlay must be zero before any model facts are cached: %+v", cs.Overlay)
	}
	if len(cs.Items) != len(upstream.Items()) {
		t.Errorf("%d rows, %d items", len(cs.Items), len(upstream.Items()))
	}
	g, d, ty := upstream.StatusGenuine, upstream.StatusDegrade, upstream.StatusTypedError
	// The Ollama column of the capability table (the n/a rows are not in the table).
	want := map[upstream.Item]upstream.Status{
		upstream.ItemCountTokens: d, upstream.ItemForcedToolChoice: d, upstream.ItemCacheControl: d,
		upstream.ItemCitations: ty, upstream.ItemPDFDocument: ty, upstream.ItemTextDocument: d,
		upstream.ItemURLImages: ty, upstream.ItemBase64Images: g, upstream.ItemStreamedErrorEvents: d,
		upstream.ItemThinkingSignature: d, upstream.ItemThinkingWhenOff: d, upstream.ItemBudgetTokens: d,
		upstream.ItemToolJSONStreaming: d, upstream.ItemToolIDs: d, upstream.ItemToolResultIsError: g,
		upstream.ItemSampling: g, upstream.ItemMaxTokens: g, upstream.ItemStopSequences: d,
		upstream.ItemAssistantPrefill: d, upstream.ItemServerTools: ty, upstream.ItemMetadataUserCM: d,
		upstream.ItemMessageBatches: g, upstream.ItemUpstreamUnavailable: ty, upstream.ItemContextOverflow: d,
		upstream.ItemNonChatModel: ty,
	}
	for it, st := range want {
		if got := cs.Get(it).Status; got != st {
			t.Errorf("%s: %s, want %s", it, got, st)
		}
	}
	for _, it := range upstream.Items() {
		if cs.Get(it).Note == "" {
			t.Errorf("%s has no note", it)
		}
	}
	if n := cs.Get(upstream.ItemForcedToolChoice).Note; n != "forwarded; forcing may be ignored on Ollama" {
		t.Errorf("forced tool choice note %q", n)
	}
	// A fresh map each call: a caller cannot corrupt the next one.
	cs.Items[upstream.ItemSampling] = upstream.Disposition{}
	if a.Capabilities("x").Get(upstream.ItemSampling).Status != g {
		t.Error("Capabilities shares state between calls")
	}
	// The adapter does no I/O to answer: a dead address changes nothing.
	dead := newAdapterAt(t, "http://"+deadAddr(t), nil)
	if len(dead.Capabilities("m").Missing()) != 0 {
		t.Error("capabilities depend on the daemon")
	}
}

func TestEmitThinkingSmoke(t *testing.T) {
	var mu sync.Mutex
	var gotBody string
	body := msgStart() + thinkStart(0) + thinkDelta(0, "reason ") + thinkDelta(0, "more") + blockStop(0) +
		textStart(1) + textDelta(1, "done") + blockStop(1) +
		msgDelta("end_turn", `{"input_tokens":5,"output_tokens":9}`) + msgStop()
	srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotBody = string(b)
		mu.Unlock()
		sseHandler(body)(w, r)
	})
	a := newAdapter(t, srv, nil)
	budget := 1024
	req := simpleReq()
	req.Thinking = &upstream.ThinkingConfig{Type: upstream.ThinkingEnabled, BudgetTokens: &budget}
	src, err := a.Open(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	evs, err := drain(src)
	if err != nil {
		t.Fatal(err)
	}
	want := []stream.EventType{
		stream.EvBlockStart, stream.EvThinkingDelta, stream.EvThinkingDelta, stream.EvBlockStop,
		stream.EvBlockStart, stream.EvTextDelta, stream.EvBlockStop, stream.EvUsage, stream.EvStop,
	}
	got := types(evs)
	if len(got) != len(want) {
		t.Fatalf("events %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("events %v, want %v", got, want)
		}
	}
	if evs[0].Block != stream.BlockThinking || evs[0].Material.Present() {
		t.Errorf("thinking start %+v: must be unsigned", evs[0])
	}
	if evs[1].TextSource != stream.TextRaw || textOf(evs, stream.EvThinkingDelta) != "reason more" {
		t.Errorf("thinking deltas %+v", evs[1:3])
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(gotBody, `"thinking":{"type":"enabled","budget_tokens":1024}`) {
		t.Errorf("thinking config not forwarded as sent: %s", gotBody)
	}
}

func TestNewConfig(t *testing.T) {
	a, err := New(Config{})
	if err != nil || a.HostPort() != "127.0.0.1:11434" {
		t.Fatalf("%v %v", a, err)
	}
	for _, v := range []string{"1.0\r\nX-Evil: 1", "has space", "tab\t", "café"} {
		if _, err := New(Config{Version: v}); err == nil {
			t.Errorf("version %q accepted", v)
		}
	}
	if tr, ok := a.client.Transport.(*http.Transport); !ok || tr.Proxy != nil || !tr.DisableCompression {
		t.Error("the built client must ignore proxy env and not add Accept-Encoding")
	}
	if a.client.CheckRedirect == nil {
		t.Error("redirects must be refused")
	}
	if _, err := a.Open(context.Background(), nil); err == nil {
		t.Error("nil request accepted")
	}
}
