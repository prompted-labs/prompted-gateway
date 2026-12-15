package transport

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"sync/atomic"
)

// readBufSize is the bufio read size. A line is accumulated from reads of at
// most this size, so memory is bounded by the line cap plus this buffer.
const readBufSize = 32 << 10

// Event is one server-sent event: the upstream's own event name and its data
// payload (multiple data lines joined with a newline).
type Event struct {
	// Name is the "event:" field, or, when the stream omits it, the "type" of the
	// JSON payload; "" when neither is present.
	Name string
	// Data is the payload. It is valid only until the next call to Next.
	Data []byte
}

// isPrelude reports whether name is in the Responses prelude set: the events
// that do not stop the first-event timer.
func isPrelude(name string) bool {
	return name == "response.created" || name == "response.in_progress"
}

// Stream is the response body of a successful call, read as SSE under the
// first-event, idle and total timers and the line, event and stream size caps.
// It is what Open returns; nothing wraps it.
//
// Next is for one consumer. Close may be called from any goroutine and is
// idempotent. After the caller has finished with the stream it MUST call Close:
// that ends the connection, the watchdog goroutine and the request context.
type Stream struct {
	call   *call
	body   io.ReadCloser
	br     *bufio.Reader
	maxLn  int
	maxEv  int
	line   []byte
	data   bytes.Buffer
	status int
	names  []string // response header names, sorted and canonical; never values
	err    error    // sticky terminal error
	closed atomic.Bool
}

func newStream(body io.ReadCloser, c *call, status, maxLine, maxEvent int) *Stream {
	return &Stream{call: c, body: body, br: bufio.NewReaderSize(body, readBufSize), maxLn: maxLine, maxEv: maxEvent, status: status}
}

// Status is the HTTP status of the response (always 200 for a Stream).
func (s *Stream) Status() int { return s.status }

// HeaderNames returns the names of the response headers, canonical and sorted,
// each once. It never returns a value, and nothing else of the header map is
// reachable from a Stream (header names only; the turn-state header is reported
// by presence alone, never echoed). The slice is a copy.
func (s *Stream) HeaderNames() []string { return append([]string(nil), s.names...) }

// Bounds on the names a Stream reports. A response header name is chosen by the
// server, can be up to the header-bytes cap long and can hold bytes a record
// should not carry, so the list is bounded and closed to a safe alphabet.
const (
	maxHeaderNames   = 64
	maxHeaderNameLen = 64
	otherHeaderName  = "(other)"
)

// responseHeaderNames is the one place the response header map is read: it keeps
// the names and drops every value. A source gate pins its shape and its single
// call site.
func responseHeaderNames(h http.Header) []string {
	seen := make(map[string]bool, len(h))
	names := make([]string, 0, len(h))
	for k := range h {
		c := http.CanonicalHeaderKey(k)
		if !seen[c] {
			seen[c] = true
			names = append(names, c)
		}
	}
	sort.Strings(names)
	return boundHeaderNames(names)
}

// boundHeaderNames replaces a name that is too long or holds a byte outside
// [A-Za-z0-9_.-] by one fixed marker, removes duplicates the replacement made,
// and keeps at most maxHeaderNames entries (the marker, when present, last).
func boundHeaderNames(in []string) []string {
	out := make([]string, 0, len(in))
	other := false
	for _, n := range in {
		if !safeHeaderName(n) {
			other = true
			continue
		}
		out = append(out, n)
	}
	if len(out) > maxHeaderNames-1 {
		out = out[:maxHeaderNames-1]
		other = true
	}
	if other {
		out = append(out, otherHeaderName)
	}
	return out
}

func safeHeaderName(n string) bool {
	if n == "" || len(n) > maxHeaderNameLen {
		return false
	}
	for i := 0; i < len(n); i++ {
		c := n[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_', c == '.':
		default:
			return false
		}
	}
	return true
}

// Next returns the next event. It returns io.EOF when the body ended cleanly at
// an event boundary; whether the stream ended on its terminal event is for the
// decoder to judge. Every other end is an error: a timer's *Error, a cap's
// *Error, a truncation *Error, the caller's own context error, or ErrClosed
// after Close. The error is sticky.
func (s *Stream) Next() (Event, error) {
	if s.closed.Load() {
		return Event{}, ErrClosed
	}
	if s.err != nil {
		return Event{}, s.err
	}
	name, data, err := s.readEvent()
	if err != nil {
		if errors.Is(err, io.EOF) {
			s.err = io.EOF
			// net/http maps only non-EOF read errors to the cancellation cause, so a
			// call a timer (or the caller) has already cut can still surface as a
			// clean EOF from the body. A cancelled call is never a clean end.
			if e, ok := s.call.cancelled(); ok {
				s.err = e
			}
		} else {
			s.err = s.call.classifyRead(err)
		}
		s.release()
		return Event{}, s.err
	}
	if !isPrelude(name) {
		s.call.wd.stopFirst()
	}
	return Event{Name: name, Data: data}, nil
}

// Close implements the owner's release. It is idempotent.
func (s *Stream) Close() error {
	s.closed.Store(true)
	s.release()
	return nil
}

// release closes the body and ends the call's timers and request.
func (s *Stream) release() {
	_ = s.body.Close()
	s.call.release()
}

// candidateWindow is the most bytes of a candidate stream's start that
// checkFirstLine examines. It is a ceiling, not a fill requirement.
const candidateWindow = 64

