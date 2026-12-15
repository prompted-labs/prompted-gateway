package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/auth"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// batchView is the slice of the retrieve response the wait helpers read.
type batchView struct {
	ProcessingStatus string `json:"processing_status"`
	RequestCounts    struct {
		Succeeded int `json:"succeeded"`
		Errored   int `json:"errored"`
		Canceled  int `json:"canceled"`
	} `json:"request_counts"`
}

// waitBatch polls the authenticated retrieve route until ready reports true
// (bounded). It exercises the real retrieve route rather than any in-package seam.
func waitBatch(t *testing.T, handler http.Handler, id, what string, ready func(batchView) bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/messages/batches/"+id, nil)
		req.Header.Set("x-api-key", testAPIKey)
		handler.ServeHTTP(rec, req)
		var b batchView
		if err := json.Unmarshal(rec.Body.Bytes(), &b); err == nil && ready(b) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("batch %s did not reach %s within the deadline", id, what)
}

// waitBatchEnded waits for processing_status "ended", so results are
// deterministically available.
func waitBatchEnded(t *testing.T, handler http.Handler, id string) {
	t.Helper()
	waitBatch(t, handler, id, "ended", func(b batchView) bool { return b.ProcessingStatus == "ended" })
}

// waitBatchTerminal waits until the batch counts show wantSucceeded succeeded and
// wantErrored errored items. An item's batch_item record is written before its
// result is counted, so a count is a deterministic signal that the item is terminal
// and its record is in the log; no cancel can overtake it. It is not a wait on time.
func waitBatchTerminal(t *testing.T, handler http.Handler, id string, wantSucceeded, wantErrored int) {
	t.Helper()
	waitBatch(t, handler, id, "the expected terminal items", func(b batchView) bool {
		return b.RequestCounts.Succeeded >= wantSucceeded && b.RequestCounts.Errored >= wantErrored
	})
}

// TestBatchRoutesMountedAndAuthGated proves the batch route wiring is closed:
// every batch route is registered (a 401 — not a 404 — means the route exists and
// the auth middleware ran) and sits behind the same auth gate and error envelope as the
// other Anthropic routes. A 404 here would mean the route was never mounted.
func TestBatchRoutesMountedAndAuthGated(t *testing.T) {
	handler := New(Config{Addr: ":0", Gate: auth.NewGate([]string{testAPIKey})}).Handler()
	routes := []struct{ method, path string }{
		{http.MethodPost, "/v1/messages/batches"},
		{http.MethodGet, "/v1/messages/batches"},
		{http.MethodGet, "/v1/messages/batches/msgbatch_deadbeef"},
		{http.MethodGet, "/v1/messages/batches/msgbatch_deadbeef/results"},
		{http.MethodPost, "/v1/messages/batches/msgbatch_deadbeef/cancel"},
	}
	for _, rt := range routes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(rt.method, rt.path, strings.NewReader("{}")))
			if rec.Code == http.StatusNotFound {
				t.Fatalf("route %s %s is not mounted (got 404)", rt.method, rt.path)
			}
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401 (auth-gated); body=%s", rec.Code, rec.Body.String())
			}
			var body struct {
				Type  string `json:"type"`
				Error struct {
					Type string `json:"type"`
				} `json:"error"`
			}
			if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
				t.Fatalf("decode envelope: %v", err)
			}
			if body.Type != "error" || body.Error.Type != "authentication_error" {
				t.Errorf("body = %+v, want a spec-valid authentication_error envelope", body)
			}
		})
	}
}

