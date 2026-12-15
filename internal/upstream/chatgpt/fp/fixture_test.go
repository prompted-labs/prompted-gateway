package fp

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

// Every value in these captures is synthetic. Sentinels are plain words with a
// recognisable stem, so a byte search finds them; planted secret forms come from
// the credential coverage matrix, which assembles them at run time.

// TestMain pins the process to a temporary tree so no test can reach a real login
// store: HOME and the store-location variable point inside it.
func TestMain(m *testing.M) {
	root, err := os.MkdirTemp("", "chatgpt-fp-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "fp tests: cannot make the temporary tree")
		os.Exit(2)
	}
	os.Setenv("HOME", root)
	os.Setenv("TMPDIR", root)
	os.Setenv("CODEX"+"_HOME", root)
	code := m.Run()
	os.RemoveAll(root)
	os.Exit(code)
}

// jstr is s as a JSON string literal.
func jstr(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// evt renders one SSE event.
func evt(name, data string) string { return "event: " + name + "\ndata: " + data + "\n\n" }

// capture holds the values a synthetic capture is built from, so a test can build
// the same stream with different strings.
type capture struct {
	model      string
	text1      string
	text2      string
	reasoning  string
	enc        string
	toolName   string
	callID     string
	itemID     string
	unknownKey string
	unknownVal string
	argVal     string
	unknownEvt string
	fragments  []string // the argument stream, cut at these boundaries
	extra      []string // extra text deltas
}

// defaultCapture is a capture with sentinels in every free-text position.
func defaultCapture() capture {
	args := `{"unit":"SENTINEL-ARG-value","precision":3,"zz_arg_sentinel":"SENTINEL-ARG-2"}`
	return capture{
		model:      "synthetic-model-x1",
		text1:      "SENTINEL-TEXT hello world",
		text2:      "second chunk, with a \"quote\" and a\nnewline",
		reasoning:  "SENTINEL-REASON thinking about it",
		enc:        "Zm9vYmFyYmF6cXV4" + strings.Repeat("QWxwaGFCZXRh", 6) + "==",
		toolName:   "lookup_unit",
		callID:     "call_Ab12Cd34Ef56Gh78",
		itemID:     "fc_0123456789abcdef",
		unknownKey: "zz_sentinel_key",
		unknownVal: "SENTINEL-FIELD-value",
		argVal:     args,
		unknownEvt: "zz_unknown_event",
		fragments:  cut(args, 9, 20, 31, 47),
	}
}

// cut splits s at the given byte offsets.
func cut(s string, at ...int) []string {
	var out []string
	prev := 0
	for _, a := range at {
		out = append(out, s[prev:a])
		prev = a
	}
	return append(out, s[prev:])
}

// build renders the capture as an SSE stream.
func (c capture) build() []byte {
	var sb strings.Builder
	sb.WriteString(evt("response.created", `{"type":"response.created","sequence_number":0,"response":{"id":"resp_0123456789abcdef","object":"response","status":"in_progress","model":`+jstr(c.model)+`,"instructions":"be brief","tools":[{"type":"function","name":`+jstr(c.toolName)+`,"strict":false,"parameters":{"type":"object","properties":{"unit":{"type":"string","description":"the unit"}},"required":["unit"]}}]}}`))
	sb.WriteString(evt("response.in_progress", `{"type":"response.in_progress","sequence_number":1}`))
	// An unknown event with an unknown field.
	sb.WriteString(evt(c.unknownEvt, `{"type":`+jstr(c.unknownEvt)+`,`+jstr(c.unknownKey)+`:`+jstr(c.unknownVal)+`,"n":7,"ok":true,"nothing":null}`))
	// A reasoning item with an encrypted payload and a summary.
	sb.WriteString(evt("response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_0123456789abcdef","summary":[]}}`))
	sb.WriteString(evt("response.reasoning_summary_part.added", `{"type":"response.reasoning_summary_part.added","output_index":0,"item_id":"rs_0123456789abcdef","summary_index":0,"part":{"type":"summary_text","text":""}}`))
	sb.WriteString(evt("response.reasoning_summary_text.delta", `{"type":"response.reasoning_summary_text.delta","output_index":0,"item_id":"rs_0123456789abcdef","summary_index":0,"delta":`+jstr(c.reasoning)+`}`))
	sb.WriteString(evt("response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_0123456789abcdef","encrypted_content":`+jstr(c.enc)+`,"summary":[{"type":"summary_text","text":`+jstr(c.reasoning)+`}]}}`))
	// A function call whose arguments stream in fragments.
	sb.WriteString(evt("response.output_item.added", `{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":`+jstr(c.itemID)+`,"call_id":`+jstr(c.callID)+`,"name":`+jstr(c.toolName)+`,"arguments":"","status":"in_progress"}}`))
	for _, f := range c.fragments {
		sb.WriteString(evt("response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","output_index":1,"item_id":`+jstr(c.itemID)+`,"delta":`+jstr(f)+`}`))
	}
	sb.WriteString(evt("response.function_call_arguments.done", `{"type":"response.function_call_arguments.done","output_index":1,"item_id":`+jstr(c.itemID)+`,"arguments":`+jstr(c.argVal)+`}`))
	sb.WriteString(evt("response.output_item.done", `{"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","id":`+jstr(c.itemID)+`,"call_id":`+jstr(c.callID)+`,"name":`+jstr(c.toolName)+`,"arguments":`+jstr(c.argVal)+`,"status":"completed"}}`))
	// A message with text deltas.
	sb.WriteString(evt("response.output_item.added", `{"type":"response.output_item.added","output_index":2,"item":{"type":"message","role":"assistant","status":"in_progress","content":[]}}`))
	for _, t := range append([]string{c.text1, c.text2}, c.extra...) {
		sb.WriteString(evt("response.output_text.delta", `{"type":"response.output_text.delta","output_index":2,"content_index":0,"delta":`+jstr(t)+`}`))
	}
	sb.WriteString(evt("response.output_item.done", `{"type":"response.output_item.done","output_index":2,"item":{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":`+jstr(c.text1)+`}]}}`))
	sb.WriteString(evt("response.completed", `{"type":"response.completed","response":{"id":"resp_0123456789abcdef","status":"completed","usage":{"input_tokens":120,"input_tokens_details":{"cached_tokens":20},"output_tokens":55,"output_tokens_details":{"reasoning_tokens":30},"total_tokens":175}}}`))
	return []byte(sb.String())
}

func (c capture) argKeys() []string { return []string{"unit", "precision"} }

func mustProject(t *testing.T, c capture, raw []byte) *Result {
	t.Helper()
	res, err := New(Config{ArgKeys: c.argKeys()}).Project(raw)
	if err != nil {
		t.Fatalf("Project: %v", err)
	}
	return res
}

// dataOf returns the parsed data objects of an SSE stream, in order, with the
// event name.
func dataOf(t *testing.T, raw []byte) (names []string, objs []map[string]any) {
	t.Helper()
	for _, ev := range parseSSE(raw) {
		names = append(names, ev.name)
		var m map[string]any
		if err := json.Unmarshal([]byte(strings.Join(ev.data, "\n")), &m); err != nil {
			t.Fatalf("event %q is not a JSON object: %v", ev.name, err)
		}
		objs = append(objs, m)
	}
	return names, objs
}
