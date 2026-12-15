// Package decode is the Responses-stream decoder of the ChatGPT route: it turns the
// raw server-sent events of one Responses call into the neutral stream.Event
// currency.
//
// The package is pure. It imports the standard library, the neutral currency, the
// closed error table, the seal and the error-row selection; it does not import the
// transport or the login store, so its test binary never reaches the network
// layer. The adapter wraps its transport in the one-method Source below.
//
// What the decoder promises:
//
//   - Serialization. The neutral stream has at most one open block and never
//     interleaves. An upstream that interleaves items has its later items'
//     events held (bounded by Options.MaxBuffered) until the open block stops,
//     then replayed in the order the items first waited.
//   - Termination. A stream ends cleanly only on response.completed or
//     response.incomplete; the end of the source before either is a typed
//     truncation error, never io.EOF.
//   - Reasoning. A thinking block carries only summary text the upstream sent,
//     byte for byte after JSON unescaping, one block per summary part. A seal is
//     the lossless encoding of one whole reasoning item the upstream returned
//     (internal/upstream/chatgpt/seal); the decoder never writes text of its own
//     and never forwards unsealed bytes.
//   - Failures. A failure event (an error event or response.failed) is read only
//     for its two structured words, each charset-checked, and ends the stream as
//     a typed error. No field of event data other than those words reaches any
//     error, log or return value, and the decoder logs nothing.
package decode

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/prompted-labs/prompted-gateway/internal/stream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/apierr"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/seal"
)

// Event is one SSE event as the transport delivers it.
type Event struct {
	// Name is the event: line's value, or "" when the event had none.
	Name string
	// Data is the event's data payload (the data lines joined).
	Data []byte
}

// Source yields the raw events of one connection. Next returns io.EOF at a clean
// connection end; any other error is returned from the decoder unchanged. Close
// releases the connection and must be safe to call while Next is blocked.
type Source interface {
	Next() (Event, error)
	Close() error
}

// Options configures one decoder.
type Options struct {
	// Model is the upstream model string, the seal's model tag.
	Model string
	// EmitThinking false drops every reasoning item completely: no block, no
	// material, no delta. The live service returns reasoning items even when none
	// was requested.
	EmitThinking bool
	// MaxBuffered bounds the bytes held for serialization; 0 means 8 MiB. A
	// breach is the stream-cap error.
	MaxBuffered int
}

// defaultMaxBuffered is the MaxBuffered default.
const defaultMaxBuffered = 8 << 20

// The upstream event names the decoder reads.
const (
	evItemAdded       = "response.output_item.added"
	evItemDone        = "response.output_item.done"
	evTextDelta       = "response.output_text.delta"
	evArgsDelta       = "response.function_call_arguments.delta"
	evSummaryPart     = "response.reasoning_summary_part.added"
	evSummaryDelta    = "response.reasoning_summary_text.delta"
	evCompleted       = "response.completed"
	evIncomplete      = "response.incomplete"
	evFailed          = "response.failed"
	evError           = "error"
	itemMessage       = "message"
	itemFunctionCall  = "function_call"
	itemReasoning     = "reasoning"
	stopEndTurn       = "end_turn"
	stopToolUse       = "tool_use"
	stopMaxTokens     = "max_tokens"
	stopRefusal       = "refusal"
	reasonMaxOutput   = "max_output_tokens"
	reasonContentFilt = "content_filter"
)

var errClosed = errors.New("chatgpt decode: source closed")

// New returns the neutral source over src. Next is for one consumer; Close may be
// called from any goroutine, any number of times.
func New(src Source, opt Options) stream.Source {
	if opt.MaxBuffered <= 0 {
		opt.MaxBuffered = defaultMaxBuffered
	}
	return &decoder{
		src:   src,
		opt:   opt,
		queue: map[string][]stream.Event{},
		items: map[string]*item{},
	}
}

// item is the decoder's state for one output item.
type item struct {
	typ         string
	started     bool // a function_call block was opened
	textOpen    bool
	thinkOpen   bool
	sawArgDelta bool
}

type decoder struct {
	src  Source
	opt  Options
	once sync.Once

	closed   atomic.Bool
	pending  []stream.Event
	err      error // sticky terminal error
	finished bool  // the Stop event is queued; io.EOF follows it

	// Serialization.
	open    string
	queue   map[string][]stream.Event
	waiting []string
	queued  int
	items   map[string]*item
	calls   int
}

