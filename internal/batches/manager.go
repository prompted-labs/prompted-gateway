package batches

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/envelope"
	"github.com/prompted-labs/prompted-gateway/internal/observability"
)

// defaultConcurrency bounds how many batch items run through the single-request
// pipeline at once. It is a backpressure control on the shared upstream, not a
// correctness knob: any positive value produces identical results, only slower or
// faster.
const defaultConcurrency = 4

// defaultMaxRequests caps requests per batch (a coarse stand-in for Anthropic's
// 100k-request / 256MB batch limit). Exceeding it is a request_too_large (413).
const defaultMaxRequests = 100_000

// batchTTL is the advisory lifetime stamped into expires_at. It mirrors Anthropic's
// "a batch must complete within 24h" contract as honest metadata. NOTE (honest
// limitation): this fan-out does not run a reaper — nothing is force-expired when
// the clock passes expires_at (see doc.go).
const batchTTL = 24 * time.Hour

// Config constructs a Manager. Process is the only required field: it is the real
// single-request pipeline seam (nil is a programming error the constructor guards
// against by refusing to process). The remaining fields default to safe values.
type Config struct {
	// Process is the injected single-request pipeline (see ProcessFunc). Required.
	Process ProcessFunc
	// Concurrency bounds in-flight items per batch. <=0 => defaultConcurrency.
	Concurrency int
	// MaxRequests caps requests per batch. <=0 => defaultMaxRequests.
	MaxRequests int
	// BaseContext is the server base context, cancelled at shutdown. Every batch's
	// context derives from it, never from the creating request's context, which
	// ends with the create response. nil => context.Background().
	BaseContext context.Context
	// Logger receives one `batch_item` record per item. nil => no item records.
	Logger *slog.Logger
	// Capture, when non-nil, runs once per batch at Create with the creating
	// request's context. What it returns is kept, opaque, on the batch; nothing in
	// this package reads it (the creating request's route access
	// decision travels with the batch, and no credential or identity does).
	Capture func(creating context.Context) any
	// Restore, when non-nil, returns the item's context carrying what Capture
	// returned for its batch. Both are set together or not at all.
	Restore func(item context.Context, captured any) context.Context

	// Test seams (nil => production defaults): a deterministic clock and id source.
	now   func() time.Time
	newID func() string
}

// Manager owns the in-memory set of batches and drives the fan-out. It is safe for
// concurrent use by multiple HTTP handlers.
type Manager struct {
	process     ProcessFunc
	concurrency int
	maxRequests int
	now         func() time.Time
	newID       func() string
	base        context.Context
	logger      *slog.Logger
	capture     func(context.Context) any
	restore     func(context.Context, any) context.Context

	mu      sync.Mutex
	batches map[string]*record
}

// record is a Manager's internal per-batch state. The public Batch snapshot and the
// per-item outcomes mutate together under mu so a retrieve/results read never sees a
// count that disagrees with the item outcomes.
type record struct {
	mu    sync.Mutex
	batch Batch
	items []*item
	done  chan struct{} // closed exactly once when the batch reaches ended
	// canceling is set by Cancel. The batch context is cancelled with it, which
	// skips not-yet-started items and stops in-flight ones.
	canceling bool

	// ctx is the per-batch cancellable context: a child of the server base
	// context, cancelled by Cancel with observability.ErrBatchCanceled as the cause.
	ctx    context.Context
	cancel context.CancelCauseFunc
	// requestID is the creating request's id, copied into every item context so the
	// redacting handler stamps it on every item log line.
	requestID string
	// captured is what Config.Capture returned at Create, handed back to every
	// item context through Config.Restore.
	captured any
}

// item is one submitted request plus its eventual outcome.
type item struct {
	customID string
	params   json.RawMessage

	done       bool
	resultType ResultType
	message    json.RawMessage
	errObj     *envelope.ErrorObject
}

// NewManager builds a Manager from cfg, filling defaults.
func NewManager(cfg Config) *Manager {
	concurrency := cfg.Concurrency
	if concurrency <= 0 {
		concurrency = defaultConcurrency
	}
	maxReq := cfg.MaxRequests
	if maxReq <= 0 {
		maxReq = defaultMaxRequests
	}
	now := cfg.now
	if now == nil {
		now = time.Now
	}
	newID := cfg.newID
	if newID == nil {
		newID = newBatchID
	}
	base := cfg.BaseContext
	if base == nil {
		base = context.Background()
	}
	return &Manager{
		process:     cfg.Process,
		concurrency: concurrency,
		maxRequests: maxReq,
		now:         now,
		newID:       newID,
		base:        base,
		logger:      cfg.Logger,
		capture:     cfg.Capture,
		restore:     cfg.Restore,
		batches:     make(map[string]*record),
	}
}

