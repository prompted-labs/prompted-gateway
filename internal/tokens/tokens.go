package tokens

import (
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// Estimator produces a model-aware token-count estimate for a count_tokens
// request. The estimate is documented as approximate, not authoritative.
type Estimator interface {
	Estimate(model string, body json.RawMessage) (int, error)
}

// Honesty note: no upstream this gateway serves returns an authoritative
// token count for this endpoint, so count_tokens is a
// genuine GATEWAY-SIDE ESTIMATE, never a claimed upstream number. Callers
// disclose this honestly (the count_tokens handler sets an
// `x-prompted-gateway-token-count: estimate` response header and the /v1/models
// capabilities document the limitation). Claude Code tolerates this: its own
// auto-compaction logic only needs the count to fire at a realistic point, and a
// missing/approximate endpoint is a doc-confirmed NO-EFFECT-to-DEGRADE case.

// charsPerToken is the baseline heuristic: English text averages ~4 characters
// per token for the Claude tokenizer family. This is deliberately coarse — an
// estimate, not the real BPE tokenization.
const charsPerToken = 4.0

// perMessageOverhead approximates the per-message role/delimiter framing tokens
// the real tokenizer adds around each message.
const perMessageOverhead = 4

// newTokenizerMultiplier reflects the ~30% larger counts the newest Claude
// tokenizer generation produces for the same text. It is applied only for
// models on that newer generation; the honest default is 1.0 (no fabricated
// precision for models whose exact tokenizer we have not measured).
const newTokenizerMultiplier = 1.30

// estimator is the default Estimator.
type estimator struct{}

// NewEstimator returns the default model-aware token estimator.
func NewEstimator() Estimator { return estimator{} }

// requestShape is the subset of the Messages request body the estimate reads.
// content is json.RawMessage so it accepts both the string and block-array forms
// without a bespoke union type.
type requestShape struct {
	System   json.RawMessage `json:"system"`
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
	Tools []json.RawMessage `json:"tools"`
}

// Estimate returns an approximate input-token count for body, counted against the
// target model's tokenizer generation. It never fabricates an authoritative
// number: the value is a deterministic character-based estimate. An empty or
// unparseable body yields 0 tokens with no error (count_tokens is a best-effort,
// free endpoint; a malformed body is surfaced by the caller's JSON validation
// before this is reached).
func (estimator) Estimate(model string, body json.RawMessage) (int, error) {
	var req requestShape
	if len(body) > 0 {
		// A parse failure here is not fatal for an estimate; fall through with
		// whatever fields decoded. The handler validates JSON separately.
		_ = json.Unmarshal(body, &req)
	}

	var chars int
	chars += countText(req.System)
	msgCount := 0
	for _, m := range req.Messages {
		chars += countText(m.Content)
		msgCount++
	}
	for _, t := range req.Tools {
		chars += countText(t)
	}

	base := float64(chars) / charsPerToken
	tokens := int(base) + msgCount*perMessageOverhead
	tokens = int(float64(tokens) * modelMultiplier(model))
	if tokens < 0 {
		tokens = 0
	}
	return tokens, nil
}

// modelMultiplier picks the tokenizer-generation adjustment for model. The newest
// Claude tokenizer generation (Sonnet 5 / Opus 4.7+ class) produces ~30% more
// tokens; everything else uses the honest 1.0 default.
func modelMultiplier(model string) float64 {
	lower := strings.ToLower(model)
	// Sonnet 5 / Opus 4.7+ generation identifiers, if a client requests them.
	if strings.Contains(lower, "sonnet-5") ||
		strings.Contains(lower, "opus-4-7") ||
		strings.Contains(lower, "opus-4.7") {
		return newTokenizerMultiplier
	}
	return 1.0
}

// countText returns the character length of the text carried by raw, which may be
// a JSON string, an array of content blocks (summing each block's "text"), or an
// object. Non-text structure contributes only its serialized length as a coarse
// proxy so tool schemas and structured content are not counted as zero.
func countText(raw json.RawMessage) int {
	raw = json.RawMessage(strings.TrimSpace(string(raw)))
	if len(raw) == 0 || string(raw) == "null" {
		return 0
	}

	// String form.
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return utf8.RuneCountInString(s)
	}

	// Array of blocks form: sum each block's text field, falling back to the
	// block's serialized length when it carries no text field.
	var blocks []json.RawMessage
	if err := json.Unmarshal(raw, &blocks); err == nil {
		total := 0
		for _, b := range blocks {
			var blk struct {
				Text string `json:"text"`
			}
			if err := json.Unmarshal(b, &blk); err == nil && blk.Text != "" {
				total += utf8.RuneCountInString(blk.Text)
				continue
			}
			total += utf8.RuneCount(b)
		}
		return total
	}

	// Any other JSON structure: count its serialized length as a proxy.
	return utf8.RuneCount(raw)
}
