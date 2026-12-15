// Package translate is the ChatGPT request translator: the canonical,
// Anthropic-shaped *upstream.Request becomes the public Responses API request
// body, stateless (store false) and streaming.
//
// The package is pure. It imports the standard library, the upstream seam
// types and the reasoning seal, and nothing that reaches a network or a login
// store; its output is deterministic bytes. It never mutates the request.
//
// What the body carries, and what it never carries:
//
//   - carried: model, instructions (top-level system only), input (messages,
//     function calls and their outputs, replayed reasoning items), tools,
//     tool_choice, parallel_tool_calls, reasoning and include (only when the
//     client enabled thinking), store false, stream true.
//   - never carried: temperature, top_p, top_k, max_output_tokens, metadata,
//     user, truncation, stop, service_tier, container, context_management,
//     cache_control, defer_loading, and any client credential or header.
//
// Anything that makes the request impossible (a URL image, a PDF, document
// citations, an unknown source kind, MCP servers, an image inside a tool
// result) is a typed refusal from the closed message table, returned before
// any body exists. There is no partial body.
package translate

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// Options are the per-call inputs the request itself does not carry.
type Options struct {
	// Model is the upstream model string: sent as "model" and used as the
	// seal's model tag.
	Model string
	// ReplayReasoning turns on replay of sealed reasoning items. When
	// false every reasoning block of the history is dropped.
	ReplayReasoning bool
}

// Result is a built request body and what was done to the reasoning history.
type Result struct {
	// Body is the JSON request body.
	Body []byte
	// ReasoningInputs are indices into the body's "input" array that hold
	// replayed reasoning items.
	ReasoningInputs []int
	// DroppedReasoning counts thinking and redacted-thinking blocks of the
	// history that did not become an input item.
	DroppedReasoning int
	// UnknownEffort is the client's output_config.effort when the request
	// asked for reasoning, no token budget decided the level, and the word is
	// not one the mapping knows. The body then carries "medium". Empty otherwise.
	UnknownEffort string
}

// errInternal is the closed table's fixed internal-error row (the Ollama
// projection uses the same one). It is used only for a nil request, an empty
// model and a canonical value no parse produces.
func errInternal() *upstream.Error {
	return upstream.NewError(upstream.MessageID("internal"))
}

// reasoningInclude is the include value that makes the upstream return the
// encrypted reasoning item the seal carries.
const reasoningInclude = "reasoning.encrypted_content"

type reasoningCfg struct {
	Effort  string `json:"effort"`
	Summary string `json:"summary"`
}

type toolWire struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
	// Strict is written explicitly on every function tool, always false: an
	// omitted value lets the upstream normalize the schema toward strict mode.
	Strict bool `json:"strict"`
}

type toolChoiceFn struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

// emptySchema is the parameters value for an empty or absent input schema.
var emptySchema = json.RawMessage(`{"type":"object","properties":{}}`)

