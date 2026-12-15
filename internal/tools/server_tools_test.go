package tools

import (
	"strings"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/envelope"
)

// TestClassifyTool asserts the server-tool classification: no type → custom; known
// versioned server-tool type prefixes → their server kind; an unrecognized
// non-empty type → ToolServerUnknown (still a server tool, not a silent custom).
func TestClassifyTool(t *testing.T) {
	cases := []struct {
		name string
		def  AnthropicToolDef
		want ToolKind
	}{
		{"custom (no type)", AnthropicToolDef{Name: "Bash"}, ToolCustom},
		{"web_search", AnthropicToolDef{Name: "web_search", Type: "web_search_20250305"}, ToolServerWebSearch},
		{"computer_use", AnthropicToolDef{Name: "computer", Type: "computer_20250124"}, ToolServerComputerUse},
		{"bash server", AnthropicToolDef{Name: "bash", Type: "bash_20250124"}, ToolServerBash},
		{"text_editor", AnthropicToolDef{Name: "str_replace", Type: "text_editor_20250124"}, ToolServerTextEditor},
		{"code_execution", AnthropicToolDef{Name: "code", Type: "code_execution_20250522"}, ToolServerCodeExecution},
		{"unknown server type", AnthropicToolDef{Name: "mystery", Type: "quantum_20990101"}, ToolServerUnknown},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ClassifyTool(c.def); got != c.want {
				t.Errorf("ClassifyTool = %v, want %v", got, c.want)
			}
		})
	}
}

// TestServerToolLimitation_TypedNotSilent is the honesty guard: every server
// tool (including web_search) produces a typed invalid_request_error — a real,
// disclosed limitation — never a nil (silent accept). Custom tools produce no
// limitation.
func TestServerToolLimitation_TypedNotSilent(t *testing.T) {
	serverKinds := []struct {
		kind ToolKind
		def  AnthropicToolDef
	}{
		{ToolServerWebSearch, AnthropicToolDef{Name: "web_search", Type: "web_search_20250305"}},
		{ToolServerComputerUse, AnthropicToolDef{Name: "computer", Type: "computer_20250124"}},
		{ToolServerBash, AnthropicToolDef{Name: "bash", Type: "bash_20250124"}},
		{ToolServerTextEditor, AnthropicToolDef{Name: "editor", Type: "text_editor_20250124"}},
		{ToolServerCodeExecution, AnthropicToolDef{Name: "code", Type: "code_execution_20250522"}},
		{ToolServerUnknown, AnthropicToolDef{Name: "mystery", Type: "quantum_20990101"}},
	}
	for _, c := range serverKinds {
		t.Run(c.def.Type, func(t *testing.T) {
			err := ServerToolLimitation(c.kind, c.def)
			if err == nil {
				t.Fatal("server tool must surface a typed limitation, not a silent accept (nil)")
			}
			if err.ErrType != envelope.ErrorInvalidRequest {
				t.Errorf("error type = %q, want invalid_request_error", err.ErrType)
			}
			// The message must name the tool so the client can act on it.
			if !strings.Contains(err.Message, c.def.Name) && !strings.Contains(err.Message, c.def.Type) {
				t.Errorf("limitation message should identify the tool: %q", err.Message)
			}
			if !strings.Contains(strings.ToLower(err.Message), "not supported") {
				t.Errorf("limitation message should state it is not supported: %q", err.Message)
			}
		})
	}
}

// TestServerToolLimitation_WebSearchHonest asserts the web_search limitation is
// honestly characterized: it does NOT claim an emulated result path, and it
// discloses that this gateway does not fabricate results.
func TestServerToolLimitation_WebSearchHonest(t *testing.T) {
	err := ServerToolLimitation(ToolServerWebSearch, AnthropicToolDef{Name: "web_search", Type: "web_search_20250305"})
	if err == nil {
		t.Fatal("web_search must surface a typed limitation")
	}
	if !strings.Contains(strings.ToLower(err.Message), "emulate") {
		t.Errorf("web_search message should disclose it does not emulate results: %q", err.Message)
	}
}

// TestServerToolLimitation_CustomIsNil asserts a custom (client) tool produces no
// limitation — customs are the tools that genuinely round-trip.
func TestServerToolLimitation_CustomIsNil(t *testing.T) {
	if err := ServerToolLimitation(ToolCustom, AnthropicToolDef{Name: "Bash"}); err != nil {
		t.Errorf("custom tool should have no limitation, got %v", err)
	}
}
