package envelope

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
)

// StopReason is an Anthropic `stop_reason` value. Claude Code's agentic loop
// branches directly on it, so the shared response constructor emits exactly
// one of the documented values and defaults an empty/unknown reason to end_turn
// rather than inventing a value.
type StopReason string

// The documented stop_reason values.
const (
	StopEndTurn                    StopReason = "end_turn"
	StopMaxTokens                  StopReason = "max_tokens"
	StopStopSequence               StopReason = "stop_sequence"
	StopToolUse                    StopReason = "tool_use"
	StopPauseTurn                  StopReason = "pause_turn"
	StopRefusal                    StopReason = "refusal"
	StopModelContextWindowExceeded StopReason = "model_context_window_exceeded"
)

// valid reports whether s is one of the documented stop_reason values.
func (s StopReason) valid() bool {
	switch s {
	case StopEndTurn, StopMaxTokens, StopStopSequence, StopToolUse,
		StopPauseTurn, StopRefusal, StopModelContextWindowExceeded:
		return true
	default:
		return false
	}
}

// Usage is the response usage object. These counts are a gateway-side
// estimate, not authoritative upstream numbers: the constructor never fabricates
// values — it reports exactly what the caller measured/estimated, and an unknown
// count is reported honestly as zero rather than a made-up figure.
//
// The cache accounting fields are always present as an explicit zero — never
// omitted — because no upstream this gateway serves exposes a caching mechanism
// (neither Ollama nor ChatGPT exposes one). A present-and-
// zero value is the honest signal that no cache was created or read; nothing in
// this gateway ever produces a non-zero value, so every construction site leaves
// them at Go's zero value. The tags carry no omitempty so the zero is emitted on
// the wire, matching Anthropic's schema.
type Usage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
}

// Response is the non-streaming Messages response body. Every non-streaming
// success path funnels through NewResponse so the shape is uniform. StopSequence
// is a pointer so it renders as JSON null when no stop sequence matched (the field
// is always present, per the schema) and as the matched string when one did.
type Response struct {
	ID           string  `json:"id"`
	Type         string  `json:"type"` // always "message"
	Role         string  `json:"role"` // always "assistant"
	Model        string  `json:"model"`
	Content      []any   `json:"content"`
	StopReason   string  `json:"stop_reason"`
	StopSequence *string `json:"stop_sequence"`
	Usage        Usage   `json:"usage"`
}

// idBytes is the number of random bytes behind a synthesized message id. 16 bytes
// (128 bits) makes collisions negligible.
const idBytes = 16

// NewID synthesizes an honest, unique message id with the `msg_` prefix Claude
// Code expects to parse. The id is genuinely gateway-generated from crypto/rand:
// it is NOT a fabricated claim that Anthropic issued it — it only matches the
// wire shape so the client parses it, while remaining honestly gateway-authored.
func NewID() string {
	b := make([]byte, idBytes)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand failure is effectively impossible; a zeroed id is still a
		// valid, parseable shape and never a fabricated authority claim.
		return "msg_" + hex.EncodeToString(make([]byte, idBytes))
	}
	return "msg_" + hex.EncodeToString(b)
}

// NewResponse builds a spec-valid non-streaming Messages response. It sets the
// invariant fields (type: "message", role: "assistant"), synthesizes an honest
// id, echoes the model, and normalizes stopReason to a documented value
// (defaulting empty/unknown to end_turn). content is emitted as an empty array,
// never null, when the caller passes none. Pass a matched stop sequence via
// WithStopSequence on the returned value if one applies.
func NewResponse(model string, content []any, stopReason StopReason, usage Usage) Response {
	if content == nil {
		content = []any{}
	}
	if !stopReason.valid() {
		stopReason = StopEndTurn
	}
	return Response{
		ID:         NewID(),
		Type:       "message",
		Role:       "assistant",
		Model:      model,
		Content:    content,
		StopReason: string(stopReason),
		Usage:      usage,
	}
}

// WithStopSequence records the stop sequence that terminated generation and sets
// stop_reason to stop_sequence. It returns the mutated response for chaining.
func (r Response) WithStopSequence(seq string) Response {
	s := seq
	r.StopSequence = &s
	r.StopReason = string(StopStopSequence)
	return r
}

// WriteResponse is the shared HTTP success funnel: it writes resp as a 200 JSON
// body so every non-streaming success shares one construction path, mirroring
// WriteError on the failure side.
func WriteResponse(w http.ResponseWriter, resp Response) {
	body, err := json.Marshal(resp)
	if err != nil {
		WriteError(w, ErrorAPI, "response serialization failed")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}
