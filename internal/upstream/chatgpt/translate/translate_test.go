package translate

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/upstream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/seal"
)

const testModel = "synth-model-1"

// ---- helpers -------------------------------------------------------------

func txt(s string) upstream.Block { return upstream.Block{Type: upstream.BlockText, Text: s} }

func user(bs ...upstream.Block) upstream.Message {
	return upstream.Message{Role: upstream.RoleUser, Content: bs}
}

func asst(bs ...upstream.Block) upstream.Message {
	return upstream.Message{Role: upstream.RoleAssistant, Content: bs}
}

func sysMsg(bs ...upstream.Block) upstream.Message {
	return upstream.Message{Role: upstream.RoleSystem, Content: bs}
}

func simple(msgs ...upstream.Message) *upstream.Request {
	return &upstream.Request{Messages: msgs}
}

func img(media, data string) upstream.Block {
	return upstream.Block{Type: upstream.BlockImage, Source: &upstream.MediaSource{Kind: upstream.SourceBase64, MediaType: media, Data: data}}
}

func toolUse(id, name, input string) upstream.Block {
	b := upstream.Block{Type: upstream.BlockToolUse, ID: id, Name: name}
	if input != "" {
		b.Input = json.RawMessage(input)
	}
	return b
}

func toolResult(id string, isErr bool, content ...upstream.Block) upstream.Block {
	return upstream.Block{Type: upstream.BlockToolResult, ToolUseID: id, Content: content, IsError: isErr}
}

func build(t *testing.T, req *upstream.Request, opt Options) Result {
	t.Helper()
	if opt.Model == "" {
		opt.Model = testModel
	}
	res, err := Build(req, opt)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if !json.Valid(res.Body) {
		t.Fatalf("body is not valid JSON: %s", res.Body)
	}
	return res
}

func parse(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return m
}

func inputOf(t *testing.T, body []byte) []any {
	t.Helper()
	in, ok := parse(t, body)["input"].([]any)
	if !ok {
		t.Fatalf("no input array in %s", body)
	}
	return in
}

// wantJSON compares a parsed value with the expected JSON text.
func wantJSON(t *testing.T, got any, want string) {
	t.Helper()
	var w any
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("bad expectation %s: %v", want, err)
	}
	if !reflect.DeepEqual(got, w) {
		g, _ := json.Marshal(got)
		t.Fatalf("got  %s\nwant %s", g, want)
	}
}

func sealed(t *testing.T, item, model string) string {
	t.Helper()
	enc, err := seal.Encode([]byte(item), model)
	if err != nil {
		t.Fatalf("seal.Encode: %v", err)
	}
	return enc
}

func reasoningItem(id string) string {
	return `{"id":"` + id + `","type":"reasoning","summary":[{"type":"summary_text","text":"s"}],"encrypted_content":"U1lOVEhFVElD-synthetic"}`
}

func wantMsgID(t *testing.T, err error, id upstream.MessageID) {
	t.Helper()
	ue, ok := err.(*upstream.Error)
	if !ok || ue == nil {
		t.Fatalf("error %v (%T) is not an *upstream.Error", err, err)
	}
	if ue.MessageID() != id {
		t.Fatalf("message id %q, want %q", ue.MessageID(), id)
	}
}

// ---- the exact body ------------------------------------------------------

func TestMinimalBodyIsExactBytes(t *testing.T) {
	res := build(t, simple(user(txt("hi <b> & you"))), Options{})
	want := `{"model":"synth-model-1","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi <b> & you"}]}],"store":false,"stream":true}`
	if string(res.Body) != want {
		t.Fatalf("got  %s\nwant %s", res.Body, want)
	}
	if len(res.ReasoningInputs) != 0 || res.DroppedReasoning != 0 {
		t.Fatalf("unexpected reasoning accounting: %+v", res)
	}
}

func TestStoreFalseStreamTrueAlways(t *testing.T) {
	for name, req := range map[string]*upstream.Request{
		"empty":    {},
		"stream":   {Stream: true, Messages: []upstream.Message{user(txt("x"))}},
		"nostream": {Stream: false, Messages: []upstream.Message{user(txt("x"))}},
	} {
		m := parse(t, build(t, req, Options{}).Body)
		if m["store"] != false || m["stream"] != true {
			t.Errorf("%s: store=%v stream=%v", name, m["store"], m["stream"])
		}
	}
	if in := inputOf(t, build(t, &upstream.Request{}, Options{}).Body); len(in) != 0 {
		t.Fatalf("empty history should give an empty input, got %v", in)
	}
}

// ---- per-field dispositions ------------------------------------

