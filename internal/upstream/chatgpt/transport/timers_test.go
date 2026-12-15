package transport

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/stream"
	"github.com/prompted-labs/prompted-gateway/internal/stream/streamtest"
)

// gate is a handler-side script: the stub writes what the test sends, when the
// test sends it, so a test advances the fake clock only after the client has
// provably read what came before (state, never a sleep).
type gate struct {
	out  chan string
	done chan struct{}
}

func newGate() *gate { return &gate{out: make(chan string), done: make(chan struct{})} }

// handler streams: the response head and head, then every chunk the test sends
// until the test closes done or the request ends.
func (g *gate) handler(head string) func(int, http.ResponseWriter, *http.Request) {
	return func(_ int, w http.ResponseWriter, r *http.Request) {
		sse(w, head)
		f, _ := w.(http.Flusher)
		for {
			select {
			case c := <-g.out:
				_, _ = io.WriteString(w, c)
				if f != nil {
					f.Flush()
				}
			case <-g.done:
				return
			case <-r.Context().Done():
				return
			}
		}
	}
}

func (g *gate) send(t *testing.T, chunk string) {
	t.Helper()
	select {
	case g.out <- chunk:
	case <-time.After(10 * time.Second):
		t.Fatal("the stub never took the chunk")
	}
}

// readBytes is how many body bytes the stream's reader has consumed.
func readBytes(s *Stream) int64 { return s.body.(*meteredBody).n.Load() }

// sendAndAwait sends a chunk and waits until the client has read it and the
// watchdog has finished handling that read. ensureFirst is a no-op whenever the
// first-event timer is running or already stopped; it is used only as a barrier:
// the watchdog takes one command at a time, so when the call returns, the
// idle-timer reset that came before it has been applied.
func sendAndAwait(t *testing.T, s *Stream, g *gate, chunk string) {
	t.Helper()
	want := readBytes(s) + int64(len(chunk))
	g.send(t, chunk)
	deadline := time.Now().Add(10 * time.Second)
	for readBytes(s) < want {
		if time.Now().After(deadline) {
			t.Fatal("the client never read the chunk")
		}
		time.Sleep(time.Millisecond)
	}
	s.call.wd.ensureFirst()
}

func fakeCfg(fc stream.Clock, mod func(*Config)) func(*Config) {
	return func(c *Config) {
		c.Clock = fc
		if mod != nil {
			mod(c)
		}
	}
}

func openFake(t *testing.T, fc *streamtest.FakeClock, g *gate, head string, mod func(*Config)) *Stream {
	t.Helper()
	tr, _, _ := simple(t, g.handler(head), fakeCfg(fc, mod))
	s, err := tr.Open(context.Background(), requestBody)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { close(g.done); _ = s.Close() })
	return s
}

func wantTimeout(t *testing.T, r nextResult, timer Timer) {
	t.Helper()
	te := kindOf(t, r.err)
	if te.Kind() != KindTimeout || te.Timer() != timer || te.ErrorClass() != "upstream_timeout" {
		t.Fatalf("error kind %v timer %q, want a %q timeout", te.Kind(), te.Timer(), timer)
	}
}

// The prelude does not stop the first-event timer; a reasoning-phase event
// does; after that only raw silence (the idle timer) can end the stream.
func TestFirstEventStopsOnTheFirstNonPreludeEvent(t *testing.T) {
	fc := newFake()
	g := newGate()
	s := openFake(t, fc, g, created()+inProgress(), nil)
	for _, want := range []string{"response.created", "response.in_progress"} {
		e, err := s.Next()
		if err != nil || e.Name != want {
			t.Fatalf("%q %v", e.Name, err)
		}
	}
	// total, first-event and idle are running
	if !fc.BlockUntilArmed(3) {
		t.Fatalf("timers armed: %d, want 3 (total, first-event, idle)", fc.Armed())
	}
	fc.Advance(100 * time.Second) // inside the 120 s first-event window
	g.send(t, ev("response.output_item.added", `{"type":"response.output_item.added","item":{"type":"reasoning"}}`))
	e, err := s.Next()
	if err != nil || e.Name != "response.output_item.added" {
		t.Fatalf("%q %v", e.Name, err)
	}
	s.call.wd.ensureFirst() // barrier: the stop of the first-event timer has been applied
	if fc.Armed() != 2 {
		t.Fatalf("timers armed after a non-prelude event: %d, want 2 (total, idle)", fc.Armed())
	}
	// 250 s of raw silence: past the 120 s first-event window from the start (350 s in all) and still
	// inside the 300 s idle window that restarted at 100 s.
	fc.Advance(250 * time.Second)
	if err := s.call.ctx.Err(); err != nil {
		t.Fatalf("the call was cancelled before the idle timer's deadline: %v", err)
	}
	ch := asyncNext(s)
	fc.Advance(51 * time.Second) // 301 s of silence
	wantTimeout(t, within(t, ch, "the idle timeout"), TimerIdle)
}

