package translate

import (
	"encoding/json"
	"strings"

	"github.com/prompted-labs/prompted-gateway/internal/envelope"
	"github.com/prompted-labs/prompted-gateway/internal/stream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// AssembleOptions carries what the non-streaming assembler needs. Enforce says
// which limits the GATEWAY enforces because the upstream does not (from
// upstream.CapabilitySet.Enforce): Ollama honours max_tokens itself and the
// gateway keeps stop_sequences enforcement; ChatGPT enforces neither upstream.
type AssembleOptions struct {
	StopSequences []string
	MaxTokens     int
	Enforce       upstream.Enforcement
}

// Assembled is the Anthropic-shaped outcome of a whole non-streamed turn.
type Assembled struct {
	// Content is the content-block array (text, thinking, redacted thinking and
	// tool_use blocks), in arrival order.
	Content []any
	// StopReason is the resolved Anthropic stop_reason.
	StopReason envelope.StopReason
	// StopSequence is the matched sequence when StopReason is stop_sequence.
	StopSequence string
	// Usage is the stream's reported usage (flags say which fields are real).
	Usage stream.Usage
	// Counts for the request record.
	ThinkingBlocks, SealedBlocks, ToolCalls int
	// TextBytes is the length of the assembled visible text, for the estimate.
	text string
}

// Assemble reads src to completion and assembles the response (every
// route has one decode path; non-streamed requests are served by assembling the
// stream). It writes nothing and runs no timers: a non-streamed request has no
// commit deadline and no pings, and every failure is returned as an error the
// caller renders as an HTTP status. The same events produce the same
// blocks as the streamed relay, with the declared stop-sequence exception.
func Assemble(src stream.Source, opts AssembleOptions) (Assembled, error) {
	col, err := stream.Collect(src)
	if err != nil {
		return Assembled{}, err
	}

	// Gateway-side truncation over the concatenated visible text.
	var all strings.Builder
	for _, b := range col.Blocks {
		if b.Kind == stream.BlockText {
			all.WriteString(b.Text)
		}
	}
	full := all.String()
	stopCut, matched := -1, ""
	if opts.Enforce.StopSequences {
		stopCut, matched = earliestStopSequence(full, opts.StopSequences)
	}
	maxCut := -1
	if opts.Enforce.MaxTokens {
		maxCut = maxTokensCut(full, opts.MaxTokens)
	}
	cut, reason := -1, envelope.StopReason("")
	switch {
	case stopCut >= 0 && (maxCut < 0 || stopCut <= maxCut):
		cut, reason = stopCut, envelope.StopStopSequence
	case maxCut >= 0:
		cut, reason = maxCut, envelope.StopMaxTokens
	}

	out := Assembled{Usage: col.Usage, StopReason: envelope.StopReason(col.StopReason)}
	pos := 0
	truncated := false
	var visible strings.Builder
	for _, b := range col.Blocks {
		if truncated {
			break
		}
		switch b.Kind {
		case stream.BlockText:
			text := b.Text
			if cut >= 0 && pos+len(text) > cut {
				text = text[:cut-pos]
				truncated = true
			}
			pos += len(b.Text)
			if text != "" {
				out.Content = append(out.Content, map[string]any{"type": "text", "text": text})
				visible.WriteString(text)
			}
		case stream.BlockThinking:
			blk := map[string]any{"type": "thinking", "thinking": b.Text}
			out.ThinkingBlocks++
			if b.Material.Present() {
				setSignature(blk, b.Material)
				out.SealedBlocks++
			}
			out.Content = append(out.Content, blk)
		case stream.BlockRedactedThinking:
			out.Content = append(out.Content, redactedBlock(b.Material))
			out.ThinkingBlocks++
			out.SealedBlocks++
		case stream.BlockToolUse:
			out.Content = append(out.Content, map[string]any{
				"type": "tool_use", "id": b.ToolID, "name": b.ToolName, "input": parseToolInput(b.ToolInput),
			})
			out.ToolCalls++
		}
	}
	out.text = visible.String()
	if truncated {
		out.StopReason = reason
		if reason == envelope.StopStopSequence {
			out.StopSequence = matched
		}
	}
	return out, nil
}

// parseToolInput decodes the concatenated partial JSON. Empty or unparseable
// input becomes an empty object, never an invented argument set.
func parseToolInput(s string) any {
	s = strings.TrimSpace(s)
	if s == "" {
		return map[string]any{}
	}
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil || v == nil {
		return map[string]any{}
	}
	return v
}

// Response builds the shared-envelope non-streaming response. model is the
// requested name (the response echoes it); inputEstimate fills input_tokens only
// when the upstream reported none. Output tokens use the upstream's count when
// reported, else the gateway estimate over the visible text.
func (a Assembled) Response(model string, inputEstimate int) envelope.Response {
	u := envelope.Usage{InputTokens: inputEstimate}
	if a.Usage.InputReported {
		u.InputTokens = a.Usage.InputTokens
	}
	if a.Usage.CacheReadInputReported {
		u.CacheReadInputTokens = a.Usage.CacheReadInputTokens
	}
	if a.Usage.OutputReported {
		u.OutputTokens = a.Usage.OutputTokens
	} else {
		u.OutputTokens = EstimateOutputTokens(a.text) + a.ToolCalls
	}
	resp := envelope.NewResponse(model, a.Content, a.StopReason, u)
	if a.StopReason == envelope.StopStopSequence && a.StopSequence != "" {
		resp = resp.WithStopSequence(a.StopSequence)
	}
	return resp
}
