package ollama

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"sync/atomic"

	"github.com/prompted-labs/prompted-gateway/internal/stream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// readBufSize is the bufio read size. A line is accumulated from reads of at
// most this size, so memory is bounded by the line cap plus this buffer.
const readBufSize = 32 << 10

// sseEvent is the one tolerant shape the decoder reads out of every data
// payload it cares about. Fields it does not name are ignored, so unknown fields
// and unknown event kinds never fail a stream.
type sseEvent struct {
	Type         string    `json:"type"`
	Index        *int      `json:"index"`
	ContentBlock *sseBlock `json:"content_block"`
	Delta        *sseDelta `json:"delta"`
	Usage        *sseUsage `json:"usage"`
	Error        *sseError `json:"error"`
}

type sseBlock struct {
	Type     string `json:"type"`
	ID       string `json:"id"`
	Name     string `json:"name"`
	Text     string `json:"text"`
	Thinking string `json:"thinking"`
}

type sseDelta struct {
	Type        string  `json:"type"`
	Text        string  `json:"text"`
	Thinking    string  `json:"thinking"`
	PartialJSON string  `json:"partial_json"`
	StopReason  *string `json:"stop_reason"`
}

type sseUsage struct {
	InputTokens          *int `json:"input_tokens"`
	OutputTokens         *int `json:"output_tokens"`
	CacheReadInputTokens *int `json:"cache_read_input_tokens"`
}

type sseError struct {
	Type string `json:"type"`
}

// decoderCfg carries the decoder's switches and caps.
type decoderCfg struct {
	emitThinking bool
	maxLine      int
	maxEvent     int
	// onFinish, when non-nil, receives the final usage at the clean end of the
	// stream, before the usage and stop events are delivered (the truncation
	// detector).
	onFinish func(stream.Usage)
}

// decoder turns the daemon's Anthropic SSE into neutral events. It is
// the stream.Source the adapter returns; nothing wraps it.
//
// Next is for one consumer. Close may be called from any goroutine.
type decoder struct {
	call *call
	body io.ReadCloser
	br   *bufio.Reader
	cfg  decoderCfg

	line []byte
	data bytes.Buffer

	pending  []stream.Event
	err      error // sticky terminal error
	finished bool  // message_stop consumed; io.EOF follows the pending events
	closed   atomic.Bool

	// Open block state. suppress hides the open block from the neutral stream
	// (thinking while hidden, or a block type this decoder does not know).
	open     bool
	hasIdx   bool
	openIdx  int
	kind     stream.BlockKind // BlockInvalid for an ignored unknown block type
	suppress bool

	stopReason string
	haveStop   bool
	usage      stream.Usage
	haveUsage  bool
}

func newDecoder(body io.ReadCloser, c *call, cfg decoderCfg) *decoder {
	if cfg.maxLine <= 0 {
		cfg.maxLine = defaultMaxLineBytes
	}
	if cfg.maxEvent <= 0 {
		cfg.maxEvent = defaultMaxEventBytes
	}
	return &decoder{call: c, body: body, br: bufio.NewReaderSize(body, readBufSize), cfg: cfg}
}

// Next implements stream.Source. io.EOF is returned exactly when the terminal
// EvStop has been delivered; every other end is an error.
func (d *decoder) Next() (stream.Event, error) {
	for {
		if d.closed.Load() {
			return stream.Event{}, errClosed
		}
		if len(d.pending) > 0 {
			ev := d.pending[0]
			d.pending = d.pending[1:]
			return ev, nil
		}
		if d.err != nil {
			return stream.Event{}, d.err
		}
		if d.finished {
			return stream.Event{}, io.EOF
		}
		name, data, err := d.readEvent()
		if err != nil {
			d.fail(d.call.classifyRead(err))
			continue
		}
		d.handle(name, data)
	}
}

// Close implements stream.Source. It is idempotent.
func (d *decoder) Close() error {
	d.closed.Store(true)
	d.release()
	return nil
}

// release closes the body and ends the call's timers and request.
func (d *decoder) release() {
	_ = d.body.Close()
	if d.call != nil {
		d.call.release()
	}
}

func (d *decoder) fail(err error) {
	if d.err == nil {
		d.err = err
	}
	d.pending = nil
	d.release()
}