// Next implements stream.Source.
func (d *decoder) Next() (stream.Event, error) {
	for {
		if d.closed.Load() {
			return stream.Event{}, errClosed
		}
		if len(d.pending) > 0 {
			ev := d.pending[0]
			d.pending[0] = stream.Event{}
			d.pending = d.pending[1:]
			return ev, nil
		}
		if d.err != nil {
			return stream.Event{}, d.err
		}
		if d.finished {
			return stream.Event{}, io.EOF
		}
		ev, err := d.src.Next()
		if err != nil {
			switch {
			case d.closed.Load():
				return stream.Event{}, errClosed
			case errors.Is(err, io.EOF):
				d.fail(apierr.FromKind(apierr.Truncated))
			default:
				d.fail(err)
			}
			continue
		}
		d.handle(ev)
	}
}

// Close implements stream.Source. It is idempotent.
func (d *decoder) Close() error {
	d.closed.Store(true)
	return d.release()
}

// release closes the source exactly once.
func (d *decoder) release() error {
	var err error
	d.once.Do(func() { err = d.src.Close() })
	return err
}

// fail records the first terminal error and releases the source. Events already
// produced are still delivered before the error.
func (d *decoder) fail(err error) {
	if d.err == nil {
		d.err = err
	}
	_ = d.release()
}

func (d *decoder) protocol() { d.fail(apierr.FromKind(apierr.Protocol)) }

// finish ends the stream cleanly: the queued events are delivered, then io.EOF,
// without another read.
func (d *decoder) finish() {
	d.finished = true
	_ = d.release()
}

// --- JSON helpers ---------------------------------------------------------

// obj is a JSON object with its members undecoded; unknown members are ignored.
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

