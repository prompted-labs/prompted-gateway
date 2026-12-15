package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/auth"
	"github.com/prompted-labs/prompted-gateway/internal/observability/obstest"
	"github.com/prompted-labs/prompted-gateway/internal/server"
)

// chainWithStartupRead builds the real handler chain and then performs the startup
// overlay read exactly as run() does (after the build, before serving).
func chainWithStartupRead(t *testing.T, ollamaURL string) http.Handler {
	t.Helper()
	clearStartupEnv(t)
	t.Setenv(envOllamaBaseURL, ollamaURL)
	t.Setenv(auth.EnvAPIKeys, key32)
	plan, ref := planStartup()
	if ref != nil {
		t.Fatalf("refused: %+v", ref)
	}
	cfg, ref := buildServerConfig(redactingTestLogger(&safeBuf{}), plan)
	if ref != nil {
		t.Fatalf("refused: %+v", ref)
	}
	plan.egress.refresh(context.Background())
	return server.New(cfg).Handler()
}

// TestModelsMakesNoUpstreamCall: GET /v1/models reads the cache only. Before
// the startup read every Ollama alias is egress "unknown"; after it, the aliases the
// daemon lists are "local"; neither state costs the daemon a single request.
func TestModelsMakesNoUpstreamCall(t *testing.T) {
	d := newCapDaemon(t)
	get := func(h http.Handler) string {
		req := newRequest(http.MethodGet, "/v1/models", "")
		req.Header.Set("x-api-key", key32)
		rec := newRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}

	cold := realChain(t, d.srv.URL)
	body := get(cold)
	if !strings.Contains(body, `"egress":"unknown"`) {
		t.Errorf("before any overlay read the egress is unknown: %s", body)
	}
	if n := d.reads.Load() + d.calls.Load(); n != 0 {
		t.Fatalf("/v1/models made %d daemon requests before the startup read, want 0", n)
	}

	warm := chainWithStartupRead(t, d.srv.URL)
	reads := d.reads.Load()
	if reads == 0 {
		t.Fatal("the startup read made no overlay request")
	}
	body = get(warm)
	body2 := get(warm)
	if !strings.Contains(body, `"egress":"local"`) || strings.Contains(body, `"egress":"unknown"`) || body != body2 {
		t.Errorf("after the startup read both aliases are local: %s", body)
	}
	if d.reads.Load() != reads || d.calls.Load() != 0 {
		t.Fatalf("/v1/models made daemon requests: reads %d -> %d, inferences %d", reads, d.reads.Load(), d.calls.Load())
	}
}

// TestStartupReadFailureIsNonFatalAndUnknown: a daemon that is down leaves the
// aliases unknown and does not stop the chain from being built.
func TestStartupReadFailureIsNonFatalAndUnknown(t *testing.T) {
	d := newCapDaemon(t)
	url := d.srv.URL
	d.srv.Close()
	h := chainWithStartupRead(t, url)
	req := newRequest(http.MethodGet, "/v1/models", "")
	req.Header.Set("x-api-key", key32)
	rec := newRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"egress":"local"`) || !strings.Contains(rec.Body.String(), `"egress":"unknown"`) {
		t.Errorf("a down daemon must leave the aliases unknown: %d %s", rec.Code, rec.Body.String())
	}
}

func newRequest(method, path, body string) *http.Request {
	return httptest.NewRequest(method, path, strings.NewReader(body))
}

func newRecorder() *httptest.ResponseRecorder { return httptest.NewRecorder() }

// TestStartupEgressFollowsOverlay: after the startup read the inventory
// counts and the per-alias warn_egress records follow the daemon's own listing:
// one alias listed with remote_host is ollama_cloud, the other is local and gets
// no warning.
func TestStartupEgressFollowsOverlay(t *testing.T) {
	d := newCapDaemon(t)
	d.tags = `{"models":[{"name":"stub-model:latest","capabilities":["completion"],"remote_host":"https://remote.invalid"},` +
		`{"name":"stub-small:latest","capabilities":["completion"]}]}`
	clearStartupEnv(t)
	t.Setenv(envOllamaBaseURL, d.srv.URL)
	t.Setenv(auth.EnvAPIKeys, key32)
	plan, ref := planStartup()
	if ref != nil {
		t.Fatalf("refused: %+v", ref)
	}
	if _, ref := buildServerConfig(redactingTestLogger(&safeBuf{}), plan); ref != nil {
		t.Fatalf("refused: %+v", ref)
	}
	plan.egress.refresh(context.Background())

	inv := inventoryFor(plan, "127.0.0.1:8080")
	if inv.Egress.OllamaCloud != 1 || inv.Egress.Local != 1 || inv.Egress.Unknown != 0 {
		t.Errorf("egress counts = %+v", inv.Egress)
	}
	var buf safeBuf
	logEgressWarnings(redactingTestLogger(&buf), plan)
	recs := obstest.Events(buf.String(), "warn_egress")
	if len(recs) != 1 || recs[0].Val("alias") != "claude-sonnet-4-5" || recs[0].Val("egress") != "ollama_cloud" {
		t.Errorf("warn_egress records: %v", recs)
	}
}
