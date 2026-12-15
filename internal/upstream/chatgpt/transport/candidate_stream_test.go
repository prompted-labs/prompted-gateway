package transport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The proofs of the candidate stream rule. A 200 with no declared media type is
// read as a stream only if its first non-blank line begins like an event-stream
// line; everything else is refused as a protocol error. No test here sends
// anything: replies come from a function round tripper or the local stub behind
// the test seam, under the refusing resolver of TestMain.

// candBody is a reply body served by the test: it counts what the transport
// reads and can hand bytes out in small pieces. A silent body (or one with no
// src) waits for the request to end when it has nothing more to give and then
// reports the request's cause, as net/http does for a read the request's end
// cuts off.
type candBody struct {
	src      io.Reader
	silent   bool // after src is used up the body goes silent instead of ending
	chunk    int  // at most this many bytes per Read; 0 means as many as asked
	req      context.Context
	inRead   chan struct{} // closed on the first Read that has to wait
	waitOnce sync.Once
	reads    atomic.Int64
	read     atomic.Int64 // bytes handed to the transport
	closes   atomic.Int64
}

func (b *candBody) Read(p []byte) (int, error) {
	b.reads.Add(1)
	if b.src != nil {
		if b.chunk > 0 && len(p) > b.chunk {
			p = p[:b.chunk]
		}
		n, err := b.src.Read(p)
		b.read.Add(int64(n))
		if n > 0 {
			if err == io.EOF && b.silent {
				err = nil
			}
			return n, err
		}
		if err != nil && !(err == io.EOF && b.silent) {
			return 0, err
		}
	}
	if b.inRead != nil {
		b.waitOnce.Do(func() { close(b.inRead) })
	}
	<-b.req.Done()
	return 0, context.Cause(b.req)
}

func (b *candBody) Close() error { b.closes.Add(1); return nil }

// candReply returns a round tripper answering status with the given content type
// header (absent when setCT is false) and body.
func candReply(status int, ct string, setCT bool, body func(r *http.Request) *candBody) http.RoundTripper {
	return rtFunc(func(r *http.Request) (*http.Response, error) {
		h := http.Header{"X-Request-Id": {"candidate-test"}}
		if setCT {
			h.Set("Content-Type", ct)
		}
		b := body(r)
		b.req = r.Context()
		return &http.Response{StatusCode: status, Header: h, Body: b, Request: r}, nil
	})
}

func candString(s string) func(*http.Request) *candBody {
	return func(*http.Request) *candBody { return &candBody{src: strings.NewReader(s)} }
}

func candTransport(t *testing.T, rt http.RoundTripper, mod func(*Config)) *Transport {
	t.Helper()
	ls := newLoginStore(t)
	ls.put(liveToken("cand"), fakeAccount("cand"))
	return newTransportFor(t, ls, nil, func(c *Config) {
		c.TestRoundTripper = rt
		if mod != nil {
			mod(c)
		}
	})
}

func candOpen(tr *Transport) (*Stream, error) { return tr.Open(context.Background(), requestBody) }

func candWantRefusal(t *testing.T, err error, status int) *Error {
	t.Helper()
	var te *Error
	if !errors.As(err, &te) || te.Kind() != KindProtocol {
		t.Fatalf("error %T %v, want the protocol refusal", err, err)
	}
	if te.Status() != status {
		t.Errorf("status %d, want %d", te.Status(), status)
	}
	return te
}

// ---- which responses are candidates ----

const candValid = "event: response.created\ndata: {\"type\":\"response.created\"}\n\n"