// TestBatchCreateGenuineReuse proves that a batch item is a REAL single request
// under the hood, not a fabricated shape. It creates a one-item batch through the
// authenticated HTTP surface, waits for the fan-out to end, then reads results and
// asserts (a) the item succeeded, (b) its message is the exact Anthropic response
// the single-request /v1/messages pipeline assembles from the same stub upstream,
// and (c) the stub upstream actually received the canonical request, routed by
// Resolve to the alias's upstream model, which only the real parse and Resolve
// pipeline produces. Reimplementing batches would fail (c).
func TestBatchCreateGenuineReuse(t *testing.T) {
	up := newStub("Hello there")
	srv := serverWithUpstream(t, up)
	handler := srv.Handler()

	createBody := `{"requests":[{"custom_id":"item-a","params":` +
		`{"model":"claude-sonnet-4-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}}]}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages/batches", strings.NewReader(createBody))
	req.Header.Set("x-api-key", testAPIKey)
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("create status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var batch struct {
		ID               string `json:"id"`
		Type             string `json:"type"`
		ProcessingStatus string `json:"processing_status"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &batch); err != nil {
		t.Fatalf("decode batch: %v; body=%s", err, rec.Body.String())
	}
	if !strings.HasPrefix(batch.ID, "msgbatch_") || batch.Type != "message_batch" {
		t.Fatalf("batch shape wrong: id=%q type=%q", batch.ID, batch.Type)
	}

	// Deterministically wait for the fan-out to finish via the real retrieve route.
	waitBatchEnded(t, handler, batch.ID)

	// Read the JSONL results through the authenticated route.
	rrec := httptest.NewRecorder()
	rreq := httptest.NewRequest(http.MethodGet, "/v1/messages/batches/"+batch.ID+"/results", nil)
	rreq.Header.Set("x-api-key", testAPIKey)
	handler.ServeHTTP(rrec, rreq)
	if rrec.Code != http.StatusOK {
		t.Fatalf("results status = %d, want 200; body=%s", rrec.Code, rrec.Body.String())
	}

	var line struct {
		CustomID string `json:"custom_id"`
		Result   struct {
			Type    string          `json:"type"`
			Message json.RawMessage `json:"message"`
		} `json:"result"`
	}
	firstLine := strings.SplitN(strings.TrimSpace(rrec.Body.String()), "\n", 2)[0]
	if err := json.Unmarshal([]byte(firstLine), &line); err != nil {
		t.Fatalf("decode result line: %v; line=%s", err, firstLine)
	}
	if line.CustomID != "item-a" || line.Result.Type != "succeeded" {
		t.Fatalf("result = custom_id=%q type=%q, want item-a/succeeded", line.CustomID, line.Result.Type)
	}

	// (b) the per-item message is the genuine single-request pipeline output.
	var msg struct {
		Type    string `json:"type"`
		Role    string `json:"role"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(line.Result.Message, &msg); err != nil {
		t.Fatalf("decode item message: %v; msg=%s", err, line.Result.Message)
	}
	if msg.Type != "message" || msg.Role != "assistant" {
		t.Errorf("item message envelope wrong: %+v", msg)
	}
	if len(msg.Content) != 1 || msg.Content[0].Text != "Hello there" {
		t.Errorf("item content = %+v, want a single \"Hello there\" text block", msg.Content)
	}

	// (c) the stub received the canonical request, resolved to the alias's upstream
	// model: proof the item ran through the actual parse and Resolve pipeline, not a
	// reimplementation.
	got := up.Last()
	if up.Calls() != 1 || got == nil {
		t.Fatalf("the stub saw %d requests, want 1", up.Calls())
	}
	if got.Route.Kind != upstream.KindOllama || got.Route.Model != stubModel || got.Route.Via != upstream.ViaAlias {
		t.Errorf("route = %+v, want the alias route to %s", got.Route, stubModel)
	}
	if got.RequestedModel != "claude-sonnet-4-5" || got.MaxTokens != 16 || got.Stream || firstText(got) != "hi" {
		t.Errorf("canonical request = model %q max_tokens %d stream %v text %q", got.RequestedModel, got.MaxTokens, got.Stream, firstText(got))
	}
}

// TestBatchItemStreamRejected confirms the honest batch-context guard: an item that
// requests stream:true is rejected as a spec-valid invalid_request_error rather than
// having a captured SSE byte stream fabricated into a "message" result.
func TestBatchItemStreamRejected(t *testing.T) {
	up := newStub("unused")
	srv := serverWithUpstream(t, up)
	handler := srv.Handler()

	createBody := `{"requests":[{"custom_id":"streamed","params":` +
		`{"model":"claude-sonnet-4-5","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}}]}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages/batches", strings.NewReader(createBody))
	req.Header.Set("x-api-key", testAPIKey)
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("create status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var batch struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &batch)

	waitBatchEnded(t, handler, batch.ID)

	rrec := httptest.NewRecorder()
	rreq := httptest.NewRequest(http.MethodGet, "/v1/messages/batches/"+batch.ID+"/results", nil)
	rreq.Header.Set("x-api-key", testAPIKey)
	handler.ServeHTTP(rrec, rreq)

	// result.error is a full Anthropic error envelope (ErrorObject): the taxonomy
	// type is nested at result.error.error.type.
	var line struct {
		Result struct {
			Type  string `json:"type"`
			Error struct {
				Error struct {
					Type string `json:"type"`
				} `json:"error"`
			} `json:"error"`
		} `json:"result"`
	}
	firstLine := strings.SplitN(strings.TrimSpace(rrec.Body.String()), "\n", 2)[0]
	if err := json.Unmarshal([]byte(firstLine), &line); err != nil {
		t.Fatalf("decode result line: %v; line=%s", err, firstLine)
	}
	if line.Result.Type != "errored" || line.Result.Error.Error.Type != "invalid_request_error" {
		t.Errorf("stream item result = type=%q error.type=%q, want errored/invalid_request_error",
			line.Result.Type, line.Result.Error.Error.Type)
	}
	if n := up.Calls(); n != 0 {
		t.Errorf("a rejected streamed item made %d upstream calls, want none", n)
	}
}
