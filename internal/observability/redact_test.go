package observability

import (
	"bytes"
	"context"
	"log/slog"
	"regexp"
	"strings"
	"testing"
)

// leakPatterns are the grep patterns applied to log output. Passing this
// check with zero matches is the bar.
var leakPatterns = map[string]*regexp.Regexp{
	"Bearer <token>":       regexp.MustCompile(`Bearer [^<]`),
	"eyJ (JWT-shaped)":     regexp.MustCompile(`eyJ`),
	"sk-ant-oat<digit>":    regexp.MustCompile(`sk-ant-oat[0-9]`),
	"access_token json kv": regexp.MustCompile(`access_token"\s*:\s*"[^<]`),
}

// plantedTokens are synthetic, credential-shaped strings — never real secrets
// — used to prove the scrubber catches every shape the grep patterns
// check for: a Bearer header value, a JWT-shaped string, an
// Anthropic OAuth-shaped token, and a raw JSON access_token/refresh_token
// field.
var plantedTokens = []string{
	`Bearer synthetic-dummy-access-token-000111222`,
	`eyJhbGciOiJIUzI1NiJ9.synthetic-dummy-payload.synthetic-dummy-sig`,
	`sk-ant-oat01-synthetic-dummy-oauth-token-000111`,
	`"access_token":"synthetic-dummy-raw-value-000111"`,
	`"refresh_token": "synthetic-dummy-raw-value-222333"`,
}

func newCapturingHandler(buf *bytes.Buffer, level slog.Level) *RedactingHandler {
	return NewRedactingHandler(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: level}))
}

// TestRedactingHandler_ScrubsPlantedTokensAtEveryLevel plants a raw
// credential-shaped token in the LOG MESSAGE at each of Debug/Info/Warn/Error
// and asserts none of it survives into the handler's output — the load-bearing
// property this handler exists to guarantee.
func TestRedactingHandler_ScrubsPlantedTokensAtEveryLevel(t *testing.T) {
	levels := []slog.Level{slog.LevelDebug, slog.LevelInfo, slog.LevelWarn, slog.LevelError}

	for _, level := range levels {
		for _, planted := range plantedTokens {
			buf := &bytes.Buffer{}
			logger := slog.New(newCapturingHandler(buf, slog.LevelDebug))
			logger.Log(context.Background(), level, "planted-token message: "+planted)

			out := buf.String()
			if out == "" {
				t.Fatalf("level %v token %q: expected a log line to be emitted, got none", level, planted)
			}
			assertNoRawSecretMaterial(t, out, planted, level)
		}
	}
}

// TestRedactingHandler_ScrubsPlantedTokensInAttrs plants the same tokens as
// STRING ATTRIBUTE VALUES (not just the message) to prove the scrub applies to
// slog.String/slog.Any attrs, the shape the codebase's own log call sites
// actually use (e.g. slog.Any("error", err)).
func TestRedactingHandler_ScrubsPlantedTokensInAttrs(t *testing.T) {
	for _, planted := range plantedTokens {
		buf := &bytes.Buffer{}
		logger := slog.New(newCapturingHandler(buf, slog.LevelDebug))
		logger.Error("simulated leak via attribute", slog.String("raw_dump", planted))

		out := buf.String()
		assertNoRawSecretMaterial(t, out, planted, slog.LevelError)
	}
}

// TestRedactingHandler_RedactsSensitiveKeysRegardlessOfShape proves the
// key-based half of the defense-in-depth: a value logged under a
// credential-shaped KEY is fully redacted even when the value itself doesn't
// match any of the shape regexes (e.g. a short or malformed token that a shape
// pattern alone would miss).
func TestRedactingHandler_RedactsSensitiveKeysRegardlessOfShape(t *testing.T) {
	cases := []struct {
		key   string
		value string
	}{
		{"Authorization", "short-oddly-shaped-value"},
		{"access_token", "unshaped-value-aaa111"},
		{"upstream_refresh_token", "unshaped-value-bbb222"},
		{"x-api-key", "unshaped-value-ccc333"},
		{"accountId", "not-shaped-but-still-credential-labeled"},
	}
	for _, c := range cases {
		buf := &bytes.Buffer{}
		logger := slog.New(newCapturingHandler(buf, slog.LevelDebug))
		logger.Info("credential-keyed attribute", slog.String(c.key, c.value))

		out := buf.String()
		if strings.Contains(out, c.value) {
			t.Errorf("key %q: raw value %q leaked into log output: %s", c.key, c.value, out)
		}
		if !strings.Contains(out, redactedValue) {
			t.Errorf("key %q: expected redacted marker %q in output, got: %s", c.key, redactedValue, out)
		}
	}
}