func TestCandidateRule_OnlyA200WithNoDeclaredTypeIsACandidate(t *testing.T) {
	type tc struct {
		name   string
		status int
		ct     string
		setCT  bool
		want   string // "stream" or "refused"
		media  Media
		reads  bool // may the body be read (only a candidate's)
	}
	cases := []tc{
		{"absent", 200, "", false, "stream", "", true},
		{"empty", 200, "", true, "stream", "", true},
		{"blank", 200, "  \t ", true, "stream", "", true},
		{"declared event stream", 200, "text/event-stream", true, "stream", "", true},
		{"declared event stream with a parameter", 200, "Text/Event-Stream; charset=utf-8", true, "stream", "", true},
		{"declared json", 200, "application/json", true, "refused", MediaJSON, false},
		{"declared vendor json", 200, "application/problem+json", true, "refused", MediaJSON, false},
		{"declared html", 200, "text/html", true, "refused", MediaHTML, false},
		{"declared text", 200, "text/plain", true, "refused", MediaText, false},
		{"declared other", 200, "application/octet-stream", true, "refused", MediaOther, false},
		{"declared malformed", 200, "text/html; charset", true, "refused", MediaMalformed, false},
		{"malformed event stream", 200, "text/event-stream; charset", true, "refused", MediaMalformed, false},
		{"201 with no type", 201, "", false, "refused", MediaNone, false},
		{"202 with no type", 202, "", false, "refused", MediaNone, false},
		{"204 with no type", 204, "", false, "refused", MediaNone, false},
		{"206 with no type", 206, "", false, "refused", MediaNone, false},
		{"302 with no type", 302, "", false, "refused", MediaNone, false},
		{"303 with no type", 303, "", false, "refused", MediaNone, false},
		{"308 with no type", 308, "", false, "refused", MediaNone, false},
		{"102 with no type", 102, "", false, "refused", MediaNone, false},
		{"201 with an event stream", 201, "text/event-stream", true, "refused", MediaSSE, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var body *candBody
			tr := candTransport(t, candReply(c.status, c.ct, c.setCT, func(*http.Request) *candBody {
				body = &candBody{src: strings.NewReader(candValid)}
				return body
			}), nil)
			s, err := candOpen(tr)
			if c.want == "stream" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				defer s.Close()
				if e, err := s.Next(); err != nil || e.Name != "response.created" {
					t.Fatalf("first event %q, %v", e.Name, err)
				}
			} else {
				te := candWantRefusal(t, err, c.status)
				if te.Media() != c.media {
					t.Errorf("media %q, want %q", te.Media(), c.media)
				}
				if te.Status() != c.status {
					t.Errorf("status %d, want %d", te.Status(), c.status)
				}
			}
			if !c.reads && body.reads.Load() != 0 {
				t.Errorf("%d reads of a body the rule does not examine", body.reads.Load())
			}
			if c.want != "stream" && body.closes.Load() != 1 {
				t.Errorf("%d closes of a refused response's body, want 1", body.closes.Load())
			}
		})
	}
}

// A declared type is never overridden by sniffing: a declared json reply that holds
// a perfect event stream is still refused, and so is every status but 200.
func TestCandidateRule_NoSniffingOfADeclaredType(t *testing.T) {
	for _, ct := range []string{"application/json", "text/html", "text/plain", "application/octet-stream", "text/html; charset"} {
		var body *candBody
		tr := candTransport(t, candReply(200, ct, true, func(*http.Request) *candBody {
			body = &candBody{src: strings.NewReader(candValid)}
			return body
		}), nil)
		if _, err := candOpen(tr); err == nil {
			t.Errorf("a %q reply with a valid stream body was accepted", ct)
		}
		if body.reads.Load() != 0 {
			t.Errorf("%q: the body of a declared type was read", ct)
		}
	}
}

// Nothing configures this. The configuration has exactly the expected fields,
// none of them a switch, and the environment is not consulted (the tripwire
// environment of TestMain would catch a read of it as a changed outcome).
func TestCandidateRule_NoSwitch(t *testing.T) {
	want := []string{"Store", "Version", "Clock", "ConnectTimeout", "FirstEventTimeout", "IdleTimeout", "TotalTimeout",
		"MaxLineBytes", "MaxEventBytes", "MaxStreamBytes", "TestRoundTripper"}
	typ := reflect.TypeOf(Config{})
	var got []string
	for i := 0; i < typ.NumField(); i++ {
		got = append(got, typ.Field(i).Name)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Config fields %v, want exactly %v", got, want)
	}
	// One behaviour for every caller: the same reply gives the same outcome with a
	// differently configured transport and with odd environment values set.
	t.Setenv("CHATGPT_CANDIDATE_STREAM", "off")
	t.Setenv("CANDIDATE_STREAM", "0")
	for _, mod := range []func(*Config){nil, func(c *Config) { c.Version = "x" }, func(c *Config) { c.MaxStreamBytes = 1 << 30 }} {
		tr := candTransport(t, candReply(200, "", false, candString(candValid)), mod)
		s, err := candOpen(tr)
		if err != nil {
			t.Fatalf("refused under a variant configuration: %v", err)
		}
		_ = s.Close()
	}
}