func TestFirstEventTimerFiresOnPreludeOnly(t *testing.T) {
	fc := newFake()
	g := newGate()
	s := openFake(t, fc, g, created()+inProgress(), nil)
	for i := 0; i < 2; i++ {
		if _, err := s.Next(); err != nil {
			t.Fatal(err)
		}
	}
	if !fc.BlockUntilArmed(3) {
		t.Fatalf("armed %d", fc.Armed())
	}
	// Bytes that are not events (comment lines) do not stop the first-event timer.
	ch := asyncNext(s)
	for i := 0; i < 6; i++ {
		fc.Advance(19 * time.Second)
		sendAndAwait(t, s, g, ": keep-alive\n")
	}
	// 114 s so far; the 120 s first-event timer fires 6 s later.
	fc.Advance(7 * time.Second)
	wantTimeout(t, within(t, ch, "the first-event timeout"), TimerFirstEvent)
	if _, err := s.Next(); err == nil || kindOf(t, err).Timer() != TimerFirstEvent {
		t.Errorf("the timeout is not sticky: %v", err)
	}
}

func TestNoIdleTimerBeforeTheFirstByteFirstEventFiresAt120(t *testing.T) {
	// The response head arrives with no body byte. Only total and first-event run.
	fc := newFake()
	g := newGate()
	tr, _, _ := simple(t, func(_ int, w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-g.done:
		case <-r.Context().Done():
		}
	}, fakeCfg(fc, nil))
	s, err := tr.Open(context.Background(), requestBody)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { close(g.done); _ = s.Close() })
	if !fc.BlockUntilArmed(2) {
		t.Fatalf("armed %d, want total and first-event", fc.Armed())
	}
	ch := asyncNext(s)
	fc.Advance(119 * time.Second)
	if fc.Armed() != 2 {
		t.Fatalf("armed %d: an idle timer exists before the first body byte", fc.Armed())
	}
	fc.Advance(2 * time.Second)
	wantTimeout(t, within(t, ch, "the first-event timeout"), TimerFirstEvent)
}

func TestIdleTimerRunsOnRawBytes(t *testing.T) {
	fc := newFake()
	g := newGate()
	s := openFake(t, fc, g, created(), nil)
	if _, err := s.Next(); err != nil {
		t.Fatal(err)
	}
	g.send(t, ev("response.output_text.delta", `{"type":"response.output_text.delta"}`))
	if _, err := s.Next(); err != nil {
		t.Fatal(err)
	}
	// Bytes that never form an event keep the connection alive; 4 x 200 s > 300 s.
	ch := asyncNext(s)
	for i := 0; i < 4; i++ {
		fc.Advance(200 * time.Second)
		sendAndAwait(t, s, g, ": still here\n")
	}
	if err := s.call.ctx.Err(); err != nil {
		t.Fatalf("raw bytes did not keep the idle timer alive: %v", err)
	}
	fc.Advance(301 * time.Second)
	wantTimeout(t, within(t, ch, "the idle timeout"), TimerIdle)
}

func TestTotalTimer(t *testing.T) {
	fc := newFake()
	g := newGate()
	s := openFake(t, fc, g, created(), func(c *Config) {
		c.FirstEventTimeout = 1000 * time.Hour
		c.IdleTimeout = 1000 * time.Hour
	})
	if _, err := s.Next(); err != nil {
		t.Fatal(err)
	}
	if !fc.BlockUntilArmed(3) { // total, first-event, idle
		t.Fatalf("armed %d", fc.Armed())
	}
	ch := asyncNext(s)
	fc.Advance(30*time.Minute - time.Second)
	if err := s.call.ctx.Err(); err != nil {
		t.Fatalf("cancelled early: %v", err)
	}
	fc.Advance(2 * time.Second)
	wantTimeout(t, within(t, ch, "the total timeout"), TimerTotal)
}

