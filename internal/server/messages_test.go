package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/stream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

const helloBody = `{"model":"claude-sonnet-4-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`

// TestMessagesNonStreaming drives the non-streamed pipeline through a stub:
// parse, Resolve, Open, assemble.
func TestMessagesNonStreaming(t *testing.T) {
	up := newStub("Hello there")
	srv := serverWithUpstream(t, up)

	rec := postMessages(t, srv, helloBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	// (a) the request reached the stub as the canonical request, on the resolved route.
	got := up.Last()
	if got == nil {
		t.Fatal("stub saw no request")
	}
	if got.Route.Kind != upstream.KindOllama || got.Route.Model != stubModel || got.Route.Via != upstream.ViaAlias {
		t.Errorf("route = %+v, want the alias route to %s", got.Route, stubModel)
	}
	if got.RequestedModel != "claude-sonnet-4-5" || got.RequestID == "" {
		t.Errorf("request = model %q id %q", got.RequestedModel, got.RequestID)
	}
	if got.Stream {
		t.Error("a non-streamed request reached the upstream as streamed")
	}

	// (b) the response is a spec-valid Anthropic message with the upstream's usage.
	var resp struct {
		Type       string `json:"type"`
		Role       string `json:"role"`
		Model      string `json:"model"`
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Usage struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v; body=%s", err, rec.Body.String())
	}
	if resp.Type != "message" || resp.Role != "assistant" {
		t.Errorf("envelope invariants wrong: %+v", resp)
	}
	if resp.Model != "claude-sonnet-4-5" {
		t.Errorf("model echo = %q, want the requested name", resp.Model)
	}
	if len(resp.Content) != 1 || resp.Content[0].Type != "text" || resp.Content[0].Text != "Hello there" {
		t.Errorf("content = %+v, want a single text block", resp.Content)
	}
	if resp.StopReason != "end_turn" {
		t.Errorf("stop_reason = %q, want end_turn", resp.StopReason)
	}
	if resp.Usage.InputTokens != 7 || resp.Usage.OutputTokens != 3 {
		t.Errorf("usage = %+v, want the upstream's 7 and 3", resp.Usage)
	}
	if h := rec.Header().Get(routeHeader); h != "ollama/"+stubModel {
		t.Errorf("%s = %q, want ollama/%s", routeHeader, h, stubModel)
	}
}

// TestMessagesStreaming drives the streamed pipeline: the stub's events are
// projected onto the Anthropic SSE sequence by the relay.
func TestMessagesStreaming(t *testing.T) {
	up := newStub("Hi")
	srv := serverWithUpstream(t, up)

	rec := postMessages(t, srv, `{"model":"claude-sonnet-4-5","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("content-type = %q, want text/event-stream", ct)
	}
	out := rec.Body.String()
	for _, want := range []string{"event: message_start", "event: content_block_delta", `"text":"Hi"`, "event: message_stop"} {
		if !strings.Contains(out, want) {
			t.Errorf("SSE output missing %q:\n%s", want, out)
		}
	}
	if h := rec.Header().Get(routeHeader); h != "ollama/"+stubModel {
		t.Errorf("%s = %q on a streamed response", routeHeader, h)
	}
	if !up.Last().Stream {
		t.Error("a streamed request reached the upstream as non-streamed")
	}
}

// TestMessagesStopSequenceEnforced confirms the gateway enforces stop_sequences
// on non-streamed responses where the upstream's capability says it must.
func TestMessagesStopSequenceEnforced(t *testing.T) {
	srv := serverWithUpstream(t, newStub("keep this END drop this"))

	rec := postMessages(t, srv, `{"model":"claude-sonnet-4-5","max_tokens":64,"stop_sequences":["END"],"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		StopReason   string  `json:"stop_reason"`
		StopSequence *string `json:"stop_sequence"`
		Content      []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.StopReason != "stop_sequence" {
		t.Errorf("stop_reason = %q, want stop_sequence", resp.StopReason)
	}
	if resp.StopSequence == nil || *resp.StopSequence != "END" {
		t.Errorf("stop_sequence = %v, want END", resp.StopSequence)
	}
	if len(resp.Content) != 1 || strings.Contains(resp.Content[0].Text, "drop this") {
		t.Errorf("content should be truncated before END: %+v", resp.Content)
	}
}

// TestMessagesToolUseNonStreaming confirms a neutral tool_use block assembles to
// an Anthropic tool_use content block with stop_reason=tool_use.
func TestMessagesToolUseNonStreaming(t *testing.T) {
	evs := []stream.Event{
		{Type: stream.EvBlockStart, Block: stream.BlockToolUse, ToolID: "tu_9", ToolName: "lookup"},
		{Type: stream.EvToolInputDelta, Text: `{"q":"x"}`},
		{Type: stream.EvBlockStop},
		{Type: stream.EvStop, StopReason: "tool_use"},
	}
	srv := serverWithUpstream(t, stubOf(sliceOpen(evs, nil)))

	rec := postMessages(t, srv, `{"model":"claude-sonnet-4-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"lookup","input_schema":{"type":"object"}}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type  string          `json:"type"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		} `json:"content"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.StopReason != "tool_use" {
		t.Errorf("stop_reason = %q, want tool_use", resp.StopReason)
	}
	last := resp.Content[len(resp.Content)-1]
	if last.Type != "tool_use" || last.ID != "tu_9" || last.Name != "lookup" || string(last.Input) != `{"q":"x"}` {
		t.Errorf("tool_use block = %+v", last)
	}
}

// TestMessagesUpstreamErrorSurfaced confirms a typed upstream failure is rendered
// through the shared envelope with its table text and status, not swallowed.
func TestMessagesUpstreamErrorSurfaced(t *testing.T) {
	srv := serverWithUpstream(t, stubOf(failOpen(upstream.MsgOllamaUnreachable, "127.0.0.1:11434")))
	rec := postMessages(t, srv, helloBody)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	want := upstream.NewError(upstream.MsgOllamaUnreachable, "127.0.0.1:11434")
	if resp.Type != "error" || resp.Error.Message != want.Msg {
		t.Errorf("body = %+v, want the closed-table message %q", resp, want.Msg)
	}
	if rec.Header().Get(routeHeader) == "" {
		t.Errorf("%s missing on an error from a resolved route", routeHeader)
	}
}

// TestMessagesUnwiredUpstreamTypedError: an alias whose kind has no upstream in
// this process is answered with the fixed typed error before any call.
func TestMessagesUnwiredUpstreamTypedError(t *testing.T) {
	up := newStub("never")
	srv := serverWithUpstream(t, up)
	rec := postMessages(t, srv, `{"model":"gpt-alias","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`)
	want := upstream.NewError(upstream.MsgUpstreamNotEnabled)
	if rec.Code != want.Status {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, want.Status, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), want.Msg) {
		t.Errorf("body lacks the table message: %s", rec.Body.String())
	}
	if up.Calls() != 0 {
		t.Errorf("the Ollama stub saw %d calls for a ChatGPT route", up.Calls())
	}
}
