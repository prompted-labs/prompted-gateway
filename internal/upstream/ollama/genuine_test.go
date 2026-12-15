package ollama

import (
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/envelope"
	"github.com/prompted-labs/prompted-gateway/internal/gates"
	"github.com/prompted-labs/prompted-gateway/internal/stream"
	"github.com/prompted-labs/prompted-gateway/internal/translate"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// Genuine-thinking check for the Ollama upstream: the real decoder and the real relay and assemble
// paths run over the committed fixtures and over hand-built streams, and the
// client-visible bytes of each go through the genuine-thinking oracle
// (internal/gates). A second test proves the oracle is not vacuous: three wrong decoders
// (test-only, in this file) must each fail it.

// reasoningKeys names the raw JSON key that carries Ollama's reasoning text.
var reasoningKeys = []string{"thinking"}

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func thinkingReq(enabled bool) *upstream.Request {
	r := reqFor("m", 5)
	if enabled {
		budget := 1024
		r.Thinking = &upstream.ThinkingConfig{Type: upstream.ThinkingEnabled, BudgetTokens: &budget}
	}
	return r
}

// wrap rewrites a source's events; nil means the real decoder untouched.
type wrapSource struct {
	stream.Source
	pending []stream.Event
	fn      func(ev stream.Event, emit func(stream.Event)) // called for each real event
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

// clientBytes runs one request through the real adapter over a daemon that
// replays raw, then renders it twice: as the streamed relay's SSE and as the
// assembled JSON message. wrap may substitute a wrong decoder.
func clientBytes(t *testing.T, raw string, req *upstream.Request, mk func() func(ev stream.Event, emit func(stream.Event))) (sseOut, jsonOut []byte) {
	t.Helper()
	d := newDaemon(t)
	d.setInfer(sseHandler(raw))
	a, _, _ := daemonAdapter(t, d, nil)
	open := func(ctx context.Context) (stream.Source, error) {
		src, err := a.Open(ctx, req)
		if err != nil {
			return nil, err
		}
		var fn func(stream.Event, func(stream.Event))
		if mk != nil {
			fn = mk() // each run of the decoder gets its own rewrite state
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

func oracle(name string, raw string, out []byte) []gates.OracleViolation {
	return gates.CheckOracle(gates.OracleCase{Name: name, Raw: []byte(raw), ReasoningKeys: reasoningKeys, Out: out})
}

// handBuilt streams cover the shapes the captured fixtures do not: more than one
// thinking block (multi-part), an empty thinking block, and thinking interleaved
// with a tool call and text.
func handBuilt() map[string]string {
	usage := msgDelta("end_turn", `{"input_tokens":9,"output_tokens":6}`)
	return map[string]string{
		"multipart": msgStart() + thinkStart(0) + thinkDelta(0, "first part ") + thinkDelta(0, `of "it"`) + blockStop(0) +
			textStart(1) + textDelta(1, "ANSWER_ONLY_MARKER") + blockStop(1) +
			thinkStart(2) + thinkDelta(2, "second\npart é") + blockStop(2) + usage + msgStop(),
		"empty": msgStart() + thinkStart(0) + blockStop(0) + textStart(1) + textDelta(1, "ANSWER_ONLY_MARKER") + blockStop(1) + usage + msgStop(),
		"interleaved": msgStart() + thinkStart(0) + thinkDelta(0, "plan the call") + blockStop(0) +
			toolStart(1, "call_1", "add") + jsonDelta(1, `{"a":1,`) + jsonDelta(1, `"b":2}`) + blockStop(1) +
			thinkStart(2) + thinkDelta(2, "after the call") + blockStop(2) +
			textStart(3) + textDelta(3, "ANSWER_ONLY_MARKER") + blockStop(3) +
			msgDelta("tool_use", `{"input_tokens":9,"output_tokens":6}`) + msgStop(),
	}
}

func TestOllamaOverFixturesThroughOracle(t *testing.T) {
	cases := map[string]string{
		"fixture thinking_on":          fixture(t, "thinking_on.sse"),
		"fixture thinking_unsolicited": fixture(t, "thinking_unsolicited.sse"),
		"fixture thinking_tool":        fixture(t, "thinking_tool.sse"),
		"fixture max_tokens":           fixture(t, "max_tokens.sse"),
	}
	for name, raw := range handBuilt() {
		cases["hand-built "+name] = raw
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			// Thinking enabled: the client sees thinking, and every byte of it is
			// the upstream's.
			sse, js := clientBytes(t, raw, thinkingReq(true), nil)
			wantThinking := strings.Contains(raw, `"thinking_delta"`)
			if got := strings.Contains(string(sse), `"thinking_delta"`); got != wantThinking {
				t.Errorf("streamed thinking present = %v, upstream sent it = %v", got, wantThinking)
			}
			if got := strings.Contains(string(js), `"type":"thinking"`); got != wantThinking && name != "hand-built empty" {
				t.Errorf("assembled thinking present = %v, upstream sent it = %v", got, wantThinking)
			}
			for _, v := range oracle(name+" (streamed)", raw, sse) {
				t.Error(v)
			}
			for _, v := range oracle(name+" (assembled)", raw, js) {
				t.Error(v)
			}
			// Thinking not enabled: nothing is shown, and nothing is fabricated.
			sse, js = clientBytes(t, raw, thinkingReq(false), nil)
			for _, out := range [][]byte{sse, js} {
				if strings.Contains(string(out), `thinking`) {
					t.Errorf("thinking reached a client that did not enable it:\n%s", out)
				}
			}
		})
	}
}

// TestOfflineReplayDropsUnsignedThinking is the offline half of the replay check: a
// replayed Ollama thinking block has no seal and is removed from the request body
// the daemon receives, whatever the thinking text is.
func TestOfflineReplayDropsUnsignedThinking(t *testing.T) {
	d := newDaemon(t)
	req := reqFor("m", 5)
	req.Messages = []upstream.Message{
		{Role: upstream.RoleUser, Content: []upstream.Block{{Type: upstream.BlockText, Text: "first question"}}},
		{Role: upstream.RoleAssistant, Content: []upstream.Block{
			{Type: upstream.BlockThinking, Thinking: "REPLAYED-THINKING-MARKER"},
			{Type: upstream.BlockText, Text: "first answer"},
		}},
		{Role: upstream.RoleUser, Content: []upstream.Block{{Type: upstream.BlockText, Text: "second question"}}},
	}
	a, _, _ := daemonAdapter(t, d, nil)
	openOK(t, a, req)
	body := d.lastBody(t)
	if strings.Contains(body, "REPLAYED-THINKING-MARKER") || strings.Contains(body, `"thinking"`) {
		t.Fatalf("replayed thinking reached the daemon: %s", body)
	}
	if !strings.Contains(body, "first answer") || !strings.Contains(body, "second question") {
		t.Fatalf("the surrounding turns must survive: %s", body)
	}
	var m map[string]any
	if json.Unmarshal([]byte(body), &m) != nil {
		t.Fatal("the daemon body is not JSON")
	}
}

// ---- the oracle is not vacuous ----

// wrongDecoders are test-only fabrication paths. Each rewrites the real decoder's
// events the way a faulty decoder might, and the oracle must fail every one of them.
func wrongDecoders() map[string]func() func(stream.Event, func(stream.Event)) {
	return map[string]func() func(stream.Event, func(stream.Event)){
		// A synthesized seal: a signature value the upstream never produced. Each
		// run gets its own state, so the streamed and assembled runs both see it.
		"synthesized seal": func() func(stream.Event, func(stream.Event)) {
			sawThinking, sealed := false, false
			return func(ev stream.Event, emit func(stream.Event)) {
				sawThinking = sawThinking || ev.Type == stream.EvThinkingDelta
				if ev.Type == stream.EvBlockStop && sawThinking && !sealed {
					sealed = true
					emit(stream.Event{Type: stream.EvReasoningMaterial, Material: stream.SealedMaterial("c3ludGhlc2l6ZWQ=")})
				}
				emit(ev)
			}
		},
		// Synthesized thinking text: same length, text the upstream never sent.
		"synthesized text": func() func(stream.Event, func(stream.Event)) {
			return func(ev stream.Event, emit func(stream.Event)) {
				if ev.Type == stream.EvThinkingDelta {
					ev.Text = strings.Repeat("Z", len(ev.Text))
				}
				emit(ev)
			}
		},
		// A non-reasoning upstream string placed in a thinking block: the answer
		// text's own bytes, shown as if they were reasoning.
		"answer text as thinking": func() func(stream.Event, func(stream.Event)) {
			return func(ev stream.Event, emit func(stream.Event)) {
				if ev.Type == stream.EvThinkingDelta {
					ev.Text = "ANSWER_ONLY_MARKER"
				}
				emit(ev)
			}
		},
	}
}

func TestOracleIsNotVacuous(t *testing.T) {
	raw := handBuilt()["multipart"]
	// The control: the real decoder passes the same input.
	sse, js := clientBytes(t, raw, thinkingReq(true), nil)
	if vs := append(oracle("control", raw, sse), oracle("control", raw, js)...); len(vs) != 0 {
		t.Fatalf("the control run fails the oracle: %v", vs)
	}
	for name, mk := range wrongDecoders() {
		t.Run(name, func(t *testing.T) {
			sse, js := clientBytes(t, raw, thinkingReq(true), mk)
			vs := oracle("fabricated "+name+" (streamed)", raw, sse)
			if len(vs) == 0 {
				t.Fatalf("the oracle passed a fabricated path: %s", sse)
			}
			for _, v := range vs {
				if v.Line < 1 || v.Case == "" {
					t.Errorf("a violation must name the case and the line: %+v", v)
				}
			}
			t.Logf("%-24s streamed: %d violation(s); first: %s", name, len(vs), vs[0])
			jv := oracle("fabricated "+name+" (assembled)", raw, js)
			if len(jv) == 0 {
				t.Fatalf("the oracle passed the assembled form of %s: %s", name, js)
			}
			t.Logf("%-24s assembled: %d violation(s); first: %s", name, len(jv), jv[0])
		})
	}
}
