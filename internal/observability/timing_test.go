package observability

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestResponseRecorder_DefaultStatusIsOK(t *testing.T) {
	w := httptest.NewRecorder()
	rec := NewResponseRecorder(w, time.Now())

	if got := rec.Status(); got != http.StatusOK {
		t.Errorf("Status() with no write = %d, want %d (implicit 200)", got, http.StatusOK)
	}
	if got := rec.FirstByteDuration(); got != 0 {
		t.Errorf("FirstByteDuration() with no write = %v, want 0", got)
	}
}

func TestResponseRecorder_RecordsExplicitStatus(t *testing.T) {
	w := httptest.NewRecorder()
	rec := NewResponseRecorder(w, time.Now())

	rec.WriteHeader(http.StatusNotFound)
	rec.WriteHeader(http.StatusInternalServerError) // second call must not overwrite (net/http semantics)

	if got := rec.Status(); got != http.StatusNotFound {
		t.Errorf("Status() = %d, want %d (first WriteHeader call wins)", got, http.StatusNotFound)
	}
}

func TestResponseRecorder_WriteImpliesOKAndRecordsFirstByte(t *testing.T) {
	w := httptest.NewRecorder()
	start := time.Now()
	rec := NewResponseRecorder(w, start)

	time.Sleep(2 * time.Millisecond)
	if _, err := rec.Write([]byte("hello")); err != nil {
		t.Fatalf("Write: %v", err)
	}

	if got := rec.Status(); got != http.StatusOK {
		t.Errorf("Status() after Write with no prior WriteHeader = %d, want %d", got, http.StatusOK)
	}
	if fb := rec.FirstByteDuration(); fb <= 0 {
		t.Errorf("FirstByteDuration() = %v, want > 0 after a Write", fb)
	}
}

func TestResponseRecorder_FirstByteRecordedOnlyOnce(t *testing.T) {
	w := httptest.NewRecorder()
	rec := NewResponseRecorder(w, time.Now())

	_, _ = rec.Write([]byte("first"))
	first := rec.FirstByteDuration()
	time.Sleep(2 * time.Millisecond)
	_, _ = rec.Write([]byte("second"))

	if second := rec.FirstByteDuration(); second != first {
		t.Errorf("FirstByteDuration changed across writes: first=%v second=%v, want stable after the first write", first, second)
	}
}

// flusherRecorder wraps httptest.ResponseRecorder to prove Flush() delegates
// through — package stream's SSE synthesizer requires this interface.
type flushCountingWriter struct {
	*httptest.ResponseRecorder
	flushes int
}

func (f *flushCountingWriter) Flush() {
	f.flushes++
	f.ResponseRecorder.Flush()
}

func TestResponseRecorder_FlushDelegates(t *testing.T) {
	inner := &flushCountingWriter{ResponseRecorder: httptest.NewRecorder()}
	rec := NewResponseRecorder(inner, time.Now())

	rec.Flush()
	rec.Flush()

	if inner.flushes != 2 {
		t.Errorf("Flush() delegated %d times, want 2", inner.flushes)
	}
}

// TestResponseRecorder_UnwrapReachesTheConnection checks that the
// recorder exposes the writer underneath, so http.ResponseController can set a
// read deadline through it.
func TestResponseRecorder_UnwrapReachesTheConnection(t *testing.T) {
	inner := httptest.NewRecorder()
	rec := NewResponseRecorder(inner, time.Now())
	if rec.Unwrap() != http.ResponseWriter(inner) {
		t.Fatal("Unwrap did not return the wrapped writer")
	}
	// A controller built on the recorder reaches the inner flusher through Unwrap.
	if err := http.NewResponseController(rec).Flush(); err != nil {
		t.Errorf("ResponseController.Flush through the recorder: %v", err)
	}
}

func TestResponseRecorder_NothingWrittenReportsNotReported(t *testing.T) {
	rec := NewResponseRecorder(httptest.NewRecorder(), time.Now())
	if rec.FirstByteMs() != NotReported || rec.FirstSubstantiveMs() != NotReported {
		t.Errorf("first_byte_ms=%d first_substantive_ms=%d, want -1 and -1", rec.FirstByteMs(), rec.FirstSubstantiveMs())
	}
	if rec.WroteHeader() {
		t.Error("WroteHeader is true before any write")
	}
}

// TestResponseRecorder_NonStreamedSubstantiveEqualsFirstWrite pins that, for a
// non-streamed response both fields are the time the body was written, and the
// substantive time is never -1.
func TestResponseRecorder_NonStreamedSubstantiveEqualsFirstWrite(t *testing.T) {
	rec := NewResponseRecorder(httptest.NewRecorder(), time.Now())
	time.Sleep(2 * time.Millisecond)
	_, _ = rec.Write([]byte(`{"ok":true}`))
	if rec.FirstSubstantiveMs() == NotReported || rec.FirstByteMs() == NotReported {
		t.Fatalf("a written body must report both times, got %d and %d", rec.FirstByteMs(), rec.FirstSubstantiveMs())
	}
	if rec.FirstByteMs() != rec.FirstSubstantiveMs() {
		t.Errorf("non-streamed first_byte_ms=%d first_substantive_ms=%d, want equal", rec.FirstByteMs(), rec.FirstSubstantiveMs())
	}
}

// TestResponseRecorder_StreamedSubstantiveWaitsForTheMarker pins the floor:
// with a marker the commit write is the first byte, and the first
// substantive event is the first write that carries the marker, never earlier.
func TestResponseRecorder_StreamedSubstantiveWaitsForTheMarker(t *testing.T) {
	rec := NewResponseRecorder(httptest.NewRecorder(), time.Now())
	rec.WatchSubstantive("event: content_block_start")
	_, _ = rec.Write([]byte("event: message_start\ndata: {}\n\n"))
	if rec.FirstByteMs() == NotReported {
		t.Fatal("commit write must set first_byte_ms")
	}
	if rec.FirstSubstantiveMs() != NotReported {
		t.Fatalf("message_start must not be substantive, got %d", rec.FirstSubstantiveMs())
	}
	time.Sleep(3 * time.Millisecond)
	_, _ = rec.Write([]byte("event: content_block_start\ndata: {}\n\n"))
	if rec.FirstSubstantiveMs() < rec.FirstByteMs() {
		t.Errorf("first_substantive_ms=%d < first_byte_ms=%d", rec.FirstSubstantiveMs(), rec.FirstByteMs())
	}
	if rec.FirstSubstantiveMs() == rec.FirstByteMs() {
		t.Errorf("substantive time should follow the commit write by the sleep, got equal %d", rec.FirstByteMs())
	}
}

// TestResponseRecorder_StreamWithoutContentIsNotSubstantive covers a stream that
// ends with only an error event: no substantive event, so -1.
func TestResponseRecorder_StreamWithoutContentIsNotSubstantive(t *testing.T) {
	rec := NewResponseRecorder(httptest.NewRecorder(), time.Now())
	rec.WatchSubstantive("event: content_block_start")
	_, _ = rec.Write([]byte("event: message_start\n\n"))
	_, _ = rec.Write([]byte("event: error\n\n"))
	if rec.FirstSubstantiveMs() != NotReported {
		t.Errorf("first_substantive_ms = %d, want -1", rec.FirstSubstantiveMs())
	}
}
