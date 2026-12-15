package tracer

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"

	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/extract"
)

// Usage is the upstream's own usage counts for one response; -1 means the field
// was absent. They are the raw counts (converted later).
type Usage struct {
	Input     int `json:"input_tokens"`
	Cached    int `json:"cached_tokens"`
	Output    int `json:"output_tokens"`
	Reasoning int `json:"reasoning_tokens"`
}

// StepResult is what one request of a case showed. Every field is a name, an
// enum word, a count or a length, except the raw capture, which Raw returns for
// the fixture projector and which this package never writes anywhere.
type StepResult struct {
	Case  ID     `json:"case"`
	Label string `json:"step"`

	// Skipped is set when the step could not be built because an earlier capture it
	// replays was missing; Why is a fixed word.
	Skipped bool   `json:"skipped,omitempty"`
	Why     string `json:"why,omitempty"`

	Accepted bool `json:"accepted"`
	// Status is the HTTP status of a rejection (0 when the request was accepted or
	// never got an answer).
	Status int `json:"status,omitempty"`
	// Code, Type and Param are the structured fields of a rejection, already
	// charset-checked and length-bounded by the transport. The message is never kept.
	Code  string `json:"error_code,omitempty"`
	Type  string `json:"error_type,omitempty"`
	Param string `json:"error_param,omitempty"`
	// Class is the transport's closed error class when the failure was not a status
	// (a timeout, a cut stream, an unreachable host).
	Class string `json:"error_class,omitempty"`
	// Media and HeaderNames describe a protocol refusal (a response the transport
	// does not accept as a stream): the closed media word of its Content-Type and
	// the bounded response header names, names only. Both are re-validated at the
	// boundary (protocolFacts) and are evidence for a reader, never an input to a
	// decision. Status above carries the refusal's status.
	Media       string   `json:"media,omitempty"`
	HeaderNames []string `json:"header_names,omitempty"`

	Events     []string        `json:"event_names,omitempty"`
	Neutral    []extract.Event `json:"-"`
	NeutralLen int             `json:"neutral_events,omitempty"`
	Terminated bool            `json:"terminated"`
	Usage      *Usage          `json:"usage,omitempty"`
	// ReasoningContext is the effective reasoning context word the response
	// reported, when it is a short plain word.
	ReasoningContext string `json:"reasoning_context,omitempty"`
	// EncryptedSizes are the byte lengths of the encrypted payloads of reasoning
	// items (so the seal cap is set from data).
	EncryptedSizes  []int    `json:"encrypted_sizes,omitempty"`
	OutputItemTypes []string `json:"output_item_types,omitempty"`
	// ArgShapes maps each optional parameter of the loose schema to "absent",
	// "null" or the JSON type of its value (case T-9).
	ArgShapes map[string]string `json:"arg_shapes,omitempty"`
	// ResponseHeaderNames are the response header names, when the stream reports
	// them; HeaderNamesKnown says whether it did.
	ResponseHeaderNames []string `json:"response_header_names,omitempty"`
	HeaderNamesKnown    bool     `json:"response_header_names_known"`

	// FailureEvent is set when the stream carried an event named error or
	// response.failed; ObjectEvents counts the events whose data was a JSON
	// object. Neither is archived: the record carries the class, code and type words.
	// A ping is accepted only with no failure event and at least one object event.
	FailureEvent bool `json:"-"`
	ObjectEvents int  `json:"-"`

	raw   []byte
	items []json.RawMessage // the response's output items, as returned
}

// Raw returns the capture as an event stream, for the fixture projector. It is the
// upstream's own bytes in memory: never write it to a tracked path, to a build
// output directory or to a log.
func (s *StepResult) Raw() []byte { return s.raw }

// String renders the result without any capture bytes, so no verb prints one.
func (s *StepResult) String() string {
	return fmt.Sprintf("tracer.StepResult{%s %s accepted=%t status=%d events=%d}", s.Case, s.Label, s.Accepted, s.Status, len(s.Events))
}

// GoString keeps the %#v verb from printing the capture.
func (s *StepResult) GoString() string { return s.String() }

