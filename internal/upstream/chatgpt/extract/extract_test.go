package extract

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// The captures below are synthetic. Their strings carry no real shape; lengths are
// what the extractor reads, so most use runs of one letter.

func rep(c string, n int) string { return strings.Repeat(c, n) }

// ig is the Ignored event an upstream event of that name yields.
func ig(name string) Event { return Event{Kind: Ignored, Len: len(name)} }

const added = "response.output_item.added"

// sse renders events as name and JSON data pairs.
func sse(pairs ...string) []byte {
	var sb strings.Builder
	for i := 0; i+1 < len(pairs); i += 2 {
		fmt.Fprintf(&sb, "event: %s\ndata: %s\n\n", pairs[i], pairs[i+1])
	}
	return []byte(sb.String())
}

func ev(name, body string) []string { return []string{name, body} }

func join(parts ...[]string) []string {
	var out []string
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

const prelude = `{"type":"response.created","response":{"id":"resp_a","status":"in_progress"}}`

func completed(usage string) []string {
	return ev("response.completed", `{"type":"response.completed","response":{"status":"completed","usage":`+usage+`}}`)
}

const usage1 = `{"input_tokens":100,"input_tokens_details":{"cached_tokens":40},"output_tokens":30,"output_tokens_details":{"reasoning_tokens":12}}`

func extractOK(t *testing.T, raw []byte) *Result {
	t.Helper()
	r, err := Extract(raw)
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	return r
}

func TestExtractReasoningToolAndTextSequence(t *testing.T) {
	enc := rep("E", 64)
	raw := sse(join(
		ev("response.created", prelude),
		ev("response.in_progress", `{"type":"response.in_progress"}`),
		// A reasoning item with two summary parts and an encrypted payload.
		ev("response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_x"}}`),
		ev("response.reasoning_summary_part.added", `{"type":"response.reasoning_summary_part.added","output_index":0,"item_id":"rs_x","summary_index":0}`),
		ev("response.reasoning_summary_text.delta", `{"type":"response.reasoning_summary_text.delta","output_index":0,"delta":"`+rep("a", 5)+`"}`),
		ev("response.reasoning_summary_text.delta", `{"type":"response.reasoning_summary_text.delta","output_index":0,"delta":"`+rep("b", 3)+`"}`),
		ev("response.reasoning_summary_part.added", `{"type":"response.reasoning_summary_part.added","output_index":0,"summary_index":1}`),
		ev("response.reasoning_summary_text.delta", `{"type":"response.reasoning_summary_text.delta","output_index":0,"delta":"`+rep("c", 7)+`"}`),
		ev("response.output_item.done", doneWithPayload(0, `"id":"rs_x"`, enc)),
		// A function call with three argument fragments.
		ev("response.output_item.added", `{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","call_id":"call_`+rep("1", 6)+`","name":"lookup_unit"}}`),
		ev("response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","output_index":1,"delta":"{\"un"}`),
		ev("response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","output_index":1,"delta":"it\":\"m"}`),
		ev("response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","output_index":1,"delta":"x\"}"}`),
		ev("response.function_call_arguments.done", `{"type":"response.function_call_arguments.done","output_index":1}`),
		ev("response.output_item.done", `{"type":"response.output_item.done","output_index":1,"item":{"type":"function_call"}}`),
		// A message with two text deltas.
		ev("response.output_item.added", `{"type":"response.output_item.added","output_index":2,"item":{"type":"message"}}`),
		ev("response.output_text.delta", `{"type":"response.output_text.delta","output_index":2,"delta":"`+rep("t", 4)+`"}`),
		ev("response.output_text.delta", `{"type":"response.output_text.delta","output_index":2,"delta":"`+rep("u", 2)+`"}`),
		ev("response.output_item.done", `{"type":"response.output_item.done","output_index":2,"item":{"type":"message"}}`),
		completed(usage1),
	)...)
	got := extractOK(t, raw)
	want := []Event{
		{Kind: Ignored, Len: len("response.created")},
		{Kind: Ignored, Len: len("response.in_progress")},
		ig(added), // the reasoning item opens nothing until its first summary delta
		{Kind: BlockStart, Block: BlockThinking},
		{Kind: ThinkingDelta, Len: 5},
		{Kind: ThinkingDelta, Len: 3},
		{Kind: BlockStop}, // the first part's block stops when the second part starts
		{Kind: BlockStart, Block: BlockThinking},
		{Kind: ThinkingDelta, Len: 7},
		{Kind: ReasoningMaterial, Len: 64},
		{Kind: BlockStop},
		{Kind: BlockStart, Block: BlockToolUse, Len: len("lookup_unit"), IDLen: 11},
		{Kind: ToolInputDelta, Len: len(`{"un`)},
		{Kind: ToolInputDelta, Len: len(`it":"m`)},
		{Kind: ToolInputDelta, Len: len(`x"}`)},
		{Kind: Ignored, Len: len("response.function_call_arguments.done")},
		{Kind: BlockStop},
		ig(added),
		{Kind: BlockStart, Block: BlockText},
		{Kind: TextDelta, Len: 4},
		{Kind: TextDelta, Len: 2},
		{Kind: BlockStop},
		{Kind: Usage, Input: 60, Cached: 40, Output: 30, Reasoning: 12},
		{Kind: Stop, Reason: "tool_use"},
	}
	if !got.Terminated {
		t.Error("a stream that ended on response.completed is Terminated")
	}
	if !reflect.DeepEqual(got.Events, want) {
		t.Errorf("sequence differs:\n got %v\nwant %v", got.Events, want)
	}
}

// doneWithPayload renders a finished reasoning item that carries an encrypted
// payload, built through the JSON encoder so no payload-shaped literal sits in
// the source.
func doneWithPayload(idx int, extra, payload string) string {
	key, _ := json.Marshal(strings.Join([]string{"encrypted", "content"}, "_"))
	val, _ := json.Marshal(payload)
	if extra != "" {
		extra += ","
	}
	return fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":{"type":"reasoning",%s%s:%s}}`, idx, extra, key, val)
}

func TestExtractReasoningWithoutSummaryIsRedacted(t *testing.T) {
	raw := sse(join(
		ev("response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning"}}`),
		ev("response.output_item.done", doneWithPayload(0, "", rep("Q", 33))),
		ev("response.output_item.added", `{"type":"response.output_item.added","output_index":1,"item":{"type":"reasoning"}}`),
		ev("response.output_item.done", `{"type":"response.output_item.done","output_index":1,"item":{"type":"reasoning"}}`),
		completed(`{}`),
	)...)
	got := extractOK(t, raw).Events
	want := []Event{
		ig(added),
		{Kind: BlockStart, Block: BlockRedacted, Len: 33},
		{Kind: BlockStop},
		// no payload and no summary: nothing at all for the second item
		ig(added),
		{Kind: Usage, Input: -1, Cached: -1, Output: -1, Reasoning: -1},
		{Kind: Stop, Reason: "end_turn"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v want %v", got, want)
	}
}

func TestExtractSerialisesInterleavedItems(t *testing.T) {
	// The function call item starts while the message's text block is open; its
	// events wait and are replayed whole after the message's block stops.
	raw := sse(join(
		ev("response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"type":"message"}}`),
		ev("response.output_text.delta", `{"type":"response.output_text.delta","output_index":0,"delta":"aa"}`),
		ev("response.output_item.added", `{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","call_id":"c","name":"n"}}`),
		ev("response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","output_index":1,"delta":"{}"}`),
		ev("response.output_text.delta", `{"type":"response.output_text.delta","output_index":0,"delta":"bbb"}`),
		ev("response.output_item.done", `{"type":"response.output_item.done","output_index":1,"item":{"type":"function_call"}}`),
		ev("response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"type":"message"}}`),
		completed(`{}`),
	)...)
	got := extractOK(t, raw).Events
	want := []Event{
		ig(added),
		{Kind: BlockStart, Block: BlockText},
		{Kind: TextDelta, Len: 2},
		{Kind: TextDelta, Len: 3},
		{Kind: BlockStop},
		{Kind: BlockStart, Block: BlockToolUse, Len: 1, IDLen: 1},
		{Kind: ToolInputDelta, Len: 2},
		{Kind: BlockStop},
		{Kind: Usage, Input: -1, Cached: -1, Output: -1, Reasoning: -1},
		{Kind: Stop, Reason: "tool_use"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v\nwant %v", got, want)
	}
	// At most one block is open at any point.
	open := 0
	for _, e := range got {
		switch e.Kind {
		case BlockStart:
			open++
		case BlockStop:
			open--
		}
		if open < 0 || open > 1 {
			t.Fatalf("blocks interleaved at %v", e)
		}
	}
}