func (d *decoder) protocol(code string) {
	e := upstream.NewError(upstream.MsgOllamaProtocol)
	if code != "" {
		e.WithCode(code)
	}
	d.fail(e)
}

func (d *decoder) emit(ev stream.Event) { d.pending = append(d.pending, ev) }

// readLine returns one line without its terminator, bounded by cfg.maxLine. The
// returned slice is valid until the next call.
func (d *decoder) readLine() ([]byte, error) {
	d.line = d.line[:0]
	for {
		chunk, err := d.br.ReadSlice('\n')
		d.line = append(d.line, chunk...)
		if len(d.line) > d.cfg.maxLine+2 {
			return nil, errLineCap
		}
		if err == nil {
			l := bytes.TrimSuffix(d.line, []byte("\n"))
			l = bytes.TrimSuffix(l, []byte("\r"))
			if len(l) > d.cfg.maxLine {
				return nil, errLineCap
			}
			return l, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return nil, err
	}
}

// readEvent reads one SSE event: its event name and its joined data lines. An
// event the stream ends in the middle of is discarded and the end is an error.
func (d *decoder) readEvent() (string, []byte, error) {
	d.data.Reset()
	name := ""
	sawData := false
	size := 0
	for {
		line, err := d.readLine()
		if err != nil {
			return "", nil, err
		}
		if len(line) == 0 {
			if name == "" && !sawData {
				continue
			}
			data := d.data.Bytes()
			if name == "" {
				name = peekType(data)
			}
			return name, data, nil
		}
		size += len(line) + 1
		if size > d.cfg.maxEvent {
			return "", nil, errEventCap
		}
		if line[0] == ':' {
			continue
		}
		field, value := line, []byte(nil)
		if i := bytes.IndexByte(line, ':'); i >= 0 {
			field, value = line[:i], line[i+1:]
			value = bytes.TrimPrefix(value, []byte(" "))
		}
		switch string(field) {
		case "event":
			name = string(value)
		case "data":
			if sawData {
				d.data.WriteByte('\n')
			}
			d.data.Write(value)
			sawData = true
		}
	}
}

// peekType reads the "type" of a data payload, for a stream that omits the SSE
// event line.
func peekType(data []byte) string {
	var t struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(data, &t) != nil {
		return ""
	}
	return t.Type
}

// The terminal-stop reasons that pass through unchanged.
func passThroughStop(s string) bool {
	switch s {
	case "end_turn", "max_tokens", "tool_use", "stop_sequence":
		return true
	}
	return false
}

// handle consumes one event. message_start and ping are the prelude: they emit
// nothing and are not looked at (message_start usage is an estimate and is never
// used). Every other event name, known or not, stops the first-event
// timer; an unknown name is otherwise ignored.
func (d *decoder) handle(name string, data []byte) {
	switch name {
	case "message_start", "ping":
		return
	}
	d.call.wd.stopFirst()

	switch name {
	case "content_block_start", "content_block_delta", "content_block_stop", "message_delta", "error":
	case "message_stop":
		d.onStop()
		return
	default:
		return
	}

	var ev sseEvent
	if err := json.Unmarshal(data, &ev); err != nil {
		d.protocol("")
		return
	}
	switch name {
	case "content_block_start":
		d.onBlockStart(&ev)
	case "content_block_delta":
		d.onDelta(&ev)
	case "content_block_stop":
		d.onBlockStop(&ev)
	case "message_delta":
		d.onMessageDelta(&ev)
	case "error":
		if ev.Error != nil && ev.Error.Type == "invalid_request_error" {
			d.fail(upstream.NewError(upstream.MsgOllama4xx))
		} else {
			d.fail(upstream.NewError(upstream.MsgOllama5xx))
		}
	}
}

func (d *decoder) indexMatches(ev *sseEvent) bool {
	return ev.Index == nil || !d.hasIdx || *ev.Index == d.openIdx
}

func (d *decoder) onBlockStart(ev *sseEvent) {
	if d.open || ev.ContentBlock == nil {
		d.protocol("")
		return
	}
	cb := ev.ContentBlock
	d.open = true
	d.hasIdx = ev.Index != nil
	if ev.Index != nil {
		d.openIdx = *ev.Index
	}
	d.suppress = false
	switch cb.Type {
	case "text":
		d.kind = stream.BlockText
		d.emit(stream.Event{Type: stream.EvBlockStart, Block: stream.BlockText})
		if cb.Text != "" {
			d.emit(stream.Event{Type: stream.EvTextDelta, Text: cb.Text})
		}
	case "thinking":
		d.kind = stream.BlockThinking
		if !d.cfg.emitThinking {
			d.suppress = true
			return
		}
		d.emit(stream.Event{Type: stream.EvBlockStart, Block: stream.BlockThinking})
		if cb.Thinking != "" {
			d.emit(stream.Event{Type: stream.EvThinkingDelta, Text: cb.Thinking, TextSource: stream.TextRaw})
		}
	case "tool_use":
		d.kind = stream.BlockToolUse
		d.emit(stream.Event{Type: stream.EvBlockStart, Block: stream.BlockToolUse, ToolID: cb.ID, ToolName: cb.Name})
	default:
		// A block type this decoder does not know is ignored whole.
		d.kind = stream.BlockInvalid
		d.suppress = true
	}
}

func (d *decoder) onDelta(ev *sseEvent) {
	if ev.Delta == nil {
		d.protocol("")
		return
	}
	var want stream.BlockKind
	switch ev.Delta.Type {
	case "text_delta":
		want = stream.BlockText
	case "thinking_delta":
		want = stream.BlockThinking
	case "input_json_delta":
		want = stream.BlockToolUse
	default:
		return // any other delta type is ignorable, never an error
	}
	if !d.open || !d.indexMatches(ev) {
		d.protocol("")
		return
	}
	if d.kind == stream.BlockInvalid {
		return // inside an ignored unknown block
	}
	if d.kind != want {
		d.protocol("")
		return
	}
	if d.suppress {
		return
	}
	switch want {
	case stream.BlockText:
		d.emit(stream.Event{Type: stream.EvTextDelta, Text: ev.Delta.Text})
	case stream.BlockThinking:
		d.emit(stream.Event{Type: stream.EvThinkingDelta, Text: ev.Delta.Thinking, TextSource: stream.TextRaw})
	case stream.BlockToolUse:
		d.emit(stream.Event{Type: stream.EvToolInputDelta, Text: ev.Delta.PartialJSON})
	}
}

func (d *decoder) onBlockStop(ev *sseEvent) {
	if !d.open || !d.indexMatches(ev) {
		d.protocol("")
		return
	}
	d.open = false
	if !d.suppress {
		d.emit(stream.Event{Type: stream.EvBlockStop})
	}
	d.suppress = false
}

// onMessageDelta remembers the stop reason and the usage. The LAST message_delta
// usage wins.
func (d *decoder) onMessageDelta(ev *sseEvent) {
	if ev.Delta != nil && ev.Delta.StopReason != nil {
		d.stopReason = *ev.Delta.StopReason
		d.haveStop = true
	}
	if u := ev.Usage; u != nil {
		var out stream.Usage
		if u.InputTokens != nil {
			out.InputTokens, out.InputReported = *u.InputTokens, true
		}
		if u.OutputTokens != nil {
			out.OutputTokens, out.OutputReported = *u.OutputTokens, true
		}
		if u.CacheReadInputTokens != nil {
			out.CacheReadInputTokens, out.CacheReadInputReported = *u.CacheReadInputTokens, true
		}
		d.usage, d.haveUsage = out, true
	}
}

// onStop handles message_stop: the only clean end. It needs a stop reason the
// gateway maps; usage (when reported) precedes the terminal EvStop.
func (d *decoder) onStop() {
	if d.open {
		d.protocol("")
		return
	}
	if !d.haveStop {
		d.protocol("")
		return
	}
	if !passThroughStop(d.stopReason) {
		d.protocol(d.stopReason)
		return
	}
	if d.haveUsage && d.cfg.onFinish != nil {
		d.cfg.onFinish(d.usage)
	}
	if d.haveUsage && (d.usage.InputReported || d.usage.OutputReported || d.usage.CacheReadInputReported) {
		d.emit(stream.Event{Type: stream.EvUsage, Usage: d.usage})
	}
	d.emit(stream.Event{Type: stream.EvStop, StopReason: d.stopReason})
	d.finished = true
	d.release()
}
