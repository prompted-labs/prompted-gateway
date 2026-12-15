package ollama

import (
	"io"
	"strings"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/stream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// decodeStr runs the decoder over an in-memory stream, returning the events
// delivered and the terminal error (nil on a clean io.EOF).
func decodeStr(t *testing.T, sse string, emitThinking bool) ([]stream.Event, error) {
	t.Helper()
	d := newDecoder(io.NopCloser(strings.NewReader(sse)), newTestCall(), decoderCfg{emitThinking: emitThinking})
	defer d.Close()
	return drain(d)
}

func TestNormalizeName(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"m", "m:latest"},
		{"m:latest", "m:latest"},
		{"m:q4", "m:q4"},
		{"qwen3:4b", "qwen3:4b"},
		{"mbse-gemma4-e2b-16k", "mbse-gemma4-e2b-16k:latest"},
		{"host:port/ns/model", "host:port/ns/model:latest"}, // a ':' in an earlier segment is not a tag
		{"host:5000/ns/model:q4", "host:5000/ns/model:q4"},
		{"ns/model", "ns/model:latest"},
		{"ns/model:tag", "ns/model:tag"},
		{"M", "M:latest"}, // no case folding
	} {
		if got := NormalizeName(tc.in); got != tc.want {
			t.Errorf("NormalizeName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// Exact equality after normalization (the overlay match rule). The alias
	// "m" matches the daemon's "m:latest"; "m:q4" does not; case is not folded.
	match := func(a, b string) bool { return NormalizeName(a) == NormalizeName(b) }
	for _, tc := range []struct {
		alias, listed string
		want          bool
	}{
		{"m", "m:latest", true},
		{"m:latest", "m:latest", true},
		{"m:q4", "m:latest", false},
		{"M", "m:latest", false},
		{"host:port/ns/m", "host:port/ns/m:latest", true},
	} {
		if got := match(tc.alias, tc.listed); got != tc.want {
			t.Errorf("match(%q,%q) = %v", tc.alias, tc.listed, got)
		}
	}

	// Mutation check: without normalization the first case fails (the
	// untagged alias "m" does not equal the daemon's "m:latest").
	naive := func(a, b string) bool { return a == b }
	if naive("m", "m:latest") {
		t.Fatal("the mutation is not a mutation")
	}
	if !match("m", "m:latest") {
		t.Fatal("the unmutated rule must match the untagged alias")
	}
}

func TestDecoderFacts(t *testing.T) {
	t.Run("null and missing content in message objects are an empty list, not an error", func(t *testing.T) {
		s := ev("message_start", `{"type":"message_start","message":{"id":"m","role":"assistant","content":null}}`) +
			ev("message_start", `{"type":"message_start","message":{"id":"m","role":"assistant"}}`) +
			textStart(0) + textDelta(0, "x") + blockStop(0) +
			msgDelta("end_turn", `{"output_tokens":1}`) + msgStop()
		evs, err := decodeStr(t, s, false)
		if err != nil || textOf(evs, stream.EvTextDelta) != "x" {
			t.Fatalf("%v %v", evs, err)
		}
	})

	t.Run("a thinking block carries no sealed material", func(t *testing.T) {
		evs, err := decodeStr(t, msgStart()+thinkStart(0)+thinkDelta(0, "a")+blockStop(0)+textStart(1)+textDelta(1, "b")+blockStop(1)+
			msgDelta("end_turn", "")+msgStop(), true)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range evs {
			if e.Material.Present() || e.Type == stream.EvReasoningMaterial || e.Block == stream.BlockRedactedThinking {
				t.Fatalf("sealed material in %+v", e)
			}
		}
	})

	t.Run("whole tool arguments in one delta yield exactly one EvToolInputDelta", func(t *testing.T) {
		args := `{"tz":"UTC","n":1}`
		evs, err := decodeStr(t, msgStart()+toolStart(0, "call_x1", "get_time")+jsonDelta(0, args)+blockStop(0)+
			msgDelta("tool_use", "")+msgStop(), false)
		if err != nil {
			t.Fatal(err)
		}
		if n := count(evs, stream.EvToolInputDelta); n != 1 || textOf(evs, stream.EvToolInputDelta) != args {
			t.Fatalf("%d deltas %q", n, textOf(evs, stream.EvToolInputDelta))
		}
		if evs[0].ToolID != "call_x1" || evs[0].ToolName != "get_time" || evs[0].Block != stream.BlockToolUse {
			t.Fatalf("start %+v", evs[0])
		}
	})

	t.Run("split tool arguments pass through verbatim, one event per delta", func(t *testing.T) {
		evs, err := decodeStr(t, msgStart()+toolStart(0, "call_x2", "f")+jsonDelta(0, `{"a":`)+jsonDelta(0, ``)+jsonDelta(0, `1}`)+blockStop(0)+
			msgDelta("tool_use", "")+msgStop(), false)
		if err != nil || count(evs, stream.EvToolInputDelta) != 3 || textOf(evs, stream.EvToolInputDelta) != `{"a":1}` {
			t.Fatalf("%v %v", evs, err)
		}
	})

	t.Run("message_start usage is never used", func(t *testing.T) {
		// Final usage differs from the start estimate (28769 in the fixture).
		evs, err := decodeStr(t, msgStart()+textStart(0)+textDelta(0, "x")+blockStop(0)+
			msgDelta("end_turn", `{"input_tokens":20035,"output_tokens":6}`)+msgStop(), false)
		if err != nil {
			t.Fatal(err)
		}
		var u stream.Usage
		for _, e := range evs {
			if e.Type == stream.EvUsage {
				u = e.Usage
			}
		}
		if u.InputTokens != 20035 || u.OutputTokens != 6 {
			t.Fatalf("usage %+v", u)
		}
		// With no message_delta usage there is NO usage event: the estimate is
		// not a fallback.
		evs, err = decodeStr(t, msgStart()+textStart(0)+textDelta(0, "x")+blockStop(0)+msgDelta("end_turn", "")+msgStop(), false)
		if err != nil || count(evs, stream.EvUsage) != 0 {
			t.Fatalf("usage invented from message_start: %v %v", evs, err)
		}
	})

	t.Run("the last message_delta usage wins", func(t *testing.T) {
		evs, err := decodeStr(t, msgStart()+textStart(0)+textDelta(0, "x")+blockStop(0)+
			msgDelta("", `{"input_tokens":1,"output_tokens":1}`)+
			msgDelta("end_turn", `{"input_tokens":20,"output_tokens":30}`)+msgStop(), false)
		if err != nil {
			t.Fatal(err)
		}
		if n := count(evs, stream.EvUsage); n != 1 {
			t.Fatalf("%d usage events", n)
		}
		u := evs[len(evs)-2].Usage
		if u.InputTokens != 20 || u.OutputTokens != 30 {
			t.Fatalf("usage %+v", u)
		}
	})

	t.Run("cache_read_input_tokens is counted and each count has a reported flag", func(t *testing.T) {
		evs, err := decodeStr(t, msgStart()+textStart(0)+textDelta(0, "x")+blockStop(0)+
			msgDelta("end_turn", `{"input_tokens":4,"output_tokens":2,"cache_read_input_tokens":9000}`)+msgStop(), false)
		if err != nil {
			t.Fatal(err)
		}
		u := evs[len(evs)-2].Usage
		if u.CacheReadInputTokens != 9000 || !u.CacheReadInputReported || !u.InputReported || !u.OutputReported {
			t.Fatalf("%+v", u)
		}
		if u.CacheCreationInputTokens != 0 || u.ReasoningTokensReported {
			t.Fatalf("invented counts %+v", u)
		}
		// Only output reported: the other flags stay false.
		evs, _ = decodeStr(t, msgStart()+textStart(0)+blockStop(0)+msgDelta("end_turn", `{"output_tokens":2}`)+msgStop(), false)
		u = evs[len(evs)-2].Usage
		if u.InputReported || u.CacheReadInputReported || !u.OutputReported {
			t.Fatalf("%+v", u)
		}
	})

	t.Run("EvUsage precedes the terminal EvStop, io.EOF follows exactly once", func(t *testing.T) {
		d := newDecoder(io.NopCloser(strings.NewReader(okStream())), newTestCall(), decoderCfg{})
		defer d.Close()
		var seq []stream.EventType
		for {
			e, err := d.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			seq = append(seq, e.Type)
		}
		n := len(seq)
		if n < 2 || seq[n-2] != stream.EvUsage || seq[n-1] != stream.EvStop {
			t.Fatalf("%v", seq)
		}
		if _, err := d.Next(); err != io.EOF {
			t.Fatalf("second EOF: %v", err)
		}
	})

	t.Run("unknown event names and unknown delta types are ignored", func(t *testing.T) {
		s := msgStart() + ev("brand_new_event", `{"type":"brand_new_event","x":1}`) + ev("brand_new_event", `not json at all`) +
			textStart(0) +
			ev("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"citations_delta","citation":{}}}`) +
			ev("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"future_delta","blob":"zz"}}`) +
			textDelta(0, "kept") + blockStop(0) + msgDelta("end_turn", `{"output_tokens":1}`) + msgStop()
		evs, err := decodeStr(t, s, false)
		if err != nil || textOf(evs, stream.EvTextDelta) != "kept" {
			t.Fatalf("%v %v", evs, err)
		}
	})

	t.Run("an unknown block type is ignored whole", func(t *testing.T) {
		s := msgStart() +
			ev("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"future_block","x":1}}`) +
			textDelta(0, "inside the ignored block") +
			ev("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"future_delta"}}`) +
			blockStop(0) +
			textStart(1) + textDelta(1, "real") + blockStop(1) + msgDelta("end_turn", "") + msgStop()
		evs, err := decodeStr(t, s, false)
		if err != nil || textOf(evs, stream.EvTextDelta) != "real" || count(evs, stream.EvBlockStart) != 1 || count(evs, stream.EvBlockStop) != 1 {
			t.Fatalf("%v %v", evs, err)
		}
	})

	t.Run("the SSE event line may be absent: the data type names the event", func(t *testing.T) {
		s := "data: " + evMsgStart + "\n\n" +
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hey"}}` + "\n\n" +
			`data: {"type":"content_block_stop","index":0}` + "\n\n" +
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"}}` + "\n\n" +
			`data: {"type":"message_stop"}` + "\n\n"
		evs, err := decodeStr(t, s, false)
		if err != nil || textOf(evs, stream.EvTextDelta) != "hey" {
			t.Fatalf("%v %v", evs, err)
		}
	})

	t.Run("CRLF framing, comments and multi-line data are accepted", func(t *testing.T) {
		s := strings.ReplaceAll(msgStart()+": a comment\n\n"+textStart(0)+textDelta(0, "crlf")+blockStop(0)+msgDelta("end_turn", "")+msgStop(), "\n", "\r\n")
		evs, err := decodeStr(t, s, false)
		if err != nil || textOf(evs, stream.EvTextDelta) != "crlf" {
			t.Fatalf("%v %v", evs, err)
		}
		split := "event: content_block_start\ndata: {\"type\":\"content_block_start\",\ndata: \"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"
		evs, err = decodeStr(t, msgStart()+split+textDelta(0, "ml")+blockStop(0)+msgDelta("end_turn", "")+msgStop(), false)
		if err != nil || textOf(evs, stream.EvTextDelta) != "ml" {
			t.Fatalf("%v %v", evs, err)
		}
	})

	t.Run("initial text in a block start is not lost", func(t *testing.T) {
		s := msgStart() + ev("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"seed"}}`) +
			textDelta(0, "+more") + blockStop(0) + msgDelta("end_turn", "") + msgStop()
		evs, err := decodeStr(t, s, false)
		if err != nil || textOf(evs, stream.EvTextDelta) != "seed+more" {
			t.Fatalf("%v %v", evs, err)
		}
	})
}

func TestDecoderProtocolGuards(t *testing.T) {
	for name, s := range map[string]string{
		"block_start while one is open":       msgStart() + textStart(0) + textStart(1),
		"delta with no open block":            msgStart() + textDelta(0, "x"),
		"delta after the block closed":        msgStart() + textStart(0) + blockStop(0) + textDelta(0, "x"),
		"delta of the wrong kind":             msgStart() + textStart(0) + jsonDelta(0, "{}"),
		"thinking delta into a text block":    msgStart() + textStart(0) + thinkDelta(0, "x"),
		"delta for another index":             msgStart() + textStart(0) + textDelta(3, "x"),
		"block_stop with no open block":       msgStart() + blockStop(0),
		"block_stop for another index":        msgStart() + textStart(0) + blockStop(2),
		"message_stop with a block open":      msgStart() + textStart(0) + msgDelta("end_turn", "") + msgStop(),
		"block_start without a content_block": msgStart() + ev("content_block_start", `{"type":"content_block_start","index":0}`),
		"malformed known event":               msgStart() + ev("content_block_start", `{"type":`),
		"delta event without a delta":         msgStart() + textStart(0) + ev("content_block_delta", `{"type":"content_block_delta","index":0}`),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := decodeStr(t, s, false)
			ue := mustUpErr(t, err)
			if ue.MessageID() != upstream.MsgOllamaProtocol || ue.Class != upstream.ClassUpstreamProtocol {
				t.Fatalf("%q %q", ue.MessageID(), ue.Class)
			}
		})
	}
	t.Run("a hidden thinking block still guards its deltas", func(t *testing.T) {
		_, err := decodeStr(t, msgStart()+thinkStart(0)+textDelta(0, "x"), false)
		if ue := mustUpErr(t, err); ue.MessageID() != upstream.MsgOllamaProtocol {
			t.Fatalf("%v", ue)
		}
	})
	t.Run("a hidden thinking block consumes nothing the relay can see", func(t *testing.T) {
		evs, err := decodeStr(t, msgStart()+thinkStart(0)+thinkDelta(0, "a")+blockStop(0)+
			thinkStart(1)+blockStop(1)+msgDelta("end_turn", `{"output_tokens":3}`)+msgStop(), false)
		if err != nil {
			t.Fatal(err)
		}
		if got := types(evs); len(got) != 2 || got[0] != stream.EvUsage || got[1] != stream.EvStop {
			t.Fatalf("%v", got)
		}
	})
	t.Run("Next after Close fails and Close is idempotent", func(t *testing.T) {
		d := newDecoder(io.NopCloser(strings.NewReader(okStream())), newTestCall(), decoderCfg{})
		_ = d.Close()
		_ = d.Close()
		if _, err := d.Next(); err == nil || err == io.EOF {
			t.Fatalf("%v", err)
		}
	})
}
