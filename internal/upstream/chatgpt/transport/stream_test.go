package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// streamOf serves body as the whole stream and returns the opened Stream.
func streamOf(t *testing.T, body string, mod func(*Config)) *Stream {
	t.Helper()
	tr, _, _ := simple(t, func(_ int, w http.ResponseWriter, _ *http.Request) { sse(w, body) }, mod)
	s, err := tr.Open(context.Background(), requestBody)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func kindOf(t *testing.T, err error) *Error {
	t.Helper()
	var te *Error
	if !errors.As(err, &te) {
		t.Fatalf("error %T %v is not a transport error", err, err)
	}
	return te
}

func TestStreamEvents(t *testing.T) {
	t.Run("a complete stream ends with io.EOF at an event boundary", func(t *testing.T) {
		s := streamOf(t, okStream(), nil)
		names, err := readAll(t, s)
		if err != io.EOF {
			t.Fatalf("ended with %v", err)
		}
		want := []string{"response.created", "response.in_progress", "response.output_text.delta", "response.completed"}
		if strings.Join(names, ",") != strings.Join(want, ",") {
			t.Errorf("names %v", names)
		}
		if _, err := s.Next(); err != io.EOF {
			t.Errorf("the end is not sticky: %v", err)
		}
		if s.Status() != 200 {
			t.Errorf("status %d", s.Status())
		}
	})
	t.Run("data lines are joined, comments and unknown fields ignored, CRLF accepted", func(t *testing.T) {
		body := ": a comment\r\nid: 7\r\nretry: 3\r\nevent: response.output_text.delta\r\ndata: {\"a\":1,\r\ndata:  \"b\":2}\r\nignored: x\r\n\r\n"
		s := streamOf(t, body, nil)
		e, err := s.Next()
		if err != nil {
			t.Fatal(err)
		}
		// One leading space after the colon is removed; the second is data.
		if e.Name != "response.output_text.delta" || string(e.Data) != "{\"a\":1,\n \"b\":2}" {
			t.Errorf("event %q %q", e.Name, e.Data)
		}
		if _, err := s.Next(); err != io.EOF {
			t.Errorf("then %v", err)
		}
	})
	t.Run("the name falls back to the payload's type, and to empty", func(t *testing.T) {
		s := streamOf(t, "data: {\"type\":\"response.completed\"}\n\ndata: not json\n\ndata: {\"x\":1}\n\n", nil)
		for i, want := range []string{"response.completed", "", ""} {
			e, err := s.Next()
			if err != nil || e.Name != want {
				t.Fatalf("event %d: %q %v, want %q", i, e.Name, err, want)
			}
		}
	})
	t.Run("blank lines and comment-only blocks between events are not events", func(t *testing.T) {
		s := streamOf(t, "\n\n: keep-alive\n\n"+ev("a", "1")+"\n: x\n\n"+ev("b", "2"), nil)
		names, err := readAll(t, s)
		if err != io.EOF || strings.Join(names, ",") != "a,b" {
			t.Errorf("%v %v", names, err)
		}
	})
	t.Run("an event with a name and no data", func(t *testing.T) {
		s := streamOf(t, "event: ping\n\n", nil)
		e, err := s.Next()
		if err != nil || e.Name != "ping" || len(e.Data) != 0 {
			t.Errorf("%q %q %v", e.Name, e.Data, err)
		}
	})
}

func TestStreamTruncation(t *testing.T) {
	for name, body := range map[string]string{
		"inside an event":          created() + "event: response.output_text.delta\ndata: {\"x\"",
		"a final line, no newline": created() + "event: response.output_text.delta",
		"fields, no blank line":    created() + "event: x\ndata: 1\n",
	} {
		t.Run(name, func(t *testing.T) {
			s := streamOf(t, body, nil)
			if _, err := s.Next(); err != nil {
				t.Fatal(err)
			}
			_, err := s.Next()
			te := kindOf(t, err)
			if te.Kind() != KindTruncated || te.ErrorClass() != "upstream_truncated" {
				t.Errorf("kind %v", te.Kind())
			}
			if _, err2 := s.Next(); err2 != err {
				t.Errorf("not sticky: %v", err2)
			}
		})
	}
	t.Run("a dropped connection is a truncation", func(t *testing.T) {
		tr, _, _ := simple(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
			sse(w, created())
			// Abort the response without finishing the chunked encoding.
			panic(http.ErrAbortHandler)
		}, nil)
		s, err := tr.Open(context.Background(), requestBody)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		_, err = readAll(t, s)
		if te := kindOf(t, err); te.Kind() != KindTruncated {
			t.Errorf("kind %v", te.Kind())
		}
	})
	t.Run("EOF is clean only at a boundary: after the last event and nothing else", func(t *testing.T) {
		s := streamOf(t, created(), nil)
		if _, err := readAll(t, s); err != io.EOF {
			t.Errorf("%v", err)
		}
	})
}

