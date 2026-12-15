package batches

import (
	"encoding/json"
	"io"
	"net/http"

	"github.com/prompted-labs/prompted-gateway/internal/envelope"
	"github.com/prompted-labs/prompted-gateway/internal/observability"
)

// contentTypeJSON is the content type for the batch object / list responses.
const contentTypeJSON = "application/json"

// contentTypeJSONL is the content type Anthropic uses for the results stream: one
// JSON object per line (JSONL). Emitting the documented type keeps a real Anthropic
// SDK's results parser working unchanged.
const contentTypeJSONL = "application/x-jsonl"

// Handler builds the Message Batches HTTP surface as a self-contained http.Handler
// (an *http.ServeMux registering the five batch routes on their full
// `/v1/messages/batches...` patterns). It is exposed for the composition root to
// mount — internal/server owns route registration and middleware, so it wires this
// behind the same auth/common middleware as the other Anthropic routes, e.g.:
//
//	bh := mgr.Handler()
//	mux.Handle("/v1/messages/batches", s.withCommon(s.withAuth(bh)))
//	mux.Handle("/v1/messages/batches/", s.withCommon(s.withAuth(bh)))
//
// The sub-mux matches on the full request path, so forwarding the exact path and
// the trailing-slash subtree is all the wiring the composition needs. This is the
// route-wiring seam: this package does not register routes itself, so mounting
// is left to the composition root.
func (m *Manager) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/messages/batches", m.handleCreate)
	mux.HandleFunc("GET /v1/messages/batches", m.handleList)
	mux.HandleFunc("GET /v1/messages/batches/{id}", m.handleRetrieve)
	mux.HandleFunc("GET /v1/messages/batches/{id}/results", m.handleResults)
	mux.HandleFunc("POST /v1/messages/batches/{id}/cancel", m.handleCancel)
	return mux
}

// handleCreate reads a create-batch body, launches the fan-out, and returns the
// initial batch object. A malformed body is normalized to a spec-valid
// invalid_request_error (the same envelope as every other route), never a framework shape.
func (m *Manager) handleCreate(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		envelope.WriteValidationError(w, "failed to read request body: "+err.Error())
		return
	}
	var cr createRequest
	if err := json.Unmarshal(body, &cr); err != nil {
		envelope.WriteValidationError(w, "request body is not a valid batch create request: "+err.Error())
		return
	}
	batch, err := m.Create(r.Context(), cr)
	if err != nil {
		envelope.WriteErrorErr(w, err)
		return
	}
	observability.AccumulatorFrom(r.Context()).SetBatchID(batch.ID)
	writeJSON(w, http.StatusOK, batch)
}

// handleRetrieve returns the current batch object for the path id.
func (m *Manager) handleRetrieve(w http.ResponseWriter, r *http.Request) {
	observability.AccumulatorFrom(r.Context()).SetBatchID(r.PathValue("id"))
	batch, err := m.Retrieve(r.PathValue("id"))
	if err != nil {
		envelope.WriteErrorErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, batch)
}

// handleList returns every batch object.
func (m *Manager) handleList(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, m.List())
}

// handleResults streams the per-item results as JSONL. It errors (through the shared
// envelope) if the batch has not ended yet, mirroring Anthropic's results gating.
func (m *Manager) handleResults(w http.ResponseWriter, r *http.Request) {
	observability.AccumulatorFrom(r.Context()).SetBatchID(r.PathValue("id"))
	lines, err := m.Results(r.PathValue("id"))
	if err != nil {
		envelope.WriteErrorErr(w, err)
		return
	}
	w.Header().Set("Content-Type", contentTypeJSONL)
	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w) // Encode writes a trailing newline → valid JSONL framing
	for _, line := range lines {
		if err := enc.Encode(line); err != nil {
			// Headers are already sent; the connection is torn down by the server.
			return
		}
	}
}

// handleCancel initiates best-effort cancellation and returns the batch object.
func (m *Manager) handleCancel(w http.ResponseWriter, r *http.Request) {
	observability.AccumulatorFrom(r.Context()).SetBatchID(r.PathValue("id"))
	batch, err := m.Cancel(r.PathValue("id"))
	if err != nil {
		envelope.WriteErrorErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, batch)
}

// writeJSON writes v as a JSON body at status. On the (practically impossible)
// marshal failure it funnels through the shared error envelope so the client never
// receives a non-envelope body.
func writeJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		envelope.WriteError(w, envelope.ErrorAPI, "batch response serialization failed")
		return
	}
	w.Header().Set("Content-Type", contentTypeJSON)
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
