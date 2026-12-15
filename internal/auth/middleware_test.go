package auth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// okNext records that it was reached and echoes the context Result.
type okNext struct {
	reached bool
	mode    Mode
	hadRes  bool
}

func (n *okNext) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n.reached = true
	res, ok := ResultFromContext(r.Context())
	n.hadRes = ok
	n.mode = res.Mode
	w.WriteHeader(http.StatusOK)
}

func serve(h http.Handler, headers map[string]string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, reqWith(headers))
	return rec
}

func TestMiddlewarePassesAuthenticatedRequest(t *testing.T) {
	g := NewGate([]string{synthKey})
	next := &okNext{}
	h := g.Middleware(next, MiddlewareOptions{})

	rec := serve(h, map[string]string{"x-api-key": synthKey})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !next.reached {
		t.Fatal("next handler was not reached for an authenticated request")
	}
	if !next.hadRes || next.mode != ModeAPIKey {
		t.Errorf("downstream Result = (present=%v mode=%v), want present ModeAPIKey", next.hadRes, next.mode)
	}
}

func TestMiddlewareRejectsUnauthenticatedWithTyped401(t *testing.T) {
	g := NewGate([]string{synthKey})
	next := &okNext{}
	h := g.Middleware(next, MiddlewareOptions{})

	rec := serve(h, nil) // no credential
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if next.reached {
		t.Fatal("next must NOT be reached on auth failure")
	}
	var body struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body.Type != "error" || body.Error.Type != "authentication_error" {
		t.Errorf("body = %+v, want type=error error.type=authentication_error", body)
	}
}

// TestMiddlewareErrorWriterSeam proves the error-writer seam: injecting a custom
// ErrorWriter reroutes every auth failure through it (this is how the shared
// Anthropic envelope replaces the default writer without touching this package).
func TestMiddlewareErrorWriterSeam(t *testing.T) {
	g := NewGate([]string{synthKey})
	var gotStatus int
	var gotType string
	h := g.Middleware(&okNext{}, MiddlewareOptions{
		WriteError: func(w http.ResponseWriter, status int, errType, _ string) {
			gotStatus, gotType = status, errType
			w.WriteHeader(status)
		},
	})

	serve(h, nil)
	if gotStatus != http.StatusUnauthorized || gotType != "authentication_error" {
		t.Fatalf("injected writer got (%d,%q), want (401,authentication_error)", gotStatus, gotType)
	}
}

func TestMiddlewareRateLimitsRepeatedFailures(t *testing.T) {
	g := NewGate([]string{synthKey})
	// Tiny bucket with no refill so the 3rd failure from one source trips 429.
	limiter := newFailureLimiter(withLimiterParams(2, 0))
	h := g.Middleware(&okNext{}, MiddlewareOptions{Limiter: limiter})

	// Same RemoteAddr across calls (httptest default). First 2 failures => 401.
	for i := 0; i < 2; i++ {
		if rec := serve(h, map[string]string{"Authorization": "Bearer short"}); rec.Code != http.StatusUnauthorized {
			t.Fatalf("failure %d: status = %d, want 401", i+1, rec.Code)
		}
	}
	// 3rd failure from the same source is rate-limited => 429.
	rec := serve(h, map[string]string{"Authorization": "Bearer short"})
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429 after burst exhausted", rec.Code)
	}
	var body struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&body)
	if body.Error.Type != "rate_limit_error" {
		t.Errorf("error.type = %q, want rate_limit_error", body.Error.Type)
	}
}
