package envelope

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestNewResponse_Shape asserts the non-streaming response invariants:
// type/role constants, honest gateway id, echoed model, non-null content, and a
// documented stop_reason.
func TestNewResponse_Shape(t *testing.T) {
	content := []any{map[string]any{"type": "text", "text": "hi"}}
	r := NewResponse("claude-sonnet-4-5", content, StopEndTurn, Usage{InputTokens: 10, OutputTokens: 3})

	if r.Type != "message" {
		t.Errorf("type = %q, want message", r.Type)
	}
	if r.Role != "assistant" {
		t.Errorf("role = %q, want assistant", r.Role)
	}
	if r.Model != "claude-sonnet-4-5" {
		t.Errorf("model = %q, want echoed model", r.Model)
	}
	if r.StopReason != string(StopEndTurn) {
		t.Errorf("stop_reason = %q, want end_turn", r.StopReason)
	}
	if !strings.HasPrefix(r.ID, "msg_") {
		t.Errorf("id = %q, want msg_ prefix", r.ID)
	}
}

// TestNewID_UniqueAndHonest asserts synthesized ids are unique and shaped for
// the client to parse, without claiming Anthropic authority (they are plainly
// gateway-generated random ids under the msg_ prefix).
func TestNewID_UniqueAndHonest(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		id := NewID()
		if !strings.HasPrefix(id, "msg_") {
			t.Fatalf("id %q missing msg_ prefix", id)
		}
		if seen[id] {
			t.Fatalf("duplicate id generated: %q", id)
		}
		seen[id] = true
	}
}

// TestNewResponse_DefaultsUnknownStopReason asserts an empty/unknown stop_reason
// is defaulted to end_turn rather than emitted as an invalid value Claude Code's
// loop cannot branch on.
func TestNewResponse_DefaultsUnknownStopReason(t *testing.T) {
	r := NewResponse("m", nil, StopReason("bogus"), Usage{})
	if r.StopReason != string(StopEndTurn) {
		t.Errorf("stop_reason = %q, want end_turn default", r.StopReason)
	}
	r2 := NewResponse("m", nil, StopReason(""), Usage{})
	if r2.StopReason != string(StopEndTurn) {
		t.Errorf("empty stop_reason = %q, want end_turn default", r2.StopReason)
	}
}

// TestNewResponse_ContentNeverNull asserts content marshals as [] (not null) when
// the caller passes none, so the client always parses an array.
func TestNewResponse_ContentNeverNull(t *testing.T) {
	r := NewResponse("m", nil, StopEndTurn, Usage{})
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(b), `"content":[]`) {
		t.Errorf("content not emitted as empty array: %s", b)
	}
}

// TestResponse_StopSequenceNullByDefault asserts stop_sequence is always present
// and renders as JSON null when no stop sequence matched.
func TestResponse_StopSequenceNullByDefault(t *testing.T) {
	r := NewResponse("m", nil, StopEndTurn, Usage{})
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(b), `"stop_sequence":null`) {
		t.Errorf("stop_sequence not present as null: %s", b)
	}
}

// TestResponse_WithStopSequence asserts a matched stop sequence sets both the
// field and stop_reason.
func TestResponse_WithStopSequence(t *testing.T) {
	r := NewResponse("m", nil, StopEndTurn, Usage{}).WithStopSequence("\n\nHuman:")
	if r.StopReason != string(StopStopSequence) {
		t.Errorf("stop_reason = %q, want stop_sequence", r.StopReason)
	}
	if r.StopSequence == nil || *r.StopSequence != "\n\nHuman:" {
		t.Errorf("stop_sequence = %v, want the matched sequence", r.StopSequence)
	}
}

// TestUsage_HonestZero asserts usage counts default to an honest zero (unknown)
// rather than a fabricated number, and are echoed verbatim when provided.
func TestUsage_HonestZero(t *testing.T) {
	r := NewResponse("m", nil, StopEndTurn, Usage{})
	if r.Usage.InputTokens != 0 || r.Usage.OutputTokens != 0 {
		t.Errorf("unknown usage should be honest zero, got %+v", r.Usage)
	}
	r2 := NewResponse("m", nil, StopEndTurn, Usage{InputTokens: 42, OutputTokens: 7})
	if r2.Usage.InputTokens != 42 || r2.Usage.OutputTokens != 7 {
		t.Errorf("provided usage not echoed verbatim, got %+v", r2.Usage)
	}
}

// TestUsage_CacheFieldsHonestZeroPresent asserts the cache accounting fields
// are always emitted as an explicit zero (present, never omitted) — the honest
// signal that no upstream has a caching mechanism.
func TestUsage_CacheFieldsHonestZeroPresent(t *testing.T) {
	r := NewResponse("m", nil, StopEndTurn, Usage{})
	if r.Usage.CacheCreationInputTokens != 0 || r.Usage.CacheReadInputTokens != 0 {
		t.Errorf("cache accounting must default to honest zero, got %+v", r.Usage)
	}

	body, err := json.Marshal(r)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatalf("body not an object: %v", err)
	}
	usageRaw, ok := raw["usage"]
	if !ok {
		t.Fatalf("usage object missing from response body")
	}
	var usageFields map[string]json.RawMessage
	if err := json.Unmarshal(usageRaw, &usageFields); err != nil {
		t.Fatalf("usage not an object: %v", err)
	}
	for _, f := range []string{"cache_creation_input_tokens", "cache_read_input_tokens"} {
		v, present := usageFields[f]
		if !present {
			t.Errorf("%s must be present in usage JSON (no omitempty), got usage=%s", f, usageRaw)
			continue
		}
		if string(v) != "0" {
			t.Errorf("%s must be explicit zero, got %s", f, string(v))
		}
	}
}

// TestWriteResponse asserts the shared success funnel writes a 200 JSON body that
// round-trips back into a Response with the invariant fields intact.
func TestWriteResponse(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteResponse(rec, NewResponse("m", nil, StopEndTurn, Usage{InputTokens: 1}))

	if rec.Code != 200 {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	var got Response
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("body not a Response: %v", err)
	}
	if got.Type != "message" || got.Role != "assistant" {
		t.Errorf("invariants lost: type=%q role=%q", got.Type, got.Role)
	}
}
