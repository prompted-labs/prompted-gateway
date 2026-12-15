package extract

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

// Kind names a neutral event kind. Ignored stands for an upstream
// event that produces nothing.
type Kind string

// The kinds.
const (
	BlockStart        Kind = "BlockStart"
	TextDelta         Kind = "TextDelta"
	ThinkingDelta     Kind = "ThinkingDelta"
	ToolInputDelta    Kind = "ToolInputDelta"
	ReasoningMaterial Kind = "ReasoningMaterial"
	BlockStop         Kind = "BlockStop"
	Stop              Kind = "Stop"
	Usage             Kind = "Usage"
	Error             Kind = "Error"
	Ignored           Kind = "Ignored"
)

// Block kinds of a BlockStart.
const (
	BlockText     = "text"
	BlockThinking = "thinking"
	BlockRedacted = "redacted_thinking"
	BlockToolUse  = "tool_use"
)

// Event is one neutral event with its strings reduced to byte lengths.
type Event struct {
	Kind Kind
	// Block is the block kind of a BlockStart.
	Block string
	// Len is the byte length of the text, thinking or tool-input delta; of the
	// reasoning material or, for a redacted_thinking BlockStart, the payload; of a
	// tool_use BlockStart's name; of an Error's code or reason; of an Ignored
	// event's name.
	Len int
	// IDLen is the byte length of a tool_use BlockStart's call id.
	IDLen int
	// Reason is a Stop's Anthropic stop reason, or the upstream event name of an
	// Error.
	Reason string
	// Input, Cached, Output and Reasoning are a Usage's counts; -1 when the
	// upstream did not report the count.
	Input, Cached, Output, Reasoning int
}

// String renders the event for a difference report. It holds lengths and enum
// words only.
func (e Event) String() string {
	switch e.Kind {
	case BlockStart:
		return fmt.Sprintf("BlockStart(%s len=%d id=%d)", e.Block, e.Len, e.IDLen)
	case Stop:
		return "Stop(" + e.Reason + ")"
	case Error:
		return fmt.Sprintf("Error(%s len=%d)", e.Reason, e.Len)
	case Usage:
		return fmt.Sprintf("Usage(in=%d cached=%d out=%d reasoning=%d)", e.Input, e.Cached, e.Output, e.Reasoning)
	}
	return fmt.Sprintf("%s(len=%d)", e.Kind, e.Len)
}

// Result is an extraction.
type Result struct {
	Events []Event
	// Terminated is true when the stream ended on a terminal event.
	Terminated bool
}

// ErrMalformed is returned for a capture that is not an event stream of JSON
// objects, or whose blocks are not properly nested at a terminal event.
var ErrMalformed = errors.New("extract: the capture is malformed")

// obj is a JSON object with its members undecoded.
type obj map[string]json.RawMessage

func parseObj(b []byte) (obj, bool) {
	var o obj
	if json.Unmarshal(b, &o) != nil || o == nil {
		return nil, false
	}
	return o, true
}