// ---- the first-line check and its refusal ----

func TestCandidateRule_FirstLineTable(t *testing.T) {
	accept := []struct{ name, body string }{
		{"data", "data: {}\n\n"},
		{"data with no space", "data:{}\n\n"},
		{"event", "event: x\ndata: {}\n\n"},
		{"id", "id: 7\ndata: {}\n\n"},
		{"retry", "retry: 100\ndata: {}\n\n"},
		{"comment", ": keepalive\n\ndata: {}\n\n"},
		{"empty comment", ":\n\ndata: {}\n\n"},
		{"leading blank lines", "\n\n\ndata: {}\n\n"},
		{"leading CRLF lines", "\r\n\r\ndata: {}\n\n"},
		{"valid first line then an invalid one", "data: {}\nGARBAGE\n\n"},
		{"exactly 63 blank bytes then data", strings.Repeat("\n", 59) + "data:\n\n"},
	}
	for _, c := range accept {
		t.Run("accept: "+c.name, func(t *testing.T) {
			tr := candTransport(t, candReply(200, "", false, candString(c.body)), nil)
			s, err := candOpen(tr)
			if err != nil {
				t.Fatalf("refused: %v", err)
			}
			defer s.Close()
			var te *Error
			for i := 0; i < 4; i++ {
				_, err := s.Next()
				if err == nil {
					continue
				}
				if errors.As(err, &te) && te.Kind() == KindProtocol {
					t.Fatalf("a protocol refusal after the stream opened: %v", err)
				}
				break
			}
		})
	}
	refuse := []struct{ name, body string }{
		{"json object", `{"error":"x"}`},
		{"json array", `[1,2]`},
		{"html", "<html><body>x</body></html>"},
		{"plain text", "hello there\n"},
		{"binary", "\x89PNG\r\n\x1a\n"},
		{"NUL first byte", "\x00data: x\n\n"},
		{"empty body", ""},
		{"one newline only", "\n"},
		{"blank lines only", strings.Repeat("\n", 200)},
		{"a very long first line", strings.Repeat("a", 1<<20)},
		{"space before the field", " data: x\n\n"},
		{"upper case field", "DATA: x\n\n"},
		{"field without a colon", "data\n\n"},
		{"near miss", "datax: y\n\n"},
		{"a field the stream does not use", "foo: x\n\n"},
		{"a prefix that the body ends inside", "dat"},
		{"a prefix that the body ends inside, 2", "ev"},
		{"window used up by blank lines", strings.Repeat("\n", 64) + "data: x\n\n"},
		{"window used up exactly", strings.Repeat("\r\n", 32) + "data: x\n\n"},
	}
	for _, c := range refuse {
		t.Run("refuse: "+c.name, func(t *testing.T) {
			var body *candBody
			tr := candTransport(t, candReply(200, "", false, func(*http.Request) *candBody {
				body = &candBody{src: strings.NewReader(c.body)}
				return body
			}), nil)
			_, err := candOpen(tr)
			te := candWantRefusal(t, err, 200)
			if body.closes.Load() != 1 {
				t.Errorf("%d closes, want 1", body.closes.Load())
			}
			// The ordinary protocol refusal, with no extra fields set.
			if te.Error() != "chatgpt transport: unexpected response" || te.ErrorClass() != "upstream_protocol" ||
				te.UpstreamErrorCode() != "" || te.Timer() != TimerNone || te.Cap() != CapNone {
				t.Errorf("the refusal is not the ordinary protocol refusal: %q %q %q", te.Error(), te.ErrorClass(), te.UpstreamErrorCode())
			}
			if len(te.HeaderNames()) == 0 || te.HeaderNames()[0] != "X-Request-Id" {
				t.Errorf("header names %v", te.HeaderNames())
			}
		})
	}
}

