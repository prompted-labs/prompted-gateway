package tools

import (
	"fmt"
	"strings"

	"github.com/prompted-labs/prompted-gateway/internal/envelope"
)

// ToolKind classifies an Anthropic tool by how (and whether) this gateway can
// deliver it. Custom tools are client-executed and round-trip fully; every other
// kind is an Anthropic server tool that runs on Anthropic's own infrastructure
// and therefore cannot be executed by either upstream.
type ToolKind int

const (
	// ToolCustom is a client-side tool: {name, description, input_schema} with no
	// server `type`. Claude Code's Bash/Read/Edit and MCP tools are all customs.
	ToolCustom ToolKind = iota
	// ToolServerWebSearch is Anthropic's web_search server tool.
	ToolServerWebSearch
	// ToolServerComputerUse is the computer-use server tool.
	ToolServerComputerUse
	// ToolServerBash is the server-side bash tool.
	ToolServerBash
	// ToolServerTextEditor is the server-side text_editor tool.
	ToolServerTextEditor
	// ToolServerCodeExecution is the code_execution server tool.
	ToolServerCodeExecution
	// ToolServerUnknown is a tool carrying a non-empty `type` that is not a
	// recognized custom tool and not a known server tool — treated as a server
	// tool for the honest-limitation surface (fail typed, never silently accept).
	ToolServerUnknown
)

// serverToolPrefixes maps the recognized Anthropic server-tool `type` prefixes to
// their kind. Anthropic versions these types with a date suffix
// (e.g. "computer_20250124", "web_search_20250305"), so classification is by
// prefix, not exact match — a new version must still be recognized as the same
// server tool rather than falling through to ToolServerUnknown.
var serverToolPrefixes = []struct {
	prefix string
	kind   ToolKind
}{
	{"web_search", ToolServerWebSearch},
	{"computer", ToolServerComputerUse},
	{"bash", ToolServerBash},
	{"text_editor", ToolServerTextEditor},
	{"code_execution", ToolServerCodeExecution},
}

// ClassifyTool determines a tool's kind. A tool with no `type` is a custom
// (client-side) tool; a tool whose `type` matches a known server-tool prefix is
// that server tool; any other non-empty `type` is ToolServerUnknown so it is
// still surfaced as an unsupported server tool rather than forwarded as a
// malformed schemaless custom.
func ClassifyTool(def AnthropicToolDef) ToolKind {
	if def.Type == "" {
		return ToolCustom
	}
	for _, p := range serverToolPrefixes {
		if strings.HasPrefix(def.Type, p.prefix) {
			return p.kind
		}
	}
	return ToolServerUnknown
}

// serverToolLabel returns a human-readable name for a server-tool kind, used in
// the limitation message.
func serverToolLabel(kind ToolKind) string {
	switch kind {
	case ToolServerWebSearch:
		return "web_search"
	case ToolServerComputerUse:
		return "computer_use"
	case ToolServerBash:
		return "bash"
	case ToolServerTextEditor:
		return "text_editor"
	case ToolServerCodeExecution:
		return "code_execution"
	default:
		return "server"
	}
}

// ServerToolLimitation builds the typed limitation returned when a request
// includes an Anthropic server tool. Anthropic server tools execute on
// Anthropic's own infrastructure; neither upstream can run them, so the
// honest disposition is a typed invalid_request_error naming the specific tool —
// never a silent acceptance that would forward a tool the upstream cannot honor
// and leave the client waiting on a capability that will never fire.
//
// web_search is called out with distinct wording: this gateway does not emulate
// it with a synthesized result path, because that would be a fabricated
// capability, not a real one. Until genuine execution is provisioned (for
// example a separate Anthropic credential), every server tool, web_search
// included, is an honest, typed limitation.
func ServerToolLimitation(kind ToolKind, def AnthropicToolDef) *envelope.APIError {
	if kind == ToolCustom {
		return nil
	}
	label := serverToolLabel(kind)
	name := def.Name
	if name == "" {
		name = def.Type
	}
	var msg string
	switch kind {
	case ToolServerWebSearch:
		msg = fmt.Sprintf(
			"server tool %q (web_search) is not supported: it runs on Anthropic's infrastructure and cannot be executed by this gateway's upstream. This gateway does not emulate web_search results.",
			name,
		)
	default:
		msg = fmt.Sprintf(
			"server tool %q (%s) is not supported: Anthropic server tools run on Anthropic's infrastructure and cannot be executed by this gateway's upstream.",
			name, label,
		)
	}
	return envelope.NewAPIError(envelope.ErrorInvalidRequest, msg)
}