var (
	wordRE  = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
	ctxWord = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,32}$`)
)

// callRef is a function_call item of a capture.
type callRef struct {
	id, callID, name, arguments string
}

// obj helpers over raw JSON, tolerant of shape surprises.
type jobj map[string]json.RawMessage

func parseObj(b []byte) (jobj, bool) {
	var o jobj
	if json.Unmarshal(b, &o) != nil || o == nil {
		return nil, false
	}
	return o, true
}

func (o jobj) str(k string) (string, bool) {
	var s string
	raw, ok := o[k]
	if !ok || json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

func (o jobj) num(k string) (int, bool) {
	raw, ok := o[k]
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(string(bytes.TrimSpace(raw)))
	return n, err == nil
}

func (o jobj) obj(k string) jobj {
	raw, ok := o[k]
	if !ok {
		return nil
	}
	v, _ := parseObj(raw)
	return v
}

// collector accumulates one response.
type collector struct {
	res       *StepResult
	doneItems map[int]json.RawMessage
	doneOrder []int
	completed []json.RawMessage
}

func newCollector(res *StepResult) *collector {
	return &collector{res: res, doneItems: map[int]json.RawMessage{}}
}

// add reads one event.
func (c *collector) add(name string, data []byte) {
	if wordRE.MatchString(name) {
		c.res.Events = append(c.res.Events, name)
	} else {
		c.res.Events = append(c.res.Events, "<other>")
	}
	o, ok := parseObj(data)
	if !ok {
		return
	}
	switch name {
	case "response.output_item.done":
		if raw, ok := o["item"]; ok {
			idx, has := o.num("output_index")
			if !has {
				idx = len(c.doneOrder)
			}
			if _, seen := c.doneItems[idx]; !seen {
				c.doneOrder = append(c.doneOrder, idx)
			}
			c.doneItems[idx] = append(json.RawMessage(nil), raw...)
		}
	case "response.completed", "response.incomplete":
		resp := o.obj("response")
		if u := resp.obj("usage"); u != nil {
			c.res.Usage = &Usage{Input: intOr(u, "input_tokens"), Output: intOr(u, "output_tokens"), Cached: -1, Reasoning: -1}
			if d := u.obj("input_tokens_details"); d != nil {
				c.res.Usage.Cached = intOr(d, "cached_tokens")
			}
			if d := u.obj("output_tokens_details"); d != nil {
				c.res.Usage.Reasoning = intOr(d, "reasoning_tokens")
			}
		}
		if raw, ok := resp["output"]; ok {
			var arr []json.RawMessage
			if json.Unmarshal(raw, &arr) == nil {
				c.completed = arr
			}
		}
		if r := resp.obj("reasoning"); r != nil {
			if w, ok := r.str("context"); ok {
				if ctxWord.MatchString(w) {
					c.res.ReasoningContext = w
				} else {
					c.res.ReasoningContext = "<other>"
				}
			}
		}
	case "response.created", "response.in_progress":
		if c.res.ReasoningContext == "" {
			if w, ok := o.obj("response").obj("reasoning").str("context"); ok && ctxWord.MatchString(w) {
				c.res.ReasoningContext = w
			}
		}
	}
}

func intOr(o jobj, k string) int {
	if n, ok := o.num(k); ok {
		return n
	}
	return -1
}

// finish settles the items (the completed response's list when it has one, else
// the done items in order) and derives the item-level observations.
func (c *collector) finish() {
	items := c.completed
	if len(items) == 0 {
		sort.Ints(c.doneOrder)
		for _, i := range c.doneOrder {
			items = append(items, c.doneItems[i])
		}
	}
	c.res.items = items
	for _, raw := range items {
		it, ok := parseObj(raw)
		if !ok {
			continue
		}
		typ, _ := it.str("type")
		if wordRE.MatchString(typ) {
			c.res.OutputItemTypes = append(c.res.OutputItemTypes, typ)
		} else {
			c.res.OutputItemTypes = append(c.res.OutputItemTypes, "<other>")
		}
		if typ == "reasoning" {
			if enc, ok := it.str("encrypted_content"); ok {
				c.res.EncryptedSizes = append(c.res.EncryptedSizes, len(enc))
			}
		}
		if typ == "function_call" {
			if args, ok := it.str("arguments"); ok {
				c.res.ArgShapes = mergeShapes(c.res.ArgShapes, argShapes(args))
			}
		}
	}
}

func mergeShapes(a, b map[string]string) map[string]string {
	if len(b) == 0 {
		return a
	}
	if a == nil {
		a = map[string]string{}
	}
	for k, v := range b {
		a[k] = v
	}
	return a
}

// argShapes reports, for the loose schema's optional parameters, whether each came
// back absent, null or with a value of some JSON type. A call to any other tool,
// or arguments that are not an object, give none.
func argShapes(arguments string) map[string]string {
	o, ok := parseObj([]byte(arguments))
	if !ok {
		return nil
	}
	if _, has := o["path"]; !has {
		return nil // not the loose tool's call
	}
	out := map[string]string{}
	for _, k := range looseOptional() {
		raw, has := o[k]
		switch {
		case !has:
			out[k] = "absent"
		default:
			out[k] = jsonType(raw)
		}
	}
	return out
}

func jsonType(raw json.RawMessage) string {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 {
		return "absent"
	}
	switch b[0] {
	case 'n':
		return "null"
	case 't', 'f':
		return "boolean"
	case '"':
		return "string"
	case '{':
		return "object"
	case '[':
		return "array"
	}
	return "number"
}

// firstOfType returns the first output item of the given type.
func (s *StepResult) firstOfType(typ string) (json.RawMessage, bool) {
	for _, raw := range s.items {
		if it, ok := parseObj(raw); ok {
			if t, _ := it.str("type"); t == typ {
				return raw, true
			}
		}
	}
	return nil, false
}

// call returns the first function_call item as a callRef.
func (s *StepResult) call() (callRef, bool) {
	raw, ok := s.firstOfType("function_call")
	if !ok {
		return callRef{}, false
	}
	it, _ := parseObj(raw)
	var c callRef
	c.id, _ = it.str("id")
	c.callID, _ = it.str("call_id")
	c.name, _ = it.str("name")
	c.arguments, _ = it.str("arguments")
	return c, c.callID != "" && c.name != ""
}
