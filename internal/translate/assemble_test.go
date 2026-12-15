package translate

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/envelope"
	"github.com/prompted-labs/prompted-gateway/internal/stream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

func ev(t stream.EventType) stream.Event { return stream.Event{Type: t} }

func mixedTurn() []stream.Event {
	return []stream.Event{
		{Type: stream.EvBlockStart, Block: stream.BlockThinking},
		{Type: stream.EvThinkingDelta, Text: "part one", TextSource: stream.TextUpstreamSummary},
		ev(stream.EvBlockStop),
		{Type: stream.EvBlockStart, Block: stream.BlockThinking},
		{Type: stream.EvThinkingDelta, Text: "part ", TextSource: stream.TextUpstreamSummary},
		{Type: stream.EvThinkingDelta, Text: "two", TextSource: stream.TextUpstreamSummary},
		{Type: stream.EvReasoningMaterial, Material: stream.SealedMaterial("pgw1.test.AAAA")},
		ev(stream.EvBlockStop),
		{Type: stream.EvBlockStart, Block: stream.BlockRedactedThinking, Material: stream.SealedMaterial("pgw1.test.BBBB")},
		ev(stream.EvBlockStop),
		{Type: stream.EvBlockStart, Block: stream.BlockText},
		{Type: stream.EvTextDelta, Text: "hel"},
		{Type: stream.EvTextDelta, Text: "lo"},
		ev(stream.EvBlockStop),
		{Type: stream.EvBlockStart, Block: stream.BlockToolUse, ToolID: "call_1", ToolName: "get_time"},
		{Type: stream.EvToolInputDelta, Text: `{"tz":`},
		{Type: stream.EvToolInputDelta, Text: `"UTC"}`},
		ev(stream.EvBlockStop),
		{Type: stream.EvBlockStart, Block: stream.BlockToolUse, ToolID: "call_2", ToolName: "noargs"},
		ev(stream.EvBlockStop),
		{Type: stream.EvUsage, Usage: stream.Usage{InputTokens: 9, InputReported: true, OutputTokens: 5, OutputReported: true}},
		{Type: stream.EvStop, StopReason: "tool_use"},
	}
}

// streamedBlocks replays events through the real Relay and rebuilds the blocks
// from the SSE it wrote, in the same neutral shape Assemble returns.
func streamedBlocks(t *testing.T, events []stream.Event) []map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	res, err := stream.NewRelay().Serve(context.Background(), rec, func(context.Context) (stream.Source, error) {
		return &stream.SliceSource{Events: events}, nil
	})
	if err != nil || res.Outcome != stream.OutcomeComplete {
		t.Fatalf("relay: %+v %v", res, err)
	}
	var blocks []map[string]any
	var inputs = map[int]*strings.Builder{}
	sc := bufio.NewScanner(strings.NewReader(rec.Body.String()))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &m); err != nil {
			t.Fatal(err)
		}
		switch m["type"] {
		case "content_block_start":
			cb := m["content_block"].(map[string]any)
			cp := map[string]any{}
			for k, v := range cb {
				cp[k] = v
			}
			blocks = append(blocks, cp)
			inputs[len(blocks)-1] = &strings.Builder{}
		case "content_block_delta":
			i := int(m["index"].(float64))
			d := m["delta"].(map[string]any)
			switch d["type"] {
			case "text_delta":
				blocks[i]["text"] = blocks[i]["text"].(string) + d["text"].(string)
			case "thinking_delta":
				blocks[i]["thinking"] = blocks[i]["thinking"].(string) + d["thinking"].(string)
			case "signature_delta":
				blocks[i]["signature"] = d["signature"]
			case "input_json_delta":
				inputs[i].WriteString(d["partial_json"].(string))
			}
		}
	}
	for i, b := range blocks {
		if b["type"] == "tool_use" {
			b["input"] = parseToolInput(inputs[i].String())
		}
	}
	return blocks
}

