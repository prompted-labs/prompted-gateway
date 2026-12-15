// Package fixmin turns a captured Responses event stream into a committable
// fixture, and scans a fixture for anything that is not a protocol word or a
// marked placeholder.
//
// The minimizer is an allowlist builder, not a filter: it parses each event and
// writes a new one from a fixed template, so a value the template does not name
// cannot appear in the output however it looked in the capture. Every string in
// the output is a field or event name, a closed-set protocol word, or a
// placeholder that starts with "synth-" and carries a counter. Identifiers are
// numbered in order of first sight, so equality and correlation (a call id and
// its item, an item id and its events) survive while no real id does. The
// opaque reasoning value is one short fixed synthetic marker. Text deltas and
// tool-argument fragments are fixed synthetic words and a fixed synthetic JSON
// object. Timestamps are one constant. Minimizing a minimized stream gives the
// same bytes (idempotence), which is what lets the committed set be re-checked.
//
// The package is offline and pure: it reads bytes and returns bytes.
package fixmin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// Marker is the synthetic opaque value every reasoning item carries.
const Marker = "U1lOVEhFVElD-synthetic-1"

// Timestamp is the one constant every time field gets.
const Timestamp = 1700000000

// keptUnknown is the name every unregistered event gets. The live captures show
// one unregistered event in every stream; whatever its real name is, the
// committed fixture calls it by this stand-in so the real name is never copied
// and the decoder's ignore path is still exercised.
const keptUnknown = "response.metadata"

// unknownEvent is kept in the closed set only so a scan can tell it from garbage;
// the minimizer never writes it.
const unknownEvent = "synth-unknown-event"

// Closed sets of protocol words.
var (
	eventNames = set("response.created", "response.in_progress", "response.completed", "response.incomplete",
		"response.failed", "error", "response.output_item.added", "response.output_item.done",
		"response.content_part.added", "response.content_part.done", "response.output_text.delta",
		"response.output_text.done", "response.function_call_arguments.delta",
		"response.function_call_arguments.done", "response.reasoning_summary_part.added",
		"response.reasoning_summary_part.done", "response.reasoning_summary_text.delta",
		"response.reasoning_summary_text.done", keptUnknown, unknownEvent)
	statusWords = set("in_progress", "completed", "incomplete", "failed", "queued")
	roleWords   = set("assistant", "user", "developer", "system")
	itemTypes   = set("message", "function_call", "reasoning")
	partTypes   = set("output_text", "summary_text")
)

func set(words ...string) map[string]bool {
	m := make(map[string]bool, len(words))
	for _, w := range words {
		m[w] = true
	}
	return m
}

// ErrNoEvents is returned for an input with no parsable event.
var ErrNoEvents = errors.New("fixmin: input holds no event")

type rawEvent struct {
	name string
	data map[string]any
}

func parse(in []byte) ([]rawEvent, error) {
	var out []rawEvent
	for _, blk := range strings.Split(strings.ReplaceAll(string(in), "\r\n", "\n"), "\n\n") {
		var name string
		var data []string
		for _, line := range strings.Split(blk, "\n") {
			switch {
			case strings.HasPrefix(line, "event:"):
				name = strings.TrimSpace(line[len("event:"):])
			case strings.HasPrefix(line, "data:"):
				data = append(data, strings.TrimPrefix(line[len("data:"):], " "))
			}
		}
		if len(data) == 0 {
			continue
		}
		dec := json.NewDecoder(strings.NewReader(strings.Join(data, "\n")))
		dec.UseNumber()
		var m map[string]any
		if err := dec.Decode(&m); err != nil {
			return nil, fmt.Errorf("fixmin: event %d: data is not a JSON object", len(out)+1)
		}
		out = append(out, rawEvent{name: name, data: m})
	}
	if len(out) == 0 {
		return nil, ErrNoEvents
	}
	return out, nil
}

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

func obj(m map[string]any, k string) map[string]any {
	o, _ := m[k].(map[string]any)
	return o
}

func intOf(v any) (int, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	i, err := strconv.Atoi(n.String())
	return i, err == nil
}

// numeric keeps a non-negative integer counter, else 0.
func numeric(m map[string]any, k string) int {
	if i, ok := intOf(m[k]); ok && i >= 0 {
		return i
	}
	return 0
}

// ids numbers source strings in order of first sight.
type ids struct {
	prefix string
	seen   map[string]int
}

func newIDs(prefix string) *ids { return &ids{prefix: prefix, seen: map[string]int{}} }

func (d *ids) get(src string) string {
	n, ok := d.seen[src]
	if !ok {
		n = len(d.seen) + 1
		d.seen[src] = n
	}
	return fmt.Sprintf("%s-%d", d.prefix, n)
}

type minimizer struct {
	item, call, name, resp *ids
	// per output index, from the first pass
	deltas map[int]int    // text or argument fragments per output index
	kind   map[int]string // item type per output index
	// frag numbers the fragments seen so far, per output index and kind.
	frag map[string]int
}

