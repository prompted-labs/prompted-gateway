package translate

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/envelope"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

func parse(t *testing.T, body string, opts ...ParseOption) *upstream.Request {
	t.Helper()
	r, err := ParseRequest([]byte(body), opts...)
	if err != nil {
		t.Fatalf("ParseRequest: %v\nbody: %s", err, body)
	}
	return r
}

func parseErr(t *testing.T, body string) *envelope.APIError {
	t.Helper()
	_, err := ParseRequest([]byte(body))
	var ae *envelope.APIError
	if !errors.As(err, &ae) {
		t.Fatalf("want *envelope.APIError, got %v\nbody: %s", err, body)
	}
	if ae.ErrType != envelope.ErrorInvalidRequest {
		t.Fatalf("type = %v", ae.ErrType)
	}
	return ae
}

func TestParseRequestFullShape(t *testing.T) {
	body := `{
	 "model":"claude-pgw-local","max_tokens":64,"stream":true,
	 "system":[{"type":"text","text":"be brief","cache_control":{"type":"ephemeral"}}],
	 "messages":[
	  {"role":"system","content":"inline sys"},
	  {"role":"user","content":"hi"},
	  {"role":"assistant","content":[
	    {"type":"thinking","thinking":"hmm","signature":"sig-from-client"},
	    {"type":"redacted_thinking","data":"opaque"},
	    {"type":"text","text":"calling"},
	    {"type":"tool_use","id":"call_1","name":"get_time","input":{"tz":"UTC"}}]},
	  {"role":"user","content":[
	    {"type":"tool_result","tool_use_id":"call_1","content":"12:00","is_error":true},
	    {"type":"tool_result","tool_use_id":"call_2","content":[{"type":"text","text":"x"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]},
	    {"type":"image","source":{"type":"url","url":"https://example.invalid/a.png"}},
	    {"type":"document","source":{"type":"text","media_type":"text/plain","data":"doc text"},"citations":{"enabled":true}},
	    {"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0="}}]}],
	 "tools":[{"name":"get_time","description":"d","input_schema":{"type":"object"},"strict":true,"cache_control":{"type":"ephemeral"}}],
	 "tool_choice":{"type":"auto","disable_parallel_tool_use":true},
	 "thinking":{"type":"enabled","budget_tokens":2048},
	 "output_config":{"effort":"high"},
	 "stop_sequences":["END"],"temperature":0.5,"top_p":0.9,"top_k":40,
	 "metadata":{"user_id":"u"},"context_management":{"edits":[]},"service_tier":"auto"}`
	r := parse(t, body)
	if r.RequestedModel != "claude-pgw-local" || r.MaxTokens != 64 || !r.Stream || r.OutputEffort != "high" || r.ServiceTier != "auto" {
		t.Fatalf("scalars = %+v", r)
	}
	if !r.System.Present() || r.System.IsString || string(r.System.Blocks[0].CacheControl) == "" {
		t.Fatalf("system = %+v", r.System)
	}
	if len(r.Messages) != 4 || r.Messages[0].Role != upstream.RoleSystem || !r.Messages[1].IsString {
		t.Fatalf("messages = %+v", r.Messages)
	}
	as := r.Messages[2].Content
	if as[0].Type != upstream.BlockThinking || as[0].Signature != "sig-from-client" || as[1].Type != upstream.BlockRedactedThinking ||
		as[2].Type != upstream.BlockText || as[3].Type != upstream.BlockToolUse || string(as[3].Input) != `{"tz":"UTC"}` {
		t.Fatalf("assistant blocks = %+v", as)
	}
	us := r.Messages[3].Content
	if us[0].Type != upstream.BlockToolResult || !us[0].ContentIsString || !us[0].IsError || us[0].Content[0].Text != "12:00" {
		t.Fatalf("tool_result 1 = %+v", us[0])
	}
	if us[1].ContentIsString || len(us[1].Content) != 2 || us[1].Content[1].Type != upstream.BlockImage || us[1].Content[1].Source.Kind != upstream.SourceBase64 {
		t.Fatalf("tool_result 2 = %+v", us[1])
	}
	if us[2].Source.Kind != upstream.SourceURL || us[3].Source.Kind != upstream.SourceText || !us[3].Citations || us[3].Source.Text != "doc text" ||
		us[4].Source.Kind != upstream.SourceBase64 || us[4].Source.MediaType != "application/pdf" {
		t.Fatalf("media blocks = %+v", us[2:])
	}
	if len(r.Tools) != 1 || r.Tools[0].Strict == nil || !*r.Tools[0].Strict || string(r.Tools[0].InputSchema) != `{"type":"object"}` {
		t.Fatalf("tools = %+v", r.Tools)
	}
	if r.ToolChoice == nil || r.ToolChoice.Type != "auto" || r.ToolChoice.DisableParallelToolUse == nil || !*r.ToolChoice.DisableParallelToolUse {
		t.Fatalf("tool_choice = %+v", r.ToolChoice)
	}
	if !r.Thinking.Enabled() || r.Thinking.BudgetTokens == nil || *r.Thinking.BudgetTokens != 2048 {
		t.Fatalf("thinking = %+v", r.Thinking)
	}
	if r.Sampling.Temperature == nil || *r.Sampling.Temperature != 0.5 || *r.Sampling.TopK != 40 || string(r.Metadata) != `{"user_id":"u"}` || string(r.ContextManagement) != `{"edits":[]}` {
		t.Fatalf("sampling/pass-through = %+v", r)
	}
	if len(r.StopSequences) != 1 || r.StopSequences[0] != "END" {
		t.Fatalf("stop_sequences = %v", r.StopSequences)
	}
}

