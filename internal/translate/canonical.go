package translate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"

	"github.com/prompted-labs/prompted-gateway/internal/envelope"
	"github.com/prompted-labs/prompted-gateway/internal/thinking"
	"github.com/prompted-labs/prompted-gateway/internal/tools"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// This file is the canonical front-door parse: the Anthropic
// Messages body becomes an upstream-neutral upstream.Request exactly once, and
// every adapter projects from it.
//
// The wire spellings of the reasoning block types appear here and in the stream
// relay's wire structs only (a structural allowlist test enforces this).

// ParseOption tunes ParseRequest.
type ParseOption func(*parseCfg)

type parseCfg struct{ allowNoMaxTokens bool }

// AllowMissingMaxTokens is for the count_tokens endpoint, whose body carries no
// max_tokens.
func AllowMissingMaxTokens() ParseOption { return func(c *parseCfg) { c.allowNoMaxTokens = true } }

type rawRequest struct {
	Model             string            `json:"model"`
	System            json.RawMessage   `json:"system"`
	Messages          []rawMessage      `json:"messages"`
	Tools             []json.RawMessage `json:"tools"`
	ToolChoice        json.RawMessage   `json:"tool_choice"`
	Thinking          json.RawMessage   `json:"thinking"`
	OutputConfig      json.RawMessage   `json:"output_config"`
	MaxTokens         int               `json:"max_tokens"`
	StopSequences     []string          `json:"stop_sequences"`
	Stream            bool              `json:"stream"`
	Temperature       *float64          `json:"temperature"`
	TopP              *float64          `json:"top_p"`
	TopK              *int              `json:"top_k"`
	Metadata          json.RawMessage   `json:"metadata"`
	ContextManagement json.RawMessage   `json:"context_management"`
	Container         json.RawMessage   `json:"container"`
	MCPServers        json.RawMessage   `json:"mcp_servers"`
	ServiceTier       string            `json:"service_tier"`
}

type rawMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type rawBlock struct {
	Type         string          `json:"type"`
	Text         string          `json:"text"`
	Source       json.RawMessage `json:"source"`
	Citations    json.RawMessage `json:"citations"`
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Input        json.RawMessage `json:"input"`
	ToolUseID    string          `json:"tool_use_id"`
	Content      json.RawMessage `json:"content"`
	IsError      bool            `json:"is_error"`
	Thinking     string          `json:"thinking"`
	Signature    string          `json:"signature"`
	Data         string          `json:"data"`
	CacheControl json.RawMessage `json:"cache_control"`
}

type rawSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
	URL       string `json:"url"`
}

type rawTool struct {
	Type         string          `json:"type"`
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	InputSchema  json.RawMessage `json:"input_schema"`
	Strict       *bool           `json:"strict"`
	DeferLoading *bool           `json:"defer_loading"`
	CacheControl json.RawMessage `json:"cache_control"`
}

var effortRe = regexp.MustCompile(`^[a-z]{1,16}$`)

func invalid(format string, a ...any) *envelope.APIError {
	return envelope.NewAPIError(envelope.ErrorInvalidRequest, fmt.Sprintf(format, a...))
}