// Build projects req onto the Responses request body.
func Build(req *upstream.Request, opt Options) (Result, error) {
	if req == nil || opt.Model == "" {
		return Result{}, errInternal()
	}
	if err := checkRefusals(req); err != nil {
		return Result{}, err
	}

	var res Result
	items, dropped, err := buildInput(req.Messages, opt)
	if err != nil {
		return Result{}, err
	}
	res.DroppedReasoning = dropped

	var buf bytes.Buffer
	w := &objWriter{buf: &buf}
	buf.WriteByte('{')
	w.field("model", opt.Model)
	if instr := instructions(req.System); instr != "" {
		w.field("instructions", instr)
	}
	w.name("input")
	buf.WriteByte('[')
	for i, it := range items {
		if i > 0 {
			buf.WriteByte(',')
		}
		if it.reasoning {
			// The sealed item, byte for byte: written verbatim, never
			// re-encoded.
			buf.Write(it.raw)
			res.ReasoningInputs = append(res.ReasoningInputs, i)
			continue
		}
		w.value(it.v)
	}
	buf.WriteByte(']')

	if len(req.Tools) > 0 {
		tools := make([]toolWire, 0, len(req.Tools))
		for _, t := range req.Tools {
			tools = append(tools, toolWire{
				Type: "function", Name: t.Name, Description: t.Description,
				Parameters: schemaOrDefault(t.InputSchema), Strict: false,
			})
		}
		w.field("tools", tools)
		if tc := toolChoice(req.ToolChoice); tc != nil {
			w.field("tool_choice", tc)
		}
		parallel := true
		if req.ToolChoice != nil && req.ToolChoice.DisableParallelToolUse != nil && *req.ToolChoice.DisableParallelToolUse {
			parallel = false
		}
		w.field("parallel_tool_calls", parallel)
	}
	if req.Thinking.Enabled() {
		level, unknown := effort(req)
		res.UnknownEffort = unknown
		w.field("reasoning", reasoningCfg{Effort: level, Summary: "auto"})
		w.field("include", []string{reasoningInclude})
	}
	w.field("store", false)
	w.field("stream", true)
	buf.WriteByte('}')
	if w.err != nil {
		return Result{}, errInternal()
	}
	res.Body = buf.Bytes()
	return res, nil
}

// objWriter writes JSON object members in call order. Values are encoded with
// HTML escaping off; the first encoding failure is kept and reported once.
type objWriter struct {
	buf   *bytes.Buffer
	wrote bool
	err   error
}

func (w *objWriter) name(n string) {
	if w.wrote {
		w.buf.WriteByte(',')
	}
	w.wrote = true
	w.buf.WriteByte('"')
	w.buf.WriteString(n)
	w.buf.WriteString(`":`)
}

func (w *objWriter) field(n string, v any) {
	w.name(n)
	w.value(v)
}

func (w *objWriter) value(v any) {
	var tmp bytes.Buffer
	enc := json.NewEncoder(&tmp)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		if w.err == nil {
			w.err = err
		}
		w.buf.WriteString("null")
		return
	}
	w.buf.Write(bytes.TrimRight(tmp.Bytes(), "\n"))
}

// instructions joins the top-level system text blocks. System never reaches
// the input array.
func instructions(s upstream.System) string {
	texts := make([]string, 0, len(s.Blocks))
	for _, b := range s.Blocks {
		if b.Type == upstream.BlockText {
			texts = append(texts, b.Text)
		}
	}
	return strings.Join(texts, "\n\n")
}

// schemaOrDefault returns the tool's input schema, or the empty object schema
// when the client sent none (absent, null or an empty object).
func schemaOrDefault(raw json.RawMessage) json.RawMessage {
	switch strings.TrimSpace(string(raw)) {
	case "", "null", "{}":
		return emptySchema
	}
	return raw
}

// toolChoice maps the client's tool_choice; nil means omit it.
func toolChoice(tc *upstream.ToolChoice) any {
	if tc == nil {
		return nil
	}
	switch tc.Type {
	case "auto":
		return "auto"
	case "any":
		return "required"
	case "none":
		return "none"
	case "tool":
		return toolChoiceFn{Type: "function", Name: tc.Name}
	}
	return nil
}

// effort maps the thinking config to a reasoning effort. A token budget picks a
// band and wins over output_config.effort. Otherwise low, medium, high, xhigh
// and max are sent as they are, and an absent effort is medium. A word the
// mapping does not know is also medium; it is returned as the second value so
// the caller can say so.
func effort(req *upstream.Request) (level, unknown string) {
	th := req.Thinking
	if th.Type == upstream.ThinkingEnabled && th.BudgetTokens != nil {
		switch b := *th.BudgetTokens; {
		case b < 8192:
			return "low", ""
		case b < 24576:
			return "medium", ""
		default:
			return "high", ""
		}
	}
	switch req.OutputEffort {
	case "low", "medium", "high", "xhigh", "max":
		return req.OutputEffort, ""
	case "":
		return "medium", ""
	}
	return "medium", req.OutputEffort
}