// The refusal is field for field the ordinary protocol refusal: the same value
// as the protocol constructor builds from the same three facts.
func TestCandidateRule_TheRefusalIsTheOrdinaryProtocolRefusal(t *testing.T) {
	tr := candTransport(t, candReply(200, "", false, candString("not a stream")), nil)
	_, err := candOpen(tr)
	te := candWantRefusal(t, err, 200)
	want := newProtocolError(200, MediaNone, []string{"X-Request-Id"})
	if !reflect.DeepEqual(te, want) {
		t.Errorf("refusal %+v, want %+v", *te, *want)
	}
	typ := reflect.TypeOf(*te)
	if typ.NumField() != 6 {
		t.Errorf("the Error type has %d fields: a candidate must add none", typ.NumField())
	}
}

// ---- nothing beyond the window; the bytes come back to the parser ----

func TestCandidateRule_ReadsNothingBeyondTheWindow(t *testing.T) {
	// One byte per read makes the examined count visible at the source.
	for _, c := range []struct {
		name string
		body string
		want int64 // bytes handed to the transport before the decision
	}{
		{"decided by the first byte", "{" + strings.Repeat("x", 4096), 1},
		{"a comment is decided by its first byte", ": a\n\ndata: {}\n\n", 1},
		{"a field is decided by its prefix", "data: " + strings.Repeat("x", 4096), 5},
		{"event needs six", "event: " + strings.Repeat("x", 4096), 6},
		{"blank lines count", strings.Repeat("\n", 4096), 64},
		{"blank lines then a field", strings.Repeat("\n", 10) + "retry: " + strings.Repeat("x", 4096), 16},
	} {
		t.Run(c.name, func(t *testing.T) {
			var body *candBody
			tr := candTransport(t, candReply(200, "", false, func(*http.Request) *candBody {
				body = &candBody{src: strings.NewReader(c.body), chunk: 1}
				return body
			}), nil)
			s, err := candOpen(tr)
			if s != nil {
				defer s.Close()
			}
			_ = err
			if got := body.read.Load(); got != c.want {
				t.Errorf("%d bytes read from the body before the decision, want %d", got, c.want)
			}
			if candidateWindow != 64 {
				t.Errorf("the window is %d, not 64", candidateWindow)
			}
		})
	}
}

// The examined bytes go back to the parser: nothing is lost or doubled, however the
// body is cut into reads.
func TestCandidateRule_TheExaminedBytesReachTheParser(t *testing.T) {
	body := "\n\r\n: hello\r\nevent: a\ndata: 1\n\nevent: b\ndata: 2\ndata: 3\n\n"
	for _, chunk := range []int{0, 1, 2, 3, 7, 64, 65} {
		t.Run(fmt.Sprint("chunk ", chunk), func(t *testing.T) {
			tr := candTransport(t, candReply(200, "", false, func(*http.Request) *candBody {
				return &candBody{src: strings.NewReader(body), chunk: chunk}
			}), nil)
			s, err := candOpen(tr)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			e1, err := s.Next()
			if err != nil || e1.Name != "a" || string(e1.Data) != "1" {
				t.Fatalf("first event %q %q %v", e1.Name, e1.Data, err)
			}
			e2, err := s.Next()
			if err != nil || e2.Name != "b" || string(e2.Data) != "2\n3" {
				t.Fatalf("second event %q %q %v", e2.Name, e2.Data, err)
			}
			if _, err := s.Next(); err != io.EOF {
				t.Fatalf("end %v", err)
			}
		})
	}
}

// The examination goes through the metered body, so the idle timer and the
// stream byte count see those bytes; there is no second buffer.
func TestCandidateRule_TheExaminationIsMeteredAndUsesTheStreamsOwnReader(t *testing.T) {
	fc := newFake()
	var body *candBody
	tr := candTransport(t, candReply(200, "", false, func(*http.Request) *candBody {
		body = &candBody{src: strings.NewReader(": hi\n")}
		return body
	}), func(c *Config) { c.Clock = fc })
	s, err := candOpen(tr)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got, want := readBytes(s), body.read.Load(); got != want || got == 0 {
		t.Errorf("the metered body counted %d bytes, the source handed out %d", got, want)
	}
	if !fc.BlockUntilArmed(3) {
		t.Errorf("%d timers armed after the examination, want total, first-event and idle", fc.Armed())
	}
	if s.br == nil || s.br.Buffered() == 0 {
		t.Error("the examined bytes are not waiting in the stream's own reader")
	}
	// the stream cap counts the examined bytes: a cap of 3 is hit by a 4-byte start
	tr2 := candTransport(t, candReply(200, "", false, candString("data: x\n\n")), func(c *Config) { c.MaxStreamBytes = 3 })
	s2, err := candOpen(tr2)
	if err == nil {
		defer s2.Close()
		for err == nil {
			_, err = s2.Next()
		}
	}
	if te := kindOf(t, err); te.Kind() != KindCap || te.Cap() != CapStream {
		t.Errorf("kind %v cap %q, want the stream cap", te.Kind(), te.Cap())
	}
}

