package tools

import (
	"encoding/json"
	"fmt"
	"regexp"

	"github.com/prompted-labs/prompted-gateway/internal/envelope"
)

// toolNameRe is the Anthropic tool-name constraint: 1-64 chars of
// [a-zA-Z0-9_-]. A name that violates it is rejected at the gateway with a typed
// invalid_request_error rather than forwarded to produce an opaque upstream 400.
var toolNameRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// AnthropicToolDef is the subset of an Anthropic `tools[]` entry this gateway
// reads. Custom (client-side) tools carry {name, description, input_schema} with
// no `type`; Anthropic server tools carry a versioned `type` (e.g.
// "computer_20250124") and are classified separately. Fields the gateway does
// not act on (input_examples, cache_control, strict, defer_loading,
// eager_input_streaming, allowed_callers) are tolerated by being ignored, never
// by erroring: an unknown-but-legal field must not break the request.
type AnthropicToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
	Type        string          `json:"type,omitempty"`
}

// ValidateNeutral is the upstream-neutral tool validation: it
// refuses an Anthropic server tool with the typed server-tool limitation (both
// upstreams refuse server tools), checks the tool name constraint and requires
// input_schema, when present, to be a JSON object. It does not translate the
// tool into any upstream shape and never rewrites the schema; adapters project
// the validated definition.
//
// typ is the tool's `type` field: empty and "custom" both mean a client-executed
// tool. Any other value is a server tool.
func ValidateNeutral(name, typ string, inputSchema json.RawMessage) *envelope.APIError {
	if typ != "" && typ != "custom" {
		def := AnthropicToolDef{Name: name, Type: typ}
		if kind := ClassifyTool(def); kind != ToolCustom {
			return ServerToolLimitation(kind, def)
		}
	}
	if !toolNameRe.MatchString(name) {
		return envelope.NewAPIError(envelope.ErrorInvalidRequest,
			fmt.Sprintf("tool name %q is invalid: names must match ^[a-zA-Z0-9_-]{1,64}$", name))
	}
	if len(inputSchema) > 0 && string(inputSchema) != "null" {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(inputSchema, &obj); err != nil || obj == nil {
			return envelope.NewAPIError(envelope.ErrorInvalidRequest,
				fmt.Sprintf("tool %q has an invalid input_schema: it must be a JSON object", name))
		}
	}
	return nil
}
