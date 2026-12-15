package server

import (
	"io"
	"log/slog"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/observability"
)

// TestRedactingLoggerNotDoubleWrapped guards the command logger: main now
// wraps its top-level logger in a RedactingHandler so the fail-closed startup path is
// redacted before the server exists. server.New must therefore NOT re-wrap an already
// redacting logger — a double wrap would scrub twice and stamp the correlation id
// twice on every record. The invariant is checked by handler identity: an
// already-redacting handler is passed through unchanged.
func TestRedactingLoggerNotDoubleWrapped(t *testing.T) {
	red := observability.NewRedactingHandler(slog.NewTextHandler(io.Discard, nil))
	srv := New(Config{Logger: slog.New(red)})
	if srv.logger.Handler() != red {
		t.Errorf("server re-wrapped an already-redacting logger; want the same RedactingHandler instance")
	}
}

// TestPlainLoggerIsWrapped confirms the other half of the invariant: a caller that
// supplies a plain (non-redacting) handler still gets redaction-by-default, so no
// non-cmd caller can regress credential hygiene by forgetting to wrap.
func TestPlainLoggerIsWrapped(t *testing.T) {
	srv := New(Config{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if _, ok := srv.logger.Handler().(*observability.RedactingHandler); !ok {
		t.Errorf("server did not wrap a plain logger in a RedactingHandler")
	}
}