// net/http maps only non-EOF read errors to the cancellation cause, so a body
// cut by a timer can still read as a clean EOF. Next must report the timer, not
// a clean end. Deterministic: the body is already at EOF when the call is cut.
func TestNextReportsTheTimerWhenACutBodyReadsAsEOF(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
		timer Timer
	}{
		{"total", errTotalTimeout, TimerTotal},
		{"idle", errIdleTimeout, TimerIdle},
		{"first-event", errFirstEventTimeout, TimerFirstEvent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(context.Background())
			c := &call{parent: context.Background(), ctx: ctx, cancel: cancel}
			s := newStream(io.NopCloser(strings.NewReader("")), c, http.StatusOK, 1<<10, 1<<10)
			cancel(tc.cause)
			_, err := s.Next()
			wantTimeout(t, nextResult{err: err}, tc.timer)
			if _, again := s.Next(); again != err {
				t.Fatalf("the timeout is not sticky: %v", again)
			}
		})
	}
	t.Run("an uncut body that ends is a clean EOF", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		c := &call{parent: context.Background(), ctx: ctx, cancel: cancel}
		s := newStream(io.NopCloser(strings.NewReader("")), c, http.StatusOK, 1<<10, 1<<10)
		if _, err := s.Next(); err != io.EOF {
			t.Fatalf("an uncut body at an event boundary: %v, want io.EOF", err)
		}
	})
}

// The headers never arrive: the first-event timer (armed when the request body
// was written) ends the wait, and Open reports a timeout, not unreachable.
func TestHeadersNeverArrive(t *testing.T) {
	fc := newFake()
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	tr, _, _ := simple(t, func(_ int, _ http.ResponseWriter, r *http.Request) {
		select {
		case <-hold:
		case <-r.Context().Done():
		}
	}, fakeCfg(fc, nil))
	done := make(chan error, 1)
	go func() {
		_, err := tr.Open(context.Background(), requestBody)
		done <- err
	}()
	if !fc.BlockUntilArmed(2) {
		t.Fatalf("armed %d, want total and first-event", fc.Armed())
	}
	fc.Advance(121 * time.Second)
	err := within(t, done, "Open to time out")
	te := kindOf(t, err)
	if te.Kind() != KindTimeout || te.Timer() != TimerFirstEvent {
		t.Fatalf("kind %v timer %q", te.Kind(), te.Timer())
	}
}

// A slow error body is bounded by the same first-event timer.
func TestErrorBodyThatNeverCompletes(t *testing.T) {
	fc := newFake()
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	tr, _, _ := simple(t, func(_ int, w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		w.(http.Flusher).Flush()
		select {
		case <-hold:
		case <-r.Context().Done():
		}
	}, fakeCfg(fc, nil))
	done := make(chan error, 1)
	go func() {
		_, err := tr.Open(context.Background(), requestBody)
		done <- err
	}()
	if !fc.BlockUntilArmed(2) {
		t.Fatalf("armed %d", fc.Armed())
	}
	fc.Advance(121 * time.Second)
	te := kindOf(t, within(t, done, "Open to time out"))
	if te.Kind() != KindTimeout || te.Timer() != TimerFirstEvent {
		t.Fatalf("kind %v timer %q", te.Kind(), te.Timer())
	}
}

// After the single 401 retry writes a second body, the first-event window starts
// again from that write.
func TestRetryRestartsTheFirstEventWindow(t *testing.T) {
	fc := newFake()
	ls := newLoginStore(t)
	ls.put(liveToken("w1"), "")
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	u := newUpstreamStub(t, func(n int, w http.ResponseWriter, r *http.Request) {
		if n == 1 {
			ls.put(liveToken("w2"), "")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		select {
		case <-hold:
		case <-r.Context().Done():
		}
	})
	tr := newTransportFor(t, ls, u, func(c *Config) { c.Clock = fc })
	done := make(chan error, 1)
	go func() {
		_, err := tr.Open(context.Background(), requestBody)
		done <- err
	}()
	for u.count() < 2 { // wait on state: the retry reached the stub
		select {
		case <-time.After(time.Millisecond):
		case err := <-done:
			t.Fatalf("Open returned early: %v", err)
		}
	}
	if !fc.BlockUntilArmed(2) {
		t.Fatalf("armed %d", fc.Armed())
	}
	fc.Advance(119 * time.Second)
	select {
	case err := <-done:
		t.Fatalf("Open returned before the window closed: %v", err)
	default:
	}
	fc.Advance(2 * time.Second)
	te := kindOf(t, within(t, done, "Open to time out"))
	if te.Kind() != KindTimeout || te.Timer() != TimerFirstEvent {
		t.Fatalf("kind %v timer %q", te.Kind(), te.Timer())
	}
}
