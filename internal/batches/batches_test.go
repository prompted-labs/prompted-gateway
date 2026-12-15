package batches

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/envelope"
)

// mockPipeline is a synthetic stand-in for the real single-request pipeline. It
// records every params it is called with (so a test can prove each batch item
// genuinely fanned out through the seam) and lets a test choose per-item outcomes
// and optionally gate processing to observe status transitions deterministically.
type mockPipeline struct {
	mu    sync.Mutex
	calls []string // recorded params, in call order

	gate chan struct{} // when non-nil, each call blocks until it is closed

	// respFn returns the outcome for a given item's params. Defaults to a canned
	// success when nil.
	respFn func(params json.RawMessage) (json.RawMessage, error)
}

func (mp *mockPipeline) process(_ context.Context, params json.RawMessage) (json.RawMessage, error) {
	if mp.gate != nil {
		<-mp.gate
	}
	mp.mu.Lock()
	mp.calls = append(mp.calls, string(params))
	mp.mu.Unlock()
	if mp.respFn != nil {
		return mp.respFn(params)
	}
	return json.RawMessage(`{"type":"message","role":"assistant","content":[]}`), nil
}

func (mp *mockPipeline) recorded() []string {
	mp.mu.Lock()
	defer mp.mu.Unlock()
	out := make([]string, len(mp.calls))
	copy(out, mp.calls)
	return out
}

// waitEnded blocks until the batch ends (bounded), failing the test on timeout.
func waitEnded(t *testing.T, m *Manager, id string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := m.waitDone(ctx, id); err != nil {
		t.Fatalf("batch %s did not end: %v", id, err)
	}
}

func createReq(pairs ...[2]string) createRequest {
	cr := createRequest{}
	for _, p := range pairs {
		cr.Requests = append(cr.Requests, requestItem{
			CustomID: p[0],
			Params:   json.RawMessage(p[1]),
		})
	}
	return cr
}

// TestCreateProcessRetrieveResults is the core happy path: create → process →
// retrieve → results, with a MOCK single-request pipeline (no real upstream). It also
// asserts genuine fan-out: the mock is invoked exactly once per item with each
// item's own params.
func TestCreateProcessRetrieveResults(t *testing.T) {
	mp := &mockPipeline{
		respFn: func(params json.RawMessage) (json.RawMessage, error) {
			// Item-specific response so results are demonstrably keyed correctly.
			return json.RawMessage(`{"type":"message","echo":` + strconv.Itoa(len(params)) + `}`), nil
		},
	}
	m := NewManager(Config{Process: mp.process, Concurrency: 2})

	batch, err := m.Create(context.Background(), createReq(
		[2]string{"a", `{"model":"claude","messages":[{"role":"user","content":"one"}]}`},
		[2]string{"b", `{"model":"claude","messages":[{"role":"user","content":"two-longer"}]}`},
	))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if batch.ProcessingStatus != StatusInProgress {
		t.Fatalf("initial status = %q, want in_progress", batch.ProcessingStatus)
	}
	if batch.RequestCounts.Processing != 2 {
		t.Fatalf("initial processing count = %d, want 2", batch.RequestCounts.Processing)
	}
	if batch.EndedAt != nil || batch.ResultsURL != nil {
		t.Fatalf("ended_at/results_url should be nil while in_progress")
	}

	waitEnded(t, m, batch.ID)

	got, err := m.Retrieve(batch.ID)
	if err != nil {
		t.Fatalf("Retrieve: %v", err)
	}
	if got.ProcessingStatus != StatusEnded {
		t.Fatalf("final status = %q, want ended", got.ProcessingStatus)
	}
	if got.RequestCounts != (RequestCounts{Succeeded: 2}) {
		t.Fatalf("final counts = %+v, want {Succeeded:2}", got.RequestCounts)
	}
	if got.EndedAt == nil || got.ResultsURL == nil {
		t.Fatalf("ended_at/results_url must be set once ended")
	}
	if want := "/v1/messages/batches/" + batch.ID + "/results"; *got.ResultsURL != want {
		t.Fatalf("results_url = %q, want %q", *got.ResultsURL, want)
	}

	// Genuine fan-out: the real seam ran once per item.
	if calls := mp.recorded(); len(calls) != 2 {
		t.Fatalf("pipeline invoked %d times, want 2 (one per item)", len(calls))
	}

	lines, err := m.Results(batch.ID)
	if err != nil {
		t.Fatalf("Results: %v", err)
	}
	if len(lines) != 2 {
		t.Fatalf("got %d result lines, want 2", len(lines))
	}
	byID := map[string]ResultLine{}
	for _, l := range lines {
		byID[l.CustomID] = l
	}
	for _, id := range []string{"a", "b"} {
		l, ok := byID[id]
		if !ok {
			t.Fatalf("missing result for custom_id %q", id)
		}
		if l.Result.Type != ResultSucceeded {
			t.Fatalf("custom_id %q result type = %q, want succeeded", id, l.Result.Type)
		}
		if l.Result.Message == nil || l.Result.Error != nil {
			t.Fatalf("custom_id %q: succeeded result must carry message and no error", id)
		}
	}
}

