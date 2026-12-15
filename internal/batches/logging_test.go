package batches

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/envelope"
	"github.com/prompted-labs/prompted-gateway/internal/observability"
	"github.com/prompted-labs/prompted-gateway/internal/observability/obstest"
)

// This file covers the batch item context and the `batch_item` record.

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func logged(buf *lockedBuf) *slog.Logger {
	return slog.New(observability.NewRedactingHandler(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
}

// createCtx is the creating request's context: it carries the correlation id and the
// request's own accumulator, as the front-door middleware would put them.
func createCtx() (context.Context, *observability.Accumulator, context.CancelFunc) {
	acc := observability.NewAccumulator(time.Now())
	ctx := observability.WithCorrelationID(context.Background(), "req_creating")
	ctx = observability.WithAccumulator(ctx, acc)
	ctx, cancel := context.WithCancel(ctx)
	return ctx, acc, cancel
}

// TestItemContext: the item context is not derived from the
// creating request (cancelling that request does not touch an item), carries only
// the request id, the batch id and the index, and holds a private accumulator.
func TestItemContext(t *testing.T) {
	var mu sync.Mutex
	seen := map[int]context.Context{}
	liveAtCall := map[int]bool{}
	gate := make(chan struct{})
	m := NewManager(Config{Concurrency: 4, Process: func(ctx context.Context, params json.RawMessage) (json.RawMessage, error) {
		<-gate
		_, idx := observability.BatchFrom(ctx)
		mu.Lock()
		seen[idx] = ctx
		liveAtCall[idx] = ctx.Err() == nil // read while the batch is still running
		mu.Unlock()
		return json.RawMessage(`{}`), nil
	}})
	cctx, creating, cancel := createCtx()
	batch, err := m.Create(cctx, createReq([2]string{"a", `{}`}, [2]string{"b", `{}`}))
	if err != nil {
		t.Fatal(err)
	}
	cancel() // the create response ended: no item may notice
	close(gate)
	waitEnded(t, m, batch.ID)

	if len(seen) != 2 {
		t.Fatalf("saw %d item contexts, want 2", len(seen))
	}
	accs := map[*observability.Accumulator]bool{}
	for idx, ctx := range seen {
		if !liveAtCall[idx] {
			t.Errorf("item %d: its context was cancelled with the creating request", idx)
		}
		if got := observability.CorrelationID(ctx); got != "req_creating" {
			t.Errorf("item %d: request id = %q, want the creating request's", idx, got)
		}
		if id, i := observability.BatchFrom(ctx); id != batch.ID || i != idx {
			t.Errorf("item %d: batch ctx = %q/%d", idx, id, i)
		}
		a := observability.AccumulatorFrom(ctx)
		if a == nil || a == creating {
			t.Errorf("item %d: accumulator = %p, creating = %p; want a private one", idx, a, creating)
		}
		accs[a] = true
	}
	if len(accs) != 2 {
		t.Error("two items share one accumulator")
	}
}

func itemRecords(out string) map[string]obstest.Record {
	got := map[string]obstest.Record{}
	for _, r := range obstest.Events(out, "batch_item") {
		got[r.Val("batch_item_index")] = r
	}
	return got
}

// TestOneRecordPerItem: success, a classified error, an item cancelled before it
// started, and a panic each write exactly one batch_item record, and the record is
// there before the batch reports ended.
func TestOneRecordPerItem(t *testing.T) {
	var buf lockedBuf
	gate := make(chan struct{})
	m := NewManager(Config{Concurrency: 1, Logger: logged(&buf), Process: func(ctx context.Context, params json.RawMessage) (json.RawMessage, error) {
		switch string(params) {
		case `{"k":"ok"}`:
			return json.RawMessage(`{"type":"message"}`), nil
		case `{"k":"bad"}`:
			return nil, envelope.NewAPIError(envelope.ErrorInvalidRequest, "nope")
		case `{"k":"hold"}`:
			<-gate
			return nil, ctx.Err()
		}
		return json.RawMessage(`{}`), nil
	}})
	cctx, _, cancel := createCtx()
	defer cancel()
	batch, err := m.Create(cctx, createReq(
		[2]string{"a", `{"k":"ok"}`},
		[2]string{"b", `{"k":"bad"}`},
		[2]string{"c", `{"k":"hold"}`},
		[2]string{"d", `{"k":"later"}`}, // never starts: the batch is cancelled first
	))
	if err != nil {
		t.Fatal(err)
	}
	// Item c is in flight, item d is waiting for the single slot.
	for {
		if strings.Contains(buf.String(), "batch_item_index=1") {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := m.Cancel(batch.ID); err != nil {
		t.Fatal(err)
	}
	close(gate)
	waitEnded(t, m, batch.ID)

	got := itemRecords(buf.String())
	if n := len(obstest.Events(buf.String(), "batch_item")); n != 4 {
		t.Fatalf("got %d batch_item records, want exactly 4\n%s", n, buf.String())
	}
	for idx, r := range got {
		obstest.AssertKeys(t, r, obstest.BatchItemKeys, true)
		if r.Val("batch_id") != batch.ID || r.Val(obstest.StampKey()) != "req_creating" {
			t.Errorf("item %s ids: %v", idx, r.Pairs)
		}
	}
	want := map[string][3]string{ // result_type, error_class, error_type
		"0": {"succeeded", "none", ""},
		"1": {"errored", "client_invalid", "invalid_request_error"},
		"2": {"canceled", "batch_canceled", ""},
		"3": {"canceled", "batch_canceled", ""},
	}
	for idx, w := range want {
		r := got[idx]
		if r.Val("result_type") != w[0] || r.Val("error_class") != w[1] || r.Val("error_type") != w[2] {
			t.Errorf("item %s: %v, want %v", idx, r.Pairs, w)
		}
	}
	if got["3"].Val("upstream_attempts") != "0" {
		t.Errorf("an item cancelled before it started has upstream_attempts=%s, want 0", got["3"].Val("upstream_attempts"))
	}
	for _, r := range got {
		if r.Val("result_type") == "expired" {
			t.Error("no batch_item may carry result_type expired")
		}
	}
}

// TestItemPanicIsRecoveredAndRecorded: a pipeline panic in an item goroutine
// does not end the process, is recorded as errored/internal, and the panic value
// never reaches the log or the result.
func TestItemPanicIsRecoveredAndRecorded(t *testing.T) {
	var buf lockedBuf
	m := NewManager(Config{Logger: logged(&buf), Process: func(_ context.Context, params json.RawMessage) (json.RawMessage, error) {
		if strings.Contains(string(params), "boom") {
			panic("SYNTHETIC-PANIC-VALUE-sk-live-0000")
		}
		return json.RawMessage(`{}`), nil
	}})
	cctx, _, cancel := createCtx()
	defer cancel()
	batch, err := m.Create(cctx, createReq([2]string{"a", `{"k":"boom"}`}, [2]string{"b", `{"k":"fine"}`}))
	if err != nil {
		t.Fatal(err)
	}
	waitEnded(t, m, batch.ID)

	items := itemRecords(buf.String())
	if len(items) != 2 {
		t.Fatalf("got %d item records, want 2\n%s", len(items), buf.String())
	}
	if r := items["0"]; r.Val("result_type") != "errored" || r.Val("error_class") != "internal" || r.Val("level") != "ERROR" {
		t.Errorf("panicking item: %v", r.Pairs)
	}
	if r := items["1"]; r.Val("result_type") != "succeeded" {
		t.Errorf("the other item must be unaffected: %v", r.Pairs)
	}
	pr := obstest.Events(buf.String(), "panic_recovered")
	if len(pr) != 1 {
		t.Fatalf("got %d panic_recovered records, want 1", len(pr))
	}
	obstest.AssertKeys(t, pr[0], []string{"event", "log_schema", "error_type"}, true)
	if pr[0].Val("level") != "ERROR" || pr[0].Val("error_type") != "string" {
		t.Errorf("panic_recovered: %v (error_type is the Go type name only)", pr[0].Pairs)
	}
	if strings.Contains(buf.String(), "SYNTHETIC-PANIC-VALUE") {
		t.Error("the panic value reached the log")
	}
	res, err := m.Results(batch.ID)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), "SYNTHETIC-PANIC-VALUE") || res[0].Result.Type != ResultErrored {
		t.Errorf("panicking item result: %s", raw)
	}
}

// TestCancelStopsInFlightItems: batch cancel now cancels the item context, so an
// in-flight item that honours it stops, and its record says why.
func TestCancelStopsInFlightItems(t *testing.T) {
	var buf lockedBuf
	started := make(chan struct{})
	m := NewManager(Config{Logger: logged(&buf), Process: func(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}})
	cctx, _, cancel := createCtx()
	defer cancel()
	batch, err := m.Create(cctx, createReq([2]string{"a", `{}`}))
	if err != nil {
		t.Fatal(err)
	}
	<-started
	if _, err := m.Cancel(batch.ID); err != nil {
		t.Fatal(err)
	}
	waitEnded(t, m, batch.ID)
	end, _ := m.Retrieve(batch.ID)
	if end.RequestCounts.Canceled != 1 {
		t.Errorf("counts = %+v, want 1 canceled", end.RequestCounts)
	}
	r := itemRecords(buf.String())["0"]
	if r.Val("result_type") != "canceled" || r.Val("error_class") != "batch_canceled" {
		t.Errorf("record: %v", r.Pairs)
	}
}

// TestShutdownCancelsItemsAndDrainWaits covers shutdown: a cancelled server
// base context stops items with error_class=shutdown, shutdown wins over a batch
// cancel that came first, and Drain returns only once every item wrote its record.
func TestShutdownCancelsItemsAndDrainWaits(t *testing.T) {
	var buf lockedBuf
	base, shutdown := context.WithCancelCause(context.Background())
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	m := NewManager(Config{BaseContext: base, Logger: logged(&buf), Process: func(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
		entered <- struct{}{}
		<-release
		return nil, ctx.Err()
	}})
	cctx, _, cancel := createCtx()
	defer cancel()
	batch, err := m.Create(cctx, createReq([2]string{"a", `{}`}, [2]string{"b", `{}`}))
	if err != nil {
		t.Fatal(err)
	}
	<-entered
	<-entered
	_, _ = m.Cancel(batch.ID)
	shutdown(observability.ErrShutdown)

	short, done := context.WithTimeout(context.Background(), 20*time.Millisecond)
	if err := m.Drain(short); err == nil {
		t.Error("Drain returned while items were still running")
	}
	done()
	close(release)
	long, done2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer done2()
	if err := m.Drain(long); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	items := itemRecords(buf.String())
	if len(items) != 2 {
		t.Fatalf("got %d records after Drain, want 2", len(items))
	}
	for idx, r := range items {
		if r.Val("result_type") != "canceled" || r.Val("error_class") != "shutdown" {
			t.Errorf("item %s: %v, want canceled/shutdown", idx, r.Pairs)
		}
	}
}

// TestNoLoggerIsSilent: a Manager built without a logger still runs every item.
func TestNoLoggerIsSilent(t *testing.T) {
	m := NewManager(Config{Process: (&mockPipeline{}).process})
	batch, err := m.Create(context.Background(), createReq([2]string{"a", `{}`}))
	if err != nil {
		t.Fatal(err)
	}
	waitEnded(t, m, batch.ID)
	if end, _ := m.Retrieve(batch.ID); end.RequestCounts.Succeeded != 1 {
		t.Errorf("counts = %+v", end.RequestCounts)
	}
}