// TestRedactingHandler_RequestIDStamping confirms the request id carried on the
// logging context is stamped onto every record automatically as request_id,
// so downstream code never attaches it by hand at a call site. The old
// correlation_id key is gone.
func TestRedactingHandler_RequestIDStamping(t *testing.T) {
	buf := &bytes.Buffer{}
	logger := slog.New(newCapturingHandler(buf, slog.LevelDebug))
	ctx := WithCorrelationID(context.Background(), "req_abc123")

	logger.InfoContext(ctx, "hello")

	out := buf.String()
	if !strings.Contains(out, "request_id=req_abc123") {
		t.Errorf("expected request_id=req_abc123 in log output, got: %s", out)
	}
	if n := strings.Count(out, "request_id="); n != 1 {
		t.Errorf("want exactly one request_id key, got %d: %s", n, out)
	}
	if strings.Contains(out, "correlation_id") {
		t.Errorf("the correlation_id key must not be written, got: %s", out)
	}
}

// TestRedactingHandler_RequestIDEmptyWhenAbsent guards the other half of the
// stamp: a record with no request in context (startup, an overlay fetch)
// carries request_id as the empty string, so every record has exactly one
// request_id key.
func TestRedactingHandler_RequestIDEmptyWhenAbsent(t *testing.T) {
	buf := &bytes.Buffer{}
	logger := slog.New(newCapturingHandler(buf, slog.LevelDebug))
	logger.InfoContext(context.Background(), "hello")

	out := buf.String()
	if n := strings.Count(out, "request_id="); n != 1 {
		t.Errorf("want exactly one request_id key on a bare context, got %d: %s", n, out)
	}
	if !strings.Contains(out, `request_id=""`) {
		t.Errorf("want an empty request_id on a bare context, got: %s", out)
	}
}

// TestRedactingHandler_RedactsGroupedAttrs proves the scrub recurses into
// slog.Group values, not just top-level attrs.
func TestRedactingHandler_RedactsGroupedAttrs(t *testing.T) {
	buf := &bytes.Buffer{}
	logger := slog.New(newCapturingHandler(buf, slog.LevelDebug))
	logger.Info("grouped",
		slog.Group("request",
			slog.String("authorization", "Bearer synthetic-dummy-grouped-token-000"),
		),
	)

	out := buf.String()
	if strings.Contains(out, "synthetic-dummy-grouped-token-000") {
		t.Errorf("raw token leaked through a grouped attr: %s", out)
	}
}

// TestRedactingHandler_WithAttrsRedactsPreBound proves logger.With(...)
// pre-bound attributes are redacted too, not just per-call attributes.
func TestRedactingHandler_WithAttrsRedactsPreBound(t *testing.T) {
	buf := &bytes.Buffer{}
	base := slog.New(newCapturingHandler(buf, slog.LevelDebug))
	logger := base.With(slog.String("api_key", "synthetic-dummy-prebound-key-000")) // gitleaks:allow
	logger.Info("using pre-bound logger")

	out := buf.String()
	if strings.Contains(out, "synthetic-dummy-prebound-key-000") {
		t.Errorf("raw pre-bound value leaked: %s", out)
	}
}

// assertNoRawSecretMaterial runs the grep-equivalent patterns
// against out, plus a raw-substring
// check for the specific planted token, and fails loudly on any hit.
func assertNoRawSecretMaterial(t *testing.T, out, planted string, level slog.Level) {
	t.Helper()

	// The literal secret text must never survive verbatim.
	rawFragment := strings.TrimPrefix(planted, "Bearer ")
	if strings.Contains(out, rawFragment) && rawFragment != "" {
		t.Errorf("level %v: raw planted token fragment %q leaked into output: %s", level, rawFragment, out)
	}

	for name, re := range leakPatterns {
		if re.MatchString(out) {
			t.Errorf("level %v: grep pattern %q matched output: %s", level, name, out)
		}
	}
}
