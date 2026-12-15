package decode

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/stream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/extract"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/seal"
)

// encLen maps a seal back to the byte length of its item's encrypted_content.
func encLen(t *testing.T, m stream.ReasoningMaterial) int {
	t.Helper()
	item, err := seal.Decode(m.Encoded(), model)
	if err != nil {
		t.Fatalf("seal does not decode: %v", err)
	}
	var probe struct {
		Enc string `json:"encrypted_content"`
	}
	if json.Unmarshal(item, &probe) != nil {
		t.Fatal("sealed item is not JSON")
	}
	return len(probe.Enc)
}

func count(reported bool, n int) int {
	if !reported {
		return -1
	}
	return n
}

// toExtract reduces neutral events to the extractor's length-only currency.
func toExtract(t *testing.T, evs []stream.Event) []extract.Event {
	t.Helper()
	var out []extract.Event
	for _, e := range evs {
		switch e.Type {
		case stream.EvBlockStart:
			x := extract.Event{Kind: extract.BlockStart}
			switch e.Block {
			case stream.BlockText:
				x.Block = extract.BlockText
			case stream.BlockThinking:
				x.Block = extract.BlockThinking
			case stream.BlockRedactedThinking:
				x.Block, x.Len = extract.BlockRedacted, encLen(t, e.Material)
			case stream.BlockToolUse:
				x.Block, x.Len, x.IDLen = extract.BlockToolUse, len(e.ToolName), len(e.ToolID)
			}
			out = append(out, x)
		case stream.EvTextDelta:
			out = append(out, extract.Event{Kind: extract.TextDelta, Len: len(e.Text)})
		case stream.EvThinkingDelta:
			out = append(out, extract.Event{Kind: extract.ThinkingDelta, Len: len(e.Text)})
		case stream.EvToolInputDelta:
			out = append(out, extract.Event{Kind: extract.ToolInputDelta, Len: len(e.Text)})
		case stream.EvReasoningMaterial:
			out = append(out, extract.Event{Kind: extract.ReasoningMaterial, Len: encLen(t, e.Material)})
		case stream.EvBlockStop:
			out = append(out, extract.Event{Kind: extract.BlockStop})
		case stream.EvUsage:
			u := e.Usage
			out = append(out, extract.Event{Kind: extract.Usage,
				Input:     count(u.InputReported, u.InputTokens),
				Cached:    count(u.CacheReadInputReported, u.CacheReadInputTokens),
				Output:    count(u.OutputReported, u.OutputTokens),
				Reasoning: count(u.ReasoningTokensReported, u.ReasoningTokens)})
		case stream.EvStop:
			out = append(out, extract.Event{Kind: extract.Stop, Reason: e.StopReason})
		default:
			t.Fatalf("unexpected neutral event type %d", e.Type)
		}
	}
	return out
}

// expected is the extractor's sequence without what the decoder does not emit: the
// Ignored markers and a Usage that reports no count at all.
func expected(t *testing.T, raw []byte) []extract.Event {
	t.Helper()
	r, err := extract.Extract(raw)
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	if !r.Terminated {
		t.Fatal("extract: capture is not terminated")
	}
	var out []extract.Event
	for _, e := range r.Events {
		if e.Kind == extract.Ignored {
			continue
		}
		if e.Kind == extract.Usage && e.Input == -1 && e.Cached == -1 && e.Output == -1 && e.Reasoning == -1 {
			continue
		}
		out = append(out, e)
	}
	return out
}

// checkParity decodes raw with thinking emission on and compares the result with
// the independent extractor event by event.
func checkParity(t *testing.T, raw []byte) {
	t.Helper()
	got := runOK(t, splitSSE(raw), Options{EmitThinking: true})
	if diff := extract.Parity(expected(t, raw), toExtract(t, got)); len(diff) > 0 {
		t.Fatalf("decoder differs from the extractor:\n%s", strings.Join(diff, "\n"))
	}
}

func fixtures(t *testing.T) map[string][]byte {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join("..", "testdata", "*.sse"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no committed fixtures found: %v", err)
	}
	out := map[string][]byte{}
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		out[filepath.Base(p)] = b
	}
	return out
}

func TestParityWithExtractorOnFixtures(t *testing.T) {
	for name, raw := range fixtures(t) {
		t.Run(name, func(t *testing.T) { checkParity(t, raw) })
	}
}