// Minimize returns the committable form of a captured stream.
func Minimize(in []byte) ([]byte, error) {
	evs, err := parse(in)
	if err != nil {
		return nil, err
	}
	m := &minimizer{
		item: newIDs("synth-item"), call: newIDs("synth-call"), name: newIDs("synth_tool"), resp: newIDs("synth-resp"),
		deltas: map[int]int{}, kind: map[int]string{},
	}
	// First pass: item types and fragment counts per output index.
	for _, e := range evs {
		typ := str(e.data, "type")
		idx := numeric(e.data, "output_index")
		switch typ {
		case "response.output_item.added", "response.output_item.done":
			if it := obj(e.data, "item"); it != nil {
				m.kind[idx] = str(it, "type")
			}
		case "response.output_text.delta", "response.function_call_arguments.delta":
			m.deltas[idx]++
		}
	}
	var buf bytes.Buffer
	for _, e := range evs {
		name, data := m.event(e)
		buf.WriteString("event: " + name + "\n")
		b, err := marshal(data)
		if err != nil {
			return nil, err
		}
		buf.WriteString("data: ")
		buf.Write(b)
		buf.WriteString("\n\n")
	}
	return buf.Bytes(), nil
}

func marshal(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}

// textOf is the full synthetic text of an output index: its fragments joined.
func (m *minimizer) textOf(idx int) string {
	n := m.deltas[idx]
	if n == 0 {
		return "synth-text"
	}
	var parts []string
	for i := 1; i <= n; i++ {
		parts = append(parts, textFragment(i, n))
	}
	return strings.Join(parts, "")
}

func textFragment(i, n int) string {
	if i == n {
		return fmt.Sprintf("synth-word-%d", i)
	}
	return fmt.Sprintf("synth-word-%d ", i)
}

// argsOf is the synthetic argument string of an output index and its fragments:
// one fixed JSON object, cut into as many near-equal pieces as the capture had.
func (m *minimizer) argsOf(idx int) (string, []string) {
	whole := `{"synth_key":"synth-value-1"}`
	n := m.deltas[idx]
	if n <= 1 {
		return whole, []string{whole}
	}
	if n > len(whole) {
		n = len(whole)
	}
	var frags []string
	step := (len(whole) + n - 1) / n
	for i := 0; i < len(whole); i += step {
		j := i + step
		if j > len(whole) {
			j = len(whole)
		}
		frags = append(frags, whole[i:j])
	}
	return whole, frags
}

func (m *minimizer) event(e rawEvent) (string, map[string]any) {
	typ := str(e.data, "type")
	if typ == "" {
		typ = e.name
	}
	out := map[string]any{"sequence_number": numeric(e.data, "sequence_number")}
	set := func(name string) (string, map[string]any) {
		out["type"] = name
		return name, out
	}
	idx := numeric(e.data, "output_index")
	switch typ {
	case "response.created", "response.in_progress", "response.completed", "response.incomplete", "response.failed":
		out["response"] = m.response(obj(e.data, "response"), typ)
		return set(typ)
	case "response.output_item.added", "response.output_item.done":
		out["output_index"] = idx
		out["item"] = m.itemObj(obj(e.data, "item"), idx, typ == "response.output_item.done")
		return set(typ)
	case "response.content_part.added", "response.content_part.done":
		out["output_index"], out["content_index"] = idx, numeric(e.data, "content_index")
		out["item_id"] = m.item.get(str(e.data, "item_id"))
		text := ""
		if typ == "response.content_part.done" {
			text = m.textOf(idx)
		}
		out["part"] = map[string]any{"type": "output_text", "text": text, "annotations": []any{}, "logprobs": []any{}}
		return set(typ)
	case "response.output_text.delta":
		out["output_index"], out["content_index"] = idx, numeric(e.data, "content_index")
		out["item_id"] = m.item.get(str(e.data, "item_id"))
		out["delta"] = textFragment(m.fragNo(idx, "t"), m.deltas[idx])
		out["logprobs"], out["obfuscation"] = []any{}, "synth-obf"
		return set(typ)
	case "response.output_text.done":
		out["output_index"], out["content_index"] = idx, numeric(e.data, "content_index")
		out["item_id"] = m.item.get(str(e.data, "item_id"))
		out["text"], out["logprobs"] = m.textOf(idx), []any{}
		return set(typ)
	case "response.function_call_arguments.delta":
		out["output_index"] = idx
		out["item_id"] = m.item.get(str(e.data, "item_id"))
		_, frags := m.argsOf(idx)
		k := m.fragNo(idx, "a") - 1
		if k >= len(frags) {
			k = len(frags) - 1
		}
		out["delta"], out["obfuscation"] = frags[k], "synth-obf"
		return set(typ)
	case "response.function_call_arguments.done":
		out["output_index"] = idx
		out["item_id"] = m.item.get(str(e.data, "item_id"))
		out["arguments"], _ = m.argsOf(idx)
		return set(typ)
	case "response.reasoning_summary_part.added", "response.reasoning_summary_part.done":
		out["output_index"], out["summary_index"] = idx, numeric(e.data, "summary_index")
		out["item_id"] = m.item.get(str(e.data, "item_id"))
		out["part"] = map[string]any{"type": "summary_text", "text": "synth-summary"}
		return set(typ)
	case "response.reasoning_summary_text.delta", "response.reasoning_summary_text.done":
		out["output_index"], out["summary_index"] = idx, numeric(e.data, "summary_index")
		out["item_id"] = m.item.get(str(e.data, "item_id"))
		if strings.HasSuffix(typ, ".delta") {
			out["delta"] = "synth-summary"
		} else {
			out["text"] = "synth-summary"
		}
		return set(typ)
	case "error":
		out["code"], out["message"] = "synth_code", "synth-message"
		return set("error")
	}
	// Unregistered event: the stand-in name and a minimal payload, whatever it held.
	out["metadata"] = map[string]any{}
	return set(keptUnknown)
}

