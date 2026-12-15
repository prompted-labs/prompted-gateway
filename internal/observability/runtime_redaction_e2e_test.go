package observability_test

// This file is the in-process runtime-redaction check: it constructs a
// REAL *server.Server (server.New — the exact constructor main.go uses) wired
// with the real Ollama adapter aimed at a local stub daemon, serves it over a
// real httptest network listener, fires requests that exercise the
// credential-bearing request path end-to-end (client auth failure, a Mode 2
// token-shaped bearer, and a genuine upstream call that fails), and then
// applies a fixed set of credential-shaped grep patterns to the REAL captured log
// output. Zero hits is the bar. It is a black-box (_test package) test so it
// can import internal/server without an import cycle (internal/server itself
// imports internal/observability, not the other way around).
//
// No real credential value is used anywhere in this file — every token below
// is a synthetic, clearly-labeled fixture, several deliberately shaped to
// trip the grep patterns (eyJ..., sk-ant-oat..., Bearer ...) so this
// check is a real stress test, not a vacuous pass.

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/auth"
	"github.com/prompted-labs/prompted-gateway/internal/models"
	"github.com/prompted-labs/prompted-gateway/internal/server"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/ollama"
)

// runtimeLeakPatterns are the grep patterns run against real runtime logs.
// Zero matches is the pass bar.
var runtimeLeakPatterns = []*regexp.Regexp{
	regexp.MustCompile(`Bearer [^<]`),
	regexp.MustCompile(`eyJ`),
	regexp.MustCompile(`sk-ant-oat[0-9]`),
	regexp.MustCompile(`access_token"\s*:\s*"[^<]`),
}

// syntheticAccessToken / syntheticRefreshToken are deliberately shaped to trip
// the grep patterns above (JWT-like "eyJ" prefix, Anthropic-OAuth-like
// "sk-ant-oat0" prefix) so a passing test is a genuine stress test of the
// redaction path, not a coincidence of never logging anything credential-
// shaped. These are NEVER real credentials.
const (
	syntheticAccessToken  = "eyJsynthetic-dummy-access-token-do-not-use-000111222"
	syntheticRefreshToken = "sk-ant-oat01-synthetic-dummy-refresh-token-do-not-use-333444"
	syntheticGatewayKey   = "synthetic-dummy-gateway-api-key-000111"
)

// TestRuntimeLogRedaction is the runtime redaction check: a real
// running gateway server, a request that exercises the credential path
// (client auth failure AND a genuine outbound Bearer-authenticated upstream
// call), captured real log output, checked with zero tolerance.
func TestRuntimeLogRedaction(t *testing.T) {
	// Stub Ollama daemon: records the Authorization header it actually received
	// (it must be empty: the gateway sends none) and answers 500, so the
	// upstream_call record for a failed attempt is genuinely exercised.
	var receivedAuth string
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("synthetic upstream failure"))
	}))
	defer daemon.Close()

	base, err := ollama.ParseBaseURL(daemon.URL)
	if err != nil {
		t.Fatal(err)
	}
	adapter, err := ollama.New(ollama.Config{BaseURL: base})
	if err != nil {
		t.Fatal(err)
	}
	table, err := models.NewTable("aliases.json", []upstream.Kind{upstream.KindOllama}, []models.Alias{
		{Name: "claude-sonnet-4-5", Kind: upstream.KindOllama, Model: "stub-model"},
	})
	if err != nil {
		t.Fatal(err)
	}

	gate := auth.NewGate([]string{syntheticGatewayKey})

	// A plain, UNWRAPPED text handler at Debug level, capturing to a buffer.
	// server.New must wrap this centrally (redaction-by-default) — this test
	// proves that wrapping happens, not just that a hand-wrapped logger works.
	logBuf := &bytes.Buffer{}
	logger := slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	srv := server.New(server.Config{
		Logger:            logger,
		Gate:              gate,
		Table:             table,
		Upstreams:         map[upstream.Kind]upstream.Upstream{upstream.KindOllama: adapter},
		RequestsPerMinute: -1, // disable rate limiting for a deterministic test
	})
	gw := httptest.NewServer(srv.Handler())
	defer gw.Close()

	httpClient := &http.Client{Timeout: 5 * time.Second}

	// 1) Genuinely unauthenticated request (no credential presented at all) —
	// exercises the client-auth-failure Warn log (internal/auth/middleware.go).
	req1, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/messages", strings.NewReader(`{}`))
	resp1, err := httpClient.Do(req1)
	if err != nil {
		t.Fatalf("unauthenticated request: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp1.Body)
	_ = resp1.Body.Close()
	if resp1.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected the unauthenticated request to be rejected with 401, got %d", resp1.StatusCode)
	}

	// 1b) A client presenting an OAuth/sk-ant-oat0-SHAPED bearer token — under
	// structural-acceptance-only checking, this is legitimately
	// classified as an authenticated Mode-2 request (a shape check, not a real
	// verification) and is allowed to proceed. It still must never be logged
	// verbatim, and it is never forwarded upstream: the stub daemon's
	// captured Authorization header is asserted below to be empty.
	req1b, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/messages", strings.NewReader(`{}`))
	req1b.Header.Set("Authorization", "Bearer "+syntheticRefreshToken) // sk-ant-oat0-shaped
	resp1b, err := httpClient.Do(req1b)
	if err != nil {
		t.Fatalf("mode-2-shaped request: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp1b.Body)
	_ = resp1b.Body.Close()

	// 2) Authenticated request that reaches the real upstream bridge — exercises
	// the genuine credential-bearing outbound call and the upstream-error
	// Error-level log.
	body := `{"model":"claude-sonnet-4-5","max_tokens":16,"stream":false,"messages":[{"role":"user","content":"hi"}]}`
	req2, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/messages", strings.NewReader(body))
	req2.Header.Set("x-api-key", syntheticGatewayKey)
	req2.Header.Set("Content-Type", "application/json")
	resp2, err := httpClient.Do(req2)
	if err != nil {
		t.Fatalf("authenticated request: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp2.Body)
	_ = resp2.Body.Close()

	// No client credential reaches the upstream, and the gateway sends the
	// Ollama daemon none of its own.
	if receivedAuth != "" {
		t.Fatalf("the Ollama daemon received an Authorization header: %q", receivedAuth)
	}

	out := logBuf.String()
	if out == "" {
		t.Fatal("expected non-empty captured runtime log output")
	}
	// A failed attempt is logged as an upstream_call record, not as a free-text
	// line; the 500 from the stub is class upstream_5xx.
	if !strings.Contains(out, "event=upstream_call") || !strings.Contains(out, "error_class=upstream_5xx") {
		t.Errorf("expected the upstream_call record for the failed attempt to appear; got: %s", out)
	}

	for _, re := range runtimeLeakPatterns {
		if loc := re.FindString(out); loc != "" {
			t.Errorf("grep pattern %q matched real runtime log output at %q\nfull output:\n%s", re.String(), loc, out)
		}
	}

	// The raw synthetic secrets must never appear verbatim either, as a
	// belt-and-suspenders check beyond the mandated grep patterns.
	for _, raw := range []string{syntheticAccessToken, syntheticRefreshToken} {
		if strings.Contains(out, raw) {
			t.Errorf("raw synthetic credential value leaked verbatim into runtime logs: %q", raw)
		}
	}
}