// ParseRequest parses an Anthropic Messages body into the canonical request. It
// returns a typed *envelope.APIError (invalid_request_error, verbatim field
// message) for every client-correctable problem, so the shared envelope renders
// a spec-valid 400; it never forwards anything unvalidated.
//
// Route, RequestID and InputTokensEstimate are not parse concerns; the server
// sets them after Resolve.
func ParseRequest(body []byte, opts ...ParseOption) (*upstream.Request, error) {
	var cfg parseCfg
	for _, o := range opts {
		o(&cfg)
	}
	var raw rawRequest
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, invalid("request body is not a valid Messages request: %s", err.Error())
	}
	if len(raw.Messages) == 0 {
		return nil, invalid("messages: at least one message is required")
	}
	if raw.MaxTokens <= 0 && !cfg.allowNoMaxTokens {
		return nil, invalid("max_tokens: a positive integer is required")
	}

	req := &upstream.Request{
		RequestedModel:    raw.Model,
		MaxTokens:         raw.MaxTokens,
		StopSequences:     raw.StopSequences,
		Stream:            raw.Stream,
		Sampling:          upstream.Sampling{Temperature: raw.Temperature, TopP: raw.TopP, TopK: raw.TopK},
		Metadata:          rawOrNil(raw.Metadata),
		ContextManagement: rawOrNil(raw.ContextManagement),
		Container:         rawOrNil(raw.Container),
		MCPServers:        rawOrNil(raw.MCPServers),
		ServiceTier:       raw.ServiceTier,
	}

	sys, err := parseSystem(raw.System)
	if err != nil {
		return nil, err
	}
	req.System = sys

	for i, m := range raw.Messages {
		msg, err := parseMessage(i, m)
		if err != nil {
			return nil, err
		}
		req.Messages = append(req.Messages, msg)
	}

	for i, rt := range raw.Tools {
		var t rawTool
		if err := json.Unmarshal(rt, &t); err != nil {
			return nil, invalid("tools[%d]: invalid object: %s", i, err.Error())
		}
		if aerr := tools.ValidateNeutral(t.Name, t.Type, t.InputSchema); aerr != nil {
			return nil, aerr
		}
		req.Tools = append(req.Tools, upstream.Tool{
			Name: t.Name, Description: t.Description, InputSchema: rawOrNil(t.InputSchema),
			Strict: t.Strict, DeferLoading: t.DeferLoading, CacheControl: rawOrNil(t.CacheControl),
		})
	}

	th, aerr := thinking.ParseNeutral(raw.Thinking)
	if aerr != nil {
		return nil, aerr
	}
	if th != nil {
		req.Thinking = &upstream.ThinkingConfig{Type: th.Type, BudgetTokens: th.BudgetTokens, Display: th.Display}
	}

	if tc, err := parseToolChoice(raw.ToolChoice); err != nil {
		return nil, err
	} else if tc != nil {
		req.ToolChoice = tc
		if verr := tools.ValidateToolChoiceThinking(&tools.ToolChoice{Type: tc.Type, Name: tc.Name}, req.Thinking.Enabled()); verr != nil {
			return nil, verr
		}
	}

	if len(raw.OutputConfig) > 0 && !isNull(raw.OutputConfig) {
		var oc struct {
			Effort string `json:"effort"`
		}
		if err := json.Unmarshal(raw.OutputConfig, &oc); err != nil {
			return nil, invalid("output_config: invalid object: %s", err.Error())
		}
		if oc.Effort != "" && !effortRe.MatchString(oc.Effort) {
			return nil, invalid("output_config.effort: must be a lowercase word")
		}
		req.OutputEffort = oc.Effort
	}
	return req, nil
}

func isNull(r json.RawMessage) bool { return bytes.Equal(bytes.TrimSpace(r), []byte("null")) }

func rawOrNil(r json.RawMessage) json.RawMessage {
	if len(r) == 0 || isNull(r) {
		return nil
	}
	return append(json.RawMessage(nil), r...)
}

func parseSystem(raw json.RawMessage) (upstream.System, error) {
	if len(raw) == 0 || isNull(raw) {
		return upstream.System{}, nil
	}
	blocks, isString, err := parseContent(raw, "system")
	if err != nil {
		return upstream.System{}, err
	}
	for _, b := range blocks {
		if b.Type != upstream.BlockText {
			return upstream.System{}, invalid("system: only text blocks are allowed")
		}
	}
	return upstream.System{Blocks: blocks, IsString: isString}, nil
}

func parseMessage(i int, m rawMessage) (upstream.Message, error) {
	var role upstream.Role
	switch upstream.Role(m.Role) {
	case upstream.RoleUser, upstream.RoleAssistant, upstream.RoleSystem:
		role = upstream.Role(m.Role)
	default:
		return upstream.Message{}, invalid("messages[%d].role: must be \"user\" or \"assistant\"", i)
	}
	blocks, isString, err := parseContent(m.Content, fmt.Sprintf("messages[%d].content", i))
	if err != nil {
		return upstream.Message{}, err
	}
	return upstream.Message{Role: role, Content: blocks, IsString: isString}, nil
}

// parseContent reads a content value: a string, or an array of blocks.
func parseContent(raw json.RawMessage, path string) ([]upstream.Block, bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || isNull(trimmed) {
		return nil, false, invalid("%s: field required", path)
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return nil, false, invalid("%s: invalid string: %s", path, err.Error())
		}
		return []upstream.Block{{Type: upstream.BlockText, Text: s}}, true, nil
	}
	var rbs []rawBlock
	if err := json.Unmarshal(trimmed, &rbs); err != nil {
		return nil, false, invalid("%s: must be a string or an array of content blocks", path)
	}
	out := make([]upstream.Block, 0, len(rbs))
	for j, rb := range rbs {
		b, err := parseBlock(rb, fmt.Sprintf("%s[%d]", path, j))
		if err != nil {
			return nil, false, err
		}
		out = append(out, b)
	}
	return out, false, nil
}