func (o obj) str(k string) (string, bool) {
	var s string
	if raw, ok := o[k]; !ok || json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

func (o obj) num(k string) (int, bool) {
	raw, ok := o[k]
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(string(bytes.TrimSpace(raw)))
	return n, err == nil
}

func (o obj) obj(k string) obj {
	raw, ok := o[k]
	if !ok {
		return nil
	}
	v, _ := parseObj(raw)
	return v
}

func (o obj) objs(k string) []obj {
	raw, ok := o[k]
	if !ok {
		return nil
	}
	var arr []json.RawMessage
	if json.Unmarshal(raw, &arr) != nil {
		return nil
	}
	var out []obj
	for _, r := range arr {
		if v, ok := parseObj(r); ok {
			out = append(out, v)
		}
	}
	return out
}

// rawEvent is one parsed SSE event.
type rawEvent struct {
	name string
	data []byte
}

// splitSSE reads events the way the transport does: an event line names the event,
// data lines are joined with a newline, a comment is skipped, and an event with no
// event line takes the type of its data.
func splitSSE(raw []byte) []rawEvent {
	var out []rawEvent
	name, sawAny := "", false
	var data [][]byte
	flush := func() {
		if sawAny {
			d := bytes.Join(data, []byte("\n"))
			n := name
			if n == "" {
				if o, ok := parseObj(d); ok {
					n, _ = o.str("type")
				}
			}
			out = append(out, rawEvent{n, d})
		}
		name, sawAny, data = "", false, nil
	}
	for _, line := range bytes.Split(raw, []byte("\n")) {
		line = bytes.TrimSuffix(line, []byte("\r"))
		if len(line) == 0 {
			flush()
			continue
		}
		if line[0] == ':' {
			continue
		}
		sawAny = true
		field, value := line, []byte(nil)
		if i := bytes.IndexByte(line, ':'); i >= 0 {
			field, value = line[:i], bytes.TrimPrefix(line[i+1:], []byte(" "))
		}
		switch string(field) {
		case "event":
			name = string(value)
		case "data":
			data = append(data, append([]byte(nil), value...))
		}
	}
	flush()
	return out
}

// item is the extractor's state for one output item.
type item struct {
	typ         string
	started     bool // a function_call block was opened
	textOpen    bool
	thinkOpen   bool
	sawArgDelta bool
}

type ex struct {
	out     []Event
	open    string
	queue   map[string][]Event
	waiting []string
	items   map[string]*item
	calls   int
	done    bool
}

// Extract reads a capture and returns its neutral event sequence.
func Extract(raw []byte) (*Result, error) {
	x := &ex{queue: map[string][]Event{}, items: map[string]*item{}}
	for _, ev := range splitSSE(raw) {
		o, ok := parseObj(ev.data)
		if !ok || x.done {
			x.ignore(ev.name)
			continue
		}
		if err := x.event(ev.name, o); err != nil {
			return nil, err
		}
	}
	return &Result{Events: x.out, Terminated: x.done}, nil
}

func (x *ex) ignore(name string) {
	x.out = append(x.out, Event{Kind: Ignored, Len: len(name)})
}

// apply writes ev to the output and tracks the open block.
func (x *ex) apply(key string, ev Event) {
	x.out = append(x.out, ev)
	switch ev.Kind {
	case BlockStart:
		x.open = key
	case BlockStop:
		x.open = ""
	}
}

// emit serialises: an event of an item other than the one with the open
// block waits for that block to stop.
func (x *ex) emit(key string, ev Event) {
	if x.open == "" || x.open == key {
		if _, queued := x.queue[key]; !queued {
			x.apply(key, ev)
			x.drain()
			return
		}
	}
	if _, queued := x.queue[key]; !queued {
		x.waiting = append(x.waiting, key)
	}
	x.queue[key] = append(x.queue[key], ev)
}

// drain replays waiting items, one at a time, while no block is open.
func (x *ex) drain() {
	for x.open == "" && len(x.waiting) > 0 {
		k := x.waiting[0]
		x.waiting = x.waiting[1:]
		ops := x.queue[k]
		delete(x.queue, k)
		for _, ev := range ops {
			x.apply(k, ev)
		}
	}
}

// itemKey names the item an event belongs to.
func itemKey(o obj) string {
	if n, ok := o.num("output_index"); ok {
		return "o" + strconv.Itoa(n)
	}
	if s, ok := o.str("item_id"); ok {
		return "i" + s
	}
	return "?"
}

func (x *ex) state(key, typ string) *item {
	it := x.items[key]
	if it == nil {
		it = &item{typ: typ}
		x.items[key] = it
	}
	if it.typ == "" {
		it.typ = typ
	}
	return it
}

func (x *ex) event(name string, o obj) error {
	switch name {
	case "response.output_item.added":
		it := o.obj("item")
		typ, _ := it.str("type")
		key := itemKey(o)
		st := x.state(key, typ)
		if typ == "function_call" && !st.started {
			x.openCall(key, st, it)
			return nil
		}
	case "response.output_text.delta":
		d, _ := o.str("delta")
		key := itemKey(o)
		st := x.state(key, "message")
		if !st.textOpen {
			st.textOpen = true
			x.emit(key, Event{Kind: BlockStart, Block: BlockText})
		}
		x.emit(key, Event{Kind: TextDelta, Len: len(d)})
		return nil
	case "response.function_call_arguments.delta":
		d, _ := o.str("delta")
		key := itemKey(o)
		x.state(key, "function_call").sawArgDelta = true
		x.emit(key, Event{Kind: ToolInputDelta, Len: len(d)})
		return nil
	case "response.reasoning_summary_part.added":
		key := itemKey(o)
		if st := x.state(key, "reasoning"); st.thinkOpen {
			st.thinkOpen = false
			x.emit(key, Event{Kind: BlockStop})
		}
		return nil
	case "response.reasoning_summary_text.delta":
		d, _ := o.str("delta")
		key := itemKey(o)
		st := x.state(key, "reasoning")
		if !st.thinkOpen {
			st.thinkOpen = true
			x.emit(key, Event{Kind: BlockStart, Block: BlockThinking})
		}
		x.emit(key, Event{Kind: ThinkingDelta, Len: len(d)})
		return nil
	case "response.output_item.done":
		x.itemDone(o)
		return nil
	case "response.completed", "response.incomplete", "response.failed", "error":
		return x.terminal(name, o)
	}
	x.ignore(name)
	return nil
}

func (x *ex) openCall(key string, st *item, it obj) {
	st.started = true
	x.calls++
	n, _ := it.str("name")
	id, _ := it.str("call_id")
	x.emit(key, Event{Kind: BlockStart, Block: BlockToolUse, Len: len(n), IDLen: len(id)})
}

func (x *ex) itemDone(o obj) {
	it := o.obj("item")
	typ, _ := it.str("type")
	key := itemKey(o)
	st := x.state(key, typ)
	switch st.typ {
	case "message":
		if st.textOpen {
			st.textOpen = false
			x.emit(key, Event{Kind: BlockStop})
		}
	case "function_call":
		if !st.started {
			x.openCall(key, st, it)
			if a, _ := it.str("arguments"); a != "" && !st.sawArgDelta {
				x.emit(key, Event{Kind: ToolInputDelta, Len: len(a)})
			}
		}
		x.emit(key, Event{Kind: BlockStop})
	case "reasoning":
		enc, _ := it.str("encrypted_content")
		switch {
		case st.thinkOpen:
			st.thinkOpen = false
			if enc != "" {
				x.emit(key, Event{Kind: ReasoningMaterial, Len: len(enc)})
			}
			x.emit(key, Event{Kind: BlockStop})
		case enc != "":
			x.emit(key, Event{Kind: BlockStart, Block: BlockRedacted, Len: len(enc)})
			x.emit(key, Event{Kind: BlockStop})
		}
	default:
		x.ignore("response.output_item.done")
	}
}

func (x *ex) terminal(name string, o obj) error {
	x.drain()
	if x.open != "" || len(x.waiting) > 0 {
		return ErrMalformed
	}
	x.done = true
	resp := o.obj("response")
	switch name {
	case "response.completed", "response.incomplete":
		x.out = append(x.out, usage(resp.obj("usage")))
		if name == "response.completed" {
			reason := "end_turn"
			if x.calls > 0 || hasCall(resp.objs("output")) {
				reason = "tool_use"
			}
			x.out = append(x.out, Event{Kind: Stop, Reason: reason})
			return nil
		}
		why, _ := resp.obj("incomplete_details").str("reason")
		switch why {
		case "max_output_tokens":
			x.out = append(x.out, Event{Kind: Stop, Reason: "max_tokens"})
		case "content_filter":
			x.out = append(x.out, Event{Kind: Stop, Reason: "refusal"})
		default:
			x.out = append(x.out, Event{Kind: Error, Reason: name, Len: len(why)})
		}
	case "response.failed":
		code, _ := resp.obj("error").str("code")
		x.out = append(x.out, Event{Kind: Error, Reason: name, Len: len(code)})
	default: // error
		code, ok := o.str("code")
		if !ok {
			code, _ = o.obj("error").str("code")
		}
		x.out = append(x.out, Event{Kind: Error, Reason: name, Len: len(code)})
	}
	return nil
}

func hasCall(items []obj) bool {
	for _, it := range items {
		if t, _ := it.str("type"); t == "function_call" {
			return true
		}
	}
	return false
}

// usage maps the upstream counts to Anthropic's meaning.
func usage(u obj) Event {
	ev := Event{Kind: Usage, Input: -1, Cached: -1, Output: -1, Reasoning: -1}
	if u == nil {
		return ev
	}
	in, hasIn := u.num("input_tokens")
	if c, ok := u.obj("input_tokens_details").num("cached_tokens"); ok {
		ev.Cached = c
	}
	if hasIn {
		ev.Input = in
		if ev.Cached > 0 {
			ev.Input = max(0, in-ev.Cached)
		}
	}
	if n, ok := u.num("output_tokens"); ok {
		ev.Output = n
	}
	if n, ok := u.obj("output_tokens_details").num("reasoning_tokens"); ok {
		ev.Reasoning = n
	}
	return ev
}

// Parity compares two sequences and returns one line per difference; an empty
// result means they are the same. The lines hold lengths and enum words only.
func Parity(a, b []Event) []string {
	var diff []string
	if len(a) != len(b) {
		diff = append(diff, fmt.Sprintf("length: %d events against %d", len(a), len(b)))
	}
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			diff = append(diff, fmt.Sprintf("event %d: %s against %s", i, a[i], b[i]))
		}
	}
	return diff
}