// ---- the caps and timers apply from the first byte ----

func TestCandidateRule_CapsApplyFromTheFirstByte(t *testing.T) {
	t.Run("line cap", func(t *testing.T) {
		tr := candTransport(t, candReply(200, "", false, candString("data: "+strings.Repeat("a", 3000)+"\n\n")), func(c *Config) { c.MaxLineBytes = 1000 })
		s, err := candOpen(tr)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		_, err = s.Next()
		if te := kindOf(t, err); te.Kind() != KindCap || te.Cap() != CapLine {
			t.Errorf("kind %v cap %q", te.Kind(), te.Cap())
		}
	})
	t.Run("event cap", func(t *testing.T) {
		var b strings.Builder
		for i := 0; i < 300; i++ {
			b.WriteString("data: " + strings.Repeat("c", 90) + "\n")
		}
		b.WriteString("\n")
		tr := candTransport(t, candReply(200, "", false, candString(b.String())), func(c *Config) { c.MaxEventBytes = 10_000 })
		s, err := candOpen(tr)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		_, err = s.Next()
		if te := kindOf(t, err); te.Kind() != KindCap || te.Cap() != CapEvent {
			t.Errorf("kind %v cap %q", te.Kind(), te.Cap())
		}
	})
	t.Run("stream cap: a long run of valid lines hits the default 256 MiB cap", func(t *testing.T) {
		const dataLen = 900_000
		ev := []byte("event: e\ndata: " + strings.Repeat("d", dataLen) + "\n\n")
		var served atomic.Int64
		tr := candTransport(t, candReply(200, "", false, func(*http.Request) *candBody {
			return &candBody{src: &candGen{pattern: ev, served: &served}}
		}), nil)
		s, err := candOpen(tr)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		n := 0
		for err == nil {
			_, err = s.Next()
			n++
		}
		te := kindOf(t, err)
		if te.Kind() != KindCap || te.Cap() != CapStream || te.ErrorClass() != "cap_exceeded" {
			t.Fatalf("kind %v cap %q after %d events", te.Kind(), te.Cap(), n)
		}
		if served.Load() > int64(defaultMaxStreamBytes)+int64(2*readBufSize) {
			t.Errorf("%d bytes were served: the cap did not hold", served.Load())
		}
		if n < 250 {
			t.Errorf("only %d events before the cap", n)
		}
	})
}

// candGen is an endless body: the same event over and over.
type candGen struct {
	pattern []byte
	off     int
	served  *atomic.Int64
}

func (g *candGen) Read(p []byte) (int, error) {
	n := copy(p, g.pattern[g.off:])
	g.off = (g.off + n) % len(g.pattern)
	g.served.Add(int64(n))
	return n, nil
}

// The three caps and the three timers are the documented defaults; the candidate
// rule adds none and raises none. (The gate in internal/gates pins the same
// values in the source text; this checks the values the transport actually runs
// with.)
func TestCandidateRule_CapsAndTimersAreTheDefaults(t *testing.T) {
	ls := newLoginStore(t)
	ls.put(liveToken("pin"), "")
	cfg, err := Config{Store: ls.open()}.withDefaults()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.FirstEventTimeout != 120*time.Second || cfg.IdleTimeout != 300*time.Second || cfg.TotalTimeout != 30*time.Minute {
		t.Errorf("timers %v %v %v", cfg.FirstEventTimeout, cfg.IdleTimeout, cfg.TotalTimeout)
	}
	if cfg.MaxLineBytes != 1<<20 || cfg.MaxEventBytes != 4<<20 || cfg.MaxStreamBytes != 256<<20 {
		t.Errorf("caps %d %d %d", cfg.MaxLineBytes, cfg.MaxEventBytes, cfg.MaxStreamBytes)
	}
	if candidateWindow != 64 || readBufSize != 32<<10 {
		t.Errorf("window %d, read buffer %d", candidateWindow, readBufSize)
	}
}

