package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"

	"github.com/prompted-labs/prompted-gateway/internal/auth"
	"github.com/prompted-labs/prompted-gateway/internal/batches"
	"github.com/prompted-labs/prompted-gateway/internal/envelope"
)

// processBatchItem is the genuine single-request fan-out seam injected into
// the batches Manager. It runs ONE batch item's Anthropic Messages params through
// the EXACT same pipeline /v1/messages uses — s.handleMessages — by driving it
// with an in-memory request/response pair, then returns the assembled Messages
// response body on success or a classified *envelope.APIError on any non-2xx.
//
// This is genuine reuse, not a reimplementation: parsing, Resolve (so an item's
// model name is resolved exactly like a request's), route authorization, the
// upstream Open call and the non-streamed assembly all execute unchanged through
// handleMessages.
// Only the HTTP plumbing (the request object and the response capture) is synthetic
// — the batch item is a real single request under the hood, exactly as ProcessFunc
// promises.
//
// Streaming is not honored for batch items: Anthropic forbids stream:true in batch
// params, and capturing an SSE byte stream as a batch "message" result would be
// dishonest. The adapter rejects such an item with a spec-valid
// invalid_request_error rather than fabricate a message body from SSE bytes.
func (s *Server) processBatchItem(ctx context.Context, params json.RawMessage) (json.RawMessage, error) {
	if requestsStreaming(params) {
		return nil, envelope.NewAPIError(envelope.ErrorInvalidRequest,
			"stream is not supported for Message Batches requests")
	}

	// Synthetic request carrying the item's Messages params as the body. No auth or
	// version headers are needed: the batch route is already auth-gated at the mux,
	// and an absent anthropic-version is tolerated by validateAnthropicVersion. The
	// caller's ctx (and thus its correlation id / cancellation) is threaded through.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/v1/messages", bytes.NewReader(params))
	if err != nil {
		return nil, envelope.NewAPIError(envelope.ErrorAPI, "batch item request construction failed")
	}
	req.Header.Set("Content-Type", "application/json")

	rec := &captureRecorder{header: make(http.Header)}
	s.handleMessages(rec, req)

	// handleMessages writes 200 on success (WriteResponse) and a taxonomy status on
	// failure (WriteError). The batches Manager keys item outcome on the returned
	// (bytes, error) pair — not the HTTP status — so a non-2xx body is reconstructed
	// into an *envelope.APIError whose Classify() preserves the taxonomy type and the
	// verbatim message, while a 2xx body is returned as the item's message.
	if rec.status == 0 || rec.status == http.StatusOK {
		return json.RawMessage(rec.body.Bytes()), nil
	}
	return nil, errorFromEnvelopeBody(rec.body.Bytes())
}

// requestsStreaming reports whether a Messages params object requests streaming.
// A malformed body is left for the pipeline itself to reject (as a spec-valid 400)
// rather than pre-judged here, keeping this guard scoped to the one batch-specific
// invariant it owns.
func requestsStreaming(params json.RawMessage) bool {
	var shape struct {
		Stream bool `json:"stream"`
	}
	_ = json.Unmarshal(params, &shape)
	return shape.Stream
}

// errorFromEnvelopeBody reconstructs an *envelope.APIError from a captured Anthropic
// error body ({"type":"error","error":{"type":..,"message":..}}). It preserves the
// wire taxonomy type and the verbatim message so the batches Manager records the
// item's error with the same type/message the HTTP path would have returned. A body
// that is not a parseable error envelope degrades to a generic api_error carrying
// the raw body text — never a silent drop.
func errorFromEnvelopeBody(body []byte) error {
	var shape struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &shape); err != nil || shape.Error.Type == "" {
		return envelope.NewAPIError(envelope.ErrorAPI, string(body))
	}
	return envelope.NewAPIError(envelope.ErrorType(shape.Error.Type), shape.Error.Message)
}

// captureRecorder is a minimal in-memory http.ResponseWriter used to run the
// single-request pipeline for a batch item and capture its status + body without a
// live socket. It buffers rather than proxies (unlike observability.ResponseRecorder,
// which wraps a real writer for timing), because a batch item has no client
// connection — its response IS the captured bytes.
type captureRecorder struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (c *captureRecorder) Header() http.Header { return c.header }

func (c *captureRecorder) WriteHeader(status int) {
	if c.status == 0 {
		c.status = status
	}
}

func (c *captureRecorder) Write(p []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	return c.body.Write(p)
}

// newBatchManager constructs the in-memory Message Batches Manager, injecting the
// server's own single-request pipeline as the fan-out ProcessFunc. It is called once
// from New after the Server is otherwise built, so the closure captures the fully
// wired dependency graph (route table, upstreams, estimator).
func (s *Server) newBatchManager() *batches.Manager {
	return batches.NewManager(batches.Config{
		Process:     s.processBatchItem,
		BaseContext: s.cfg.BaseContext,
		Logger:      s.logger,
		Capture:     captureRouteAccess,
		Restore:     restoreRouteAccess,
	})
}

// captureRouteAccess keeps the creating request's route access decision with its
// batch. The decision was made by
// withBatchCreateBody from the request's own connection facts; what is kept is
// the enum outcome and nothing from the request, so no credential or identity
// travels with the batch. A context with no decision (a batch made outside the
// create route) is kept as a refusal, so an item can never be more privileged
// than the request that made it.
func captureRouteAccess(creating context.Context) any {
	if a, ok := auth.RouteAccessFromContext(creating); ok {
		return a
	}
	return auth.RouteAccess{Reason: auth.ForbidPeerNotLoopback}
}

// restoreRouteAccess puts the stored decision on an item's context, where the
// route authorization stage reads it instead of the item's synthetic request.
func restoreRouteAccess(item context.Context, captured any) context.Context {
	a, ok := captured.(auth.RouteAccess)
	if !ok {
		a = auth.RouteAccess{Reason: auth.ForbidPeerNotLoopback}
	}
	return auth.WithRouteAccess(item, a)
}

// DrainBatches waits for in-flight batch items to finish, or for ctx to end. The
// command calls it during shutdown, after cancelling the server base context.
func (s *Server) DrainBatches(ctx context.Context) error {
	return s.batchMgr.Drain(ctx)
}
