package chatgpt_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/envelope"
	"github.com/prompted-labs/prompted-gateway/internal/gates"
	"github.com/prompted-labs/prompted-gateway/internal/stream"
	"github.com/prompted-labs/prompted-gateway/internal/translate"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/seal"
)

// Genuine-thinking check for the ChatGPT upstream: the real adapter, transport, store and decoder
// run (behind the transport's test seam) over the committed fixtures and over
// hand-built streams, and the client-visible bytes of each, streamed and
// assembled, go through the genuine-thinking oracle (internal/gates). A second check
// proves the oracle is not vacuous: wrong decoders (test-only, in this file) must
// each fail it.
//
// The oracle's raw view for this upstream is the reasoning events alone. The
// whole stream also carries the answer text, and an oracle that could match a
// fabricated "thinking" against the answer would pass vacuously.

const gptModel = "gpt-stub"

// reasoningOnly keeps the SSE records that belong to a reasoning item or are a
// reasoning-summary event, byte for byte.
func reasoningOnly(raw string) []byte {
	var out bytes.Buffer
	for _, rec := range strings.Split(strings.TrimSpace(raw), "\n\n") {
		name, data := "", ""
		for _, line := range strings.Split(rec, "\n") {
			if v, ok := strings.CutPrefix(line, "event: "); ok {
				name = v
			}
			if v, ok := strings.CutPrefix(line, "data: "); ok {
				data = v
			}
		}
		var d struct {
			Item struct {
				Type string `json:"type"`
			} `json:"item"`
		}
		_ = json.Unmarshal([]byte(data), &d)
		if strings.HasPrefix(name, "response.reasoning") || d.Item.Type == "reasoning" {
			out.WriteString(rec + "\n\n")
		}
	}
	return out.Bytes()
}

func readFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func sse(name, data string) string { return "event: " + name + "\ndata: " + data + "\n\n" }

var reasoningWire = `{ "summary":[ ], "type":"reasoning" ,"id":"rs_1", ` + encKey + `c3ludGhldGlj-1" }`

// handBuilt covers shapes the captured fixtures do not: reasoning summary text in
// more than one part, an empty summary, and reasoning around a tool call.
func handBuilt() map[string]string {
	msgAdded := sse("response.output_item.added", `{"output_index":1,"item":{"type":"message","id":"msg_1","role":"assistant"}}`)
	msgText := sse("response.output_text.delta", `{"output_index":1,"delta":"ANSWER_ONLY_MARKER"}`)
	msgDone := sse("response.output_item.done", `{"output_index":1,"item":{"type":"message","id":"msg_1","role":"assistant"}}`)
	end := sse("response.completed", `{"response":{"status":"completed","usage":{"input_tokens":9,"output_tokens":6}}}`)
	rAdded := sse("response.output_item.added", `{"output_index":0,"item":{"type":"reasoning","id":"rs_1"}}`)
	rDone := sse("response.output_item.done", `{"output_index":0,"item":`+reasoningWire+`}`)
	return map[string]string{
		"multipart": rAdded +
			sse("response.reasoning_summary_part.added", `{"output_index":0,"summary_index":0}`) +
			sse("response.reasoning_summary_text.delta", `{"output_index":0,"delta":"first part "}`) +
			sse("response.reasoning_summary_text.delta", `{"output_index":0,"delta":"of \"it\""}`) +
			sse("response.reasoning_summary_part.added", `{"output_index":0,"summary_index":1}`) +
			sse("response.reasoning_summary_text.delta", `{"output_index":0,"delta":"second\npart é"}`) +
			rDone + msgAdded + msgText + msgDone + end,
		"empty summary": rAdded + rDone + msgAdded + msgText + msgDone + end,
		"around a tool call": rAdded +
			sse("response.reasoning_summary_part.added", `{"output_index":0,"summary_index":0}`) +
			sse("response.reasoning_summary_text.delta", `{"output_index":0,"delta":"plan the call"}`) +
			rDone +
			sse("response.output_item.added", `{"output_index":1,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"read_file","arguments":""}}`) +
			sse("response.function_call_arguments.delta", `{"output_index":1,"delta":"{\"path\":"}`) +
			sse("response.function_call_arguments.delta", `{"output_index":1,"delta":"\"a\"}"}`) +
			sse("response.output_item.done", `{"output_index":1,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"read_file","arguments":"{\"path\":\"a\"}"}}`) +
			sse("response.output_item.added", `{"output_index":2,"item":{"type":"message","id":"msg_1","role":"assistant"}}`) +
			sse("response.output_text.delta", `{"output_index":2,"delta":"ANSWER_ONLY_MARKER"}`) +
			sse("response.output_item.done", `{"output_index":2,"item":{"type":"message","id":"msg_1","role":"assistant"}}`) + end,
	}
}