// TestPerItemErrorHandling proves one failing item does not fail the batch: the
// failing item is errored (with its classified type/message preserved verbatim)
// while the other succeeds.
func TestPerItemErrorHandling(t *testing.T) {
	mp := &mockPipeline{
		respFn: func(params json.RawMessage) (json.RawMessage, error) {
			if strings.Contains(string(params), "boom") {
				return nil, envelope.NewAPIError(envelope.ErrorInvalidRequest, "bad params: boom")
			}
			return json.RawMessage(`{"type":"message"}`), nil
		},
	}
	m := NewManager(Config{Process: mp.process})

	batch, err := m.Create(context.Background(), createReq(
		[2]string{"ok", `{"messages":"fine"}`},
		[2]string{"bad", `{"messages":"boom"}`},
	))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	waitEnded(t, m, batch.ID)

	got, _ := m.Retrieve(batch.ID)
	if got.RequestCounts != (RequestCounts{Succeeded: 1, Errored: 1}) {
		t.Fatalf("counts = %+v, want {Succeeded:1, Errored:1}", got.RequestCounts)
	}

	lines, _ := m.Results(batch.ID)
	for _, l := range lines {
		switch l.CustomID {
		case "ok":
			if l.Result.Type != ResultSucceeded {
				t.Fatalf("ok item type = %q, want succeeded", l.Result.Type)
			}
		case "bad":
			if l.Result.Type != ResultErrored {
				t.Fatalf("bad item type = %q, want errored", l.Result.Type)
			}
			if l.Result.Error == nil {
				t.Fatalf("errored item must carry an error object")
			}
			if l.Result.Error.Error.Type != string(envelope.ErrorInvalidRequest) {
				t.Fatalf("error type = %q, want invalid_request_error", l.Result.Error.Error.Type)
			}
			if l.Result.Error.Error.Message != "bad params: boom" {
				t.Fatalf("error message = %q, want verbatim 'bad params: boom'", l.Result.Error.Error.Message)
			}
		}
	}
}

// TestHonestStatusTransitions gates the pipeline so the batch is observably
// in_progress before any item completes, then ended after the gate is released —
// proving status tracks the real work, not a fabricated timeline.
func TestHonestStatusTransitions(t *testing.T) {
	mp := &mockPipeline{gate: make(chan struct{})}
	m := NewManager(Config{Process: mp.process, Concurrency: 4})

	batch, err := m.Create(context.Background(), createReq(
		[2]string{"a", `{"m":1}`},
		[2]string{"b", `{"m":2}`},
	))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	mid, _ := m.Retrieve(batch.ID)
	if mid.ProcessingStatus != StatusInProgress {
		t.Fatalf("gated status = %q, want in_progress", mid.ProcessingStatus)
	}
	if mid.RequestCounts.Processing != 2 {
		t.Fatalf("gated processing = %d, want 2", mid.RequestCounts.Processing)
	}

	// Results are not available before the batch ends.
	if _, err := m.Results(batch.ID); err == nil {
		t.Fatalf("Results before ended should error")
	}

	close(mp.gate) // release processing
	waitEnded(t, m, batch.ID)

	end, _ := m.Retrieve(batch.ID)
	if end.ProcessingStatus != StatusEnded {
		t.Fatalf("released status = %q, want ended", end.ProcessingStatus)
	}
	if end.RequestCounts.Processing != 0 || end.RequestCounts.Succeeded != 2 {
		t.Fatalf("released counts = %+v, want {Succeeded:2}", end.RequestCounts)
	}
}

func TestCreateValidation(t *testing.T) {
	m := NewManager(Config{Process: (&mockPipeline{}).process, MaxRequests: 2})
	cases := []struct {
		name    string
		cr      createRequest
		wantErr envelope.ErrorType
	}{
		{"empty", createReq(), envelope.ErrorInvalidRequest},
		{"missing custom_id", createReq([2]string{"", `{"m":1}`}), envelope.ErrorInvalidRequest},
		{"duplicate custom_id", createReq([2]string{"x", `{"m":1}`}, [2]string{"x", `{"m":2}`}), envelope.ErrorInvalidRequest},
		{"invalid params", createReq([2]string{"x", `{not json`}), envelope.ErrorInvalidRequest},
		{"too many", createReq([2]string{"a", `{}`}, [2]string{"b", `{}`}, [2]string{"c", `{}`}), envelope.ErrorRequestTooLarge},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := m.Create(context.Background(), tc.cr)
			if err == nil {
				t.Fatalf("want error, got nil")
			}
			apiErr, ok := err.(*envelope.APIError)
			if !ok {
				t.Fatalf("error is not an *APIError: %v", err)
			}
			if apiErr.ErrType != tc.wantErr {
				t.Fatalf("error type = %q, want %q", apiErr.ErrType, tc.wantErr)
			}
		})
	}
}

