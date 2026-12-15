package chatgpt

import (
	"context"
	"net/http"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// countingTripper notes one attempt for every request it is handed, as the
// production connection layer's own hook does (a custom round tripper never
// reaches that hook), and then delegates.
type countingTripper struct{ rt http.RoundTripper }

func (c countingTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	upstream.NoteAttempt(r.Context())
	return c.rt.RoundTrip(r)
}

// SetSeamForTest aims the production transport at rt (the transport's test seam).
// It reverts when the test ends. rt is required: with none the production
// transport would dial. It is the only place the variable is assigned.
func SetSeamForTest(t testing.TB, rt http.RoundTripper) {
	t.Helper()
	if rt == nil {
		t.Fatal("a test round tripper is required: with none the production transport would dial")
	}
	prev := transportSeam
	transportSeam = countingTripper{rt}
	t.Cleanup(func() { transportSeam = prev })
}

// SetReplayForTest turns replay of sealed reasoning on for one adapter.
// Production adapters never have it on.
func SetReplayForTest(a *Adapter, on bool) { a.replay = on }

// WithAttemptTrace exposes the connection-layer hook that notes one attempt per
// request the HTTP client starts, so a test can prove it against a loopback server.
func WithAttemptTrace(ctx context.Context) context.Context { return withAttemptTrace(ctx) }

// SentForTest exposes the not-sent decision for a transport failure: the error is
// marked when the call's own sink holds no note.
func SentForTest(a *Adapter, sink *upstream.Attempts, err error) error { return a.sent(sink, err) }