func TestParseRequestAbsentOptionals(t *testing.T) {
	r := parse(t, `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"x"}]}`)
	if r.System.Present() || r.Thinking != nil || r.ToolChoice != nil || len(r.Tools) != 0 || r.Metadata != nil || r.OutputEffort != "" {
		t.Fatalf("absent optionals were invented: %+v", r)
	}
	// null forms equal absent.
	r = parse(t, `{"model":"m","max_tokens":1,"system":null,"thinking":null,"tool_choice":null,"metadata":null,"messages":[{"role":"user","content":"x"}]}`)
	if r.System.Present() || r.Thinking != nil || r.ToolChoice != nil || r.Metadata != nil {
		t.Fatalf("null forms: %+v", r)
	}
}

func TestParseRequestRejections(t *testing.T) {
	cases := map[string]struct{ body, want string }{
		"bad json":             {`{`, "not a valid Messages request"},
		"no messages":          {`{"model":"m","max_tokens":1,"messages":[]}`, "at least one message"},
		"no max tokens":        {`{"model":"m","messages":[{"role":"user","content":"x"}]}`, "max_tokens"},
		"bad role":             {`{"model":"m","max_tokens":1,"messages":[{"role":"bot","content":"x"}]}`, "messages[0].role"},
		"missing content":      {`{"model":"m","max_tokens":1,"messages":[{"role":"user"}]}`, "messages[0].content"},
		"content wrong type":   {`{"model":"m","max_tokens":1,"messages":[{"role":"user","content":5}]}`, "string or an array"},
		"unknown block":        {`{"model":"m","max_tokens":1,"messages":[{"role":"user","content":[{"type":"search_result"}]}]}`, "content block type is not supported"},
		"tool_use no id":       {`{"model":"m","max_tokens":1,"messages":[{"role":"assistant","content":[{"type":"tool_use","name":"x"}]}]}`, "tool_use requires"},
		"tool_result no id":    {`{"model":"m","max_tokens":1,"messages":[{"role":"user","content":[{"type":"tool_result"}]}]}`, "tool_use_id"},
		"image no source":      {`{"model":"m","max_tokens":1,"messages":[{"role":"user","content":[{"type":"image"}]}]}`, "source"},
		"system non text":      {`{"model":"m","max_tokens":1,"system":[{"type":"image","source":{"type":"url","url":"u"}}],"messages":[{"role":"user","content":"x"}]}`, "system"},
		"server tool":          {`{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"x"}],"tools":[{"type":"web_search_20250305","name":"web_search"}]}`, "server tool"},
		"bad tool name":        {`{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"x"}],"tools":[{"name":"bad name!","input_schema":{"type":"object"}}]}`, "tool name"},
		"bad schema":           {`{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"x"}],"tools":[{"name":"ok","input_schema":[1]}]}`, "input_schema"},
		"thinking no type":     {`{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"x"}],"thinking":{}}`, "thinking.type"},
		"thinking low budget":  {`{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"x"}],"thinking":{"type":"enabled","budget_tokens":10}}`, "budget_tokens"},
		"bad tool_choice":      {`{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"x"}],"tool_choice":{"type":"sometimes"}}`, "tool_choice.type"},
		"choice tool no name":  {`{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"x"}],"tool_choice":{"type":"tool"}}`, "tool_choice.name"},
		"forced with thinking": {`{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"x"}],"thinking":{"type":"enabled","budget_tokens":2048},"tool_choice":{"type":"any"}}`, "not allowed when thinking is enabled"},
		"bad effort":           {`{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"x"}],"output_config":{"effort":"HIGH!"}}`, "output_config.effort"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			ae := parseErr(t, c.body)
			if !strings.Contains(ae.Message, c.want) {
				t.Fatalf("message %q does not contain %q", ae.Message, c.want)
			}
		})
	}
}

func TestParseRequestCountTokensWithoutMaxTokens(t *testing.T) {
	r := parse(t, `{"model":"m","messages":[{"role":"user","content":"x"}]}`, AllowMissingMaxTokens())
	if r.MaxTokens != 0 {
		t.Fatal("max_tokens invented")
	}
}

func TestParseRequestCustomToolTypeAndAdaptive(t *testing.T) {
	r := parse(t, `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"x"}],
	  "tools":[{"type":"custom","name":"t","input_schema":{"type":"object"}}],"thinking":{"type":"adaptive"}}`)
	if len(r.Tools) != 1 || r.Thinking.Type != upstream.ThinkingAdaptive || r.Thinking.BudgetTokens != nil {
		t.Fatalf("%+v", r)
	}
	// disabled thinking is carried, and does not forbid forced tool_choice.
	r = parse(t, `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"x"}],"thinking":{"type":"disabled"},"tool_choice":{"type":"any"}}`)
	if r.Thinking.Enabled() || r.ToolChoice.Type != "any" {
		t.Fatalf("%+v", r)
	}
}

func TestParseRequestKeepsRawPassThroughValues(t *testing.T) {
	r := parse(t, `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"x"}],"mcp_servers":[{"name":"s"}],"container":"c1"}`)
	var v []map[string]string
	if err := json.Unmarshal(r.MCPServers, &v); err != nil || v[0]["name"] != "s" || string(r.Container) != `"c1"` {
		t.Fatalf("raw pass-through lost: %s %s", r.MCPServers, r.Container)
	}
}
