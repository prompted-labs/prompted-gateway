package ollama

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// ProjectOpts tunes BuildBody.
type ProjectOpts struct {
	// EmitThinking forwards the client's thinking request config (type and
	// budget_tokens, as sent) when the client enabled it. The adapter sets it per
	// request: true only when the client enabled thinking and the model can think.
	// When false the field is omitted and upstream thinking blocks
	// are hidden by the decoder.
	EmitThinking bool
}

// errInternal is the closed table's fixed fallback row. It is used only for a
// programmer error (a nil request, a block type the canonical parse cannot
// produce); it carries no text of this package.
func errInternal() *upstream.Error {
	return upstream.NewError(upstream.MessageID("internal"))
}

// The wire structs below fix the JSON field order so the body is deterministic.
// A field is omitted only when the canonical request did not carry it.

type wireRequest struct {
	Model             string          `json:"model"`
	MaxTokens         int             `json:"max_tokens,omitempty"`
	Stream            bool            `json:"stream"`
	System            any             `json:"system,omitempty"`
	Messages          []wireMessage   `json:"messages"`
	Tools             []wireTool      `json:"tools,omitempty"`
	ToolChoice        *wireToolChoice `json:"tool_choice,omitempty"`
	Thinking          *wireThinking   `json:"thinking,omitempty"`
	Temperature       *float64        `json:"temperature,omitempty"`
	TopP              *float64        `json:"top_p,omitempty"`
	TopK              *int            `json:"top_k,omitempty"`
	StopSequences     []string        `json:"stop_sequences,omitempty"`
	Metadata          json.RawMessage `json:"metadata,omitempty"`
	ContextManagement json.RawMessage `json:"context_management,omitempty"`
	Container         json.RawMessage `json:"container,omitempty"`
	ServiceTier       string          `json:"service_tier,omitempty"`
	OutputConfig      *wireOutput     `json:"output_config,omitempty"`
}

type wireMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type wireText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type wireMedia struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

type wireImage struct {
	Type   string    `json:"type"`
	Source wireMedia `json:"source"`
}