// Create validates a decoded create request, registers the batch as in_progress,
// launches the fan-out in the background, and returns the initial batch snapshot.
// Validation failures are classified *envelope.APIError values the caller renders
// through the shared envelope. Create never blocks on processing — status is
// observed via Retrieve, mirroring Anthropic's async, poll-based contract.
//
// ctx is the creating request's context. Only its correlation id is read;
// the batch never derives its own context from it.
func (m *Manager) Create(ctx context.Context, cr createRequest) (Batch, error) {
	if len(cr.Requests) == 0 {
		return Batch{}, envelope.NewAPIError(envelope.ErrorInvalidRequest,
			"a batch must contain at least one request")
	}
	if len(cr.Requests) > m.maxRequests {
		return Batch{}, envelope.NewAPIError(envelope.ErrorRequestTooLarge,
			"batch exceeds the maximum number of requests")
	}

	seen := make(map[string]struct{}, len(cr.Requests))
	items := make([]*item, 0, len(cr.Requests))
	for _, ri := range cr.Requests {
		if ri.CustomID == "" {
			return Batch{}, envelope.NewAPIError(envelope.ErrorInvalidRequest,
				"each batch request requires a non-empty custom_id")
		}
		if _, dup := seen[ri.CustomID]; dup {
			return Batch{}, envelope.NewAPIError(envelope.ErrorInvalidRequest,
				"custom_id values must be unique within a batch: "+ri.CustomID)
		}
		seen[ri.CustomID] = struct{}{}
		if len(ri.Params) == 0 || !json.Valid(ri.Params) {
			return Batch{}, envelope.NewAPIError(envelope.ErrorInvalidRequest,
				"batch request params must be a valid Messages request object: "+ri.CustomID)
		}
		items = append(items, &item{customID: ri.CustomID, params: ri.Params})
	}

	created := m.now().UTC()
	id := m.newID()
	rec := &record{
		items: items,
		done:  make(chan struct{}),
		batch: Batch{
			ID:               id,
			Type:             "message_batch",
			ProcessingStatus: StatusInProgress,
			RequestCounts:    RequestCounts{Processing: len(items)},
			CreatedAt:        created.Format(time.RFC3339),
			ExpiresAt:        created.Add(batchTTL).Format(time.RFC3339),
		},
	}

	rec.ctx, rec.cancel = context.WithCancelCause(m.base)
	rec.requestID = observability.CorrelationID(ctx)
	if m.capture != nil {
		rec.captured = m.capture(ctx)
	}

	m.mu.Lock()
	m.batches[id] = rec
	m.mu.Unlock()

	go m.run(rec)

	return m.snapshot(rec), nil
}

// Retrieve returns the current batch snapshot, or a not_found_error if the id is
// unknown.
func (m *Manager) Retrieve(id string) (Batch, error) {
	rec, err := m.lookup(id)
	if err != nil {
		return Batch{}, err
	}
	return m.snapshot(rec), nil
}

// List returns every batch snapshot (most-recently-created first is not guaranteed;
// this subset returns insertion-order-independent snapshots). has_more is always
// false — this in-memory store returns the full set in one page (an honest subset
// of Anthropic's cursor pagination).
func (m *Manager) List() listResponse {
	m.mu.Lock()
	recs := make([]*record, 0, len(m.batches))
	for _, rec := range m.batches {
		recs = append(recs, rec)
	}
	m.mu.Unlock()

	data := make([]Batch, 0, len(recs))
	for _, rec := range recs {
		data = append(data, m.snapshot(rec))
	}
	resp := listResponse{Data: data, HasMore: false}
	if len(data) > 0 {
		first := data[0].ID
		last := data[len(data)-1].ID
		resp.FirstID = &first
		resp.LastID = &last
	}
	return resp
}

