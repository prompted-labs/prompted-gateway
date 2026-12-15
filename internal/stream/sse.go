package stream

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
)

// ErrNotFlushable is returned when the response writer cannot stream (does not
// implement http.Flusher), so the caller can fail loudly rather than buffer a
// stream-first response.
var ErrNotFlushable = errors.New("stream: response writer is not an http.Flusher")

// ErrorEnvelopeFunc renders the `data:` JSON body of an Anthropic `event: error`
// SSE event from a stream-terminating error. It is the seam the shared
// error-envelope constructor plugs into: pass it via WithRelayErrorEnvelope so
// every terminal error is rendered by the single shared envelope.
// defaultErrorEnvelope emits a minimal spec-shaped Anthropic error object so the
// termination path never closes silently.
type ErrorEnvelopeFunc func(cause error) []byte

// defaultErrorEnvelope renders a minimal spec-shaped Anthropic error object. It
// preserves the cause's type/message verbatim when the cause is a typed
// UpstreamError. The shared constructor supersedes this via
// WithRelayErrorEnvelope.
func defaultErrorEnvelope(cause error) []byte {
	errType := "api_error"
	message := ""
	if cause != nil {
		message = cause.Error()
	}
	var ue *UpstreamError
	if errors.As(cause, &ue) && ue != nil {
		if ue.Type != "" {
			errType = ue.Type
		}
		message = ue.Message
	}
	b, err := json.Marshal(map[string]any{
		"type": "error",
		"error": map[string]string{
			"type":    errType,
			"message": message,
		},
	})
	if err != nil {
		// Should never happen for this shape; emit a static safe fallback.
		return []byte(`{"type":"error","error":{"type":"api_error","message":"stream error"}}`)
	}
	return b
}

// sseWriter frames values as Server-Sent Events and flushes each one so the
// client sees genuine incremental streaming.
type sseWriter struct {
	w io.Writer
	f http.Flusher
}

func newSSEWriter(w http.ResponseWriter) (*sseWriter, error) {
	f, ok := w.(http.Flusher)
	if !ok {
		return nil, ErrNotFlushable
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	return &sseWriter{w: w, f: f}, nil
}

// event marshals v to JSON and writes it as a named SSE event.
func (s *sseWriter) event(name string, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.raw(name, body)
}

// raw writes an already-marshaled JSON body as a named SSE event and flushes.
func (s *sseWriter) raw(name string, body []byte) error {
	if _, err := fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", name, body); err != nil {
		return err
	}
	s.f.Flush()
	return nil
}
