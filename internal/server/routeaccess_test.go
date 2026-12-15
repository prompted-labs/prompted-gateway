package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/auth"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// TestBatchItemsSeeTheCreatingDecision: the route access
// decision is made once, from the batch-create request's own connection facts,
// and every item's route authorization reads that stored value, not anything of
// its own. A plain messages request carries no stored decision.
func TestBatchItemsSeeTheCreatingDecision(t *testing.T) {
	type seen struct {
		stored bool
		access auth.RouteAccess
	}
	run := func(t *testing.T, cred func(*http.Request)) []seen {
		t.Helper()
		var mu sync.Mutex
		var got []seen
		up := newStub("ok")
		l := newLG(t, up, func(cfg *Config) {
			cfg.AuthorizeRoute = func(r *http.Request, _ upstream.Route) *upstream.Error {
				a, ok := auth.RouteAccessFromContext(r.Context())
				mu.Lock()
				got = append(got, seen{ok, a})
				mu.Unlock()
				return nil
			}
		})
		var items []string
		for _, id := range []string{"a", "b"} {
			items = append(items, `{"custom_id":"`+id+`","params":`+lgModelBody("claude-sonnet-4-5")+`}`)
		}
		req := httptest.NewRequest(http.MethodPost, "/v1/messages/batches", strings.NewReader(`{"requests":[`+strings.Join(items, ",")+`]}`))
		req.Host = "127.0.0.1:8080"
		cred(req)
		rec := httptest.NewRecorder()
		l.h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("create status %d: %s", rec.Code, rec.Body.String())
		}
		id := createdID(t, rec.Body.Bytes())
		waitBatchEnded(t, l.h, id)
		mu.Lock()
		defer mu.Unlock()
		return append([]seen(nil), got...)
	}

	t.Run("a key-created batch stores an allowed decision", func(t *testing.T) {
		got := run(t, func(r *http.Request) { r.Header.Set("x-api-key", testAPIKey) })
		if len(got) != 2 {
			t.Fatalf("authorizer ran %d times, want once per item", len(got))
		}
		for _, s := range got {
			if !s.stored || !s.access.Allowed {
				t.Errorf("item saw %+v", s)
			}
		}
	})
	t.Run("a Mode 2 batch from a remote peer stores the refusal", func(t *testing.T) {
		got := run(t, func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+synthMode2Token) })
		if len(got) != 2 {
			t.Fatalf("authorizer ran %d times, want once per item", len(got))
		}
		for _, s := range got {
			if !s.stored || s.access.Allowed || s.access.Reason != auth.ForbidPeerNotLoopback {
				t.Errorf("item saw %+v", s)
			}
		}
	})
	t.Run("a plain messages request carries no stored decision", func(t *testing.T) {
		var stored bool
		l := newLG(t, newStub("ok"), func(cfg *Config) {
			cfg.AuthorizeRoute = func(r *http.Request, _ upstream.Route) *upstream.Error {
				_, stored = auth.RouteAccessFromContext(r.Context())
				return nil
			}
		})
		if rec := l.do(http.MethodPost, "/v1/messages", lgBody, nil); rec.Code != http.StatusOK {
			t.Fatalf("status %d", rec.Code)
		}
		if stored {
			t.Error("a messages request carried a stored decision")
		}
	})
}

// createdID reads the batch id out of a create response.
func createdID(t *testing.T, body []byte) string {
	t.Helper()
	var b struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &b); err != nil || b.ID == "" {
		t.Fatalf("batch create body: %s", body)
	}
	return b.ID
}