// The 64 bytes are a ceiling. A valid first line followed by silence ends
// as the first-event timeout, and Open does not wait for more bytes.
func TestCandidateRule_ValidFirstLineThenSilenceIsTheFirstEventTimeout(t *testing.T) {
	for _, first := range []string{": keepalive\n", "data: ", "event:", "id:", ":", "\n\n\nretry:"} {
		t.Run(fmt.Sprintf("%q", first), func(t *testing.T) {
			fc := newFake()
			tr := candTransport(t, candReply(200, "", false, func(*http.Request) *candBody {
				return &candBody{src: strings.NewReader(first), silent: true}
			}), func(c *Config) { c.Clock = fc })
			done := make(chan *Stream, 1)
			go func() {
				s, err := candOpen(tr)
				if err != nil {
					t.Errorf("Open: %v", err)
				}
				done <- s
			}()
			s := within(t, done, "Open to return without waiting for 64 bytes")
			if s == nil {
				return
			}
			defer s.Close()
			if !fc.BlockUntilArmed(3) {
				t.Fatalf("armed %d", fc.Armed())
			}
			ch := asyncNext(s)
			fc.Advance(121 * time.Second)
			r := within(t, ch, "the first-event timeout")
			te := kindOf(t, r.err)
			if te.Kind() != KindTimeout || te.Timer() != TimerFirstEvent {
				t.Fatalf("kind %v timer %q, want the first-event timeout, not a protocol refusal", te.Kind(), te.Timer())
			}
		})
	}
}

// A timer or the caller's cancellation that fires while the first line
// is being waited for is reported as itself, never as the protocol refusal.
func TestCandidateRule_ATimerOrACancelDuringTheExaminationIsReportedAsItself(t *testing.T) {
	for _, start := range []string{"", "da", "ev", "\n\n"} {
		t.Run(fmt.Sprintf("timer after %q", start), func(t *testing.T) {
			fc := newFake()
			inRead := make(chan struct{})
			tr := candTransport(t, candReply(200, "", false, func(*http.Request) *candBody {
				return &candBody{src: strings.NewReader(start), silent: true, inRead: inRead}
			}), func(c *Config) { c.Clock = fc })
			done := make(chan error, 1)
			go func() { _, err := candOpen(tr); done <- err }()
			within(t, inRead, "the examination to wait for bytes")
			if !fc.BlockUntilArmed(2) {
				t.Fatalf("armed %d", fc.Armed())
			}
			fc.Advance(121 * time.Second)
			err := within(t, done, "Open to return")
			te := kindOf(t, err)
			if te.Kind() != KindTimeout || te.Timer() != TimerFirstEvent {
				t.Fatalf("kind %v timer %q, want the first-event timeout", te.Kind(), te.Timer())
			}
		})
	}
	t.Run("the total timer", func(t *testing.T) {
		fc := newFake()
		inRead := make(chan struct{})
		tr := candTransport(t, candReply(200, "", false, func(*http.Request) *candBody {
			return &candBody{src: strings.NewReader(""), silent: true, inRead: inRead}
		}), func(c *Config) { c.Clock = fc; c.FirstEventTimeout = 2 * time.Hour })
		done := make(chan error, 1)
		go func() { _, err := candOpen(tr); done <- err }()
		within(t, inRead, "the examination to wait for bytes")
		fc.BlockUntilArmed(2)
		fc.Advance(31 * time.Minute)
		te := kindOf(t, within(t, done, "Open to return"))
		if te.Kind() != KindTimeout || te.Timer() != TimerTotal {
			t.Fatalf("kind %v timer %q", te.Kind(), te.Timer())
		}
	})
	t.Run("the caller's own cancellation", func(t *testing.T) {
		inRead := make(chan struct{})
		tr := candTransport(t, candReply(200, "", false, func(*http.Request) *candBody {
			return &candBody{src: strings.NewReader("d"), silent: true, inRead: inRead}
		}), nil)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { _, err := tr.Open(ctx, requestBody); done <- err }()
		within(t, inRead, "the examination to wait for bytes")
		cancel()
		err := within(t, done, "Open to return")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error %v, want the caller's context.Canceled", err)
		}
		var te *Error
		if errors.As(err, &te) {
			t.Errorf("a transport error %v for the caller's own cancellation", te.Kind())
		}
	})
	t.Run("a body that ends first is the refusal, not a timeout", func(t *testing.T) {
		fc := newFake()
		tr := candTransport(t, candReply(200, "", false, candString("da")), func(c *Config) { c.Clock = fc })
		_, err := candOpen(tr)
		candWantRefusal(t, err, 200)
	})
	t.Run("a read that fails is not a refusal", func(t *testing.T) {
		tr := candTransport(t, candReply(200, "", false, func(*http.Request) *candBody {
			return &candBody{src: io.MultiReader(strings.NewReader("da"), errReader{errors.New("connection reset")})}
		}), nil)
		_, err := candOpen(tr)
		if te := kindOf(t, err); te.Kind() != KindTruncated {
			t.Errorf("kind %v, want the truncation kind", te.Kind())
		}
	})
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