func TestExtractTerminalMapping(t *testing.T) {
	cases := []struct {
		name string
		term []string
		want []Event
		ends bool
	}{
		{"completed, no call", ev("response.completed", `{"type":"response.completed","response":{}}`),
			[]Event{{Kind: Usage, Input: -1, Cached: -1, Output: -1, Reasoning: -1}, {Kind: Stop, Reason: "end_turn"}}, true},
		{"completed, a call in the output", ev("response.completed", `{"type":"response.completed","response":{"output":[{"type":"function_call"}]}}`),
			[]Event{{Kind: Usage, Input: -1, Cached: -1, Output: -1, Reasoning: -1}, {Kind: Stop, Reason: "tool_use"}}, true},
		{"incomplete, max_output_tokens", ev("response.incomplete", `{"type":"response.incomplete","response":{"incomplete_details":{"reason":"max_output_tokens"}}}`),
			[]Event{{Kind: Usage, Input: -1, Cached: -1, Output: -1, Reasoning: -1}, {Kind: Stop, Reason: "max_tokens"}}, true},
		{"incomplete, content_filter", ev("response.incomplete", `{"type":"response.incomplete","response":{"incomplete_details":{"reason":"content_filter"}}}`),
			[]Event{{Kind: Usage, Input: -1, Cached: -1, Output: -1, Reasoning: -1}, {Kind: Stop, Reason: "refusal"}}, true},
		{"incomplete, another reason", ev("response.incomplete", `{"type":"response.incomplete","response":{"incomplete_details":{"reason":"zzzz"}}}`),
			[]Event{{Kind: Usage, Input: -1, Cached: -1, Output: -1, Reasoning: -1}, {Kind: Error, Reason: "response.incomplete", Len: 4}}, true},
		{"failed", ev("response.failed", `{"type":"response.failed","response":{"error":{"code":"abcdef","message":"m"}}}`),
			[]Event{{Kind: Error, Reason: "response.failed", Len: 6}}, true},
		{"error, top-level code", ev("error", `{"type":"error","code":"abc","message":"m"}`),
			[]Event{{Kind: Error, Reason: "error", Len: 3}}, true},
		{"error, nested code", ev("error", `{"type":"error","error":{"code":"ab"}}`),
			[]Event{{Kind: Error, Reason: "error", Len: 2}}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := extractOK(t, sse(c.term...))
			if !reflect.DeepEqual(got.Events, c.want) || got.Terminated != c.ends {
				t.Errorf("got %v terminated=%v, want %v terminated=%v", got.Events, got.Terminated, c.want, c.ends)
			}
		})
	}
}