func parseBlock(rb rawBlock, path string) (upstream.Block, error) {
	b := upstream.Block{CacheControl: rawOrNil(rb.CacheControl)}
	switch rb.Type {
	case "text":
		b.Type, b.Text = upstream.BlockText, rb.Text
	case "image":
		src, err := parseSource(rb.Source, path)
		if err != nil {
			return b, err
		}
		b.Type, b.Source = upstream.BlockImage, src
	case "document":
		src, err := parseSource(rb.Source, path)
		if err != nil {
			return b, err
		}
		b.Type, b.Source = upstream.BlockDocument, src
		b.Citations = citationsEnabled(rb.Citations)
	case "tool_use":
		if rb.ID == "" || rb.Name == "" {
			return b, invalid("%s: tool_use requires id and name", path)
		}
		b.Type, b.ID, b.Name, b.Input = upstream.BlockToolUse, rb.ID, rb.Name, rawOrNil(rb.Input)
	case "tool_result":
		if rb.ToolUseID == "" {
			return b, invalid("%s: tool_result requires tool_use_id", path)
		}
		b.Type, b.ToolUseID, b.IsError = upstream.BlockToolResult, rb.ToolUseID, rb.IsError
		if len(rb.Content) == 0 || isNull(rb.Content) {
			b.Content, b.ContentIsString = nil, false
		} else {
			content, isString, err := parseContent(rb.Content, path+".content")
			if err != nil {
				return b, err
			}
			b.Content, b.ContentIsString = content, isString
		}
	case "thinking":
		b.Type, b.Thinking, b.Signature = upstream.BlockThinking, rb.Thinking, rb.Signature
	case "redacted_thinking":
		b.Type, b.Data = upstream.BlockRedactedThinking, rb.Data
	default:
		return b, invalid("%s: this content block type is not supported", path)
	}
	return b, nil
}

func parseSource(raw json.RawMessage, path string) (*upstream.MediaSource, error) {
	if len(raw) == 0 || isNull(raw) {
		return nil, invalid("%s.source: field required", path)
	}
	var s rawSource
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, invalid("%s.source: invalid object: %s", path, err.Error())
	}
	switch s.Type {
	case "base64":
		return &upstream.MediaSource{Kind: upstream.SourceBase64, MediaType: s.MediaType, Data: s.Data}, nil
	case "url":
		return &upstream.MediaSource{Kind: upstream.SourceURL, MediaType: s.MediaType, URL: s.URL}, nil
	case "text":
		return &upstream.MediaSource{Kind: upstream.SourceText, MediaType: s.MediaType, Text: s.Data}, nil
	default:
		return &upstream.MediaSource{Kind: upstream.SourceOther, MediaType: s.MediaType}, nil
	}
}

func citationsEnabled(raw json.RawMessage) bool {
	if len(raw) == 0 || isNull(raw) {
		return false
	}
	var c struct {
		Enabled bool `json:"enabled"`
	}
	return json.Unmarshal(raw, &c) == nil && c.Enabled
}

func parseToolChoice(raw json.RawMessage) (*upstream.ToolChoice, error) {
	if len(raw) == 0 || isNull(raw) {
		return nil, nil
	}
	var tc struct {
		Type                   string `json:"type"`
		Name                   string `json:"name"`
		DisableParallelToolUse *bool  `json:"disable_parallel_tool_use"`
	}
	if err := json.Unmarshal(raw, &tc); err != nil {
		return nil, invalid("tool_choice: invalid object: %s", err.Error())
	}
	switch tc.Type {
	case tools.ChoiceAuto, tools.ChoiceAny, tools.ChoiceNone:
	case tools.ChoiceTool:
		if tc.Name == "" {
			return nil, invalid("tool_choice.name: required when tool_choice.type is \"tool\"")
		}
	default:
		return nil, invalid("tool_choice.type: must be one of \"auto\", \"any\", \"tool\", \"none\"")
	}
	return &upstream.ToolChoice{Type: tc.Type, Name: tc.Name, DisableParallelToolUse: tc.DisableParallelToolUse}, nil
}