type wireToolUse struct {
	Type  string          `json:"type"`
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

type wireToolResult struct {
	Type      string `json:"type"`
	ToolUseID string `json:"tool_use_id"`
	Content   any    `json:"content,omitempty"`
	IsError   bool   `json:"is_error,omitempty"`
}

type wireTool struct {
	Name         string          `json:"name"`
	Description  string          `json:"description,omitempty"`
	InputSchema  json.RawMessage `json:"input_schema,omitempty"`
	Strict       *bool           `json:"strict,omitempty"`
	DeferLoading *bool           `json:"defer_loading,omitempty"`
}

type wireToolChoice struct {
	Type                   string `json:"type"`
	Name                   string `json:"name,omitempty"`
	DisableParallelToolUse *bool  `json:"disable_parallel_tool_use,omitempty"`
}

type wireThinking struct {
	Type         string `json:"type"`
	BudgetTokens *int   `json:"budget_tokens,omitempty"`
}

type wireOutput struct {
	Effort string `json:"effort"`
}

// BuildBody projects the canonical request onto the Ollama /v1/messages body. The body is the canonical
// request with fields removed or replaced, never synthesized:
//
//   - model is req.Route.Model; "stream" is ALWAYS true. That boolean is the one
//     gateway-chosen value (every route is called streaming).
//   - thinking-type and redacted-thinking history blocks are removed. An
//     assistant message that those removals leave with no blocks is dropped
//     entirely (an empty assistant turn is not a valid history entry and
//     sending one would be inventing content); an assistant message that was
//     already empty is passed as sent. Dropping may leave two adjacent same-role
//     messages; the daemon accepts that.
//   - cache_control is removed everywhere (system, messages, tool results, tools).
//   - the thinking request config is omitted unless opts.EmitThinking and the
//     client enabled it (then type and budget_tokens as sent). "disabled" is
//     never forwarded and no top-level think field is ever sent.
//   - text documents become text blocks with the same text.
//   - inline role "system" messages with empty content ("" or []) are dropped;
//     non-empty ones pass.
//   - everything else passes with its original value and original string or
//     array form.
//
// A tool_use block with no input is sent with an empty object (an empty object
// carries no leaf value).
//
// Unsupported inputs fail BEFORE any call with a typed *upstream.Error from the
// closed table: PDF document, URL image or document, document citations,
// non-empty mcp_servers, and any source type the gateway does not know. The
// image-versus-vision preflight is the adapter's, not done here.
func BuildBody(req *upstream.Request, opts ProjectOpts) ([]byte, error) {
	if req == nil {
		return nil, errInternal()
	}
	if err := checkRefusals(req); err != nil {
		return nil, err
	}

	w := wireRequest{
		Model:             req.Route.Model,
		MaxTokens:         req.MaxTokens,
		Stream:            true,
		Messages:          make([]wireMessage, 0, len(req.Messages)),
		Temperature:       req.Sampling.Temperature,
		TopP:              req.Sampling.TopP,
		TopK:              req.Sampling.TopK,
		StopSequences:     req.StopSequences,
		Metadata:          req.Metadata,
		ContextManagement: req.ContextManagement,
		Container:         req.Container,
		ServiceTier:       req.ServiceTier,
	}

	if req.System.Present() {
		if req.System.IsString {
			w.System = joinText(req.System.Blocks)
		} else {
			blocks, _, err := projectBlocks(req.System.Blocks)
			if err != nil {
				return nil, err
			}
			w.System = blocks
		}
	}

	for _, m := range req.Messages {
		if m.Role == upstream.RoleSystem && emptyContent(m) {
			continue
		}
		var content any
		if m.IsString {
			content = joinText(m.Content)
		} else {
			blocks, removed, err := projectBlocks(m.Content)
			if err != nil {
				return nil, err
			}
			if m.Role == upstream.RoleAssistant && removed && len(blocks) == 0 {
				continue
			}
			content = blocks
		}
		w.Messages = append(w.Messages, wireMessage{Role: string(m.Role), Content: content})
	}

	for _, t := range req.Tools {
		w.Tools = append(w.Tools, wireTool{
			Name: t.Name, Description: t.Description, InputSchema: t.InputSchema,
			Strict: t.Strict, DeferLoading: t.DeferLoading,
		})
	}
	if tc := req.ToolChoice; tc != nil {
		w.ToolChoice = &wireToolChoice{Type: tc.Type, Name: tc.Name, DisableParallelToolUse: tc.DisableParallelToolUse}
	}
	if opts.EmitThinking && req.Thinking.Enabled() {
		w.Thinking = &wireThinking{Type: req.Thinking.Type, BudgetTokens: req.Thinking.BudgetTokens}
	}
	if req.OutputEffort != "" {
		w.OutputConfig = &wireOutput{Effort: req.OutputEffort}
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(&w); err != nil {
		return nil, errInternal()
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// emptyContent reports whether m's content is empty ("" or []).
func emptyContent(m upstream.Message) bool {
	if m.IsString {
		return joinText(m.Content) == ""
	}
	return len(m.Content) == 0
}

// joinText concatenates the text of text blocks; for the string form of content
// there is exactly one.
func joinText(bs []upstream.Block) string {
	if len(bs) == 1 {
		return bs[0].Text
	}
	var sb strings.Builder
	for _, b := range bs {
		if b.Type == upstream.BlockText {
			sb.WriteString(b.Text)
		}
	}
	return sb.String()
}

// projectBlocks projects a block list. removed reports whether any block was
// dropped (history reasoning blocks).
func projectBlocks(bs []upstream.Block) (out []any, removed bool, err error) {
	out = make([]any, 0, len(bs))
	for _, b := range bs {
		pb, keep, perr := projectBlock(b)
		if perr != nil {
			return nil, false, perr
		}
		if !keep {
			removed = true
			continue
		}
		out = append(out, pb)
	}
	return out, removed, nil
}

func projectBlock(b upstream.Block) (any, bool, error) {
	switch b.Type {
	case upstream.BlockText:
		return wireText{Type: "text", Text: b.Text}, true, nil
	case upstream.BlockThinking, upstream.BlockRedactedThinking:
		return nil, false, nil
	case upstream.BlockImage:
		// checkRefusals has already admitted only a base64 source.
		return wireImage{Type: "image", Source: wireMedia{Type: "base64", MediaType: b.Source.MediaType, Data: b.Source.Data}}, true, nil
	case upstream.BlockDocument:
		// checkRefusals has already admitted only a text source.
		return wireText{Type: "text", Text: b.Source.Text}, true, nil
	case upstream.BlockToolUse:
		input := b.Input
		if len(bytes.TrimSpace(input)) == 0 {
			input = json.RawMessage(`{}`)
		}
		return wireToolUse{Type: "tool_use", ID: b.ID, Name: b.Name, Input: input}, true, nil
	case upstream.BlockToolResult:
		tr := wireToolResult{Type: "tool_result", ToolUseID: b.ToolUseID, IsError: b.IsError}
		if b.ContentIsString {
			tr.Content = joinText(b.Content)
		} else {
			inner, _, err := projectBlocks(b.Content)
			if err != nil {
				return nil, false, err
			}
			if len(inner) > 0 || b.Content != nil {
				tr.Content = inner
			}
		}
		return tr, true, nil
	}
	return nil, false, errInternal()
}

// checkRefusals returns the first typed refusal, before anything is built.
func checkRefusals(req *upstream.Request) error {
	if nonEmptyJSON(req.MCPServers) {
		return upstream.NewError(upstream.MsgMCPUnsupported)
	}
	if err := checkBlocks(req.System.Blocks); err != nil {
		return err
	}
	for _, m := range req.Messages {
		if err := checkBlocks(m.Content); err != nil {
			return err
		}
	}
	return nil
}

func checkBlocks(bs []upstream.Block) error {
	for _, b := range bs {
		switch b.Type {
		case upstream.BlockImage:
			if b.Source == nil {
				return upstream.NewError(upstream.MsgSourceUnsupported)
			}
			switch b.Source.Kind {
			case upstream.SourceBase64:
			case upstream.SourceURL:
				return upstream.NewError(upstream.MsgURLImageUnsupported)
			default:
				return upstream.NewError(upstream.MsgSourceUnsupported)
			}
		case upstream.BlockDocument:
			if b.Source == nil {
				return upstream.NewError(upstream.MsgSourceUnsupported)
			}
			switch b.Source.Kind {
			case upstream.SourceText:
			case upstream.SourceURL:
				return upstream.NewError(upstream.MsgURLImageUnsupported)
			case upstream.SourceBase64:
				if isPDF(b.Source.MediaType) {
					return upstream.NewError(upstream.MsgPDFUnsupported)
				}
				return upstream.NewError(upstream.MsgSourceUnsupported)
			default:
				return upstream.NewError(upstream.MsgSourceUnsupported)
			}
			if b.Citations {
				return upstream.NewError(upstream.MsgCitationsUnsupported)
			}
		case upstream.BlockToolResult:
			if err := checkBlocks(b.Content); err != nil {
				return err
			}
		}
	}
	return nil
}

func isPDF(mediaType string) bool {
	mt := strings.ToLower(strings.TrimSpace(mediaType))
	if i := strings.IndexByte(mt, ';'); i >= 0 {
		mt = strings.TrimSpace(mt[:i])
	}
	return mt == "application/pdf"
}

// nonEmptyJSON reports whether raw carries a value other than absent, null, an
// empty array or an empty object.
func nonEmptyJSON(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	switch s {
	case "", "null", "[]", "{}":
		return false
	}
	return true
}