// fragNo numbers the fragments of an output index in arrival order.
func (m *minimizer) fragNo(idx int, kind string) int {
	if m.frag == nil {
		m.frag = map[string]int{}
	}
	k := kind + strconv.Itoa(idx)
	m.frag[k]++
	return m.frag[k]
}

func (m *minimizer) itemObj(it map[string]any, idx int, done bool) map[string]any {
	if it == nil {
		return map[string]any{"type": "message", "id": "synth-item-0"}
	}
	typ := str(it, "type")
	status := "in_progress"
	if done {
		status = "completed"
	}
	switch typ {
	case "function_call":
		args := ""
		if done {
			args, _ = m.argsOf(idx)
		}
		return map[string]any{
			"type": "function_call", "id": m.item.get(str(it, "id")), "call_id": m.call.get(str(it, "call_id")),
			"name": m.name.get(str(it, "name")), "arguments": args, "status": status,
		}
	case "reasoning":
		o := map[string]any{"type": "reasoning", "id": m.item.get(str(it, "id")), "summary": []any{}, "status": status}
		if s := str(it, "encrypted_content"); s != "" {
			o["encrypted_content"] = Marker
		}
		return o
	default: // message and anything unknown is a message
		content := []any{}
		if done {
			content = append(content, map[string]any{"type": "output_text", "text": m.textOf(idx), "annotations": []any{}, "logprobs": []any{}})
		}
		return map[string]any{"type": "message", "id": m.item.get(str(it, "id")), "role": "assistant", "status": status, "content": content}
	}
}

func (m *minimizer) response(r map[string]any, evType string) map[string]any {
	out := map[string]any{
		"id": m.resp.get(str(r, "id")), "object": "response", "model": "synth-model", "created_at": Timestamp,
		"store": false, "user": nil, "error": nil, "incomplete_details": nil,
		"safety_identifier": "synth-safety", "prompt_cache_key": "synth-cache-key", "service_tier": "synth-tier",
	}
	switch evType {
	case "response.completed":
		out["status"], out["completed_at"] = "completed", Timestamp
	case "response.incomplete":
		out["status"], out["incomplete_details"] = "incomplete", map[string]any{"reason": incompleteReason(obj(r, "incomplete_details"))}
	case "response.failed":
		out["status"], out["error"] = "failed", map[string]any{"code": "synth_code", "message": "synth-message"}
	default:
		out["status"] = "in_progress"
	}
	if evType == "response.completed" {
		var items []any
		if arr, ok := r["output"].([]any); ok {
			for i, x := range arr {
				if it, ok := x.(map[string]any); ok {
					items = append(items, m.itemObj(it, i, true))
				}
			}
		}
		if items == nil {
			items = []any{}
		}
		out["output"] = items
		if u := obj(r, "usage"); u != nil {
			out["usage"] = usage(u)
		}
	} else {
		out["output"] = []any{}
	}
	return out
}

// incompleteReason keeps the two reasons the decoder maps and names any other
// one as a synthetic word.
func incompleteReason(d map[string]any) string {
	switch r := str(d, "reason"); r {
	case "max_output_tokens", "content_filter":
		return r
	}
	return "synth-reason"
}

func usage(u map[string]any) map[string]any {
	out := map[string]any{
		"input_tokens": numeric(u, "input_tokens"), "output_tokens": numeric(u, "output_tokens"),
		"total_tokens": numeric(u, "total_tokens"),
	}
	if d := obj(u, "input_tokens_details"); d != nil {
		out["input_tokens_details"] = map[string]any{"cached_tokens": numeric(d, "cached_tokens")}
	}
	if d := obj(u, "output_tokens_details"); d != nil {
		out["output_tokens_details"] = map[string]any{"reasoning_tokens": numeric(d, "reasoning_tokens")}
	}
	return out
}

// sortedKeys is used by the scan for stable reports.
func sortedKeys(m map[string]any) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}