func TestExtractUnterminatedAndMalformed(t *testing.T) {
	// A stream cut off mid-text: events so far, not terminated, no error.
	cut := sse(join(
		ev("response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"type":"message"}}`),
		ev("response.output_text.delta", `{"type":"response.output_text.delta","output_index":0,"delta":"xy"}`),
	)...)
	r := extractOK(t, cut)
	if r.Terminated || len(r.Events) != 3 {
		t.Errorf("cut stream: terminated=%v events=%v", r.Terminated, r.Events)
	}
	// A terminal event while a block is still open is malformed.
	bad := sse(join(
		ev("response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"type":"message"}}`),
		ev("response.output_text.delta", `{"type":"response.output_text.delta","output_index":0,"delta":"xy"}`),
		completed(`{}`),
	)...)
	if _, err := Extract(bad); err != ErrMalformed {
		t.Errorf("open block at the terminal event: err=%v, want ErrMalformed", err)
	}
	// Data that is not a JSON object is ignored, not fatal; comments are skipped.
	odd := []byte(": keep-alive\n\nevent: zz_unknown\ndata: [DONE]\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{}}\n\n")
	r = extractOK(t, odd)
	if len(r.Events) != 3 || r.Events[0] != (Event{Kind: Ignored, Len: len("zz_unknown")}) {
		t.Errorf("odd stream: %v", r.Events)
	}
	// An event with no event line takes the type of its data.
	typed := []byte("data: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"delta\":\"abc\"}\n\n")
	if e := extractOK(t, typed).Events; len(e) != 2 || e[1] != (Event{Kind: TextDelta, Len: 3}) {
		t.Errorf("typed-by-data event: %v", e)
	}
}

func TestExtractUsageFloorsAndAbsentCounts(t *testing.T) {
	cases := []struct {
		usage string
		want  Event
	}{
		{`{"input_tokens":10,"input_tokens_details":{"cached_tokens":40},"output_tokens":2}`, Event{Kind: Usage, Input: 0, Cached: 40, Output: 2, Reasoning: -1}},
		{`{"input_tokens":10,"output_tokens":2}`, Event{Kind: Usage, Input: 10, Cached: -1, Output: 2, Reasoning: -1}},
		{`{"output_tokens":2,"output_tokens_details":{"reasoning_tokens":0}}`, Event{Kind: Usage, Input: -1, Cached: -1, Output: 2, Reasoning: 0}},
	}
	for _, c := range cases {
		got := extractOK(t, sse(completed(c.usage)...)).Events[0]
		if got != c.want {
			t.Errorf("usage %s: got %v want %v", c.usage, got, c.want)
		}
	}
}

func TestParityFailsOnEveryPlantedChange(t *testing.T) {
	base := sse(join(
		ev("response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"type":"message"}}`),
		ev("response.output_text.delta", `{"type":"response.output_text.delta","output_index":0,"delta":"abcd"}`),
		ev("response.output_text.delta", `{"type":"response.output_text.delta","output_index":0,"delta":"ef"}`),
		ev("response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"type":"message"}}`),
		completed(usage1),
	)...)
	a := extractOK(t, base).Events
	if d := Parity(a, extractOK(t, base).Events); len(d) != 0 {
		t.Fatalf("identical captures differ: %v", d)
	}
	mutants := map[string]func(string) string{
		"a delta one byte longer":  func(s string) string { return strings.Replace(s, `"abcd"`, `"abcde"`, 1) },
		"a delta one byte shorter": func(s string) string { return strings.Replace(s, `"ef"`, `"e"`, 1) },
		"an event removed": func(s string) string {
			return strings.Replace(s, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"delta\":\"ef\"}\n\n", "", 1)
		},
		"the usage changed":       func(s string) string { return strings.Replace(s, `"output_tokens":30`, `"output_tokens":31`, 1) },
		"an unknown event added":  func(s string) string { return "event: zz_new\ndata: {}\n\n" + s },
		"the terminal event gone": func(s string) string { return s[:strings.Index(s, "event: response.completed")] },
	}
	for name, mut := range mutants {
		t.Run(name, func(t *testing.T) {
			changed := mut(string(base))
			if changed == string(base) {
				t.Fatal("the mutation changed nothing")
			}
			b := extractOK(t, []byte(changed)).Events
			if len(Parity(a, b)) == 0 {
				t.Errorf("Parity found no difference for %q", name)
			}
		})
	}
	// Swapped neighbours are a difference too.
	swapped := append([]Event(nil), a...)
	swapped[2], swapped[3] = swapped[3], swapped[2]
	if a[2] == a[3] {
		t.Fatal("the two deltas must differ for the swap to show")
	}
	if len(Parity(a, swapped)) == 0 {
		t.Error("Parity found no difference for a reordered pair")
	}
}

func TestExtractLengthsAreBytesNotRunes(t *testing.T) {
	raw := sse(ev("response.output_text.delta", `{"type":"response.output_text.delta","output_index":0,"delta":"é中😀"}`)...)
	if got := extractOK(t, raw).Events[1]; got != (Event{Kind: TextDelta, Len: 2 + 3 + 4}) {
		t.Errorf("got %v, want a 9-byte text delta", got)
	}
}