// Results returns the per-item JSONL result lines in submission order. It is an
// error to request results before the batch has ended (Anthropic gates results on
// processing_status: ended; results_url is null until then).
func (m *Manager) Results(id string) ([]ResultLine, error) {
	rec, err := m.lookup(id)
	if err != nil {
		return nil, err
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.batch.ProcessingStatus != StatusEnded {
		return nil, envelope.NewAPIError(envelope.ErrorInvalidRequest,
			"batch results are not yet available; processing_status is "+string(rec.batch.ProcessingStatus))
	}
	lines := make([]ResultLine, 0, len(rec.items))
	for _, it := range rec.items {
		lines = append(lines, ResultLine{
			CustomID: it.customID,
			Result: ResultDetail{
				Type:    it.resultType,
				Message: it.message,
				Error:   it.errObj,
			},
		})
	}
	return lines, nil
}

// Cancel requests cancellation. Requests that have not yet started are resolved as
// canceled, and in-flight requests are stopped through the batch context (their
// upstream call is cancelled; an item that finishes first keeps its result).
// Returns the batch snapshot after initiating cancellation.
func (m *Manager) Cancel(id string) (Batch, error) {
	rec, err := m.lookup(id)
	if err != nil {
		return Batch{}, err
	}
	rec.mu.Lock()
	if rec.batch.ProcessingStatus == StatusInProgress {
		rec.canceling = true
		rec.cancel(observability.ErrBatchCanceled)
		rec.batch.ProcessingStatus = StatusCanceling
		ci := m.now().UTC().Format(time.RFC3339)
		rec.batch.CancelInitiatedAt = &ci
	}
	rec.mu.Unlock()
	return m.snapshot(rec), nil
}

// run drives the fan-out: a bounded worker pool processes items concurrently, each
// through the injected single-request pipeline. When every item is terminal, the
// batch transitions to ended, results_url is populated, and done is closed. Each
// item writes exactly one `batch_item` record before it becomes terminal, so a
// batch that has ended has written all of its item records.
func (m *Manager) run(rec *record) {
	defer rec.cancel(nil)
	sem := make(chan struct{}, m.concurrency)
	var wg sync.WaitGroup

	for idx, it := range rec.items {
		// Skip items whose batch was canceled, or whose server began shutting down,
		// before they started.
		if rec.ctx.Err() != nil {
			m.skipItem(rec, idx, it)
			continue
		}

		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, it *item) {
			defer wg.Done()
			defer func() { <-sem }()
			// An item that waited for a slot while its batch was cancelled, or the
			// server began shutting down, never starts.
			if rec.ctx.Err() != nil {
				m.skipItem(rec, idx, it)
				return
			}
			m.runItem(rec, idx, it)
		}(idx, it)
	}

	wg.Wait()

	rec.mu.Lock()
	rec.batch.ProcessingStatus = StatusEnded
	ended := m.now().UTC().Format(time.RFC3339)
	rec.batch.EndedAt = &ended
	url := "/v1/messages/batches/" + rec.batch.ID + "/results"
	rec.batch.ResultsURL = &url
	rec.mu.Unlock()

	close(rec.done)
}

// itemContext builds one item's context: it derives from the batch
// context, carries only the creating request's id, the batch id and the item index,
// and a PRIVATE accumulator. The creating request's accumulator is never copied, so
// no item can write to the create call's record.
func (m *Manager) itemContext(rec *record, idx int) (context.Context, *observability.Accumulator) {
	acc := observability.NewAccumulator(time.Now())
	ctx := observability.WithServerBase(rec.ctx, m.base)
	ctx = observability.WithCorrelationID(ctx, rec.requestID)
	ctx = observability.WithBatch(ctx, rec.batch.ID, idx)
	ctx = observability.WithAccumulator(ctx, acc)
	if m.restore != nil {
		ctx = m.restore(ctx, rec.captured)
	}
	return ctx, acc
}

// skipItem resolves an item that never started because its batch was canceled or
// the server began shutting down. It writes the item's record (`upstream_attempts=0`)
// and resolves the item as canceled.
func (m *Manager) skipItem(rec *record, idx int, it *item) {
	ctx, acc := m.itemContext(rec, idx)
	class, _ := observability.CancelClass(ctx)
	acc.EmitBatchItem(ctx, m.logger, observability.ItemEnd{
		BatchID:    rec.batch.ID,
		Index:      idx,
		ResultType: observability.ResultCanceled,
		Class:      class,
	})
	m.finish(rec, it, resultCanceled(nil, nil))
}