func TestStreamCaps(t *testing.T) {
	capOf := func(t *testing.T, err error) Cap {
		t.Helper()
		te := kindOf(t, err)
		if te.Kind() != KindCap || te.ErrorClass() != "cap_exceeded" {
			t.Fatalf("kind %v", te.Kind())
		}
		return te.Cap()
	}
	t.Run("line cap: a line of exactly the cap passes, one byte more fails", func(t *testing.T) {
		const lim = 1000
		ok := "data: " + strings.Repeat("a", lim-len("data: ")) + "\n\n"
		s := streamOf(t, ok, func(c *Config) { c.MaxLineBytes = lim })
		if e, err := s.Next(); err != nil || len(e.Data) != lim-len("data: ") {
			t.Fatalf("a line at the cap was refused: %v", err)
		}
		over := "data: " + strings.Repeat("a", lim-len("data: ")+1) + "\n\n"
		s = streamOf(t, over, func(c *Config) { c.MaxLineBytes = lim })
		_, err := s.Next()
		if got := capOf(t, err); got != CapLine {
			t.Errorf("cap %q", got)
		}
	})
	t.Run("line cap with CRLF counts the line, not its terminator", func(t *testing.T) {
		const lim = 100
		ok := "data: " + strings.Repeat("a", lim-len("data: ")) + "\r\n\r\n"
		s := streamOf(t, ok, func(c *Config) { c.MaxLineBytes = lim })
		if _, err := s.Next(); err != nil {
			t.Fatalf("%v", err)
		}
	})
	t.Run("a line longer than the read buffer and under the cap passes", func(t *testing.T) {
		n := 3*readBufSize + 17
		s := streamOf(t, "data: "+strings.Repeat("b", n)+"\n\n", nil)
		if e, err := s.Next(); err != nil || len(e.Data) != n {
			t.Fatalf("%d bytes: %v", len(e.Data), err)
		}
	})
	t.Run("event cap: many short lines add up", func(t *testing.T) {
		var b strings.Builder
		for i := 0; i < 200; i++ {
			b.WriteString("data: " + strings.Repeat("c", 90) + "\n")
		}
		b.WriteString("\n")
		s := streamOf(t, b.String(), func(c *Config) { c.MaxEventBytes = 10_000; c.MaxLineBytes = 1000 })
		_, err := s.Next()
		if got := capOf(t, err); got != CapEvent {
			t.Errorf("cap %q", got)
		}
	})
	t.Run("event cap counts comment lines too", func(t *testing.T) {
		var b strings.Builder
		for i := 0; i < 200; i++ {
			b.WriteString(": " + strings.Repeat("c", 90) + "\n")
		}
		b.WriteString("event: x\n\n")
		s := streamOf(t, b.String(), func(c *Config) { c.MaxEventBytes = 10_000; c.MaxLineBytes = 1000 })
		_, err := s.Next()
		if got := capOf(t, err); got != CapEvent {
			t.Errorf("cap %q", got)
		}
	})
	t.Run("stream cap: total bytes", func(t *testing.T) {
		var b strings.Builder
		for i := 0; i < 500; i++ {
			b.WriteString(ev("e", strings.Repeat("d", 100)))
		}
		s := streamOf(t, b.String(), func(c *Config) { c.MaxStreamBytes = 20_000 })
		var err error
		n := 0
		for ; err == nil; n++ {
			_, err = s.Next()
		}
		if got := capOf(t, err); got != CapStream {
			t.Errorf("cap %q", got)
		}
		if n >= 500 {
			t.Errorf("read %d events past the cap", n)
		}
	})
	t.Run("stream cap: exactly the cap passes", func(t *testing.T) {
		body := ev("e", "1")
		s := streamOf(t, body, func(c *Config) { c.MaxStreamBytes = int64(len(body)) })
		if _, err := readAll(t, s); err != io.EOF {
			t.Errorf("a stream of exactly the cap failed: %v", err)
		}
	})
}