// A candidate over a real connection (the production connection layer pointed at
// the local stub): the same outcomes as above through net/http.
func TestCandidateRule_OverTheStub(t *testing.T) {
	noType := func(body string) func(int, http.ResponseWriter, *http.Request) {
		return func(_ int, w http.ResponseWriter, _ *http.Request) {
			w.Header()["Content-Type"] = nil
			w.WriteHeader(200)
			_, _ = io.WriteString(w, body)
		}
	}
	t.Run("a stream", func(t *testing.T) {
		tr, _, _ := simple(t, noType(okStream()), nil)
		s, err := candOpen(tr)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		names, err := readAll(t, s)
		if err != io.EOF || len(names) != 4 {
			t.Fatalf("events %v, %v", names, err)
		}
	})
	t.Run("slow drip", func(t *testing.T) {
		tr, _, _ := simple(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
			w.Header()["Content-Type"] = nil
			w.WriteHeader(200)
			f := w.(http.Flusher)
			for _, b := range []byte(okStream()) {
				_, _ = w.Write([]byte{b})
				f.Flush()
			}
		}, nil)
		s, err := candOpen(tr)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if names, err := readAll(t, s); err != io.EOF || len(names) != 4 {
			t.Fatalf("events %v, %v", names, err)
		}
	})
	t.Run("not a stream", func(t *testing.T) {
		tr, _, _ := simple(t, noType(`{"detail":"nope"}`), nil)
		_, err := candOpen(tr)
		candWantRefusal(t, err, 200)
	})
	t.Run("the request is the same whatever the reply", func(t *testing.T) {
		a, ua, _ := simple(t, noType(okStream()), nil)
		b, ub, _ := simple(t, nil, nil)
		for _, tr := range []*Transport{a, b} {
			s, err := candOpen(tr)
			if err != nil {
				t.Fatal(err)
			}
			_ = s.Close()
		}
		ra, rb := ua.requests(), ub.requests()
		if len(ra) != 1 || len(rb) != 1 {
			t.Fatalf("%d and %d requests", len(ra), len(rb))
		}
		if ra[0].method != rb[0].method || ra[0].host != rb[0].host || ra[0].path != rb[0].path || string(ra[0].body) != string(rb[0].body) {
			t.Error("the request line or body depends on the reply")
		}
		names := func(h http.Header) []string {
			var out []string
			for k := range h {
				out = append(out, k)
			}
			return out
		}
		if len(names(ra[0].header)) != len(names(rb[0].header)) {
			t.Errorf("header sets differ: %v vs %v", names(ra[0].header), names(rb[0].header))
		}
		for k, v := range rb[0].header {
			if k == "Authorization" || k == "Content-Length" {
				continue
			}
			if !reflect.DeepEqual(ra[0].header[k], v) {
				t.Errorf("header %q differs", k)
			}
		}
	})
}

// ---- the leak sentinel, extended to candidate bodies ----

