package batches

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/envelope"
)

// doReq drives the batches Handler in-process (httptest), returning the recorder.
func doReq(t *testing.T, h http.Handler, method, target string, body string) *httptest.ResponseRecorder {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, r)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// TestHandlerEndToEnd exercises the full HTTP surface: create → retrieve → results
// → list → cancel, over the mock pipeline.
func TestHandlerEndToEnd(t *testing.T) {
	mp := &mockPipeline{}
	m := NewManager(Config{Process: mp.process, Concurrency: 2})
	h := m.Handler()

	// Create.
	createBody := `{"requests":[
		{"custom_id":"a","params":{"model":"claude","messages":[{"role":"user","content":"hi"}]}},
		{"custom_id":"b","params":{"model":"claude","messages":[{"role":"user","content":"yo"}]}}
	]}`
	rec := doReq(t, h, http.MethodPost, "/v1/messages/batches", createBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("create status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var created Batch
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("create body not a Batch: %v", err)
	}
	if created.Type != "message_batch" || !strings.HasPrefix(created.ID, "msgbatch_") {
		t.Fatalf("unexpected batch object: %+v", created)
	}

	// Deterministically wait for the fan-out to end.
	waitEnded(t, m, created.ID)

	// Retrieve.
	rec = doReq(t, h, http.MethodGet, "/v1/messages/batches/"+created.ID, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("retrieve status = %d, want 200", rec.Code)
	}
	var got Batch
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if got.ProcessingStatus != StatusEnded {
		t.Fatalf("retrieve status = %q, want ended", got.ProcessingStatus)
	}

	// Results (JSONL).
	rec = doReq(t, h, http.MethodGet, "/v1/messages/batches/"+created.ID+"/results", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("results status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != contentTypeJSONL {
		t.Fatalf("results content-type = %q, want %q", ct, contentTypeJSONL)
	}
	ids := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(rec.Body.Bytes()))
	for sc.Scan() {
		line := sc.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var rl ResultLine
		if err := json.Unmarshal(line, &rl); err != nil {
			t.Fatalf("results line not valid JSON: %v (line=%s)", err, line)
		}
		ids[rl.CustomID] = true
		if rl.Result.Type != ResultSucceeded {
			t.Fatalf("custom_id %q result type = %q, want succeeded", rl.CustomID, rl.Result.Type)
		}
	}
	if !ids["a"] || !ids["b"] {
		t.Fatalf("results missing an expected custom_id: %v", ids)
	}

	// List.
	rec = doReq(t, h, http.MethodGet, "/v1/messages/batches", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d, want 200", rec.Code)
	}
	var lr listResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &lr)
	if len(lr.Data) != 1 || lr.HasMore {
		t.Fatalf("list = %+v, want one batch, has_more false", lr)
	}

	// Cancel (already ended → remains ended; must not error).
	rec = doReq(t, h, http.MethodPost, "/v1/messages/batches/"+created.ID+"/cancel", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel status = %d, want 200", rec.Code)
	}
}

// TestHandlerMalformedCreate confirms a malformed body is a spec-valid Anthropic
// invalid_request_error at 400 (the same envelope as every other route), not a framework shape.
func TestHandlerMalformedCreate(t *testing.T) {
	m := NewManager(Config{Process: (&mockPipeline{}).process})
	rec := doReq(t, m.Handler(), http.MethodPost, "/v1/messages/batches", `{not json`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	var eo envelope.ErrorObject
	if err := json.Unmarshal(rec.Body.Bytes(), &eo); err != nil {
		t.Fatalf("body not an Anthropic error object: %v", err)
	}
	if eo.Type != "error" || eo.Error.Type != string(envelope.ErrorInvalidRequest) {
		t.Fatalf("error object = %+v, want invalid_request_error", eo)
	}
}

// TestHandlerRetrieveUnknown confirms an unknown id is a 404 not_found_error.
func TestHandlerRetrieveUnknown(t *testing.T) {
	m := NewManager(Config{Process: (&mockPipeline{}).process})
	rec := doReq(t, m.Handler(), http.MethodGet, "/v1/messages/batches/msgbatch_nope", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body=%s)", rec.Code, rec.Body.String())
	}
	var eo envelope.ErrorObject
	_ = json.Unmarshal(rec.Body.Bytes(), &eo)
	if eo.Error.Type != string(envelope.ErrorNotFound) {
		t.Fatalf("error type = %q, want not_found_error", eo.Error.Type)
	}
}

// TestHandlerResultsBeforeEnded confirms requesting results while a gated batch is
// still in_progress errors through the shared envelope rather than returning a
// partial/empty JSONL body.
func TestHandlerResultsBeforeEnded(t *testing.T) {
	mp := &mockPipeline{gate: make(chan struct{})}
	m := NewManager(Config{Process: mp.process})
	h := m.Handler()

	rec := doReq(t, h, http.MethodPost, "/v1/messages/batches",
		`{"requests":[{"custom_id":"a","params":{"m":1}}]}`)
	var created Batch
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	rec = doReq(t, h, http.MethodGet, "/v1/messages/batches/"+created.ID+"/results", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("early results status = %d, want 400", rec.Code)
	}

	// Release so the background goroutine can finish before the test returns.
	close(mp.gate)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = m.waitDone(ctx, created.ID)
}
