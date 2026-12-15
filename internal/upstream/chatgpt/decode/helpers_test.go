package decode

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/stream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// Every value in these tests is invented. Streams are built as raw event lists in
// the test; nothing reads a network or a file outside the repo.

const model = "synth-model"

// fakeSource is a Source over a fixed event list. After the list it returns final
// (io.EOF when nil). It counts reads and closes.
type fakeSource struct {
	mu     sync.Mutex
	evs    []Event
	final  error
	reads  int
	closes int
	// block, when non-nil, makes Next wait for it to close once the list is spent.
	block chan struct{}
}

func (f *fakeSource) Next() (Event, error) {
	f.mu.Lock()
	if len(f.evs) > 0 {
		ev := f.evs[0]
		f.evs = f.evs[1:]
		f.reads++
		f.mu.Unlock()
		return ev, nil
	}
	block, final := f.block, f.final
	f.mu.Unlock()
	if block != nil {
		<-block
		return Event{}, errors.New("fake: closed")
	}
	if final != nil {
		return Event{}, final
	}
	return Event{}, io.EOF
}

func (f *fakeSource) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closes++
	if f.block != nil && f.closes == 1 {
		close(f.block)
	}
	return nil
}

func (f *fakeSource) readCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

func (f *fakeSource) closeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closes
}

// ev builds a raw event; an empty name means the event line is absent.
func ev(name, data string) Event { return Event{Name: name, Data: []byte(data)} }

// jstr renders s as a JSON string literal.
func jstr(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func added(idx int, item string) Event {
	return ev("response.output_item.added", fmt.Sprintf(`{"type":"response.output_item.added","output_index":%d,"item":%s}`, idx, item))
}

func done(idx int, item string) Event {
	return ev("response.output_item.done", fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":%s}`, idx, item))
}

func text(idx int, s string) Event {
	return ev("response.output_text.delta", fmt.Sprintf(`{"type":"response.output_text.delta","output_index":%d,"delta":%s}`, idx, jstr(s)))
}

func args(idx int, s string) Event {
	return ev("response.function_call_arguments.delta", fmt.Sprintf(`{"type":"response.function_call_arguments.delta","output_index":%d,"delta":%s}`, idx, jstr(s)))
}

func part(idx, n int) Event {
	return ev("response.reasoning_summary_part.added", fmt.Sprintf(`{"type":"response.reasoning_summary_part.added","output_index":%d,"summary_index":%d}`, idx, n))
}

func think(idx int, s string) Event {
	return ev("response.reasoning_summary_text.delta", fmt.Sprintf(`{"type":"response.reasoning_summary_text.delta","output_index":%d,"delta":%s}`, idx, jstr(s)))
}

func completedWith(usage, output string) Event {
	body := `{"type":"response.completed","response":{"status":"completed"`
	if usage != "" {
		body += `,"usage":` + usage
	}
	if output != "" {
		body += `,"output":` + output
	}
	return ev("response.completed", body+`}}`)
}

func completed() Event { return completedWith("", "") }

func incomplete(reason string) Event {
	return ev("response.incomplete", `{"type":"response.incomplete","response":{"incomplete_details":{"reason":`+jstr(reason)+`}}}`)
}

const (
	msgItem  = `{"type":"message","id":"msg_1","role":"assistant"}`
	callItem = `{"type":"function_call","id":"fc_1","call_id":"call_1","name":"tool_a","arguments":""}`
)

func callDone(args string) string {
	return `{"type":"function_call","id":"fc_1","call_id":"call_1","name":"tool_a","arguments":` + jstr(args) + `}`
}

// reasoningItem renders a reasoning item with an exact layout (odd spacing and
// key order are deliberate: the seal must keep the bytes as sent).
func reasoningItem(id, enc string) string {
	return `{ "summary":[ ], "type":"reasoning" ,"id":` + jstr(id) + `, "encrypted_content":` + jstr(enc) + ` }`
}

// run decodes src to its end and returns the events and the terminal error.
func run(src Source, opt Options) ([]stream.Event, error) {
	dec := New(src, opt)
	defer dec.Close()
	var out []stream.Event
	for i := 0; i < 10000; i++ {
		e, err := dec.Next()
		if err != nil {
			return out, err
		}
		out = append(out, e)
	}
	return out, errors.New("test: stream did not end")
}

// runOK decodes a stream that must end cleanly (Stop then io.EOF).
func runOK(t *testing.T, evs []Event, opt Options) []stream.Event {
	t.Helper()
	if opt.Model == "" {
		opt.Model = model
	}
	out, err := run(&fakeSource{evs: evs}, opt)
	if err != io.EOF {
		t.Fatalf("stream ended with %v, want io.EOF (events: %v)", err, kinds(out))
	}
	if len(out) == 0 || out[len(out)-1].Type != stream.EvStop {
		t.Fatalf("stream did not end with Stop: %v", kinds(out))
	}
	return out
}

func kinds(evs []stream.Event) []string {
	var out []string
	for _, e := range evs {
		switch e.Type {
		case stream.EvBlockStart:
			out = append(out, fmt.Sprintf("start(%d)", e.Block))
		case stream.EvTextDelta:
			out = append(out, "text")
		case stream.EvThinkingDelta:
			out = append(out, "think")
		case stream.EvReasoningMaterial:
			out = append(out, "material")
		case stream.EvToolInputDelta:
			out = append(out, "args")
		case stream.EvBlockStop:
			out = append(out, "stop")
		case stream.EvUsage:
			out = append(out, "usage")
		case stream.EvStop:
			out = append(out, "STOP:"+e.StopReason)
		default:
			out = append(out, fmt.Sprintf("type%d", e.Type))
		}
	}
	return out
}

func shape(evs []stream.Event) string { return strings.Join(kinds(evs), " ") }

// typedErr returns the *upstream.Error inside err.
func typedErr(t *testing.T, err error) *upstream.Error {
	t.Helper()
	ue, ok := upstream.AsError(err)
	if !ok {
		t.Fatalf("error %v is not an *upstream.Error", err)
	}
	return ue
}

// sameRow reports whether two typed errors select the same table row and code.
func sameRow(a, b *upstream.Error) bool {
	return a.MessageID() == b.MessageID() && a.Code == b.Code && a.Msg == b.Msg && a.Class == b.Class
}

// splitSSE parses raw SSE text the way the transport delivers it: an event line
// names the event, data lines are joined with a newline, comments are skipped.
func splitSSE(raw []byte) []Event {
	var out []Event
	name, sawAny := "", false
	var data [][]byte
	flush := func() {
		if sawAny {
			out = append(out, Event{Name: name, Data: bytes.Join(data, []byte("\n"))})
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

// renderSSE renders events as raw SSE text.
func renderSSE(evs []Event) []byte {
	var sb strings.Builder
	for _, e := range evs {
		if e.Name != "" {
			fmt.Fprintf(&sb, "event: %s\n", e.Name)
		}
		fmt.Fprintf(&sb, "data: %s\n\n", e.Data)
	}
	return []byte(sb.String())
}