func TestCandidateRule_LeakSentinel(t *testing.T) {
	markers := []string{"SENTINEL-cand-body-1f7a", "SENTINEL-cand-first-line-83c2", "SENTINEL-cand-comment-5be0"}
	bodies := map[string]string{
		"json":            `{"detail":"` + markers[0] + `"}`,
		"html":            "<html>" + markers[0] + "</html>",
		"text":            markers[0],
		"binary":          "\x00\x01" + markers[0],
		"long first line": strings.Repeat("a", 5000) + markers[0],
		"near miss":       "datax: " + markers[1],
		"prefix and eof":  "da",
		"blank lines":     strings.Repeat("\n", 70) + "data: " + markers[1],
		"leading space":   " data: " + markers[1],
	}
	for name, body := range bodies {
		t.Run("refused: "+name, func(t *testing.T) {
			d := newDbgRun(t)
			var cb *candBody
			tr := candDbgTransport(d, candReply(200, "", false, func(*http.Request) *candBody {
				cb = &candBody{src: strings.NewReader(body)}
				return cb
			}))
			s := d.open(tr)
			if s != nil {
				t.Fatal("a body that is not a stream was accepted")
			}
			candCheckNoMarkers(t, d, markers)
			var te *Error
			if !errors.As(d.errs[0], &te) || te.Kind() != KindProtocol {
				t.Fatalf("error %v", d.errs[0])
			}
			if b, err := json.Marshal(te); err != nil || strings.Contains(string(b), "SENTINEL") {
				t.Errorf("the refusal marshals to %s (%v)", b, err)
			}
		})
	}
	t.Run("accepted: a comment first line", func(t *testing.T) {
		d := newDbgRun(t)
		tr := candDbgTransport(d, candReply(200, "", false, candString(": "+markers[2]+"\n\n"+"event: x\ndata: ok\n\n")))
		s := d.open(tr)
		if s == nil {
			t.Fatalf("refused: %v", d.errs)
		}
		e, err := s.Next()
		if err != nil || e.Name != "x" || string(e.Data) != "ok" {
			t.Fatalf("event %q %q %v", e.Name, e.Data, err)
		}
		for _, h := range append([]string{e.Name, string(e.Data), fmt.Sprint(s.Status())}, s.HeaderNames()...) {
			if strings.Contains(h, "SENTINEL") {
				t.Errorf("the comment's marker reached an event or field: %q", h)
			}
		}
		_, err = s.Next()
		d.note(err)
		candCheckNoMarkers(t, d, markers)
	})
	t.Run("accepted then a truncation", func(t *testing.T) {
		d := newDbgRun(t)
		tr := candDbgTransport(d, candReply(200, "", false, candString("data: "+markers[1])))
		s := d.open(tr)
		if s == nil {
			t.Fatalf("refused: %v", d.errs)
		}
		d.drain(s)
		if len(d.errs) == 0 {
			t.Fatal("no error")
		}
		candCheckNoMarkers(t, d, markers)
	})
}

// candDbgTransport is dbgRun.transport over a function round tripper.
func candDbgTransport(d *dbgRun, rt http.RoundTripper) *Transport {
	d.t.Helper()
	return d.transport(nil, func(c *Config) { c.TestRoundTripper = rt })
}

func candCheckNoMarkers(t *testing.T, d *dbgRun, markers []string) {
	t.Helper()
	var sb strings.Builder
	sb.WriteString(d.buf.String())
	for _, s := range d.text {
		sb.WriteString(s)
		sb.WriteByte('|')
	}
	for _, e := range d.errs {
		lg := slog.New(slog.NewJSONHandler(&sb, &slog.HandlerOptions{Level: slog.LevelDebug}))
		lg.Debug("x", slog.Any("err", e), slog.Any("deref", e))
		fmt.Fprintf(&sb, "%v %+v %#v %s %q %d %x", e, e, e, e, e, e, e)
	}
	out := sb.String()
	for _, m := range markers {
		if strings.Contains(out, m) {
			t.Errorf("marker %q reached an output", m)
		}
	}
	for _, frag := range []string{"SENTINEL", "datax", "<html>"} {
		if strings.Contains(out, frag) {
			t.Errorf("a fragment of the examined bytes (%q) reached an output", frag)
		}
	}
}