func TestStreamCloseAndCancel(t *testing.T) {
	t.Run("Close ends the upstream connection and Next reports ErrClosed", func(t *testing.T) {
		gone := make(chan struct{})
		tr, _, _ := simple(t, func(_ int, w http.ResponseWriter, r *http.Request) {
			sse(w, created())
			<-r.Context().Done()
			close(gone)
		}, nil)
		s, err := tr.Open(context.Background(), requestBody)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Next(); err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
		_ = s.Close() // idempotent
		within(t, gone, "the upstream request to be cancelled")
		if _, err := s.Next(); err != ErrClosed {
			t.Errorf("Next after Close: %v", err)
		}
	})
	t.Run("a caller that cancels while Next is blocked gets its own error", func(t *testing.T) {
		tr, _, _ := simple(t, func(_ int, w http.ResponseWriter, r *http.Request) {
			sse(w, created())
			<-r.Context().Done()
		}, nil)
		ctx, cancel := context.WithCancel(context.Background())
		s, err := tr.Open(ctx, requestBody)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if _, err := s.Next(); err != nil {
			t.Fatal(err)
		}
		ch := asyncNext(s)
		cancel()
		if r := within(t, ch, "Next to return"); !errors.Is(r.err, context.Canceled) {
			t.Errorf("error %v, want context.Canceled", r.err)
		}
	})
	t.Run("Close from another goroutine while Next is blocked", func(t *testing.T) {
		tr, _, _ := simple(t, func(_ int, w http.ResponseWriter, r *http.Request) {
			sse(w, created())
			<-r.Context().Done()
		}, nil)
		s, err := tr.Open(context.Background(), requestBody)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Next(); err != nil {
			t.Fatal(err)
		}
		ch := asyncNext(s)
		_ = s.Close()
		r := within(t, ch, "Next to return")
		if r.err == nil || r.err == io.EOF {
			t.Errorf("Next returned %v after Close", r.err)
		}
	})
}

func TestStatusAndTransportFailuresReleaseTheCall(t *testing.T) {
	// Every failed Open must leave no goroutine running: the watchdog is stopped.
	before := countWatchdogs()
	tr, _, _ := simple(t, func(_ int, w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) }, nil)
	for i := 0; i < 20; i++ {
		if _, err := tr.Open(context.Background(), requestBody); err == nil {
			t.Fatal("no error")
		}
	}
	waitForGoroutines(t, before)
}

func waitForGoroutines(t *testing.T, before int) {
	t.Helper()
	// The assertion is by state, not by sleeping: the watchdog's own done channel
	// is closed by stop(), which release() waits on, so a call that returned has
	// no watchdog left. This checks the count of such goroutines directly.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if countWatchdogs() <= before {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%d watchdog goroutines are still running, %d before", countWatchdogs(), before)
}

func countWatchdogs() int {
	buf := make([]byte, 1<<20)
	n := runtimeStack(buf)
	return strings.Count(string(buf[:n]), "transport.(*watchdog).run")
}

var _ = fmt.Sprint
