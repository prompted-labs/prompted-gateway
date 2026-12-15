// Package batches owns the Anthropic Message Batches API, implemented as
// genuine gateway-side fan-out over the real single-request pipeline — never a
// fabricated batch. The upstreams have no native batch mechanism, so each batch
// item is run as a real Anthropic Messages request through the injected ProcessFunc
// seam, which composition wires to the same `/v1/messages` pipeline (resolve the
// model name, open the routed upstream, project the response). The Manager never
// reimplements resolution or calls an upstream directly.
//
// Surface implemented (the create+retrieve+results core plus list and
// best-effort cancel):
//
//	POST /v1/messages/batches            create a batch, launch async fan-out
//	GET  /v1/messages/batches            list batches
//	GET  /v1/messages/batches/{id}       retrieve batch status + request_counts
//	GET  /v1/messages/batches/{id}/results   JSONL results keyed by custom_id
//	POST /v1/messages/batches/{id}/cancel    best-effort cancellation
//
// Processing is async and poll-based, matching Anthropic's contract: create returns
// immediately with processing_status=in_progress; a bounded worker pool processes
// items and the batch transitions to ended (results_url populated) once every item
// is terminal. Per-item outcomes are honest: succeeded (real Messages response),
// errored (the pipeline's classified error, verbatim), or canceled (never started,
// or stopped by a batch cancel or a server shutdown).
//
// Logging: each item runs under its own context, derived from the
// batch context and never from the creating request, with a private accumulator.
// The item runner writes exactly one `batch_item` record per item. A panic in the
// pipeline is recovered and recorded, never re-raised: nothing above an item
// goroutine recovers.
//
// Honest limitations (documented, not faked):
//
//   - In-memory store only. Batches, status, and results live in process memory;
//     a restart loses them. There is no durable async queue.
//   - No retention reaper. expires_at is stamped (created + 24h) as advisory
//     metadata mirroring Anthropic's completion window, but nothing force-expires a
//     batch or purges results when the clock passes it; the "expired" result type is
//     modeled for wire parity but never emitted.
//   - Cancel stops what it can. Items not yet started resolve as canceled, and an
//     item in flight is stopped through its context (the batch context, derived
//     from the server base context and cancelled by Cancel). An item that finishes
//     before it sees the cancellation keeps its result.
//   - List is single-page. It returns the full set with has_more=false rather than
//     Anthropic's after_id/before_id cursor pagination.
//
// Route wiring is a seam: internal/server/ owns route registration and
// middleware, so Manager.Handler() exposes the batch routes as a self-contained
// http.Handler for the composition root to mount behind the same auth/common
// middleware as the other Anthropic routes.
package batches
