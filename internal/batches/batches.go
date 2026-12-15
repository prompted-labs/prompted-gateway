package batches

import (
	"context"
	"encoding/json"

	"github.com/prompted-labs/prompted-gateway/internal/envelope"
)

// ProcessFunc runs ONE batch item's Anthropic Messages request through the real
// single-request pipeline and returns the Anthropic Messages response body. This
// is the genuine fan-out seam: batches NEVER reimplements translation or
// upstream calls — composition injects the real `/v1/messages` pipeline here,
// so every batch item is a real single request under the hood, not a fabricated
// batch. `params` is the item's Anthropic Messages request object (the `params`
// field of a batch request); the returned bytes are the Anthropic Messages
// response object for a succeeded item.
//
// A non-nil error marks the item errored. An *envelope.APIError surfaces its real
// taxonomy type and verbatim message; any other error is normalized to
// api_error, matching the shared HTTP envelope's classification.
type ProcessFunc func(ctx context.Context, params json.RawMessage) (json.RawMessage, error)

// ProcessingStatus is the message_batch `processing_status` value. The three
// documented states are modeled; batches transition in_progress → (canceling) →
// ended and never fabricate a status the underlying work has not reached.
type ProcessingStatus string

const (
	// StatusInProgress means at least one request is still being processed.
	StatusInProgress ProcessingStatus = "in_progress"
	// StatusCanceling means cancellation was requested and is being applied to
	// requests that have not yet started; in-flight requests are stopped through
	// their context.
	StatusCanceling ProcessingStatus = "canceling"
	// StatusEnded means processing has finished (every request reached a terminal
	// result) and results are available.
	StatusEnded ProcessingStatus = "ended"
)

// ResultType is the per-item `result.type`. succeeded/errored are the two outcomes
// the fan-out actually produces; canceled is produced for requests that never
// started because the batch was canceled first. expired is modeled for wire
// completeness but never emitted (see the honest limitation in doc.go: this
// in-memory fan-out does not run a retention reaper).
type ResultType string

const (
	// ResultSucceeded — the single-request pipeline returned a Messages response.
	ResultSucceeded ResultType = "succeeded"
	// ResultErrored — the single-request pipeline returned a classified error.
	ResultErrored ResultType = "errored"
	// ResultCanceled — the request was canceled before it started processing.
	ResultCanceled ResultType = "canceled"
	// ResultExpired — modeled for wire parity; not emitted by this fan-out.
	ResultExpired ResultType = "expired"
)

// RequestCounts is the message_batch `request_counts` object. Every count reflects
// the real state of the fan-out; the five buckets always sum to the number of
// requests submitted.
type RequestCounts struct {
	Processing int `json:"processing"`
	Succeeded  int `json:"succeeded"`
	Errored    int `json:"errored"`
	Canceled   int `json:"canceled"`
	Expired    int `json:"expired"`
}

// Batch is the Anthropic message_batch object returned by create, retrieve, and
// list. Nullable timestamp/url fields are pointers so they render as JSON null
// (always present per the schema) until they have a real value — never omitted,
// never fabricated. ResultsURL is populated only once ProcessingStatus is ended.
type Batch struct {
	ID                string           `json:"id"`
	Type              string           `json:"type"` // always "message_batch"
	ProcessingStatus  ProcessingStatus `json:"processing_status"`
	RequestCounts     RequestCounts    `json:"request_counts"`
	CreatedAt         string           `json:"created_at"`
	EndedAt           *string          `json:"ended_at"`
	ExpiresAt         string           `json:"expires_at"`
	ArchivedAt        *string          `json:"archived_at"`
	CancelInitiatedAt *string          `json:"cancel_initiated_at"`
	ResultsURL        *string          `json:"results_url"`
}

// ResultLine is one line of the JSONL results stream (retrieve results). It keys
// the outcome to the caller-supplied custom_id so the caller can correlate results
// to inputs regardless of processing order.
type ResultLine struct {
	CustomID string       `json:"custom_id"`
	Result   ResultDetail `json:"result"`
}

// ResultDetail carries exactly one of Message (on success) or Error (on failure),
// discriminated by Type. Both are pointers/raw so the unused one is omitted.
type ResultDetail struct {
	Type    ResultType            `json:"type"`
	Message json.RawMessage       `json:"message,omitempty"`
	Error   *envelope.ErrorObject `json:"error,omitempty"`
}

// createRequest is the create-batch request body: a list of requests, each with a
// caller-chosen custom_id and the Messages request params to run.
type createRequest struct {
	Requests []requestItem `json:"requests"`
}

// requestItem is one submitted batch request.
type requestItem struct {
	CustomID string          `json:"custom_id"`
	Params   json.RawMessage `json:"params"`
}

// listResponse is the list-batches response shape.
type listResponse struct {
	Data    []Batch `json:"data"`
	HasMore bool    `json:"has_more"`
	FirstID *string `json:"first_id"`
	LastID  *string `json:"last_id"`
}
