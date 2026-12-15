package tracer

import (
	"encoding/json"
	"errors"
)

// The tracer's request bodies are built here, by hand, from synthetic strings
// (only the body is hand-built). Nothing in them is taken from any
// other client: the instructions, the prompts and the tool schemas are written for
// this tracer and say nothing about who is calling.

// Config configures a Runner.
type Config struct {
	// Model is the upstream model name every request names. Required: the tracer
	// does not guess one.
	Model string
	// Instructions is the top-level instruction string. Empty means a short neutral
	// sentence.
	Instructions string
	// Effort is the reasoning effort of the reasoning cases. Empty means "low".
	Effort string
	// MaxCapture bounds the bytes of one raw capture held in memory. Zero means
	// 16 MiB.
	MaxCapture int
}

const (
	defaultInstructions = "Answer briefly."
	defaultEffort       = "low"
	defaultMaxCapture   = 16 << 20

	toolLookup = "lookup_unit"
	toolLoose  = "read_note"

	includeReasoning = "reasoning.encrypted_content"
)

// ErrNoModel is returned when Config.Model is empty.
var ErrNoModel = errors.New("tracer: a model name is required")

func (c Config) withDefaults() (Config, error) {
	if c.Model == "" {
		return c, ErrNoModel
	}
	if c.Instructions == "" {
		c.Instructions = defaultInstructions
	}
	if c.Effort == "" {
		c.Effort = defaultEffort
	}
	if c.MaxCapture <= 0 {
		c.MaxCapture = defaultMaxCapture
	}
	return c, nil
}

// ArgKeys returns every argument name of the tracer's own synthetic tool schemas.
// The fixture projector treats these names as known and keeps them: they come from
// the tracer's own schemas, never from a capture.
func ArgKeys() []string {
	return []string{"unit", "precision", "path", "offset", "limit", "pattern"}
}

// looseOptional are the optional parameters of the loose schema (case T-9); the
// record notes, for each, whether it came back absent, null or with a value.
func looseOptional() []string { return []string{"offset", "limit", "pattern"} }

type m = map[string]any

func userMsg(text string) m { return msg("user", "input_text", text) }
func devMsg(text string) m  { return msg("developer", "input_text", text) }
func asstMsg(text string) m { return msg("assistant", "output_text", text) }

func msg(role, partType, text string) m {
	return m{"type": "message", "role": role, "content": []any{m{"type": partType, "text": text}}}
}

// lookupTool is a small schema with one required and one optional parameter. The
// tracer sends every function tool with strict false, as the gateway does.
func lookupTool() m {
	return m{
		"type": "function", "name": toolLookup, "strict": false,
		"description": "Look up one unit by name.",
		"parameters": m{
			"type": "object",
			"properties": m{
				"unit":      m{"type": "string", "description": "the unit name"},
				"precision": m{"type": "integer", "description": "digits after the point"},
			},
			"required": []any{"unit"},
		},
	}
}

// looseTool is a loose, client-style schema: optional parameters, no
// additionalProperties false (case T-9).
func looseTool() m {
	return m{
		"type": "function", "name": toolLoose, "strict": false,
		"description": "Read a note.",
		"parameters": m{
			"type": "object",
			"properties": m{
				"path":    m{"type": "string", "description": "the note name"},
				"offset":  m{"type": "integer", "description": "first line"},
				"limit":   m{"type": "integer", "description": "line count"},
				"pattern": m{"type": "string", "description": "a filter"},
			},
			"required": []any{"path"},
		},
	}
}

// choice names a tool choice: "auto", "required", or a forced function.
func forced(name string) m { return m{"type": "function", "name": name} }

// request is one request body under construction.
type request struct {
	input       []any
	tools       []any
	toolChoice  any
	reasoning   bool
	instruction string
	model       string
	effort      string
}

func (r request) marshal() ([]byte, error) {
	body := m{
		"model":        r.model,
		"instructions": r.instruction,
		"store":        false,
		"stream":       true,
		"input":        r.input,
	}
	if len(r.tools) > 0 {
		body["tools"] = r.tools
		body["tool_choice"] = r.toolChoice
		body["parallel_tool_calls"] = true
	}
	if r.reasoning {
		body["reasoning"] = m{"effort": r.effort, "summary": "auto"}
		body["include"] = []any{includeReasoning}
	}
	return json.Marshal(body)
}

// functionCallItem is a replayed function_call item, with or without its own id.
func functionCallItem(call callRef, withID bool) m {
	it := m{"type": "function_call", "call_id": call.callID, "name": call.name, "arguments": call.arguments}
	if withID && call.id != "" {
		it["id"] = call.id
	}
	return it
}

func functionOutputItem(call callRef, output string) m {
	return m{"type": "function_call_output", "call_id": call.callID, "output": output}
}

// reasoningItem returns the captured reasoning item as returned (raw bytes, every
// field), or with its id removed.
func reasoningItem(raw json.RawMessage, withID bool) (any, error) {
	if withID {
		return raw, nil
	}
	var o map[string]json.RawMessage
	if err := json.Unmarshal(raw, &o); err != nil {
		return nil, err
	}
	delete(o, "id")
	return o, nil
}

// ---- ping body B ------------------------------------------------------
//
// PingBodyLite builds the one alternative hello of the live runner's ping phase: the
// same message the T-1 hello sends, arranged without a top-level instruction string
// (an instruction sits in a developer message of the input instead) and with the
// request fields the public Responses documentation lists for a reasoning model. It
// returns bytes and nothing else: no request, no header, no I/O. The live runner
// does not call it; it sends this body through the Runner's own step code by naming
// the case T1B, so classification, stop errors and recording are the same code as
// for every other request. The key set is exact (RunTracerLiteBodyGate): nothing
// is added, in particular no instructions, no tools and nothing that names a client.
//
// The developer sentence below is written for this tracer; it is not taken or
// derived from any client's prompt.

const (
	liteDeveloperText = "Answer in one short sentence."
	liteSummary       = "auto"
	liteToolChoice    = "auto"
)

type liteContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type liteMessage struct {
	Type    string        `json:"type"`
	Role    string        `json:"role"`
	Content []liteContent `json:"content"`
}

type liteReasoning struct {
	Effort  string `json:"effort"`
	Summary string `json:"summary"`
}

// liteBody is the body, field by field, in wire order.
type liteBody struct {
	Model             string        `json:"model"`
	Stream            bool          `json:"stream"`
	Input             []liteMessage `json:"input"`
	ToolChoice        string        `json:"tool_choice"`
	ParallelToolCalls bool          `json:"parallel_tool_calls"`
	Reasoning         liteReasoning `json:"reasoning"`
	Store             bool          `json:"store"`
	Include           []string      `json:"include"`
}

// PingBodyLite returns the body of ping B for model. An empty model is an error.
func PingBodyLite(model string) ([]byte, error) {
	if model == "" {
		return nil, ErrNoModel
	}
	return json.Marshal(liteBody{
		Model:  model,
		Stream: true,
		Input: []liteMessage{
			{Type: "message", Role: "developer", Content: []liteContent{{Type: "input_text", Text: liteDeveloperText}}},
			{Type: "message", Role: "user", Content: []liteContent{{Type: "input_text", Text: promptHello}}},
		},
		ToolChoice:        liteToolChoice,
		ParallelToolCalls: false,
		Reasoning:         liteReasoning{Effort: defaultEffort, Summary: liteSummary},
		Store:             false,
		Include:           []string{includeReasoning},
	})
}