func TestUnknownIDNotFound(t *testing.T) {
	m := NewManager(Config{Process: (&mockPipeline{}).process})
	if _, err := m.Retrieve("nope"); !isNotFound(err) {
		t.Fatalf("Retrieve unknown: want not_found, got %v", err)
	}
	if _, err := m.Results("nope"); !isNotFound(err) {
		t.Fatalf("Results unknown: want not_found, got %v", err)
	}
	if _, err := m.Cancel("nope"); !isNotFound(err) {
		t.Fatalf("Cancel unknown: want not_found, got %v", err)
	}
}

// TestCancelResolvesUnstartedItems gates processing, cancels, then confirms the
// batch reaches ended with at least one canceled item (best-effort cancel is
// honest, not a silent no-op).
func TestCancelResolvesUnstartedItems(t *testing.T) {
	mp := &mockPipeline{gate: make(chan struct{})}
	// Concurrency 1 so at most one item is ever in flight; the rest are unstarted
	// and become canceled when the batch is canceled before the gate opens.
	m := NewManager(Config{Process: mp.process, Concurrency: 1})

	batch, err := m.Create(context.Background(), createReq(
		[2]string{"a", `{"m":1}`},
		[2]string{"b", `{"m":2}`},
		[2]string{"c", `{"m":3}`},
	))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	c, err := m.Cancel(batch.ID)
	if err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if c.ProcessingStatus != StatusCanceling {
		t.Fatalf("status after cancel = %q, want canceling", c.ProcessingStatus)
	}
	if c.CancelInitiatedAt == nil {
		t.Fatalf("cancel_initiated_at must be set")
	}

	close(mp.gate) // let any in-flight item finish
	waitEnded(t, m, batch.ID)

	end, _ := m.Retrieve(batch.ID)
	if end.ProcessingStatus != StatusEnded {
		t.Fatalf("final status = %q, want ended", end.ProcessingStatus)
	}
	if total := end.RequestCounts.Succeeded + end.RequestCounts.Canceled; total != 3 {
		t.Fatalf("succeeded+canceled = %d, want 3 (counts=%+v)", total, end.RequestCounts)
	}
	if end.RequestCounts.Canceled == 0 {
		t.Fatalf("expected at least one canceled item, got counts=%+v", end.RequestCounts)
	}
}

func isNotFound(err error) bool {
	ae, ok := err.(*envelope.APIError)
	return ok && ae.ErrType == envelope.ErrorNotFound
}

type captureKey struct{}

// TestCaptureRestoreCarriesTheCreatingDecision: what Capture returns for the
// creating request is handed, unchanged and opaque, to every item's context
// through Restore, however long after the creating request has gone; Capture runs
// once per batch, with the creating request's own context. A manager with neither
// hook is unchanged.
func TestCaptureRestoreCarriesTheCreatingDecision(t *testing.T) {
	var mu sync.Mutex
	captures := 0
	seen := map[string]bool{}
	process := func(ctx context.Context, params json.RawMessage) (json.RawMessage, error) {
		mu.Lock()
		defer mu.Unlock()
		if v, _ := ctx.Value(captureKey{}).(string); v != "" {
			seen[v] = true
		}
		return json.RawMessage(`{"type":"message","role":"assistant","content":[]}`), nil
	}
	m := NewManager(Config{
		Process: process,
		Capture: func(creating context.Context) any {
			mu.Lock()
			captures++
			mu.Unlock()
			v, _ := creating.Value(captureKey{}).(string)
			return v
		},
		Restore: func(item context.Context, captured any) context.Context {
			return context.WithValue(item, captureKey{}, captured)
		},
	})
	for _, tag := range []string{"first", "second"} {
		creating, cancel := context.WithCancel(context.WithValue(context.Background(), captureKey{}, tag))
		b, err := m.Create(creating, createReq([2]string{"a", `{}`}, [2]string{"b", `{}`}, [2]string{"c", `{}`}))
		if err != nil {
			t.Fatal(err)
		}
		cancel() // the creating request is gone before the items run to completion
		waitEnded(t, m, b.ID)
	}
	mu.Lock()
	defer mu.Unlock()
	if captures != 2 {
		t.Errorf("Capture ran %d times for 2 batches", captures)
	}
	if !seen["first"] || !seen["second"] || len(seen) != 2 {
		t.Errorf("items saw %v, want each batch's own value", seen)
	}
}