// firstLinePrefixes are the five ways the first non-blank line of an event
// stream may begin: the four SSE fields the transport knows and a comment.
var firstLinePrefixes = [...]string{"event:", "data:", "id:", "retry:", ":"}

// errNotStream says the start of a candidate is not an event stream. It is
// internal: Open turns it into the one protocol refusal, so its text reaches
// nobody.
var errNotStream = errors.New("chatgpt transport: not an event stream")

// checkFirstLine is the only function that reads a body for classification
// (a source gate pins this). It takes no header. For a candidate stream (a 200
// that declares no media type) it peeks at the start of the body, through the
// stream's own buffered reader over the metered body, so the caps and the idle
// timer count the bytes and no second buffer exists, and the peeked bytes stay
// in front of the parser. It looks at no more than candidateWindow bytes, skips
// leading blank lines, and decides as soon as the first non-blank line's prefix
// is known: it returns nil when that line begins with one of firstLinePrefixes,
// errNotStream when it cannot, when the body ends first, or when the window is
// used up. A timer or the caller's cancellation that surfaces while it waits is
// returned as itself, never as errNotStream. The examined bytes are only
// compared: they are assigned nowhere, formatted nowhere and returned nowhere,
// and their count is not kept.
func (s *Stream) checkFirstLine() error {
	for k := 1; k <= candidateWindow; k++ {
		b, err := s.br.Peek(k)
		if err != nil {
			if e, ok := s.call.cancelled(); ok {
				return e
			}
			if errors.Is(err, io.EOF) {
				return errNotStream
			}
			return s.call.classifyRead(err)
		}
		i := 0
		for i < len(b) && (b[i] == '\n' || b[i] == '\r') {
			i++
		}
		rest := b[i:]
		if len(rest) == 0 {
			continue
		}
		undecided := false
		for _, p := range firstLinePrefixes {
			n := len(rest)
			if n > len(p) {
				n = len(p)
			}
			match := true
			for j := 0; j < n; j++ {
				if rest[j] != p[j] {
					match = false
					break
				}
			}
			if !match {
				continue
			}
			if len(rest) >= len(p) {
				return nil
			}
			undecided = true
		}
		if !undecided {
			return errNotStream
		}
	}
	return errNotStream
}

// errMidEvent marks an end of body in the middle of an event.
var errMidEvent = errors.New("chatgpt transport: body ended inside an event")

// readLine returns one line without its terminator, bounded by maxLn. The
// returned slice is valid until the next call.
func (s *Stream) readLine() ([]byte, error) {
	s.line = s.line[:0]
	for {
		chunk, err := s.br.ReadSlice('\n')
		s.line = append(s.line, chunk...)
		if len(s.line) > s.maxLn+2 {
			return nil, errLineCap
		}
		if err == nil {
			l := bytes.TrimSuffix(s.line, []byte("\n"))
			l = bytes.TrimSuffix(l, []byte("\r"))
			if len(l) > s.maxLn {
				return nil, errLineCap
			}
			return l, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) && len(s.line) > 0 {
			return nil, errMidEvent // a final line with no terminator
		}
		return nil, err
	}
}

// readEvent reads one SSE event. A body that ends at an event boundary is
// io.EOF; one that ends inside an event is errMidEvent (a truncation), and the
// partial event is discarded.
func (s *Stream) readEvent() (string, []byte, error) {
	s.data.Reset()
	name := ""
	sawData, sawAny := false, false
	size := 0
	for {
		line, err := s.readLine()
		if err != nil {
			if errors.Is(err, io.EOF) && sawAny {
				return "", nil, errMidEvent
			}
			return "", nil, err
		}
		if len(line) == 0 {
			if !sawAny {
				continue
			}
			data := s.data.Bytes()
			if name == "" {
				name = peekType(data)
			}
			return name, data, nil
		}
		size += len(line) + 1
		if size > s.maxEv {
			return "", nil, errEventCap
		}
		if line[0] == ':' {
			continue // a comment is bytes (the idle timer saw them) but not an event
		}
		sawAny = true
		field, value := line, []byte(nil)
		if i := bytes.IndexByte(line, ':'); i >= 0 {
			field, value = line[:i], line[i+1:]
			value = bytes.TrimPrefix(value, []byte(" "))
		}
		switch string(field) {
		case "event":
			name = string(value)
		case "data":
			if sawData {
				s.data.WriteByte('\n')
			}
			s.data.Write(value)
			sawData = true
		}
	}
}

// peekType reads the "type" of a data payload, for a stream that omits the SSE
// event line.
func peekType(data []byte) string {
	var t struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(data, &t) != nil {
		return ""
	}
	return t.Type
}

// meteredBody is the response body as the stream reads it: it counts the total
// stream bytes against the cap and feeds the idle timer on every read that
// returns bytes.
type meteredBody struct {
	rc  io.ReadCloser
	wd  *watchdog
	max int64
	n   atomic.Int64 // bytes read so far; atomic so a test can wait on it
}

func (m *meteredBody) Read(p []byte) (int, error) {
	n, err := m.rc.Read(p)
	if n > 0 {
		m.wd.touch()
		if m.n.Add(int64(n)) > m.max {
			return n, errStreamCap
		}
	}
	return n, err
}

func (m *meteredBody) Close() error { return m.rc.Close() }