// runItem runs one item through the injected pipeline and writes its `batch_item`
// record exactly once. A panic in the pipeline is recovered and recorded as an
// internal error; it is never re-raised, because nothing above an item goroutine
// recovers and a re-raise would end the whole process.
func (m *Manager) runItem(rec *record, idx int, it *item) {
	start := time.Now()
	ctx, acc := m.itemContext(rec, idx)

	var (
		resp     json.RawMessage
		perr     error
		panicked bool
	)
	func() {
		defer func() {
			if p := recover(); p != nil {
				panicked = true
				observability.EmitPanicRecovered(ctx, m.logger, p)
			}
		}()
		if m.process != nil {
			resp, perr = m.process(ctx, it.params)
		} else {
			perr = envelope.NewAPIError(envelope.ErrorAPI,
				"batch processing pipeline is not configured")
		}
	}()

	end := observability.ItemEnd{BatchID: rec.batch.ID, Index: idx, Duration: time.Since(start)}
	var resolve func(*item)
	// An item is canceled, not errored, when a cancellation is what stopped it: the
	// pipeline named a cancel class on the item's own accumulator, or it returned a
	// context error while the item's context was cancelled. A real upstream answer
	// that arrived first keeps its own class. Shutdown is reported before a batch
	// cancel (CancelClass checks the server base context first).
	cancelClass, cancelled := observability.CancelClass(ctx)
	if c := acc.ErrorClass(); c == observability.ClassShutdown || c == observability.ClassBatchCanceled {
		cancelClass, cancelled = c, true
	} else if !errors.Is(perr, context.Canceled) {
		cancelled = false
	}
	switch {
	case panicked:
		// Reported as errored with the gateway's own error: the panic value is never
		// shown to the client or the log.
		perr = envelope.NewAPIError(envelope.ErrorAPI, "batch item failed")
		resolve = outcome(nil, perr)
		end.ResultType, end.ErrorType, end.Class = observability.ResultErrored, string(envelope.ErrorAPI), observability.ClassInternal
	case perr != nil && cancelled && (cancelClass == observability.ClassShutdown || cancelClass == observability.ClassBatchCanceled):
		// Server shutdown is checked first (CancelClass), then batch cancel.
		resolve = resultCanceled(nil, nil)
		end.ResultType, end.Class = observability.ResultCanceled, cancelClass
	case perr != nil:
		t, _ := envelope.Classify(perr)
		resolve = outcome(nil, perr)
		end.ResultType, end.ErrorType = observability.ResultErrored, string(t)
	default:
		resolve = outcome(resp, nil)
		end.ResultType = observability.ResultSucceeded
	}
	acc.EmitBatchItem(ctx, m.logger, end)
	m.finish(rec, it, resolve)
}

// outcome maps a single-request pipeline result into a per-item resolution.
func outcome(resp json.RawMessage, err error) func(*item) {
	if err != nil {
		t, msg := envelope.Classify(err)
		obj := envelope.NewError(t, msg)
		return func(it *item) {
			it.resultType = ResultErrored
			it.errObj = &obj
			it.message = nil
		}
	}
	return func(it *item) {
		it.resultType = ResultSucceeded
		it.message = resp
		it.errObj = nil
	}
}

// resultCanceled resolves an item as canceled (never started, or stopped by a batch
// cancel or a shutdown).
func resultCanceled(json.RawMessage, error) func(*item) {
	return func(it *item) {
		it.resultType = ResultCanceled
		it.message = nil
		it.errObj = nil
	}
}

// finish records an item's terminal result and advances the batch's request counts
// atomically under the record lock.
func (m *Manager) finish(rec *record, it *item, resolve func(*item)) {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if it.done {
		return
	}
	resolve(it)
	it.done = true
	rec.batch.RequestCounts.Processing--
	switch it.resultType {
	case ResultSucceeded:
		rec.batch.RequestCounts.Succeeded++
	case ResultErrored:
		rec.batch.RequestCounts.Errored++
	case ResultCanceled:
		rec.batch.RequestCounts.Canceled++
	case ResultExpired:
		rec.batch.RequestCounts.Expired++
	}
}

// snapshot returns a copy of the public Batch under the record lock so a reader
// never observes a partially-updated object.
func (m *Manager) snapshot(rec *record) Batch {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return rec.batch
}

// lookup finds a batch record or returns a not_found_error.
func (m *Manager) lookup(id string) (*record, error) {
	m.mu.Lock()
	rec, ok := m.batches[id]
	m.mu.Unlock()
	if !ok {
		return nil, envelope.NewAPIError(envelope.ErrorNotFound, "batch not found: "+id)
	}
	return rec, nil
}

// Drain waits until every batch the Manager holds has ended, or ctx is done. It is
// the shutdown drain: after the server base context is cancelled the items stop,
// and Drain returns once each has written its `batch_item` record. It returns
// ctx's error when the budget runs out first; items still running then write no
// record before the process exits (a disclosed residual).
func (m *Manager) Drain(ctx context.Context) error {
	m.mu.Lock()
	recs := make([]*record, 0, len(m.batches))
	for _, rec := range m.batches {
		recs = append(recs, rec)
	}
	m.mu.Unlock()
	for _, rec := range recs {
		select {
		case <-rec.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// waitDone blocks until the batch reaches ended or ctx is done. It is the
// deterministic synchronization seam used by in-package tests (and is a legitimate
// convenience for a caller that wants to block instead of poll); it never changes
// batch state.
func (m *Manager) waitDone(ctx context.Context, id string) error {
	rec, err := m.lookup(id)
	if err != nil {
		return err
	}
	select {
	case <-rec.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// newBatchID synthesizes an honest, unique id with the `msgbatch_` prefix Anthropic
// uses. It is genuinely gateway-generated from crypto/rand — a wire-shape match, not
// a claim that Anthropic issued it.
func newBatchID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "msgbatch_" + hex.EncodeToString(make([]byte, 16))
	}
	return "msgbatch_" + hex.EncodeToString(b)
}