// Streaming and non-streaming produce the same blocks for the same
// events (the stop-sequence exception is tested separately).
func TestStreamingAndNonStreamingParity(t *testing.T) {
	events := mixedTurn()
	a, err := Assemble(&stream.SliceSource{Events: events}, AssembleOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := streamedBlocks(t, events)
	var got []map[string]any
	for _, c := range a.Content {
		got = append(got, c.(map[string]any))
	}
	// Normalize: JSON round trip so numeric and map types compare equal.
	norm := func(v any) any {
		b, _ := json.Marshal(v)
		var out any
		_ = json.Unmarshal(b, &out)
		return out
	}
	if !reflect.DeepEqual(norm(got), norm(want)) {
		t.Fatalf("blocks differ\nassembled: %s\nstreamed:  %s", mustJSON(got), mustJSON(want))
	}
	if a.StopReason != envelope.StopToolUse || a.ThinkingBlocks != 3 || a.SealedBlocks != 2 || a.ToolCalls != 2 {
		t.Fatalf("assembled = %+v", a)
	}
	// Fixture sanity: the last thinking part carries the seal, the first does not.
	if _, has := got[0]["signature"]; has || got[1]["signature"] != "pgw1.test.AAAA" || got[2]["data"] != "pgw1.test.BBBB" {
		t.Fatalf("reasoning blocks = %v", mustJSON(got[:3]))
	}
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestAssembleProtocolAndTruncationErrorsMatchRelay(t *testing.T) {
	cases := map[string][]stream.Event{
		"no stop at EOF": {{Type: stream.EvBlockStart, Block: stream.BlockText}, {Type: stream.EvTextDelta, Text: "x"}},
		"interleave":     {{Type: stream.EvBlockStart, Block: stream.BlockText}, {Type: stream.EvBlockStart, Block: stream.BlockText}},
		"orphan delta":   {{Type: stream.EvTextDelta, Text: "x"}},
		"stop mid block": {{Type: stream.EvBlockStart, Block: stream.BlockText}, {Type: stream.EvStop, StopReason: "end_turn"}},
	}
	for name, events := range cases {
		t.Run(name, func(t *testing.T) {
			_, aerr := Assemble(&stream.SliceSource{Events: events}, AssembleOptions{})
			var te stream.TypedError
			if !errors.As(aerr, &te) {
				t.Fatalf("assemble error not typed: %v", aerr)
			}
			rec := httptest.NewRecorder()
			res, _ := stream.NewRelay().Serve(context.Background(), rec, func(context.Context) (stream.Source, error) {
				return &stream.SliceSource{Events: events}, nil
			})
			if res.ErrorClass != te.ErrorClass() {
				t.Fatalf("relay class %q != assemble class %q", res.ErrorClass, te.ErrorClass())
			}
		})
	}
	// A typed in-stream error is returned as is.
	failure := &stream.ProtocolError{}
	_, err := Assemble(&stream.SliceSource{Events: []stream.Event{{Type: stream.EvError, Err: failure}}}, AssembleOptions{})
	if !errors.Is(err, failure) {
		t.Fatalf("err = %v", err)
	}
}

func textSource(text string, stop string) stream.Source {
	return &stream.SliceSource{Events: []stream.Event{
		{Type: stream.EvBlockStart, Block: stream.BlockText},
		{Type: stream.EvTextDelta, Text: text},
		ev(stream.EvBlockStop),
		{Type: stream.EvStop, StopReason: stop},
	}}
}

func TestAssembleStopSequenceDeclaredException(t *testing.T) {
	opts := AssembleOptions{StopSequences: []string{"STOP"}, Enforce: upstream.Enforcement{StopSequences: true}}
	a, err := Assemble(textSource("abc STOP def", "end_turn"), opts)
	if err != nil {
		t.Fatal(err)
	}
	if a.StopReason != envelope.StopStopSequence || a.StopSequence != "STOP" {
		t.Fatalf("stop = %q %q", a.StopReason, a.StopSequence)
	}
	if got := a.Content[0].(map[string]any)["text"]; got != "abc " {
		t.Fatalf("text = %q", got)
	}
	resp := a.Response("alias-x", 100)
	if resp.StopSequence == nil || *resp.StopSequence != "STOP" || resp.Model != "alias-x" {
		t.Fatalf("response = %+v", resp)
	}
	// Not enforced when the upstream does it (Enforce off): text passes whole.
	a, _ = Assemble(textSource("abc STOP def", "end_turn"), AssembleOptions{StopSequences: []string{"STOP"}})
	if a.StopReason != envelope.StopEndTurn || a.Content[0].(map[string]any)["text"] != "abc STOP def" {
		t.Fatalf("unenforced = %+v", a)
	}
}

func TestAssembleMaxTokensGatewaySide(t *testing.T) {
	text := strings.Repeat("a", 100)
	a, err := Assemble(textSource(text, "end_turn"), AssembleOptions{MaxTokens: 5, Enforce: upstream.Enforcement{MaxTokens: true}})
	if err != nil {
		t.Fatal(err)
	}
	if a.StopReason != envelope.StopMaxTokens || len(a.Content[0].(map[string]any)["text"].(string)) != 20 {
		t.Fatalf("assembled = %+v", a)
	}
	// A truncation drops later blocks after the cut but keeps tool blocks before it.
	events := []stream.Event{
		{Type: stream.EvBlockStart, Block: stream.BlockText}, {Type: stream.EvTextDelta, Text: "hello"}, ev(stream.EvBlockStop),
		{Type: stream.EvBlockStart, Block: stream.BlockToolUse, ToolID: "c1", ToolName: "t"}, ev(stream.EvBlockStop),
		{Type: stream.EvBlockStart, Block: stream.BlockText}, {Type: stream.EvTextDelta, Text: " world STOP tail"}, ev(stream.EvBlockStop),
		{Type: stream.EvBlockStart, Block: stream.BlockToolUse, ToolID: "c2", ToolName: "t"}, ev(stream.EvBlockStop),
		{Type: stream.EvStop, StopReason: "tool_use"},
	}
	a, _ = Assemble(&stream.SliceSource{Events: events}, AssembleOptions{StopSequences: []string{"STOP"}, Enforce: upstream.Enforcement{StopSequences: true}})
	if len(a.Content) != 3 || a.ToolCalls != 1 || a.StopReason != envelope.StopStopSequence {
		t.Fatalf("assembled = %s", mustJSON(a.Content))
	}
}

func TestAssembleUsagePreference(t *testing.T) {
	src := &stream.SliceSource{Events: []stream.Event{
		{Type: stream.EvBlockStart, Block: stream.BlockText}, {Type: stream.EvTextDelta, Text: "abcdefgh"}, ev(stream.EvBlockStop),
		{Type: stream.EvUsage, Usage: stream.Usage{CacheReadInputTokens: 4, CacheReadInputReported: true}},
		{Type: stream.EvStop, StopReason: "end_turn"},
	}}
	a, _ := Assemble(src, AssembleOptions{})
	u := a.Response("m", 77).Usage
	if u.InputTokens != 77 || u.CacheReadInputTokens != 4 || u.OutputTokens != 2 {
		t.Fatalf("usage = %+v (estimate input, reported cache read, estimated output)", u)
	}
	src = &stream.SliceSource{Events: mixedTurn()}
	a, _ = Assemble(src, AssembleOptions{})
	u = a.Response("m", 77).Usage
	if u.InputTokens != 9 || u.OutputTokens != 5 {
		t.Fatalf("reported usage not preferred: %+v", u)
	}
}

func TestAssembleNullishToolInput(t *testing.T) {
	for _, in := range []string{"", " ", "null", "{bad"} {
		if v, ok := parseToolInput(in).(map[string]any); !ok || len(v) != 0 {
			t.Errorf("parseToolInput(%q) = %v", in, parseToolInput(in))
		}
	}
}
