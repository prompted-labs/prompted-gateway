package server

import (
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/auth"
	"github.com/prompted-labs/prompted-gateway/internal/envelope"
)

// Bounds on untrusted input and the body-read deadlines. The values
// are constants: no environment variable, because the env surface is closed.
const (
	// maxMessagesBodyBytes caps POST /v1/messages and /v1/messages/count_tokens.
	maxMessagesBodyBytes int64 = 32 << 20
	// maxBatchBodyBytes caps POST /v1/messages/batches.
	maxBatchBodyBytes int64 = 64 << 20

	// messagesReadDeadline bounds reading a messages or count_tokens body.
	messagesReadDeadline = 60 * time.Second
	// batchReadDeadline bounds reading a batch create body.
	batchReadDeadline = 120 * time.Second
)

// Fixed client-visible texts for a failed body read. None of them carries the
// read error's text, which names the local and remote socket addresses.
const (
	msgBodyTimeout    = "The request body was not received in time."
	msgBodyTooLarge   = "The request body is larger than this gateway accepts."
	msgBodyUnreadable = "The request body could not be read."
)

// readBody reads the request body after authentication, under a per-handler read
// deadline and a size cap. On any failure it has already written a fixed-text
// envelope error (400 for a timeout or an unreadable body, 413 for an oversize
// one) and returns ok=false; the caller must return. The read deadline is reset
// on every path as soon as the read returns, so it cannot cut a later response.
func readBody(w http.ResponseWriter, r *http.Request, limit int64, deadline time.Duration) (body []byte, ok bool) {
	rc := http.NewResponseController(w)
	// A writer that cannot set a deadline (a test recorder) returns an error; the
	// size cap still applies, so the error is deliberately not fatal.
	_ = rc.SetReadDeadline(time.Now().Add(deadline))
	defer func() { _ = rc.SetReadDeadline(time.Time{}) }()

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err == nil {
		return body, true
	}
	var tooLarge *http.MaxBytesError
	var netErr net.Error
	switch {
	case errors.As(err, &tooLarge):
		envelope.WriteError(w, envelope.ErrorRequestTooLarge, msgBodyTooLarge)
	case errors.Is(err, os.ErrDeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()):
		envelope.WriteValidationError(w, msgBodyTimeout)
	default:
		envelope.WriteValidationError(w, msgBodyUnreadable)
	}
	return nil, false
}

// withBatchCreateBody applies the batch create cap and read deadline in front of
// the batches handler. The batches package reads the body itself, so for the one
// body-carrying route (POST /v1/messages/batches) the body is read here, under
// the deadline and the 64 MiB cap, and handed on from memory. Every other batch
// route passes through untouched.
func (s *Server) withBatchCreateBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/messages/batches" {
			next.ServeHTTP(w, r)
			return
		}
		body, ok := readBody(w, r, maxBatchBodyBytes, s.batchDeadline())
		if !ok {
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		// The route access decision for the creating request is made here, where
		// its connection facts are live, and stored with the batch.
		r = r.WithContext(auth.WithRouteAccess(r.Context(), auth.DecideRouteAccess(r)))
		next.ServeHTTP(w, r)
	})
}

func (s *Server) messagesDeadline() time.Duration {
	if s.cfg.messagesReadDeadline > 0 {
		return s.cfg.messagesReadDeadline
	}
	return messagesReadDeadline
}

func (s *Server) batchDeadline() time.Duration {
	if s.cfg.batchReadDeadline > 0 {
		return s.cfg.batchReadDeadline
	}
	return batchReadDeadline
}
