package observability

import (
	"bytes"
	"net/http"
	"time"
)

// ResponseRecorder wraps an http.ResponseWriter to capture what the request
// record needs about the response: the status, the time of the first byte written
// to the client, and the time of the first substantive event.
// It passes through http.Flusher so it never breaks the SSE synthesizer (package
// stream), which requires one, and it exposes the writer underneath through Unwrap
// so http.ResponseController reaches the connection (read deadlines, flushing).
//
// All times are taken on the monotonic clock.
type ResponseRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	start       time.Time
	firstByte   time.Time

	// marker, when set, makes only a Write containing it substantive. When nil the
	// first body Write is substantive, which is the non-streamed rule.
	marker           []byte
	firstSubstantive time.Time
}

// NewResponseRecorder wraps w, recording start as the timing origin (the
// moment the request began being handled).
func NewResponseRecorder(w http.ResponseWriter, start time.Time) *ResponseRecorder {
	return &ResponseRecorder{ResponseWriter: w, start: start}
}

// Unwrap returns the wrapped writer, for http.ResponseController.
func (r *ResponseRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// WatchSubstantive makes a streamed response's first substantive event the first
// Write whose bytes contain marker (for the Anthropic SSE stream, the first
// `event: content_block_start`). Before this is called, and for every response that
// never calls it, the first body Write is the substantive event.
func (r *ResponseRecorder) WatchSubstantive(marker string) { r.marker = []byte(marker) }

// WriteHeader records the status and the first-byte timestamp on the first
// call (matching net/http's own "first call wins" semantics), then forwards it.
func (r *ResponseRecorder) WriteHeader(status int) {
	if !r.wroteHeader {
		r.status = status
		r.wroteHeader = true
		if r.firstByte.IsZero() {
			r.firstByte = time.Now()
		}
	}
	r.ResponseWriter.WriteHeader(status)
}

// Write records an implicit-200 status and the first-byte timestamp on the
// first call (a handler that never calls WriteHeader explicitly gets net/
// http's own implicit 200), then forwards to the wrapped writer.
func (r *ResponseRecorder) Write(b []byte) (int, error) {
	if !r.wroteHeader {
		r.status = http.StatusOK
		r.wroteHeader = true
	}
	now := time.Now()
	if r.firstByte.IsZero() {
		r.firstByte = now
	}
	if r.firstSubstantive.IsZero() && len(b) > 0 && (r.marker == nil || bytes.Contains(b, r.marker)) {
		r.firstSubstantive = now
	}
	return r.ResponseWriter.Write(b)
}

// Status returns the recorded status, defaulting to 200 if the handler never
// wrote anything (matching net/http's own implicit-200 behavior).
func (r *ResponseRecorder) Status() int {
	if !r.wroteHeader {
		return http.StatusOK
	}
	return r.status
}

// WroteHeader reports whether the response header was written, by WriteHeader or
// by a first Write.
func (r *ResponseRecorder) WroteHeader() bool { return r.wroteHeader }

// FirstByteDuration returns the elapsed time from start to the first byte
// written, or zero if nothing was ever written (e.g. the connection was
// abandoned before any output).
func (r *ResponseRecorder) FirstByteDuration() time.Duration {
	if r.firstByte.IsZero() {
		return 0
	}
	return r.firstByte.Sub(r.start)
}

// FirstByteMs is `first_byte_ms`: request start to the first byte written to the
// client, or NotReported when none was. For a streamed response the first written
// byte is the commit write, so it cannot be earlier than the commit point.
func (r *ResponseRecorder) FirstByteMs() int64 {
	if r.firstByte.IsZero() {
		return NotReported
	}
	return r.firstByte.Sub(r.start).Milliseconds()
}

// FirstSubstantiveMs is `first_substantive_ms`: request start to the first
// substantive event written, or NotReported when none was. For a non-streamed
// response it is the time the body was written.
func (r *ResponseRecorder) FirstSubstantiveMs() int64 {
	if r.firstSubstantive.IsZero() {
		return NotReported
	}
	return r.firstSubstantive.Sub(r.start).Milliseconds()
}

// Flush implements http.Flusher by delegating to the wrapped writer when it
// supports one, so streaming (SSE) responses keep flushing incrementally —
// package stream's synthesizer requires this interface and fails loudly
// (ErrNotFlushable) without it.
func (r *ResponseRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
