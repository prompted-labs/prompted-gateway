package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

const testAPIKey = "test-operator-key"

// newTestServer builds a server whose auth gate accepts testAPIKey (Mode 1) and
// oauth-shaped bearers (Mode 2), over the test alias table and a stub upstream.
func newTestServer(t testing.TB) *Server {
	return serverWithUpstream(t, newStub("ok"))
}

func TestHealthOK(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	newTestServer(t).Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("health status = %d, want %d", rec.Code, http.StatusOK)
	}
	// Even the unauthenticated health route carries the common headers.
	if rec.Header().Get(headerRequestID) == "" {
		t.Error("request-id header missing on health response")
	}
}

// TestAuthGateMountedUnauthenticated401 confirms the auth gate is mounted on the
// protected routes and that an unauthenticated request is rejected through the
// shared error envelope (spec-valid Anthropic authentication_error, not a plain body).
func TestAuthGateMountedUnauthenticated401(t *testing.T) {
	handler := newTestServer(t).Handler()
	routes := []struct {
		method, path string
	}{
		{http.MethodPost, "/v1/messages"},
		{http.MethodPost, "/v1/messages/count_tokens"},
		{http.MethodGet, "/v1/models"},
	}
	for _, rt := range routes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(rt.method, rt.path, nil))
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", rec.Code)
			}
			var body struct {
				Type  string `json:"type"`
				Error struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
				t.Fatalf("decode envelope: %v", err)
			}
			if body.Type != "error" || body.Error.Type != "authentication_error" {
				t.Errorf("body = %+v, want type=error error.type=authentication_error", body)
			}
		})
	}
}

// TestErrorBodyRequestIDMatchesHeader is the end-to-end regression for request-id correlation: on an
// unauthenticated request to a protected route, the Request-Id RESPONSE HEADER
// (minted by withCommon) and the JSON error body's request_id field must be the
// SAME non-empty value — the behavior a live curl probe showed was missing (header
// present, body request_id absent).
func TestErrorBodyRequestIDMatchesHeader(t *testing.T) {
	rec := httptest.NewRecorder()
	// No credentials -> auth failure routed through the shared envelope by withAuth,
	// while withCommon (outermost) has already set the Request-Id header.
	newTestServer(t).Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	hdrID := rec.Header().Get(headerRequestID)
	if hdrID == "" {
		t.Fatal("Request-Id response header missing")
	}

	var body struct {
		Type      string `json:"type"`
		RequestID string `json:"request_id"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	if body.Type != "error" {
		t.Errorf("body type = %q, want error", body.Type)
	}
	if body.RequestID == "" {
		t.Error("body request_id missing: error body must echo the Request-Id header")
	}
	if body.RequestID != hdrID {
		t.Errorf("request_id mismatch: header = %q, body = %q; want equal", hdrID, body.RequestID)
	}
}

// TestModelsDualAuth confirms /v1/models accepts BOTH x-api-key and Bearer
// (not Bearer only), and rejects no-credential.
func TestModelsDualAuth(t *testing.T) {
	handler := newTestServer(t).Handler()
	longOAuth := "sk-ant-oat-" + strings.Repeat("a", 50)

	cases := []struct {
		name       string
		setHeader  func(*http.Request)
		wantStatus int
	}{
		{"x-api-key", func(r *http.Request) { r.Header.Set("x-api-key", testAPIKey) }, http.StatusOK},
		{"bearer-mode1", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+testAPIKey) }, http.StatusOK},
		{"bearer-mode2-oauth", func(r *http.Request) {
			r.Host = "localhost:8080" // Mode 2 needs a loopback Host
			r.Header.Set("Authorization", bearerScheme+longOAuth)
		}, http.StatusOK},
		{"no-credential", func(*http.Request) {}, http.StatusUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			tc.setHeader(req)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
		})
	}
}

// TestModelsDisclosure is the /v1/models disclosure test: the
// body lists the alias table in file order with the Anthropic list fields plus
// the upstream, upstream_model, egress and capabilities extensions, makes zero
// upstream calls, never enumerates native names, and carries nothing
// account-shaped.
func TestModelsDisclosure(t *testing.T) {
	up := newStub("unused")
	srv := serverWithUpstream(t, up, func(c *Config) {
		c.Egress = func(k upstream.Kind, _ string) upstream.Egress {
			if k == upstream.KindOllama {
				return upstream.EgressLocal
			}
			return upstream.EgressOpenAI
		}
	})
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("x-api-key", testAPIKey)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var body struct {
		Data []struct {
			ID            string                       `json:"id"`
			Type          string                       `json:"type"`
			DisplayName   string                       `json:"display_name"`
			Upstream      string                       `json:"upstream"`
			UpstreamModel string                       `json:"upstream_model"`
			Egress        string                       `json:"egress"`
			Capabilities  map[string]map[string]string `json:"capabilities"`
		} `json:"data"`
		FirstID *string `json:"first_id"`
		LastID  *string `json:"last_id"`
		HasMore bool    `json:"has_more"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	want := []struct{ id, up, model, egress string }{
		{"claude-sonnet-4-5", "ollama", stubModel, "local"},
		{"claude-haiku-4-5", "ollama", "stub-small", "local"},
		{"gpt-alias", "chatgpt", "gpt-stub", "openai"},
	}
	if len(body.Data) != len(want) {
		t.Fatalf("got %d models, want %d", len(body.Data), len(want))
	}
	for i, w := range want {
		m := body.Data[i]
		if m.ID != w.id || m.Upstream != w.up || m.UpstreamModel != w.model || m.Egress != w.egress || m.Type != "model" {
			t.Errorf("model %d = %+v, want %+v", i, m, w)
		}
		if !strings.Contains(m.DisplayName, w.up+":"+w.model) || !strings.HasPrefix(m.DisplayName, w.id+" ") {
			t.Errorf("display_name %q does not disclose the route", m.DisplayName)
		}
	}
	if c := body.Data[0].Capabilities["count_tokens"]; c["status"] != "degrade" {
		t.Errorf("capabilities were not rendered from the upstream's set: %+v", body.Data[0].Capabilities)
	}
	if body.FirstID == nil || *body.FirstID != "claude-sonnet-4-5" || body.LastID == nil || *body.LastID != "gpt-alias" || body.HasMore {
		t.Errorf("list envelope wrong: first=%v last=%v has_more=%v", body.FirstID, body.LastID, body.HasMore)
	}
	if up.Calls() != 0 {
		t.Errorf("/v1/models made %d upstream calls", up.Calls())
	}
	for _, banned := range []string{"ollama/", "email", "account", "plan"} {
		if strings.Contains(rec.Body.String(), `"`+banned) {
			t.Errorf("body names %q: native names are not enumerated and nothing account-shaped is disclosed", banned)
		}
	}
}

// TestCountTokensEstimateAndHonestLabel checks the count_tokens estimate fires
// and is honestly labeled as an estimate via the disclosure header.
func TestCountTokensEstimateAndHonestLabel(t *testing.T) {
	body := `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"count these tokens please, a reasonably sized prompt"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(body))
	req.Header.Set("x-api-key", testAPIKey)
	rec := httptest.NewRecorder()
	newTestServer(t).Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("x-prompted-gateway-token-count") != "estimate" {
		t.Error("count_tokens must honestly label the count as an estimate")
	}
	var out struct {
		InputTokens int `json:"input_tokens"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.InputTokens <= 0 {
		t.Errorf("input_tokens = %d, want > 0", out.InputTokens)
	}
}

// TestCountTokensMalformedBodyEnvelope confirms that a malformed
// body returns a spec-valid Anthropic invalid_request_error (400), not a 422.
func TestCountTokensMalformedBodyEnvelope(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader("{not json"))
	req.Header.Set("x-api-key", testAPIKey)
	rec := httptest.NewRecorder()
	newTestServer(t).Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	var body struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&body)
	if body.Error.Type != "invalid_request_error" {
		t.Errorf("error.type = %q, want invalid_request_error", body.Error.Type)
	}
}