// num reads a non-negative whole number.
func (o obj) num(k string) (int, bool) {
	raw, ok := o[k]
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(string(bytes.TrimSpace(raw)))
	return n, err == nil && n >= 0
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

// word reads a structured failure word: a JSON string within the code charset,
// otherwise "" (a number is dropped, never coerced).
func (o obj) word(k string) string {
	s, _ := o.str(k)
	return upstream.SafeCode(s)
}

// --- event dispatch -------------------------------------------------------

func isFailureName(n string) bool { return n == evError || n == evFailed }

// mustRead names the events whose data the decoder reads; a payload that is not
// a JSON object on one of them is a protocol violation.
func (d *decoder) mustRead(name string) bool {
	switch name {
	case evItemAdded, evItemDone, evTextDelta, evArgsDelta,
		evCompleted, evIncomplete, evFailed, evError:
		return true
	case evSummaryPart, evSummaryDelta:
		return d.opt.EmitThinking
	}
	return false
}

func (d *decoder) handle(ev Event) {
	o, ok := parseObj(ev.Data)
	if !ok {
		if d.mustRead(ev.Name) {
			d.protocol()
		}
		return
	}
	dataType, _ := o.str("type")
	name := ev.Name
	if name == "" {
		name = dataType
	}
	if isFailureName(ev.Name) || isFailureName(dataType) {
		d.fail(failure(ev.Name, dataType, o))
		return
	}
	switch name {
	case evItemAdded:
		d.onItemAdded(o)
	case evTextDelta:
		d.onTextDelta(o)
	case evArgsDelta:
		d.onArgsDelta(o)
	case evSummaryPart:
		if d.opt.EmitThinking {
			d.onSummaryPart(o)
		}
	case evSummaryDelta:
		if d.opt.EmitThinking {
			d.onSummaryDelta(o)
		}
	case evItemDone:
		d.onItemDone(o)
	case evCompleted, evIncomplete:
		d.onTerminal(name, o)
	}
	// Everything else (created, in_progress, metadata, part and text "done"
	// markers, unregistered events) produces nothing.
}

// failure builds the typed error of a failure event from its two structured
// words only. For an error event the code is the top-level string code, else
// error.code, and the type is error.type only (the flat top-level type is the
// word "error"). For response.failed both come from response.error.
func failure(evName, dataType string, o obj) error {
	var code, typ string
	if evName == evFailed || dataType == evFailed {
		e := o.obj("response").obj("error")
		code, typ = e.word("code"), e.word("type")
	} else {
		if _, flat := o.str("code"); flat {
			code = o.word("code")
		} else {
			code = o.obj("error").word("code")
		}
		typ = o.obj("error").word("type")
	}
	return apierr.FromFailure(code, typ)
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

func (d *decoder) state(key, typ string) *item {
	it := d.items[key]
	if it == nil {
		it = &item{typ: typ}
		d.items[key] = it
	}
	if it.typ == "" {
		it.typ = typ
	}
	return it
}

// --- serialization --------------------------------------------------

// apply appends ev to the output and tracks the open block.
func (d *decoder) apply(key string, ev stream.Event) {
	d.pending = append(d.pending, ev)
	switch ev.Type {
	case stream.EvBlockStart:
		d.open = key
	case stream.EvBlockStop:
		d.open = ""
	}
}

func evSize(ev stream.Event) int {
	return 32 + len(ev.Text) + len(ev.ToolID) + len(ev.ToolName) + len(ev.Material.Encoded())
}

// emit serializes: an event of an item other than the one with the open block
// waits for that block to stop.
func (d *decoder) emit(key string, ev stream.Event) {
	if d.open == "" || d.open == key {
		if _, queued := d.queue[key]; !queued {
			d.apply(key, ev)
			d.drain()
			return
		}
	}
	if _, queued := d.queue[key]; !queued {
		d.waiting = append(d.waiting, key)
	}
	d.queue[key] = append(d.queue[key], ev)
	d.queued += evSize(ev)
	if d.queued > d.opt.MaxBuffered {
		d.fail(apierr.FromKind(apierr.Cap))
	}
}

// drain replays waiting items, one at a time, while no block is open.
func (d *decoder) drain() {
	for d.open == "" && len(d.waiting) > 0 {
		k := d.waiting[0]
		d.waiting = d.waiting[1:]
		ops := d.queue[k]
		delete(d.queue, k)
		for _, ev := range ops {
			d.queued -= evSize(ev)
			d.apply(k, ev)
		}
	}
}

// --- item events ----------------------------------------------------------

func (d *decoder) onItemAdded(o obj) {
	it := o.obj("item")
	typ, _ := it.str("type")
	key := itemKey(o)
	st := d.state(key, typ)
	if typ == itemFunctionCall && !st.started {
		d.openCall(key, st, it)
	}
}

func (d *decoder) openCall(key string, st *item, it obj) {
	st.started = true
	d.calls++
	name, _ := it.str("name")
	id, _ := it.str("call_id")
	d.emit(key, stream.Event{Type: stream.EvBlockStart, Block: stream.BlockToolUse, ToolID: id, ToolName: name})
}

func (d *decoder) onTextDelta(o obj) {
	delta, _ := o.str("delta")
	key := itemKey(o)
	st := d.state(key, itemMessage)
	if !st.textOpen {
		st.textOpen = true
		d.emit(key, stream.Event{Type: stream.EvBlockStart, Block: stream.BlockText})
	}
	d.emit(key, stream.Event{Type: stream.EvTextDelta, Text: delta})
}

func (d *decoder) onArgsDelta(o obj) {
	delta, _ := o.str("delta")
	key := itemKey(o)
	d.state(key, itemFunctionCall).sawArgDelta = true
	d.emit(key, stream.Event{Type: stream.EvToolInputDelta, Text: delta})
}

func (d *decoder) onSummaryPart(o obj) {
	key := itemKey(o)
	if st := d.state(key, itemReasoning); st.thinkOpen {
		st.thinkOpen = false
		d.emit(key, stream.Event{Type: stream.EvBlockStop})
	}
}

func (d *decoder) onSummaryDelta(o obj) {
	delta, _ := o.str("delta")
	key := itemKey(o)
	st := d.state(key, itemReasoning)
	if !st.thinkOpen {
		st.thinkOpen = true
		d.emit(key, stream.Event{Type: stream.EvBlockStart, Block: stream.BlockThinking})
	}
	d.emit(key, stream.Event{Type: stream.EvThinkingDelta, Text: delta, TextSource: stream.TextUpstreamSummary})
}

func (d *decoder) onItemDone(o obj) {
	it := o.obj("item")
	typ, _ := it.str("type")
	key := itemKey(o)
	st := d.state(key, typ)
	switch st.typ {
	case itemMessage:
		if st.textOpen {
			st.textOpen = false
			d.emit(key, stream.Event{Type: stream.EvBlockStop})
		}
	case itemFunctionCall:
		args, _ := it.str("arguments")
		if !st.started {
			d.openCall(key, st, it)
		}
		// Arguments that arrived only here (no deltas), whether or not the call
		// was started earlier, are emitted as one delta.
		if args != "" && !st.sawArgDelta {
			st.sawArgDelta = true
			d.emit(key, stream.Event{Type: stream.EvToolInputDelta, Text: args})
		}
		d.emit(key, stream.Event{Type: stream.EvBlockStop})
	case itemReasoning:
		if d.opt.EmitThinking {
			d.reasoningDone(key, st, o["item"], it)
		}
	}
}

// reasoningDone closes a reasoning item. raw is the item's JSON bytes exactly as
// the upstream sent them; the seal encodes those bytes whole.
func (d *decoder) reasoningDone(key string, st *item, raw json.RawMessage, it obj) {
	enc, _ := it.str("encrypted_content")
	switch {
	case st.thinkOpen:
		st.thinkOpen = false
		if enc != "" {
			if mat, err := seal.Seal(raw, d.opt.Model); err == nil {
				d.emit(key, stream.Event{Type: stream.EvReasoningMaterial, Material: mat})
			}
		}
		d.emit(key, stream.Event{Type: stream.EvBlockStop})
	case enc != "":
		mat, err := seal.Seal(raw, d.opt.Model)
		if err != nil {
			return // a would-be redacted block with no seal is skipped
		}
		d.emit(key, stream.Event{Type: stream.EvBlockStart, Block: stream.BlockRedactedThinking, Material: mat})
		d.emit(key, stream.Event{Type: stream.EvBlockStop})
	}
}

// --- terminal events ------------------------------------------------------

func (d *decoder) onTerminal(name string, o obj) {
	d.drain()
	if d.err != nil {
		return
	}
	if d.open != "" || len(d.waiting) > 0 {
		d.protocol()
		return
	}
	resp := o.obj("response")
	if u, ok := usageOf(resp.obj("usage")); ok {
		d.pending = append(d.pending, stream.Event{Type: stream.EvUsage, Usage: u})
	}
	if name == evCompleted {
		reason := stopEndTurn
		if d.calls > 0 || hasCall(resp.objs("output")) {
			reason = stopToolUse
		}
		d.pending = append(d.pending, stream.Event{Type: stream.EvStop, StopReason: reason})
		d.finish()
		return
	}
	why, _ := resp.obj("incomplete_details").str("reason")
	switch why {
	case reasonMaxOutput:
		d.pending = append(d.pending, stream.Event{Type: stream.EvStop, StopReason: stopMaxTokens})
		d.finish()
	case reasonContentFilt:
		d.pending = append(d.pending, stream.Event{Type: stream.EvStop, StopReason: stopRefusal})
		d.finish()
	default:
		d.fail(apierr.FromIncomplete())
	}
}

func hasCall(items []obj) bool {
	for _, it := range items {
		if t, _ := it.str("type"); t == itemFunctionCall {
			return true
		}
	}
	return false
}

// usageOf maps the upstream counts to Anthropic's meaning. It reports false
// when the upstream reported none of them.
func usageOf(u obj) (stream.Usage, bool) {
	var out stream.Usage
	if u == nil {
		return out, false
	}
	in, hasIn := u.num("input_tokens")
	if c, ok := u.obj("input_tokens_details").num("cached_tokens"); ok {
		out.CacheReadInputTokens, out.CacheReadInputReported = c, true
	}
	if hasIn {
		out.InputTokens, out.InputReported = in, true
		if out.CacheReadInputTokens > 0 {
			out.InputTokens = max(0, in-out.CacheReadInputTokens)
		}
	}
	if n, ok := u.num("output_tokens"); ok {
		out.OutputTokens, out.OutputReported = n, true
	}
	if n, ok := u.obj("output_tokens_details").num("reasoning_tokens"); ok {
		out.ReasoningTokens, out.ReasoningTokensReported = n, true
	}
	reported := out.InputReported || out.OutputReported || out.CacheReadInputReported || out.ReasoningTokensReported
	return out, reported
}
