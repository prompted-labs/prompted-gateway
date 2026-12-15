package upstream

import "encoding/json"

// Request is the canonical, upstream-neutral request: the front-door
// parse is owned once (translate.ParseRequest) and each adapter projects from
// this value, never from client bytes. Adapters treat it as read-only.
//
// Pass-through fields stay raw JSON so an adapter can forward them with their
// original value (every leaf value in an Ollama body equals a value in the
// canonical request or is the upstream model).
type Request struct {
	// RequestID is the stamp-only correlation id; empty in tests.
	RequestID string
	// RequestedModel is the client's model string, echoed in the response.
	RequestedModel string
	// Route is what Resolve decided. Adapters send Route.Model upstream.
	Route Route

	System   System
	Messages []Message
	Tools    []Tool
	// ToolChoice is nil when the client sent none.
	ToolChoice *ToolChoice
	// Thinking is nil when the client sent no thinking config.
	Thinking *ThinkingConfig
	// OutputEffort is output_config.effort as sent (low, medium, high, xhigh, max) or "".
	OutputEffort string

	MaxTokens     int
	StopSequences []string
	Sampling      Sampling
	// Stream is the CLIENT's stream flag. Adapters always call upstream with
	// streaming on.
	Stream bool

	// Pass-through values, raw as sent; nil/empty when absent.
	Metadata          json.RawMessage
	ContextManagement json.RawMessage
	Container         json.RawMessage
	MCPServers        json.RawMessage
	ServiceTier       string

	// InputTokensEstimate is the gateway's input estimate (used for preflights and
	// message_start). Zero when the server has not set it.
	InputTokensEstimate int
}

// Role is a message role. The parse admits user, assistant and the inline
// system form a real Claude Code session emits inside messages.
type Role string

// Message roles.
const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleSystem    Role = "system"
)

// System is the top-level system prompt. IsString records that the client sent
// a bare string, so a projection can pass the original form.
type System struct {
	Blocks   []Block
	IsString bool
}

// Present reports whether the client sent a non-empty system prompt.
func (s System) Present() bool { return len(s.Blocks) > 0 }

// Message is one conversation turn. IsString records a bare-string content.
type Message struct {
	Role     Role
	Content  []Block
	IsString bool
}

// BlockType is the closed set of canonical content-block types. It is an integer
// enum on purpose: the wire spellings of the reasoning block types live only in
// the canonical parse and the synthesizer wire structs (a structural
// allowlist enforces this), never in an adapter.
type BlockType uint8

// Canonical block types.
const (
	BlockInvalid BlockType = iota
	BlockText
	BlockImage
	BlockDocument
	BlockToolUse
	BlockToolResult
	BlockThinking
	BlockRedactedThinking
)

// MediaSourceKind is how an image or document carries its data.
type MediaSourceKind uint8

// Media source kinds.
const (
	SourceBase64 MediaSourceKind = iota + 1
	SourceURL
	SourceText
	// SourceOther is any source type the gateway does not know (files API,
	// content blocks); adapters refuse it.
	SourceOther
)

// MediaSource is the source of an image or document block.
type MediaSource struct {
	Kind      MediaSourceKind
	MediaType string
	Data      string // base64 payload (SourceBase64)
	URL       string // SourceURL
	Text      string // SourceText (a text document)
}

// Block is one canonical content block. Only the fields for its Type are set.
type Block struct {
	Type BlockType

	// BlockText.
	Text string

	// BlockImage, BlockDocument.
	Source    *MediaSource
	Citations bool // BlockDocument: the client asked for citations

	// BlockToolUse.
	ID    string
	Name  string
	Input json.RawMessage

	// BlockToolResult. Content is the result content; ContentIsString records a
	// bare-string result.
	ToolUseID       string
	Content         []Block
	ContentIsString bool
	IsError         bool

	// BlockThinking (replayed history) and BlockRedactedThinking.
	Thinking  string
	Signature string
	Data      string

	// CacheControl is the client's marker as sent; adapters strip it (Dd).
	CacheControl json.RawMessage
}

// Tool is a custom (client-executed) tool. Server tools are refused at parse.
type Tool struct {
	Name         string
	Description  string
	InputSchema  json.RawMessage
	Strict       *bool
	DeferLoading *bool
	CacheControl json.RawMessage
}

// ToolChoice is the tool_choice field. Type is auto, any, tool or none.
type ToolChoice struct {
	Type                   string
	Name                   string
	DisableParallelToolUse *bool
}

// Thinking config types as sent by the client.
const (
	ThinkingEnabled  = "enabled"
	ThinkingDisabled = "disabled"
	ThinkingAdaptive = "adaptive"
)

// ThinkingConfig is the client's thinking request, validated at parse.
type ThinkingConfig struct {
	Type         string
	BudgetTokens *int
	Display      string
}

// Enabled reports whether the client asked for thinking (enabled or adaptive).
func (t *ThinkingConfig) Enabled() bool {
	return t != nil && (t.Type == ThinkingEnabled || t.Type == ThinkingAdaptive)
}

// Sampling carries the sampling parameters the client sent (nil = absent).
type Sampling struct {
	Temperature *float64
	TopP        *float64
	TopK        *int
}
