package fp

import "strings"

// This file is the known catalogue: the protocol words a fixture keeps.
// A word missing here is replaced and reported, never guessed, so the lists err
// toward replacing. They are data: extending one is a one-line change and the
// report shows what a real capture needed.

func set(words ...string) map[string]bool {
	m := make(map[string]bool, len(words))
	for _, w := range words {
		m[w] = true
	}
	return m
}

// knownEvents are the SSE event names (and the matching "type" values of their
// data) the Responses stream uses.
var knownEvents = set(
	"response.created", "response.in_progress", "response.completed", "response.incomplete", "response.failed",
	"response.queued", "error",
	"response.output_item.added", "response.output_item.done",
	"response.content_part.added", "response.content_part.done",
	"response.output_text.delta", "response.output_text.done",
	"response.refusal.delta", "response.refusal.done",
	"response.function_call_arguments.delta", "response.function_call_arguments.done",
	"response.reasoning_summary_part.added", "response.reasoning_summary_part.done",
	"response.reasoning_summary_text.delta", "response.reasoning_summary_text.done",
	"response.reasoning_text.delta", "response.reasoning_text.done",
)

// itemTypes are the non-event words of a "type" field.
var itemTypes = set(
	"message", "reasoning", "function_call", "function_call_output",
	"output_text", "input_text", "input_image", "summary_text", "reasoning_text", "refusal",
	"text", "function", "json_schema", "json_object",
	// JSON Schema type words, which a response echoes with the request's tools.
	"object", "string", "integer", "number", "boolean", "array", "null",
)

// knownFields are the field names of the Responses wire that a fixture keeps.
var knownFields = set(
	"type", "sequence_number", "response", "id", "object", "created_at", "completed_at", "status", "background",
	"error", "incomplete_details", "instructions", "max_output_tokens", "max_tool_calls", "model", "output",
	"parallel_tool_calls", "previous_response_id", "reasoning", "store", "temperature", "text", "tool_choice",
	"tools", "top_p", "truncation", "usage", "user", "metadata", "service_tier", "prompt_cache_key", "safety_identifier",
	"output_index", "item", "item_id", "content_index", "part", "delta", "summary_index", "summary", "content",
	"role", "call_id", "name", "arguments", "encrypted_content", "annotations", "logprobs", "obfuscation",
	"effort", "context", "generate_summary", "format", "verbosity", "include", "input", "stream",
	"input_tokens", "input_tokens_details", "cached_tokens", "output_tokens", "output_tokens_details",
	"reasoning_tokens", "total_tokens", "reason", "code", "message", "param",
	"description", "parameters", "properties", "required", "strict", "additionalProperties", "items", "enum",
	"finish_reason", "stop_reason", "refusal", "title", "default",
)

// closedValues are the closed value sets, by field name. A string under one of
// these fields is kept when it is in the set and is otherwise replaced and
// counted as an unknown type value. The "type" set is the event names plus the
// item types.
var closedValues = buildClosed()

func buildClosed() map[string]map[string]bool {
	types := map[string]bool{}
	for w := range knownEvents {
		types[w] = true
	}
	for w := range itemTypes {
		types[w] = true
	}
	return map[string]map[string]bool{
		"type":          types,
		"role":          set("assistant", "user", "system", "developer", "tool"),
		"status":        set("in_progress", "completed", "incomplete", "failed", "queued", "cancelled", "searching", "generating"),
		"reason":        set("max_output_tokens", "content_filter"),
		"effort":        set("minimal", "low", "medium", "high"),
		"summary":       set("auto", "concise", "detailed"),
		"object":        set("response"),
		"tool_choice":   set("auto", "none", "required"),
		"truncation":    set("auto", "disabled"),
		"service_tier":  set("auto", "default", "flex", "priority", "scale"),
		"verbosity":     set("low", "medium", "high"),
		"include":       set("reasoning.encrypted_content"),
		"finish_reason": set("stop", "length", "tool_calls", "content_filter", "function_call"),
		"stop_reason":   set("end_turn", "max_tokens", "tool_use", "stop_sequence", "refusal"),
	}
}

// knownIDPrefixes keep their prefix when an id is replaced.
var knownIDPrefixes = []string{"resp_", "rs_", "call_", "fc_", "msg_"}

func idPrefix(s string) string {
	for _, p := range knownIDPrefixes {
		if len(s) > len(p) && strings.HasPrefix(s, p) {
			return p
		}
	}
	return ""
}

// reservedWords is every catalogue word. A synthetic value never equals one, so
// a replaced string cannot be read as a protocol word.
var reservedWords = buildReserved()

func buildReserved() map[string]bool {
	r := map[string]bool{}
	for w := range knownEvents {
		r[w] = true
	}
	for w := range itemTypes {
		r[w] = true
	}
	for w := range knownFields {
		r[w] = true
	}
	for _, s := range closedValues {
		for w := range s {
			r[w] = true
		}
	}
	return r
}
