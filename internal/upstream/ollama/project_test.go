package ollama

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// ---- a tiny test-side canonicalizer: client JSON -> upstream.Request ----

func raw(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func str(m map[string]any, k string) string { s, _ := m[k].(string); return s }

func hasKey(m map[string]any, k string) bool { _, ok := m[k]; return ok }

func canonBlock(b map[string]any) upstream.Block {
	var out upstream.Block
	switch str(b, "type") {
	case "text":
		out = upstream.Block{Type: upstream.BlockText, Text: str(b, "text")}
	case "image", "document":
		src, _ := b["source"].(map[string]any)
		ms := &upstream.MediaSource{}
		switch str(src, "type") {
		case "base64":
			ms.Kind, ms.MediaType, ms.Data = upstream.SourceBase64, str(src, "media_type"), str(src, "data")
		case "url":
			ms.Kind, ms.URL = upstream.SourceURL, str(src, "url")
		case "text":
			ms.Kind, ms.MediaType, ms.Text = upstream.SourceText, str(src, "media_type"), str(src, "data")
		default:
			ms.Kind = upstream.SourceOther
		}
		t := upstream.BlockImage
		if str(b, "type") == "document" {
			t = upstream.BlockDocument
		}
		out = upstream.Block{Type: t, Source: ms}
		if c, ok := b["citations"].(map[string]any); ok {
			out.Citations, _ = c["enabled"].(bool)
		}
	case "tool_use":
		out = upstream.Block{Type: upstream.BlockToolUse, ID: str(b, "id"), Name: str(b, "name"), Input: raw(b["input"])}
	case "tool_result":
		out = upstream.Block{Type: upstream.BlockToolResult, ToolUseID: str(b, "tool_use_id")}
		out.IsError, _ = b["is_error"].(bool)
		switch c := b["content"].(type) {
		case string:
			out.ContentIsString = true
			out.Content = []upstream.Block{{Type: upstream.BlockText, Text: c}}
		case []any:
			out.Content = canonBlocks(c)
		}
	case "thinking":
		out = upstream.Block{Type: upstream.BlockThinking, Thinking: str(b, "thinking"), Signature: str(b, "sig")}
	case "redacted":
		out = upstream.Block{Type: upstream.BlockRedactedThinking, Data: str(b, "data")}
	}
	if cc, ok := b["cache_control"]; ok {
		out.CacheControl = raw(cc)
	}
	return out
}

func canonBlocks(a []any) []upstream.Block {
	out := make([]upstream.Block, 0, len(a))
	for _, x := range a {
		out = append(out, canonBlock(x.(map[string]any)))
	}
	return out
}

func canonContent(v any) ([]upstream.Block, bool) {
	switch c := v.(type) {
	case string:
		return []upstream.Block{{Type: upstream.BlockText, Text: c}}, true
	case []any:
		return canonBlocks(c), false
	}
	return nil, false
}

// canonFromClient is deliberately independent of the adapter's own code.
func canonFromClient(t *testing.T, clientJSON, upstreamModel string) *upstream.Request {
	t.Helper()
	var m map[string]any
	dec := json.NewDecoder(strings.NewReader(clientJSON))
	if err := dec.Decode(&m); err != nil {
		t.Fatal(err)
	}
	req := &upstream.Request{
		RequestedModel: str(m, "model"),
		Route:          upstream.Route{Kind: upstream.KindOllama, Model: upstreamModel, Via: upstream.ViaAlias},
		ServiceTier:    str(m, "service_tier"),
	}
	if v, ok := m["max_tokens"].(float64); ok {
		req.MaxTokens = int(v)
	}
	if v, ok := m["system"]; ok {
		req.System.Blocks, req.System.IsString = canonContent(v)
	}
	for _, x := range m["messages"].([]any) {
		mm := x.(map[string]any)
		msg := upstream.Message{Role: upstream.Role(str(mm, "role"))}
		msg.Content, msg.IsString = canonContent(mm["content"])
		req.Messages = append(req.Messages, msg)
	}
	for _, x := range anySlice(m["tools"]) {
		tm := x.(map[string]any)
		tl := upstream.Tool{Name: str(tm, "name"), Description: str(tm, "description"), InputSchema: raw(tm["input_schema"])}
		if v, ok := tm["strict"].(bool); ok {
			tl.Strict = &v
		}
		if v, ok := tm["defer_loading"].(bool); ok {
			tl.DeferLoading = &v
		}
		if cc, ok := tm["cache_control"]; ok {
			tl.CacheControl = raw(cc)
		}
		req.Tools = append(req.Tools, tl)
	}
	if tc, ok := m["tool_choice"].(map[string]any); ok {
		c := &upstream.ToolChoice{Type: str(tc, "type"), Name: str(tc, "name")}
		if v, ok := tc["disable_parallel_tool_use"].(bool); ok {
			c.DisableParallelToolUse = &v
		}
		req.ToolChoice = c
	}
	if th, ok := m["thinking"].(map[string]any); ok {
		c := &upstream.ThinkingConfig{Type: str(th, "type")}
		if v, ok := th["budget_tokens"].(float64); ok {
			n := int(v)
			c.BudgetTokens = &n
		}
		req.Thinking = c
	}
	if oc, ok := m["output_config"].(map[string]any); ok {
		req.OutputEffort = str(oc, "effort")
	}
	if v, ok := m["temperature"].(float64); ok {
		req.Sampling.Temperature = &v
	}
	for _, s := range anySlice(m["stop_sequences"]) {
		req.StopSequences = append(req.StopSequences, s.(string))
	}
	if v, ok := m["metadata"]; ok {
		req.Metadata = raw(v)
	}
	return req
}

func anySlice(v any) []any { s, _ := v.([]any); return s }

// ---- leaf extraction and the leaf-value check ----

func flatten(prefix string, v any, out map[string]any) {
	switch x := v.(type) {
	case map[string]any:
		for k, c := range x {
			flatten(prefix+"."+k, c, out)
		}
	case []any:
		for i, c := range x {
			flatten(fmt.Sprintf("%s[%d]", prefix, i), c, out)
		}
	default:
		out[prefix] = x
	}
}

func leafKey(v any) string { return fmt.Sprintf("%T|%v", v, v) }

// inventedLeaves returns every leaf of body that is neither a leaf of the
// original client JSON, nor the upstream model at model, nor stream:true.
func inventedLeaves(t *testing.T, body []byte, clientJSON, upstreamModel string) []string {
	t.Helper()
	var orig, got any
	if err := json.Unmarshal([]byte(clientJSON), &orig); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	origLeaves, bodyLeaves := map[string]any{}, map[string]any{}
	flatten("", orig, origLeaves)
	flatten("", got, bodyLeaves)
	set := map[string]bool{}
	for _, v := range origLeaves {
		set[leafKey(v)] = true
	}
	var bad []string
	for p, v := range bodyLeaves {
		switch {
		case p == ".model":
			if v != upstreamModel {
				bad = append(bad, p)
			}
		case p == ".stream":
			if v != true {
				bad = append(bad, p)
			}
		case !set[leafKey(v)]:
			bad = append(bad, fmt.Sprintf("%s=%v", p, v))
		}
	}
	sort.Strings(bad)
	return bad
}

const leafCheckClient = `{
  "model": "claude-pgw-local",
  "max_tokens": 4096,
  "temperature": 0.25,
  "stop_sequences": ["END"],
  "metadata": {"user_id": "u-1"},
  "system": [
    {"type": "text", "text": "You are terse.", "cache_control": {"type": "ephemeral"}},
    {"type": "text", "text": "Use tools."}
  ],
  "tools": [
    {"name": "get_time", "description": "Time in a zone", "strict": true,
     "input_schema": {"type": "object", "properties": {"tz": {"type": "string"}}, "required": ["tz"]},
     "cache_control": {"type": "ephemeral"}},
    {"name": "noop", "input_schema": {"type": "object", "properties": {}}, "defer_loading": true}
  ],
  "tool_choice": {"type": "auto", "disable_parallel_tool_use": true},
  "output_config": {"effort": "high"},
  "messages": [
    {"role": "user", "content": "plain string turn"},
    {"role": "assistant", "content": [
      {"type": "thinking", "thinking": "hidden chain", "sig": "SEALED-1"},
      {"type": "redacted", "data": "OPAQUE-1"},
      {"type": "text", "text": "calling"},
      {"type": "tool_use", "id": "call_ab12cd34", "name": "get_time", "input": {"tz": "UTC"}}
    ]},
    {"role": "user", "content": [
      {"type": "tool_result", "tool_use_id": "call_ab12cd34", "content": "12:00", "is_error": true},
      {"type": "tool_result", "tool_use_id": "call_ab12cd34", "content": [{"type": "text", "text": "array form", "cache_control": {"type": "ephemeral"}}]},
      {"type": "image", "source": {"type": "base64", "media_type": "image/png", "data": "iVBORw0KGgo="}},
      {"type": "document", "source": {"type": "text", "media_type": "text/plain", "data": "doc body text"}},
      {"type": "text", "text": "and a question", "cache_control": {"type": "ephemeral"}}
    ]},
    {"role": "system", "content": "inline system note"}
  ]
}`

func TestBodyLeavesAreCanonicalOrUpstreamModel(t *testing.T) {
	const upModel = "qwen3:4b"
	req := canonFromClient(t, leafCheckClient, upModel)
	body, err := BuildBody(req, ProjectOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if bad := inventedLeaves(t, body, leafCheckClient, upModel); len(bad) > 0 {
		t.Fatalf("invented leaves in the Ollama body: %v\nbody=%s", bad, body)
	}

	// The checker is a real instrument: a synthesized leaf is flagged.
	var m map[string]any
	_ = json.Unmarshal(body, &m)
	m["invented_field"] = "gateway-made"
	tampered, _ := json.Marshal(m)
	if bad := inventedLeaves(t, tampered, leafCheckClient, upModel); len(bad) == 0 {
		t.Fatal("leaf checker missed a synthesized leaf")
	}
	// ... and so is a wrong model.
	if bad := inventedLeaves(t, body, leafCheckClient, "other-model"); len(bad) == 0 {
		t.Fatal("leaf checker missed a wrong upstream model")
	}

	s := string(body)
	for _, gone := range []string{"cache_control", "hidden chain", "SEALED-1", "OPAQUE-1", `"think"`} {
		if strings.Contains(s, gone) {
			t.Errorf("body still carries %q", gone)
		}
	}
	for _, kept := range []string{`"system":[{"type":"text","text":"You are terse."}`, `"content":"plain string turn"`,
		`"content":"12:00"`, `"is_error":true`, `"disable_parallel_tool_use":true`, `"strict":true`,
		`"defer_loading":true`, `"effort":"high"`, `"doc body text"`, `"content":"inline system note"`, `"stream":true`} {
		if !strings.Contains(s, kept) {
			t.Errorf("body lost %q\nbody=%s", kept, s)
		}
	}
	// Deterministic: same input, same bytes, top-level order fixed.
	body2, _ := BuildBody(req, ProjectOpts{})
	if !bytes.Equal(body, body2) {
		t.Error("BuildBody is not deterministic")
	}
	if !strings.HasPrefix(s, `{"model":"qwen3:4b","max_tokens":4096,"stream":true,"system":`) {
		t.Errorf("unexpected top-level field order: %.80s", s)
	}
}

func block(t upstream.BlockType, text string) upstream.Block {
	return upstream.Block{Type: t, Text: text}
}

func decodeBody(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("body not JSON: %v\n%s", err, body)
	}
	return m
}

func msgs(m map[string]any) []any { return m["messages"].([]any) }

func TestOllamaDispositionRows(t *testing.T) {
	user := func(bs ...upstream.Block) upstream.Message {
		return upstream.Message{Role: upstream.RoleUser, Content: bs}
	}
	txt := block(upstream.BlockText, "hello")
	cc := json.RawMessage(`{"type":"ephemeral"}`)

	// --- cases that change the body ---
	t.Run("empty inline system string is dropped", func(t *testing.T) {
		r := simpleReq()
		r.Messages = []upstream.Message{
			{Role: upstream.RoleSystem, IsString: true, Content: []upstream.Block{block(upstream.BlockText, "")}},
			user(txt),
		}
		m := decodeBody(t, mustBody(t, r, ProjectOpts{}))
		if n := len(msgs(m)); n != 1 {
			t.Fatalf("want 1 message, got %d", n)
		}
	})
	t.Run("empty inline system array is dropped", func(t *testing.T) {
		r := simpleReq()
		r.Messages = []upstream.Message{{Role: upstream.RoleSystem, Content: nil}, user(txt)}
		if n := len(msgs(decodeBody(t, mustBody(t, r, ProjectOpts{})))); n != 1 {
			t.Fatalf("want 1 message, got %d", n)
		}
	})
	t.Run("non-empty inline system passes", func(t *testing.T) {
		r := simpleReq()
		r.Messages = []upstream.Message{{Role: upstream.RoleSystem, IsString: true, Content: []upstream.Block{block(upstream.BlockText, "note")}}, user(txt)}
		ms := msgs(decodeBody(t, mustBody(t, r, ProjectOpts{})))
		if len(ms) != 2 || ms[0].(map[string]any)["role"] != "system" || ms[0].(map[string]any)["content"] != "note" {
			t.Fatalf("got %v", ms)
		}
	})
	t.Run("thinking history removed, text kept, empty assistant dropped", func(t *testing.T) {
		r := simpleReq()
		r.Messages = []upstream.Message{
			user(txt),
			{Role: upstream.RoleAssistant, Content: []upstream.Block{
				{Type: upstream.BlockThinking, Thinking: "secret chain", Signature: "SEAL"},
				{Type: upstream.BlockRedactedThinking, Data: "OPAQUE"},
				block(upstream.BlockText, "answer"),
			}},
			user(txt),
			{Role: upstream.RoleAssistant, Content: []upstream.Block{{Type: upstream.BlockThinking, Thinking: "only thought"}}},
			user(txt),
		}
		body := mustBody(t, r, ProjectOpts{})
		ms := msgs(decodeBody(t, body))
		if len(ms) != 4 {
			t.Fatalf("want 4 messages (thinking-only assistant dropped), got %d: %s", len(ms), body)
		}
		a := ms[1].(map[string]any)["content"].([]any)
		if len(a) != 1 || a[0].(map[string]any)["text"] != "answer" {
			t.Fatalf("assistant content: %v", a)
		}
		for _, s := range []string{"secret chain", "SEAL", "OPAQUE", "only thought"} {
			if strings.Contains(string(body), s) {
				t.Errorf("body carries %q", s)
			}
		}
	})
	t.Run("an assistant message that was already empty is passed as sent", func(t *testing.T) {
		r := simpleReq()
		r.Messages = []upstream.Message{user(txt), {Role: upstream.RoleAssistant, Content: nil}}
		if n := len(msgs(decodeBody(t, mustBody(t, r, ProjectOpts{})))); n != 2 {
			t.Fatalf("want 2, got %d", n)
		}
	})
	t.Run("cache_control stripped everywhere", func(t *testing.T) {
		r := simpleReq()
		r.System = upstream.System{Blocks: []upstream.Block{{Type: upstream.BlockText, Text: "s", CacheControl: cc}}}
		r.Tools = []upstream.Tool{{Name: "t", InputSchema: json.RawMessage(`{"type":"object"}`), CacheControl: cc}}
		r.Messages = []upstream.Message{user(
			upstream.Block{Type: upstream.BlockText, Text: "x", CacheControl: cc},
			upstream.Block{Type: upstream.BlockToolResult, ToolUseID: "c", CacheControl: cc,
				Content: []upstream.Block{{Type: upstream.BlockText, Text: "r", CacheControl: cc}}},
		)}
		if b := mustBody(t, r, ProjectOpts{}); strings.Contains(string(b), "cache_control") || strings.Contains(string(b), "ephemeral") {
			t.Fatalf("cache_control survived: %s", b)
		}
	})
	t.Run("text document inlined as a text block", func(t *testing.T) {
		r := simpleReq()
		r.Messages = []upstream.Message{user(upstream.Block{Type: upstream.BlockDocument,
			Source: &upstream.MediaSource{Kind: upstream.SourceText, MediaType: "text/plain", Text: "the doc"}})}
		c := msgs(decodeBody(t, mustBody(t, r, ProjectOpts{})))[0].(map[string]any)["content"].([]any)[0].(map[string]any)
		if c["type"] != "text" || c["text"] != "the doc" || len(c) != 2 {
			t.Fatalf("got %v", c)
		}
	})
	t.Run("base64 image passed", func(t *testing.T) {
		r := simpleReq()
		r.Messages = []upstream.Message{user(upstream.Block{Type: upstream.BlockImage,
			Source: &upstream.MediaSource{Kind: upstream.SourceBase64, MediaType: "image/png", Data: "AAAA"}})}
		c := msgs(decodeBody(t, mustBody(t, r, ProjectOpts{})))[0].(map[string]any)["content"].([]any)[0].(map[string]any)
		src := c["source"].(map[string]any)
		if c["type"] != "image" || src["type"] != "base64" || src["media_type"] != "image/png" || src["data"] != "AAAA" {
			t.Fatalf("got %v", c)
		}
	})
	t.Run("tool_result is_error passed, string and array forms kept", func(t *testing.T) {
		r := simpleReq()
		r.Messages = []upstream.Message{user(
			upstream.Block{Type: upstream.BlockToolResult, ToolUseID: "a", IsError: true, ContentIsString: true,
				Content: []upstream.Block{block(upstream.BlockText, "boom")}},
			upstream.Block{Type: upstream.BlockToolResult, ToolUseID: "b",
				Content: []upstream.Block{block(upstream.BlockText, "ok")}},
		)}
		cs := msgs(decodeBody(t, mustBody(t, r, ProjectOpts{})))[0].(map[string]any)["content"].([]any)
		a, b := cs[0].(map[string]any), cs[1].(map[string]any)
		if a["is_error"] != true || a["content"] != "boom" {
			t.Fatalf("a=%v", a)
		}
		if _, has := b["is_error"]; has {
			t.Fatalf("is_error invented: %v", b)
		}
		if arr, ok := b["content"].([]any); !ok || len(arr) != 1 {
			t.Fatalf("b=%v", b)
		}
	})
	t.Run("tools, tool_choice, sampling and pass-through fields keep their values", func(t *testing.T) {
		r := simpleReq()
		tr, tp, tk := true, 0.9, 40
		r.Tools = []upstream.Tool{{Name: "t", Description: "d", InputSchema: json.RawMessage(`{"type":"object"}`), Strict: &tr, DeferLoading: &tr}}
		r.ToolChoice = &upstream.ToolChoice{Type: "tool", Name: "t", DisableParallelToolUse: &tr}
		r.Sampling = upstream.Sampling{TopP: &tp, TopK: &tk}
		r.StopSequences = []string{"X"}
		r.Metadata = json.RawMessage(`{"user_id":"u"}`)
		r.ContextManagement = json.RawMessage(`{"edits":[]}`)
		r.ServiceTier = "auto"
		r.OutputEffort = "low"
		m := decodeBody(t, mustBody(t, r, ProjectOpts{}))
		tool := m["tools"].([]any)[0].(map[string]any)
		if tool["strict"] != true || tool["defer_loading"] != true || tool["description"] != "d" {
			t.Errorf("tool=%v", tool)
		}
		tc := m["tool_choice"].(map[string]any)
		if tc["type"] != "tool" || tc["name"] != "t" || tc["disable_parallel_tool_use"] != true {
			t.Errorf("tool_choice=%v", tc)
		}
		if m["top_p"] != 0.9 || m["top_k"] != 40.0 || m["service_tier"] != "auto" || m["stream"] != true {
			t.Errorf("m=%v", m)
		}
		if _, has := m["temperature"]; has {
			t.Error("temperature invented")
		}
		if m["output_config"].(map[string]any)["effort"] != "low" {
			t.Errorf("output_config=%v", m["output_config"])
		}
		if m["metadata"].(map[string]any)["user_id"] != "u" || m["context_management"] == nil {
			t.Errorf("m=%v", m)
		}
	})
	t.Run("string forms preserved", func(t *testing.T) {
		r := simpleReq()
		r.System = upstream.System{IsString: true, Blocks: []upstream.Block{block(upstream.BlockText, "sys")}}
		r.Messages = []upstream.Message{{Role: upstream.RoleUser, IsString: true, Content: []upstream.Block{block(upstream.BlockText, "plain")}}}
		m := decodeBody(t, mustBody(t, r, ProjectOpts{}))
		if m["system"] != "sys" || msgs(m)[0].(map[string]any)["content"] != "plain" {
			t.Fatalf("m=%v", m)
		}
	})
	t.Run("thinking config: omitted by default, never disabled, forwarded only when enabled and emitting", func(t *testing.T) {
		budget := 2048
		mk := func(typ string) *upstream.Request {
			r := simpleReq()
			r.Thinking = &upstream.ThinkingConfig{Type: typ, BudgetTokens: &budget}
			return r
		}
		for _, tc := range []struct {
			name string
			typ  string
			emit bool
			want bool
		}{
			{"enabled, emit off", upstream.ThinkingEnabled, false, false},
			{"disabled, emit on", upstream.ThinkingDisabled, true, false},
			{"enabled, emit on", upstream.ThinkingEnabled, true, true},
		} {
			m := decodeBody(t, mustBody(t, mk(tc.typ), ProjectOpts{EmitThinking: tc.emit}))
			_, has := m["thinking"]
			if has != tc.want {
				t.Errorf("%s: thinking present=%v want %v", tc.name, has, tc.want)
			}
			if _, bad := m["think"]; bad {
				t.Errorf("%s: top-level think sent", tc.name)
			}
			if tc.want {
				th := m["thinking"].(map[string]any)
				if th["type"] != "enabled" || th["budget_tokens"] != 2048.0 {
					t.Errorf("thinking=%v", th)
				}
			}
		}
	})

	// --- typed refusals: BuildBody returns them, and Open makes ZERO requests ---
	pdf := upstream.Block{Type: upstream.BlockDocument, Source: &upstream.MediaSource{Kind: upstream.SourceBase64, MediaType: "application/pdf", Data: "JVBER"}}
	refusals := []struct {
		name string
		mut  func(*upstream.Request)
		id   upstream.MessageID
	}{
		{"pdf document", func(r *upstream.Request) { r.Messages[0].Content = append(r.Messages[0].Content, pdf) }, upstream.MsgPDFUnsupported},
		{"pdf with parameters in the media type", func(r *upstream.Request) {
			p := pdf
			p.Source = &upstream.MediaSource{Kind: upstream.SourceBase64, MediaType: "Application/PDF; x=y", Data: "J"}
			r.Messages[0].Content = append(r.Messages[0].Content, p)
		}, upstream.MsgPDFUnsupported},
		{"url image", func(r *upstream.Request) {
			r.Messages[0].Content = append(r.Messages[0].Content, upstream.Block{Type: upstream.BlockImage, Source: &upstream.MediaSource{Kind: upstream.SourceURL, URL: "https://example.invalid/a.png"}})
		}, upstream.MsgURLImageUnsupported},
		{"url document", func(r *upstream.Request) {
			r.Messages[0].Content = append(r.Messages[0].Content, upstream.Block{Type: upstream.BlockDocument, Source: &upstream.MediaSource{Kind: upstream.SourceURL, URL: "https://example.invalid/a.txt"}})
		}, upstream.MsgURLImageUnsupported},
		{"document with citations", func(r *upstream.Request) {
			r.Messages[0].Content = append(r.Messages[0].Content, upstream.Block{Type: upstream.BlockDocument, Citations: true, Source: &upstream.MediaSource{Kind: upstream.SourceText, Text: "t"}})
		}, upstream.MsgCitationsUnsupported},
		{"mcp servers", func(r *upstream.Request) {
			r.MCPServers = json.RawMessage(`[{"type":"url","url":"https://example.invalid/mcp","name":"x"}]`)
		}, upstream.MsgMCPUnsupported},
		{"unknown image source", func(r *upstream.Request) {
			r.Messages[0].Content = append(r.Messages[0].Content, upstream.Block{Type: upstream.BlockImage, Source: &upstream.MediaSource{Kind: upstream.SourceOther}})
		}, upstream.MsgSourceUnsupported},
		{"unknown document source", func(r *upstream.Request) {
			r.Messages[0].Content = append(r.Messages[0].Content, upstream.Block{Type: upstream.BlockDocument, Source: &upstream.MediaSource{Kind: upstream.SourceOther}})
		}, upstream.MsgSourceUnsupported},
		{"pdf nested in a tool result", func(r *upstream.Request) {
			r.Messages[0].Content = append(r.Messages[0].Content, upstream.Block{Type: upstream.BlockToolResult, ToolUseID: "c", Content: []upstream.Block{pdf}})
		}, upstream.MsgPDFUnsupported},
	}
	var hits atomic.Int64
	srv := newStub(t, counted(&hits, sseHandler(okStream())))
	a := newAdapter(t, srv, nil)
	for _, tc := range refusals {
		t.Run("refusal: "+tc.name, func(t *testing.T) {
			r := simpleReq()
			tc.mut(r)
			before := hits.Load()
			_, err := BuildBody(r, ProjectOpts{})
			ue := mustUpErr(t, err)
			if ue.MessageID() != tc.id || ue.Class != upstream.ClassCapabilityRefused || ue.Status != 400 {
				t.Fatalf("got id=%q class=%q status=%d", ue.MessageID(), ue.Class, ue.Status)
			}
			if _, oerr := a.Open(context.Background(), r); oerr == nil || mustUpErr(t, oerr).MessageID() != tc.id {
				t.Fatalf("Open: %v", oerr)
			} else if !upstream.IsNotSent(oerr) {
				t.Fatal("the refusal is not marked not sent")
			}
			if hits.Load() != before {
				t.Fatal("a refused request reached the daemon")
			}
		})
	}
}

func mustBody(t *testing.T, r *upstream.Request, o ProjectOpts) []byte {
	t.Helper()
	b, err := BuildBody(r, o)
	if err != nil {
		t.Fatalf("BuildBody: %v", err)
	}
	return b
}

func TestBuildBodyNilRequest(t *testing.T) {
	if _, err := BuildBody(nil, ProjectOpts{}); err == nil {
		t.Fatal("want an error")
	}
}