// TestAnthropicVersionValidation exercises the version check: a bad version is a 400
// invalid_request_error through the envelope; the documented value is accepted.
func TestAnthropicVersionValidation(t *testing.T) {
	body := `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}]}`

	bad := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(body))
	bad.Header.Set("x-api-key", testAPIKey)
	bad.Header.Set("anthropic-version", "1999-01-01")
	recBad := httptest.NewRecorder()
	newTestServer(t).Handler().ServeHTTP(recBad, bad)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("bad version status = %d, want 400", recBad.Code)
	}

	ok := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(body))
	ok.Header.Set("x-api-key", testAPIKey)
	ok.Header.Set("anthropic-version", "2023-06-01")
	recOK := httptest.NewRecorder()
	newTestServer(t).Handler().ServeHTTP(recOK, ok)
	if recOK.Code != http.StatusOK {
		t.Fatalf("documented version status = %d, want 200", recOK.Code)
	}
}

// TestResponseHeadersPresent asserts the request-id and rate-limit headers appear on responses.
func TestResponseHeadersPresent(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("x-api-key", testAPIKey)
	rec := httptest.NewRecorder()
	newTestServer(t).Handler().ServeHTTP(rec, req)

	if rec.Header().Get(headerRequestID) == "" {
		t.Error("request-id header missing")
	}
	if rec.Header().Get(headerRateLimitReqLimit) == "" {
		t.Error("anthropic-ratelimit-requests-limit header missing")
	}
	if rec.Header().Get(headerRateLimitReqRemaining) == "" {
		t.Error("anthropic-ratelimit-requests-remaining header missing")
	}
}

// TestRateLimit429 drives a capacity-1 limiter to a real 429 with retry-after,
// rendered through the shared envelope.
func TestRateLimit429(t *testing.T) {
	srv := serverWithUpstream(t, newStub("ok"), func(c *Config) { c.RequestsPerMinute = 1 })
	handler := srv.Handler()

	do := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("x-api-key", testAPIKey)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	if rec := do(); rec.Code != http.StatusOK {
		t.Fatalf("first request status = %d, want 200", rec.Code)
	}
	rec := do()
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second request status = %d, want 429", rec.Code)
	}
	if rec.Header().Get(headerRetryAfter) == "" {
		t.Error("429 must carry a retry-after header")
	}
	var body struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&body)
	if body.Error.Type != "rate_limit_error" {
		t.Errorf("429 error.type = %q, want rate_limit_error", body.Error.Type)
	}
}

// TestMessagesUnavailableModel404 confirms a model name that is in no alias row
// is an honest not_found_error, never a silent swap.
func TestMessagesUnavailableModel404(t *testing.T) {
	body := `{"model":"claude-opus-4-1-20250805","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("x-api-key", testAPIKey)
	rec := httptest.NewRecorder()
	newTestServer(t).Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 for an unavailable model", rec.Code)
	}
	var body2 struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&body2)
	if body2.Error.Type != "not_found_error" {
		t.Errorf("error.type = %q, want not_found_error", body2.Error.Type)
	}
}