// Each fixture decodes to a clean stream: Stop, then io.EOF without error, and
// the stream passes the same protocol checks the relay-side collector applies,
// with thinking emission on and off.
func TestFixturesDecodeCleanly(t *testing.T) {
	for name, raw := range fixtures(t) {
		for _, think := range []bool{true, false} {
			t.Run(name, func(t *testing.T) {
				opt := Options{Model: model, EmitThinking: think}
				evs := runOK(t, splitSSE(raw), opt)
				if !think {
					for _, e := range evs {
						switch e.Type {
						case stream.EvThinkingDelta, stream.EvReasoningMaterial:
							t.Fatalf("reasoning event with emission off: %v", kinds(evs))
						case stream.EvBlockStart:
							if e.Block == stream.BlockThinking || e.Block == stream.BlockRedactedThinking {
								t.Fatalf("reasoning block with emission off: %v", kinds(evs))
							}
						}
					}
				}
				if _, err := stream.Collect(New(&fakeSource{evs: splitSSE(raw)}, opt)); err != nil {
					t.Fatalf("Collect: %v", err)
				}
				// A second Next after the end stays io.EOF.
				dec := New(&fakeSource{evs: splitSSE(raw)}, opt)
				for {
					e, err := dec.Next()
					if err != nil {
						t.Fatalf("ended early: %v", err)
					}
					if e.Type == stream.EvStop {
						break
					}
				}
				for i := 0; i < 2; i++ {
					if _, err := dec.Next(); err != io.EOF {
						t.Fatalf("after Stop, Next = %v, want io.EOF", err)
					}
				}
			})
		}
	}
}

// A fixture with a reasoning item and its seal: the message turn after it is the
// fixture's text, and the redacted block carries the item whole.
func TestReasoningFixtureYieldsRedactedBlockAndText(t *testing.T) {
	raw := fixtures(t)["reasoning_message_turn.sse"]
	evs := runOK(t, splitSSE(raw), Options{EmitThinking: true})
	if got := shape(evs); !strings.HasPrefix(got, "start(3) stop start(1) text stop") {
		t.Fatalf("shape = %s", got)
	}
	item, err := seal.Decode(evs[0].Material.Encoded(), model)
	if err != nil || !strings.Contains(string(raw), string(item)) {
		t.Fatalf("seal does not decode to bytes of the capture: %v", err)
	}
}

func TestParityOnSyntheticStreams(t *testing.T) {
	usage := `{"input_tokens":100,"input_tokens_details":{"cached_tokens":40},"output_tokens":30,"output_tokens_details":{"reasoning_tokens":12}}`
	cases := map[string][]Event{
		"reasoning, tool and text interleaved": {
			ev("response.created", `{"type":"response.created"}`),
			added(0, `{"type":"reasoning","id":"rs_1"}`),
			part(0, 0),
			think(0, "aaaaa"),
			added(1, callItem),
			args(1, `{"a"`),
			think(0, "bbb"),
			args(1, `:1}`),
			part(0, 1),
			think(0, "ccccccc"),
			done(1, callDone(`{"a":1}`)),
			done(0, reasoningItem("rs_1", strings.Repeat("E", 64))),
			added(2, msgItem),
			text(2, "hello"),
			ev("response.metadata", `{"type":"response.metadata"}`),
			text(2, " world"),
			done(2, msgItem),
			completedWith(usage, ""),
		},
		"redacted then message": {
			added(0, `{"type":"reasoning","id":"rs_2"}`),
			done(0, reasoningItem("rs_2", strings.Repeat("Q", 17))),
			added(1, msgItem),
			text(1, "café"),
			done(1, msgItem),
			completed(),
		},
		"reasoning with neither": {
			added(0, `{"type":"reasoning","id":"rs_3"}`),
			done(0, `{"type":"reasoning","id":"rs_3","summary":[]}`),
			added(1, msgItem),
			text(1, "x"),
			done(1, msgItem),
			completed(),
		},
		"call without added": {
			done(0, callDone(`{"k":"v"}`)),
			completed(),
		},
		"tool stop reason from output only": {
			added(0, msgItem),
			text(0, "x"),
			done(0, msgItem),
			completedWith("", `[{"type":"function_call"}]`),
		},
		"max tokens": {
			added(0, msgItem),
			text(0, "x"),
			done(0, msgItem),
			incomplete("max_output_tokens"),
		},
		"content filter": {
			incomplete("content_filter"),
		},
		"cached above input": {
			completedWith(`{"input_tokens":5,"input_tokens_details":{"cached_tokens":9},"output_tokens":1}`, ""),
		},
		"counts missing": {
			completedWith(`{"output_tokens":4}`, ""),
		},
	}
	for name, evs := range cases {
		t.Run(name, func(t *testing.T) { checkParity(t, renderSSE(evs)) })
	}
}
