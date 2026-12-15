package observability

import (
	"context"
	"testing"
)

// TestCorrelationIDRoundTrip guards the correlation-ID context helpers that the
// server threads through the request path.
func TestCorrelationIDRoundTrip(t *testing.T) {
	ctx := WithCorrelationID(context.Background(), "req-123")
	if got := CorrelationID(ctx); got != "req-123" {
		t.Errorf("CorrelationID = %q, want %q", got, "req-123")
	}
	if got := CorrelationID(context.Background()); got != "" {
		t.Errorf("CorrelationID on bare context = %q, want empty", got)
	}
}