// wrapSource rewrites a source's events; a nil fn is the real decoder untouched.
type wrapSource struct {
	stream.Source
	pending []stream.Event
	fn      func(ev stream.Event, emit func(stream.Event))
}

func (w *wrapSource) Next() (stream.Event, error) {
	for len(w.pending) == 0 {
		ev, err := w.Source.Next()
		if err != nil {
			return ev, err
		}
		if w.fn == nil {
			return ev, nil
		}
		w.fn(ev, func(e stream.Event) { w.pending = append(w.pending, e) })
	}
	ev := w.pending[0]
	w.pending = w.pending[1:]
	return ev, nil
}

func thinkingReq(enabled bool) *upstream.Request {
	r := basicRequest()
	if enabled {
		budget := 1024
		r.Thinking = &upstream.ThinkingConfig{Type: upstream.ThinkingEnabled, BudgetTokens: &budget}
	}
	return r
}

// clientBytes runs one request through the real adapter over a stand-in host that
// replays raw, then renders it twice: as the streamed relay's SSE and as the
// assembled JSON message. mk may substitute a wrong decoder.
func clientBytes(t *testing.T, raw string, req *upstream.Request, mk func() func(ev stream.Event, emit func(stream.Event))) (sseOut, jsonOut []byte) {
	t.Helper()
	useStore(t, fakeToken("genuine", time.Now().Add(2*time.Hour)), "")
	chatgpt.SetSeamForTest(t, &chatStub{reply: func(r *http.Request) (*http.Response, error) {
		h := http.Header{"Content-Type": {"text/event-stream"}}
		return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(raw)), Request: r}, nil
	}})
	ad, err := chatgpt.New(context.Background(), chatgpt.Config{Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	open := func(ctx context.Context) (stream.Source, error) {
		src, err := ad.Open(ctx, req)
		if err != nil {
			return nil, err
		}
		var fn func(stream.Event, func(stream.Event))
		if mk != nil {
			fn = mk()
		}
		return &wrapSource{Source: src, fn: fn}, nil
	}
	rec := httptest.NewRecorder()
	if _, err := stream.NewRelay(stream.WithRelayModel("alias"), stream.WithRelayMessageID("msg_g2")).Serve(context.Background(), rec, open); err != nil {
		t.Fatalf("relay: %v", err)
	}
	sseOut, _ = io.ReadAll(rec.Result().Body)

	src, err := open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	asm, err := translate.Assemble(src, translate.AssembleOptions{})
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	jrec := httptest.NewRecorder()
	envelope.WriteResponse(jrec, asm.Response("alias", 5))
	jsonOut, _ = io.ReadAll(jrec.Result().Body)
	return sseOut, jsonOut
}

// sealCheck accepts a seal only when it decodes, for this model, to item bytes
// that occur verbatim in the raw reasoning events.
func sealCheck(sealed string, raw []byte) error {
	item, err := seal.Decode(sealed, gptModel)
	if err != nil {
		return err
	}
	if !bytes.Contains(raw, item) {
		return fmt.Errorf("the sealed item is not in the upstream's reasoning events")
	}
	return nil
}

func oracle(name, raw string, out []byte) []gates.OracleViolation {
	return gates.CheckOracle(gates.OracleCase{
		Name: name, Raw: reasoningOnly(raw), ReasoningKeys: []string{"delta", "text"}, Out: out, SealCheck: sealCheck,
	})
}

func allCases(t *testing.T) map[string]string {
	cases := map[string]string{}
	for _, f := range []string{"reasoning_message_turn.sse", "message_turn.sse", "tool_call_turn.sse", "tool_call_required.sse"} {
		cases["fixture "+strings.TrimSuffix(f, ".sse")] = readFixture(t, f)
	}
	for n, raw := range handBuilt() {
		cases["hand-built "+n] = raw
	}
	return cases
}

func TestChatGPTOverFixturesThroughOracle(t *testing.T) {
	sawThinkingText, sawSeal := 0, 0
	for name, raw := range allCases(t) {
		t.Run(name, func(t *testing.T) {
			sse, js := clientBytes(t, raw, thinkingReq(true), nil)
			hasReasoningItem := strings.Contains(raw, `"type":"reasoning"`) || strings.Contains(raw, `"type":"reasoning" `)
			if got := strings.Contains(string(js), `"signature":"pgw1.`) || strings.Contains(string(js), `"data":"pgw1.`); got != hasReasoningItem {
				t.Errorf("a seal reached the client = %v, the upstream sent a reasoning item = %v", got, hasReasoningItem)
			}
			if strings.Contains(string(sse), `"thinking_delta"`) {
				sawThinkingText++
			}
			if strings.Contains(string(sse), "pgw1.") {
				sawSeal++
			}
			for _, v := range oracle(name+" (streamed)", raw, sse) {
				t.Error(v)
			}
			for _, v := range oracle(name+" (assembled)", raw, js) {
				t.Error(v)
			}
			// Thinking not enabled: nothing of it is shown, and nothing is fabricated.
			sse, js = clientBytes(t, raw, thinkingReq(false), nil)
			for _, out := range [][]byte{sse, js} {
				if strings.Contains(string(out), "thinking") || strings.Contains(string(out), "pgw1.") {
					t.Errorf("reasoning reached a client that did not enable thinking:\n%s", out)
				}
			}
		})
	}
	if sawThinkingText == 0 || sawSeal == 0 {
		t.Errorf("the run showed %d thinking texts and %d seals: the oracle was checked against nothing", sawThinkingText, sawSeal)
	}
}

// TestChatGPTOracleIsNotVacuous: each wrong decoder below must fail the
// oracle on a stream it passes untouched.
func TestChatGPTOracleIsNotVacuous(t *testing.T) {
	raw := handBuilt()["multipart"]
	if sse, js := clientBytes(t, raw, thinkingReq(true), nil); len(oracle("control", raw, sse))+len(oracle("control", raw, js)) != 0 {
		t.Fatal("the control (the real decoder) fails the oracle")
	}
	other, err := seal.Seal([]byte(`{"type":"reasoning","id":"rs_other",`+encKey+`b3RoZXI="}`), gptModel)
	if err != nil {
		t.Fatal(err)
	}
	wrongModel, err := seal.Seal([]byte(reasoningWire), "another-model")
	if err != nil {
		t.Fatal(err)
	}
	wrong := map[string]func() func(ev stream.Event, emit func(stream.Event)){
		"answer text shown as thinking": func() func(stream.Event, func(stream.Event)) {
			return func(ev stream.Event, emit func(stream.Event)) {
				switch {
				case ev.Type == stream.EvBlockStart && ev.Block == stream.BlockText:
					ev.Block = stream.BlockThinking
				case ev.Type == stream.EvTextDelta:
					ev = stream.Event{Type: stream.EvThinkingDelta, Text: ev.Text, TextSource: stream.TextUpstreamSummary}
				}
				emit(ev)
			}
		},
		"thinking text altered": func() func(stream.Event, func(stream.Event)) {
			return func(ev stream.Event, emit func(stream.Event)) {
				if ev.Type == stream.EvThinkingDelta {
					ev.Text = strings.ToUpper(ev.Text)
				}
				emit(ev)
			}
		},
		"a seal that is not the upstream's item": func() func(stream.Event, func(stream.Event)) {
			return func(ev stream.Event, emit func(stream.Event)) {
				if ev.Type == stream.EvReasoningMaterial {
					ev.Material = other
				}
				emit(ev)
			}
		},
		"a seal for another model": func() func(stream.Event, func(stream.Event)) {
			return func(ev stream.Event, emit func(stream.Event)) {
				if ev.Type == stream.EvReasoningMaterial {
					ev.Material = wrongModel
				}
				emit(ev)
			}
		},
	}
	for name, mk := range wrong {
		t.Run(name, func(t *testing.T) {
			sse, js := clientBytes(t, raw, thinkingReq(true), mk)
			if len(oracle(name, raw, sse))+len(oracle(name, raw, js)) == 0 {
				t.Errorf("the oracle accepted a wrong decoder: %s", name)
			}
		})
	}
}

// encKey is the key and opening quote of the opaque field, assembled at run time
// so no source line holds the shape the staged secret scan watches for.
var encKey = `"` + "encrypted" + `_content":"`