func TestFieldDispositionRows(t *testing.T) {
	budget := 10000
	cases := []struct {
		name  string
		req   *upstream.Request
		input string // expected "input" array
		extra string // expected object of other top-level keys, merged
	}{
		{"user text",
			simple(user(txt("a"), txt("b"))),
			`[{"type":"message","role":"user","content":[{"type":"input_text","text":"a"},{"type":"input_text","text":"b"}]}]`, `{}`},
		{"assistant text, consecutive blocks one item",
			simple(user(txt("q")), asst(txt("a"), txt("b"))),
			`[{"type":"message","role":"user","content":[{"type":"input_text","text":"q"}]},
			  {"type":"message","role":"assistant","content":[{"type":"output_text","text":"a"},{"type":"output_text","text":"b"}]}]`, `{}`},
		{"base64 image",
			simple(user(txt("see"), img("image/png", "QUJD"))),
			`[{"type":"message","role":"user","content":[{"type":"input_text","text":"see"},{"type":"input_image","image_url":"data:image/png;base64,QUJD"}]}]`, `{}`},
		{"text document",
			simple(user(upstream.Block{Type: upstream.BlockDocument, Source: &upstream.MediaSource{Kind: upstream.SourceText, MediaType: "text/plain", Text: "doc text"}})),
			`[{"type":"message","role":"user","content":[{"type":"input_text","text":"doc text"}]}]`, `{}`},
		{"tool_use then tool_result string",
			simple(asst(toolUse("call_1", "run", `{"a": 1}`)), user(toolResult("call_1", false, txt("done")))),
			`[{"type":"function_call","call_id":"call_1","name":"run","arguments":"{\"a\":1}"},
			  {"type":"function_call_output","call_id":"call_1","output":"done"}]`, `{}`},
		{"tool_use empty input",
			simple(asst(toolUse("c", "n", ""))),
			`[{"type":"function_call","call_id":"c","name":"n","arguments":"{}"}]`, `{}`},
		{"tool_result array content text parts joined",
			simple(user(toolResult("c", false, txt("l1"), txt("l2")))),
			`[{"type":"function_call_output","call_id":"c","output":"l1\nl2"}]`, `{}`},
		{"tool_result is_error content unchanged",
			simple(user(toolResult("c", true, txt("boom")))),
			`[{"type":"function_call_output","call_id":"c","output":"boom"}]`, `{}`},
		{"tool_result empty content",
			simple(user(toolResult("c", false))),
			`[{"type":"function_call_output","call_id":"c","output":""}]`, `{}`},
		{"assistant prefill trailing",
			simple(user(txt("q")), asst(txt("The answer is"))),
			`[{"type":"message","role":"user","content":[{"type":"input_text","text":"q"}]},
			  {"type":"message","role":"assistant","content":[{"type":"output_text","text":"The answer is"}]}]`, `{}`},
		{"thinking disabled, no reasoning params",
			&upstream.Request{Messages: []upstream.Message{user(txt("q"))}, Thinking: &upstream.ThinkingConfig{Type: upstream.ThinkingDisabled}},
			`[{"type":"message","role":"user","content":[{"type":"input_text","text":"q"}]}]`, `{}`},
		{"thinking enabled with budget",
			&upstream.Request{Messages: []upstream.Message{user(txt("q"))}, Thinking: &upstream.ThinkingConfig{Type: upstream.ThinkingEnabled, BudgetTokens: &budget}},
			`[{"type":"message","role":"user","content":[{"type":"input_text","text":"q"}]}]`,
			`{"reasoning":{"effort":"medium","summary":"auto"},"include":["reasoning.encrypted_content"]}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := parse(t, build(t, c.req, Options{}).Body)
			wantJSON(t, m["input"], c.input)
			want := map[string]any{"model": testModel, "input": m["input"], "store": false, "stream": true}
			var extra map[string]any
			if err := json.Unmarshal([]byte(c.extra), &extra); err != nil {
				t.Fatal(err)
			}
			for k, v := range extra {
				want[k] = v
			}
			if !reflect.DeepEqual(m, want) {
				t.Fatalf("top-level keys differ:\ngot  %v\nwant %v", m, want)
			}
		})
	}
}

func TestToolUseIDVerbatimAndNoItemID(t *testing.T) {
	res := build(t, simple(asst(toolUse("toolu_01AbC-xyz_9", "n", `{}`))), Options{})
	in := inputOf(t, res.Body)
	fc := in[0].(map[string]any)
	if fc["call_id"] != "toolu_01AbC-xyz_9" {
		t.Fatalf("call_id changed: %v", fc["call_id"])
	}
	if _, has := fc["id"]; has {
		t.Fatal("function_call item must not carry an id")
	}
}

func TestToolUseArgumentsHandling(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", `{}`},
		{"null", `{}`},
		{"  \n ", `{}`},
		{"{}", `{}`},
		{"{\n  \"a\" : [1, 2],\n  \"b\": \"x<y>&z\"\n}", `{"a":[1,2],"b":"x<y>&z"}`},
	}
	for _, c := range cases {
		b := upstream.Block{Type: upstream.BlockToolUse, ID: "c", Name: "n"}
		if c.in != "" {
			b.Input = json.RawMessage(c.in)
		}
		res := build(t, simple(asst(b)), Options{})
		fc := inputOf(t, res.Body)[0].(map[string]any)
		if fc["arguments"] != c.want {
			t.Errorf("input %q: arguments %q, want %q", c.in, fc["arguments"], c.want)
		}
	}
	// HTML characters stay unescaped in the raw body bytes.
	res := build(t, simple(asst(toolUse("c", "n", `{"b":"x<y>&z"}`))), Options{})
	if !strings.Contains(string(res.Body), `x<y>&z`) {
		t.Fatalf("html characters were escaped: %s", res.Body)
	}
}

func TestToolResultMixedMessageOrdering(t *testing.T) {
	req := simple(
		asst(toolUse("c1", "a", `{}`), toolUse("c2", "b", `{}`)),
		user(txt("before"), toolResult("c1", false, txt("r1")), img("image/png", "QUJD"), toolResult("c2", true, txt("r2")), txt("after")),
	)
	in := inputOf(t, build(t, req, Options{}).Body)
	wantJSON(t, in[2:], `[
		{"type":"function_call_output","call_id":"c1","output":"r1"},
		{"type":"function_call_output","call_id":"c2","output":"r2"},
		{"type":"message","role":"user","content":[
			{"type":"input_text","text":"before"},
			{"type":"input_image","image_url":"data:image/png;base64,QUJD"},
			{"type":"input_text","text":"after"}]}]`)
	// Only tool results: no user message.
	in = inputOf(t, build(t, simple(user(toolResult("c1", false, txt("r")))), Options{}).Body)
	if len(in) != 1 {
		t.Fatalf("a user message of only tool results must not add a message item: %v", in)
	}
}

// ---- system, instructions and developer items -------------------

func TestSystemToInstructionsAndInlineSystemToDeveloper(t *testing.T) {
	req := simple(
		user(txt("u1")),
		sysMsg(txt("inline rule")),
		asst(txt("a1")),
		user(txt("u2")),
	)
	req.System = upstream.System{Blocks: []upstream.Block{txt("top one"), txt("top two")}}
	m := parse(t, build(t, req, Options{}).Body)
	if m["instructions"] != "top one\n\ntop two" {
		t.Fatalf("instructions = %q", m["instructions"])
	}
	wantJSON(t, m["input"], `[
		{"type":"message","role":"user","content":[{"type":"input_text","text":"u1"}]},
		{"type":"message","role":"developer","content":[{"type":"input_text","text":"inline rule"}]},
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":"a1"}]},
		{"type":"message","role":"user","content":[{"type":"input_text","text":"u2"}]}]`)
	// No merge: the top-level system text appears nowhere in input, and the
	// inline text appears nowhere in instructions.
	raw, _ := json.Marshal(m["input"])
	if strings.Contains(string(raw), "top one") || strings.Contains(m["instructions"].(string), "inline") {
		t.Fatal("system content was merged across instructions and input")
	}
}

func TestNoSystemMeansNoInstructions(t *testing.T) {
	m := parse(t, build(t, simple(user(txt("x"))), Options{}).Body)
	if _, has := m["instructions"]; has {
		t.Fatal("instructions must be absent without a system prompt")
	}
	req := simple(user(txt("x")))
	req.System = upstream.System{Blocks: []upstream.Block{txt("")}, IsString: true}
	if _, has := parse(t, build(t, req, Options{}).Body)["instructions"]; has {
		t.Fatal("an empty system string must not produce instructions")
	}
}

// ---- tools -----------------------------------------------------

func TestToolsAreFunctionToolsWithStrictFalseEverywhere(t *testing.T) {
	yes, no := true, false
	req := simple(user(txt("x")))
	req.Tools = []upstream.Tool{
		{Name: "strict_yes", Description: "d1", InputSchema: json.RawMessage(`{"type":"object","properties":{"a":{"type":"string"}},"required":["a"]}`), Strict: &yes, DeferLoading: &yes, CacheControl: json.RawMessage(`{"type":"ephemeral"}`)},
		{Name: "strict_no", InputSchema: json.RawMessage(`{"type":"object"}`), Strict: &no},
		{Name: "strict_absent", Description: "", InputSchema: nil},
		{Name: "schema_null", InputSchema: json.RawMessage(`null`)},
		{Name: "schema_empty_obj", InputSchema: json.RawMessage(`{}`)},
	}
	res := build(t, req, Options{})
	m := parse(t, res.Body)
	tools := m["tools"].([]any)
	if len(tools) != 5 {
		t.Fatalf("tools = %d", len(tools))
	}
	for i, tl := range tools {
		tm := tl.(map[string]any)
		if tm["type"] != "function" || tm["strict"] != false {
			t.Errorf("tool %d: type=%v strict=%v", i, tm["type"], tm["strict"])
		}
		for _, banned := range []string{"defer_loading", "cache_control"} {
			if _, has := tm[banned]; has {
				t.Errorf("tool %d carries %s", i, banned)
			}
		}
	}
	wantJSON(t, tools[0], `{"type":"function","name":"strict_yes","description":"d1","parameters":{"type":"object","properties":{"a":{"type":"string"}},"required":["a"]},"strict":false}`)
	for _, i := range []int{2, 3, 4} {
		wantJSON(t, tools[i].(map[string]any)["parameters"], `{"type":"object","properties":{}}`)
	}
	if _, has := tools[2].(map[string]any)["description"]; has {
		t.Error("an empty description must be omitted")
	}
	// Tool order is kept.
	for i, n := range []string{"strict_yes", "strict_no", "strict_absent", "schema_null", "schema_empty_obj"} {
		if tools[i].(map[string]any)["name"] != n {
			t.Errorf("tool order changed at %d", i)
		}
	}
	// The strict flag is written explicitly in the bytes.
	if got := strings.Count(string(res.Body), `"strict":false`); got != 5 {
		t.Errorf(`"strict":false appears %d times, want 5`, got)
	}
	if strings.Contains(string(res.Body), `"strict":true`) {
		t.Error("a client strict:true reached the body")
	}
}

func TestToolSchemaRawPassthrough(t *testing.T) {
	schema := `{"type":"object","properties":{"q":{"type":"string","description":"a<b>&c é"}},"additionalProperties":false}`
	req := simple(user(txt("x")))
	req.Tools = []upstream.Tool{{Name: "t", InputSchema: json.RawMessage(schema)}}
	res := build(t, req, Options{})
	if !strings.Contains(string(res.Body), `"parameters":`+schema+`,"strict":false`) {
		t.Fatalf("schema bytes changed: %s", res.Body)
	}
}

func TestToolChoiceAndParallel(t *testing.T) {
	tr := true
	fl := false
	tool := []upstream.Tool{{Name: "t"}}
	cases := []struct {
		name     string
		tc       *upstream.ToolChoice
		tools    []upstream.Tool
		choice   string // JSON, "" = absent
		parallel string // JSON, "" = absent
	}{
		{"none given", nil, tool, ``, `true`},
		{"auto", &upstream.ToolChoice{Type: "auto"}, tool, `"auto"`, `true`},
		{"any", &upstream.ToolChoice{Type: "any"}, tool, `"required"`, `true`},
		{"tool", &upstream.ToolChoice{Type: "tool", Name: "t"}, tool, `{"type":"function","name":"t"}`, `true`},
		{"none", &upstream.ToolChoice{Type: "none"}, tool, `"none"`, `true`},
		{"disable parallel", &upstream.ToolChoice{Type: "auto", DisableParallelToolUse: &tr}, tool, `"auto"`, `false`},
		{"explicit allow parallel", &upstream.ToolChoice{Type: "any", DisableParallelToolUse: &fl}, tool, `"required"`, `true`},
		{"no tools: neither emitted", &upstream.ToolChoice{Type: "any", DisableParallelToolUse: &tr}, nil, ``, ``},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := simple(user(txt("x")))
			req.Tools, req.ToolChoice = c.tools, c.tc
			m := parse(t, build(t, req, Options{}).Body)
			for key, want := range map[string]string{"tool_choice": c.choice, "parallel_tool_calls": c.parallel} {
				got, has := m[key]
				if want == "" {
					if has {
						t.Errorf("%s present: %v", key, got)
					}
					continue
				}
				if !has {
					t.Errorf("%s absent", key)
					continue
				}
				wantJSON(t, got, want)
			}
			if c.tools == nil {
				if _, has := m["tools"]; has {
					t.Error("tools must be absent")
				}
			}
		})
	}
}

// ---- thinking ---------------------------------------------------

func TestThinkingEffortAndInclude(t *testing.T) {
	ip := func(n int) *int { return &n }
	cases := []struct {
		name   string
		th     *upstream.ThinkingConfig
		effort string
		want   string // "" = no reasoning and no include
	}{
		{"absent", nil, "", ""},
		{"disabled", &upstream.ThinkingConfig{Type: upstream.ThinkingDisabled}, "high", ""},
		{"budget 1", &upstream.ThinkingConfig{Type: upstream.ThinkingEnabled, BudgetTokens: ip(1)}, "", "low"},
		{"budget 8191", &upstream.ThinkingConfig{Type: upstream.ThinkingEnabled, BudgetTokens: ip(8191)}, "", "low"},
		{"budget 8192", &upstream.ThinkingConfig{Type: upstream.ThinkingEnabled, BudgetTokens: ip(8192)}, "", "medium"},
		{"budget 24575", &upstream.ThinkingConfig{Type: upstream.ThinkingEnabled, BudgetTokens: ip(24575)}, "", "medium"},
		{"budget 24576", &upstream.ThinkingConfig{Type: upstream.ThinkingEnabled, BudgetTokens: ip(24576)}, "", "high"},
		{"budget wins over effort", &upstream.ThinkingConfig{Type: upstream.ThinkingEnabled, BudgetTokens: ip(100)}, "high", "low"},
		{"enabled no budget, no effort", &upstream.ThinkingConfig{Type: upstream.ThinkingEnabled}, "", "medium"},
		{"enabled no budget, low", &upstream.ThinkingConfig{Type: upstream.ThinkingEnabled}, "low", "low"},
		{"enabled no budget, xhigh", &upstream.ThinkingConfig{Type: upstream.ThinkingEnabled}, "xhigh", "xhigh"},
		{"enabled no budget, max", &upstream.ThinkingConfig{Type: upstream.ThinkingEnabled}, "max", "max"},
		{"adaptive no effort", &upstream.ThinkingConfig{Type: upstream.ThinkingAdaptive}, "", "medium"},
		{"adaptive low", &upstream.ThinkingConfig{Type: upstream.ThinkingAdaptive}, "low", "low"},
		{"adaptive medium", &upstream.ThinkingConfig{Type: upstream.ThinkingAdaptive}, "medium", "medium"},
		{"adaptive high", &upstream.ThinkingConfig{Type: upstream.ThinkingAdaptive}, "high", "high"},
		{"adaptive xhigh", &upstream.ThinkingConfig{Type: upstream.ThinkingAdaptive}, "xhigh", "xhigh"},
		{"adaptive max", &upstream.ThinkingConfig{Type: upstream.ThinkingAdaptive}, "max", "max"},
		{"adaptive unknown effort", &upstream.ThinkingConfig{Type: upstream.ThinkingAdaptive}, "bogus", "medium"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := simple(user(txt("x")))
			req.Thinking, req.OutputEffort = c.th, c.effort
			m := parse(t, build(t, req, Options{}).Body)
			if m["store"] != false {
				t.Fatal("store must be false")
			}
			if c.want == "" {
				if _, has := m["reasoning"]; has {
					t.Error("reasoning present")
				}
				if _, has := m["include"]; has {
					t.Error("include present")
				}
				return
			}
			wantJSON(t, m["reasoning"], `{"effort":"`+c.want+`","summary":"auto"}`)
			wantJSON(t, m["include"], `["reasoning.encrypted_content"]`)
		})
	}
}

func TestReplayedReasoningDoesNotAddInclude(t *testing.T) {
	enc := sealed(t, reasoningItem("rs_synth-1"), testModel)
	req := simple(user(txt("q")), asst(upstream.Block{Type: upstream.BlockThinking, Thinking: "s", Signature: enc}, txt("a")), user(txt("q2")))
	res := build(t, req, Options{ReplayReasoning: true})
	m := parse(t, res.Body)
	if _, has := m["include"]; has {
		t.Fatal("replayed reasoning must not add include by itself")
	}
	if _, has := m["reasoning"]; has {
		t.Fatal("replayed reasoning must not add reasoning by itself")
	}
}

// ---- reasoning replay ---------------------------------------------

func thinkingBlock(sig string) upstream.Block {
	return upstream.Block{Type: upstream.BlockThinking, Thinking: "summary text", Signature: sig}
}

func redacted(data string) upstream.Block {
	return upstream.Block{Type: upstream.BlockRedactedThinking, Data: data}
}

func TestReplayOffDropsEveryReasoningBlock(t *testing.T) {
	enc := sealed(t, reasoningItem("rs_synth-1"), testModel)
	req := simple(user(txt("q")), asst(thinkingBlock(enc), redacted(enc), txt("a")), user(txt("q2")))
	res := build(t, req, Options{ReplayReasoning: false})
	if res.DroppedReasoning != 2 || len(res.ReasoningInputs) != 0 {
		t.Fatalf("dropped=%d inputs=%v", res.DroppedReasoning, res.ReasoningInputs)
	}
	if strings.Contains(string(res.Body), "reasoning") || strings.Contains(string(res.Body), "U1lOVEhFVElD") {
		t.Fatalf("reasoning material reached the body: %s", res.Body)
	}
	if n := len(inputOf(t, res.Body)); n != 3 {
		t.Fatalf("input items = %d, want 3", n)
	}
}

func TestReplayByteExactReconstruction(t *testing.T) {
	// Odd spacing and HTML-sensitive text: the item must reach the body as it
	// was sealed, byte for byte.
	item := `{ "id" : "rs_synth-7" ,"type":"reasoning","summary":[{"type":"summary_text","text":"a<b>&c"}],"encrypted_content":"U1lOVEhFVElD-synthetic" , "x":[1, 2]}`
	enc := sealed(t, item, testModel)
	req := simple(
		user(txt("q")),
		asst(thinkingBlock(enc), txt("a"), toolUse("call_1", "run", `{"k":1}`)),
		user(toolResult("call_1", false, txt("ok"))),
	)
	res := build(t, req, Options{ReplayReasoning: true})
	if !bytes.Contains(res.Body, []byte(item)) {
		t.Fatalf("sealed item was not reproduced byte for byte:\n%s", res.Body)
	}
	if res.DroppedReasoning != 0 || !reflect.DeepEqual(res.ReasoningInputs, []int{1}) {
		t.Fatalf("dropped=%d inputs=%v", res.DroppedReasoning, res.ReasoningInputs)
	}
	in := inputOf(t, res.Body)
	if in[1].(map[string]any)["type"] != "reasoning" || in[2].(map[string]any)["type"] != "message" || in[3].(map[string]any)["type"] != "function_call" {
		t.Fatalf("order wrong: %v", in)
	}
	// The recorded index points at the item bytes inside the array.
	var arr []json.RawMessage
	if err := json.Unmarshal(extractInput(t, res.Body), &arr); err != nil {
		t.Fatal(err)
	}
	if string(arr[res.ReasoningInputs[0]]) != item {
		t.Fatalf("index %d holds %s", res.ReasoningInputs[0], arr[res.ReasoningInputs[0]])
	}
}

func extractInput(t *testing.T, body []byte) json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}
	return m["input"]
}

func TestReplayRedactedThinkingAndPositions(t *testing.T) {
	a := sealed(t, reasoningItem("rs_synth-a"), testModel)
	b := sealed(t, reasoningItem("rs_synth-b"), testModel)
	req := simple(
		user(txt("q")),
		asst(redacted(a), toolUse("c1", "t", `{}`), redacted(b), txt("done")),
	)
	res := build(t, req, Options{ReplayReasoning: true})
	if !reflect.DeepEqual(res.ReasoningInputs, []int{1, 3}) {
		t.Fatalf("ReasoningInputs = %v", res.ReasoningInputs)
	}
	in := inputOf(t, res.Body)
	types := make([]any, len(in))
	for i, it := range in {
		types[i] = it.(map[string]any)["type"]
	}
	wantJSON(t, types, `["message","reasoning","function_call","reasoning","message"]`)
}

func TestReplayDropsAndCounts(t *testing.T) {
	good := sealed(t, reasoningItem("rs_synth-1"), testModel)
	otherModel := sealed(t, reasoningItem("rs_synth-2"), "another-model")
	cases := []struct {
		name    string
		blocks  []upstream.Block
		dropped int
		kept    int
	}{
		{"unsigned thinking", []upstream.Block{thinkingBlock(""), txt("a")}, 1, 0},
		{"empty redacted data", []upstream.Block{redacted(""), txt("a")}, 1, 0},
		{"foreign signature", []upstream.Block{thinkingBlock("not-a-seal-at-all"), txt("a")}, 1, 0},
		{"foreign prefix, bad body", []upstream.Block{thinkingBlock(seal.Prefix + "!!!!"), txt("a")}, 1, 0},
		{"other model seal", []upstream.Block{thinkingBlock(otherModel), txt("a")}, 1, 0},
		{"other model redacted", []upstream.Block{redacted(otherModel), txt("a")}, 1, 0},
		{"oversize", []upstream.Block{thinkingBlock(seal.Prefix + strings.Repeat("A", seal.MaxEncoded)), txt("a")}, 1, 0},
		{"unsigned earlier parts, last part sealed",
			[]upstream.Block{thinkingBlock(""), thinkingBlock(""), thinkingBlock(good), txt("a")}, 2, 1},
		{"good then foreign", []upstream.Block{thinkingBlock(good), thinkingBlock("junk"), txt("a")}, 1, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := simple(user(txt("q")), asst(c.blocks...), user(txt("q2")))
			res := build(t, req, Options{ReplayReasoning: true})
			if res.DroppedReasoning != c.dropped || len(res.ReasoningInputs) != c.kept {
				t.Fatalf("dropped=%d kept=%v, want %d/%d", res.DroppedReasoning, res.ReasoningInputs, c.dropped, c.kept)
			}
			if c.kept == 0 && strings.Contains(string(res.Body), "U1lOVEhFVElD") {
				t.Fatal("dropped reasoning material reached the body")
			}
		})
	}
}

func TestReplayOrphanReasoningIsDropped(t *testing.T) {
	enc := sealed(t, reasoningItem("rs_synth-1"), testModel)
	// Reasoning only, at the end of a turn: orphan.
	res := build(t, simple(user(txt("q")), asst(thinkingBlock(enc))), Options{ReplayReasoning: true})
	if res.DroppedReasoning != 1 || len(res.ReasoningInputs) != 0 || len(inputOf(t, res.Body)) != 1 {
		t.Fatalf("orphan kept: %+v / %s", res, res.Body)
	}
	// Reasoning after the turn's last message/function_call: orphan; the one
	// before it is kept.
	a := sealed(t, reasoningItem("rs_synth-a"), testModel)
	b := sealed(t, reasoningItem("rs_synth-b"), testModel)
	res = build(t, simple(user(txt("q")), asst(thinkingBlock(a), txt("t"), thinkingBlock(b))), Options{ReplayReasoning: true})
	if res.DroppedReasoning != 1 || !reflect.DeepEqual(res.ReasoningInputs, []int{1}) {
		t.Fatalf("got %+v", res)
	}
	// A following message in the NEXT turn does not rescue an orphan.
	res = build(t, simple(user(txt("q")), asst(thinkingBlock(a)), user(txt("next")), asst(txt("later"))), Options{ReplayReasoning: true})
	if res.DroppedReasoning != 1 || len(res.ReasoningInputs) != 0 {
		t.Fatalf("cross-turn rescue: %+v", res)
	}
	// Reasoning in a user message is never replayed.
	res = build(t, simple(user(thinkingBlock(a), txt("q"))), Options{ReplayReasoning: true})
	if res.DroppedReasoning != 1 || len(res.ReasoningInputs) != 0 {
		t.Fatalf("user-turn reasoning replayed: %+v", res)
	}
}

func TestReplayIndicesCountEarlierItems(t *testing.T) {
	a := sealed(t, reasoningItem("rs_synth-a"), testModel)
	b := sealed(t, reasoningItem("rs_synth-b"), testModel)
	req := simple(
		user(txt("q1")),
		asst(thinkingBlock(a), txt("a1")),
		user(txt("q2")),
		asst(thinkingBlock(b), toolUse("c", "t", `{}`)),
		user(toolResult("c", false, txt("r"))),
	)
	res := build(t, req, Options{ReplayReasoning: true})
	if !reflect.DeepEqual(res.ReasoningInputs, []int{1, 4}) {
		t.Fatalf("ReasoningInputs = %v", res.ReasoningInputs)
	}
	in := inputOf(t, res.Body)
	for _, i := range res.ReasoningInputs {
		if in[i].(map[string]any)["type"] != "reasoning" {
			t.Fatalf("index %d is not a reasoning item", i)
		}
	}
}

// ---- refusals ------------------------------------------------------------

func TestTypedRefusals(t *testing.T) {
	pdf := upstream.Block{Type: upstream.BlockDocument, Source: &upstream.MediaSource{Kind: upstream.SourceBase64, MediaType: "application/pdf", Data: "QUJD"}}
	pdfParams := upstream.Block{Type: upstream.BlockDocument, Source: &upstream.MediaSource{Kind: upstream.SourceBase64, MediaType: "Application/PDF; x=y", Data: "QUJD"}}
	cited := upstream.Block{Type: upstream.BlockDocument, Citations: true, Source: &upstream.MediaSource{Kind: upstream.SourceText, Text: "t"}}
	urlImg := upstream.Block{Type: upstream.BlockImage, Source: &upstream.MediaSource{Kind: upstream.SourceURL, URL: "https://example.invalid/a.png"}}
	urlDoc := upstream.Block{Type: upstream.BlockDocument, Source: &upstream.MediaSource{Kind: upstream.SourceURL, URL: "https://example.invalid/a.txt"}}
	otherImg := upstream.Block{Type: upstream.BlockImage, Source: &upstream.MediaSource{Kind: upstream.SourceOther}}
	otherDoc := upstream.Block{Type: upstream.BlockDocument, Source: &upstream.MediaSource{Kind: upstream.SourceOther}}
	b64Doc := upstream.Block{Type: upstream.BlockDocument, Source: &upstream.MediaSource{Kind: upstream.SourceBase64, MediaType: "application/zip", Data: "QUJD"}}

	cases := []struct {
		name string
		req  *upstream.Request
		id   upstream.MessageID
	}{
		{"url image", simple(user(urlImg)), upstream.MsgURLImageUnsupported},
		{"url document", simple(user(urlDoc)), upstream.MsgURLImageUnsupported},
		{"pdf", simple(user(pdf)), upstream.MsgPDFUnsupported},
		{"pdf with params", simple(user(pdfParams)), upstream.MsgPDFUnsupported},
		{"citations", simple(user(cited)), upstream.MsgCitationsUnsupported},
		{"other image source", simple(user(otherImg)), upstream.MsgSourceUnsupported},
		{"other document source", simple(user(otherDoc)), upstream.MsgSourceUnsupported},
		{"base64 non-pdf document", simple(user(b64Doc)), upstream.MsgSourceUnsupported},
		{"image without source", simple(user(upstream.Block{Type: upstream.BlockImage})), upstream.MsgSourceUnsupported},
		{"document without source", simple(user(upstream.Block{Type: upstream.BlockDocument})), upstream.MsgSourceUnsupported},
		{"image in tool result", simple(user(toolResult("c", false, txt("t"), img("image/png", "QUJD")))), upstream.MsgSourceUnsupported},
		{"url image in tool result", simple(user(toolResult("c", false, urlImg))), upstream.MsgSourceUnsupported},
		{"pdf in tool result", simple(user(toolResult("c", false, pdf))), upstream.MsgPDFUnsupported},
		{"nested tool result", simple(user(toolResult("c", false, toolResult("d", false, txt("x"))))), upstream.MsgSourceUnsupported},
		{"image in assistant turn", simple(asst(img("image/png", "QUJD"))), upstream.MsgSourceUnsupported},
		{"non-text system block", func() *upstream.Request {
			r := simple(user(txt("x")))
			r.System = upstream.System{Blocks: []upstream.Block{img("image/png", "QUJD")}}
			return r
		}(), upstream.MsgSourceUnsupported},
		{"mcp servers", func() *upstream.Request {
			r := simple(user(txt("x")))
			r.MCPServers = json.RawMessage(`[{"type":"url","url":"https://example.invalid/mcp","name":"m"}]`)
			return r
		}(), upstream.MsgMCPUnsupported},
		{"refusal after good messages", simple(user(txt("ok")), asst(txt("fine")), user(txt("x"), urlImg)), upstream.MsgURLImageUnsupported},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res, err := Build(c.req, Options{Model: testModel})
			if err == nil {
				t.Fatalf("expected a refusal, got body %s", res.Body)
			}
			wantMsgID(t, err, c.id)
			if res.Body != nil || res.ReasoningInputs != nil || res.DroppedReasoning != 0 {
				t.Fatalf("a refusal returned a partial result: %+v", res)
			}
		})
	}
}

func TestEmptyMCPServersAreNotRefused(t *testing.T) {
	for _, raw := range []string{``, `null`, `[]`, `{}`, ` [] `} {
		r := simple(user(txt("x")))
		r.MCPServers = json.RawMessage(raw)
		if _, err := Build(r, Options{Model: testModel}); err != nil {
			t.Errorf("mcp_servers %q refused: %v", raw, err)
		}
	}
}

func TestNilRequestAndEmptyModel(t *testing.T) {
	if _, err := Build(nil, Options{Model: testModel}); err == nil {
		t.Fatal("nil request must fail")
	}
	if _, err := Build(simple(user(txt("x"))), Options{}); err == nil {
		t.Fatal("empty model must fail")
	}
}

// ---- dropped fields and banned words -------------------------------------

func richRequest() *upstream.Request {
	yes := true
	temp, topP, topK, budget := 0.3, 0.9, 40, 12000
	enc := "pgw" + "1.chatgpt.invalid-for-richness"
	return &upstream.Request{
		RequestID:      "req-1",
		RequestedModel: "claude-synth",
		Route:          upstream.Route{Model: testModel},
		System:         upstream.System{Blocks: []upstream.Block{{Type: upstream.BlockText, Text: "be brief", CacheControl: json.RawMessage(`{"type":"ephemeral"}`)}}},
		Messages: []upstream.Message{
			user(txt("hello <there>"), img("image/jpeg", "QUJD")),
			asst(upstream.Block{Type: upstream.BlockThinking, Thinking: "t", Signature: enc}, txt("calling"), toolUse("toolu_1", "lookup", `{"q": "x"}`)),
			user(toolResult("toolu_1", true, txt("err text")), txt("thanks")),
			sysMsg(txt("inline")),
			asst(txt("prefill")),
		},
		Tools: []upstream.Tool{{
			Name: "lookup", Description: "d", InputSchema: json.RawMessage(`{"type":"object"}`),
			Strict: &yes, DeferLoading: &yes, CacheControl: json.RawMessage(`{"type":"ephemeral"}`),
		}},
		ToolChoice:          &upstream.ToolChoice{Type: "any", DisableParallelToolUse: &yes},
		Thinking:            &upstream.ThinkingConfig{Type: upstream.ThinkingEnabled, BudgetTokens: &budget},
		OutputEffort:        "high",
		MaxTokens:           4096,
		StopSequences:       []string{"STOP"},
		Sampling:            upstream.Sampling{Temperature: &temp, TopP: &topP, TopK: &topK},
		Stream:              true,
		Metadata:            json.RawMessage(`{"user_id":"u"}`),
		ContextManagement:   json.RawMessage(`{"edits":[]}`),
		Container:           json.RawMessage(`"cont_1"`),
		ServiceTier:         "auto",
		InputTokensEstimate: 123,
	}
}

func TestDroppedFieldsNeverAppear(t *testing.T) {
	m := parse(t, build(t, richRequest(), Options{}).Body)
	allowed := map[string]bool{"model": true, "instructions": true, "input": true, "tools": true, "tool_choice": true,
		"parallel_tool_calls": true, "reasoning": true, "include": true, "store": true, "stream": true}
	for k := range m {
		if !allowed[k] {
			t.Errorf("unexpected top-level key %q", k)
		}
	}
	body := string(build(t, richRequest(), Options{}).Body)
	for _, banned := range []string{
		"temperature", "top_p", "top_k", "max_output_tokens", "max_tokens", "metadata", "truncation",
		`"stop"`, "stop_sequences", "service_tier", "container", "context_management", "cache_control",
		"defer_loading", "anthropic", "x-api-key", "authorization", "ephemeral", "STOP", "cont_1",
	} {
		if strings.Contains(strings.ToLower(body), strings.ToLower(banned)) {
			t.Errorf("body contains %q: %s", banned, body)
		}
	}
	wantJSON(t, m["parallel_tool_calls"], `false`)
	wantJSON(t, m["tool_choice"], `"required"`)
	if m["model"] != testModel {
		t.Fatalf("model = %v", m["model"])
	}
}

func TestBodyNeverNamesTheForbiddenWords(t *testing.T) {
	// Built from parts so this file does not itself spell them as one token.
	words := []string{"co" + "dex", "origin" + "ator"}
	for _, replay := range []bool{false, true} {
		body := strings.ToLower(string(build(t, richRequest(), Options{ReplayReasoning: replay}).Body))
		for _, w := range words {
			if strings.Contains(body, w) {
				t.Errorf("replay=%v: body contains %q", replay, w)
			}
		}
	}
}

func TestBuildDoesNotMutateRequest(t *testing.T) {
	for _, replay := range []bool{false, true} {
		req := richRequest()
		build(t, req, Options{ReplayReasoning: replay})
		if !reflect.DeepEqual(req, richRequest()) {
			t.Fatalf("replay=%v: Build mutated the request", replay)
		}
	}
	// The body does not alias request memory: changing it afterwards leaves
	// the request alone and a second build identical.
	req := richRequest()
	r1 := build(t, req, Options{})
	for i := range r1.Body {
		r1.Body[i] = 'x'
	}
	r2 := build(t, req, Options{})
	if !bytes.Equal(r2.Body, build(t, richRequest(), Options{}).Body) {
		t.Fatal("second build differs")
	}
}

func TestDeterministic(t *testing.T) {
	a := build(t, richRequest(), Options{}).Body
	for i := 0; i < 5; i++ {
		if !bytes.Equal(a, build(t, richRequest(), Options{}).Body) {
			t.Fatal("body is not deterministic")
		}
	}
}

// ---- robustness ----------------------------------------------------------

func TestMalformedRequestsNeverPanic(t *testing.T) {
	blocks := []upstream.Block{
		{},
		{Type: upstream.BlockInvalid},
		{Type: upstream.BlockText},
		{Type: upstream.BlockText, Text: "t"},
		{Type: upstream.BlockImage},
		{Type: upstream.BlockImage, Source: &upstream.MediaSource{}},
		{Type: upstream.BlockImage, Source: &upstream.MediaSource{Kind: upstream.SourceBase64}},
		img("image/png", "QUJD"),
		{Type: upstream.BlockDocument},
		{Type: upstream.BlockDocument, Source: &upstream.MediaSource{Kind: upstream.SourceText}},
		{Type: upstream.BlockDocument, Source: &upstream.MediaSource{Kind: upstream.SourceText, Text: "x"}, Citations: true},
		{Type: upstream.BlockToolUse},
		{Type: upstream.BlockToolUse, ID: "i", Name: "n", Input: json.RawMessage(`{bad`)},
		{Type: upstream.BlockToolUse, ID: "i", Name: "n", Input: json.RawMessage(`[1,2]`)},
		{Type: upstream.BlockToolResult},
		{Type: upstream.BlockToolResult, ToolUseID: "i", Content: []upstream.Block{{}, {Type: upstream.BlockText}}},
		{Type: upstream.BlockToolResult, ToolUseID: "i", Content: []upstream.Block{{Type: upstream.BlockDocument}}},
		{Type: upstream.BlockThinking},
		{Type: upstream.BlockThinking, Signature: seal.Prefix},
		{Type: upstream.BlockRedactedThinking, Data: "x"},
		{Type: upstream.BlockType(200)},
	}
	roles := []upstream.Role{upstream.RoleUser, upstream.RoleAssistant, upstream.RoleSystem, upstream.Role(""), upstream.Role("bogus")}
	tools := [][]upstream.Tool{nil, {{}}, {{Name: "t", InputSchema: json.RawMessage(`{bad`)}}}
	choices := []*upstream.ToolChoice{nil, {}, {Type: "tool"}, {Type: "weird"}}
	thinkings := []*upstream.ThinkingConfig{nil, {}, {Type: upstream.ThinkingEnabled}, {Type: upstream.ThinkingAdaptive}}
	for _, role := range roles {
		for i := range blocks {
			for j := range blocks {
				req := &upstream.Request{
					Messages:   []upstream.Message{{Role: role, Content: []upstream.Block{blocks[i], blocks[j]}}},
					Tools:      tools[(i+j)%len(tools)],
					ToolChoice: choices[(i+j)%len(choices)],
					Thinking:   thinkings[(i*j)%len(thinkings)],
					System:     upstream.System{Blocks: []upstream.Block{blocks[(i+j)%len(blocks)]}},
					MCPServers: json.RawMessage(`{bad`),
				}
				for _, replay := range []bool{false, true} {
					func() {
						defer func() {
							if r := recover(); r != nil {
								t.Fatalf("panic on role=%q blocks %d,%d replay=%v: %v", role, i, j, replay, r)
							}
						}()
						res, err := Build(req, Options{Model: testModel, ReplayReasoning: replay})
						if err == nil && !json.Valid(res.Body) {
							t.Fatalf("invalid JSON body for role=%q blocks %d,%d", role, i, j)
						}
						if err != nil {
							if _, ok := err.(*upstream.Error); !ok {
								t.Fatalf("error is not an *upstream.Error: %T", err)
							}
						}
					}()
				}
				req.MCPServers = nil
				req.System = upstream.System{}
				func() {
					defer func() {
						if r := recover(); r != nil {
							t.Fatalf("panic (no mcp) role=%q blocks %d,%d: %v", role, i, j, r)
						}
					}()
					res, err := Build(req, Options{Model: testModel, ReplayReasoning: true})
					if err == nil && !json.Valid(res.Body) {
						t.Fatalf("invalid JSON body (no mcp) role=%q blocks %d,%d: %s", role, i, j, res.Body)
					}
				}()
			}
		}
	}
}
