package decode

import (
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/stream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/apierr"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/seal"
)

func texts(evs []stream.Event, typ stream.EventType) []string {
	var out []string
	for _, e := range evs {
		if e.Type == typ {
			out = append(out, e.Text)
		}
	}
	return out
}

func TestInterleavedItemsAreSerialised(t *testing.T) {
	evs := runOK(t, []Event{
		added(0, msgItem),
		text(0, "ab"),
		added(1, callItem), // arrives while the text block is open: held
		args(1, `{"x"`),
		text(0, "cd"),
		args(1, `:1}`),
		done(0, msgItem),
		done(1, callDone(`{"x":1}`)),
		completed(),
	}, Options{})
	want := "start(1) text text stop start(4) args args stop STOP:tool_use"
	if got := shape(evs); got != want {
		t.Fatalf("shape = %s\nwant    %s", got, want)
	}
	if got := strings.Join(texts(evs, stream.EvTextDelta), "|"); got != "ab|cd" {
		t.Fatalf("text = %q", got)
	}
	if got := strings.Join(texts(evs, stream.EvToolInputDelta), ""); got != `{"x":1}` {
		t.Fatalf("tool input = %q", got)
	}
}

func TestInterleavedMessagesKeepItemOrder(t *testing.T) {
	evs := runOK(t, []Event{
		added(0, msgItem), text(0, "a1"),
		added(1, msgItem), text(1, "b1"),
		added(2, msgItem), text(2, "c1"),
		text(1, "b2"), text(0, "a2"), text(2, "c2"),
		done(2, msgItem), done(1, msgItem), done(0, msgItem),
		completed(),
	}, Options{})
	if got := strings.Join(texts(evs, stream.EvTextDelta), "|"); got != "a1|a2|b1|b2|c1|c2" {
		t.Fatalf("text = %q (shape %s)", got, shape(evs))
	}
	open := 0
	for _, e := range evs {
		switch e.Type {
		case stream.EvBlockStart:
			open++
		case stream.EvBlockStop:
			open--
		}
		if open < 0 || open > 1 {
			t.Fatalf("blocks interleave: %s", shape(evs))
		}
	}
}

func TestMultiPartSummaryOneBlockPerPartSealOnLast(t *testing.T) {
	item := reasoningItem("rs_9", "synthetic-encrypted-9")
	first := "line one\n\"quoted\" \\ back"
	second := "café ☃ \U0001F600 tab\t"
	evs := runOK(t, []Event{
		added(0, `{"type":"reasoning","id":"rs_9"}`),
		part(0, 0),
		think(0, first[:5]),
		think(0, first[5:]),
		part(0, 1),
		think(0, second),
		done(0, item),
		completed(),
	}, Options{EmitThinking: true})
	want := "start(2) think think stop start(2) think material stop STOP:end_turn"
	if got := shape(evs); got != want {
		t.Fatalf("shape = %s\nwant    %s", got, want)
	}
	if got := strings.Join(texts(evs, stream.EvThinkingDelta), ""); got != first+second {
		t.Fatalf("thinking text = %q", got)
	}
	for _, e := range evs {
		if e.Type == stream.EvThinkingDelta && e.TextSource != stream.TextUpstreamSummary {
			t.Fatal("thinking text is not marked as the upstream summary")
		}
	}
	for _, e := range evs {
		if e.Type == stream.EvReasoningMaterial {
			got, err := seal.Decode(e.Material.Encoded(), model)
			if err != nil || string(got) != item {
				t.Fatalf("seal = %q, %v; want the item bytes as sent", got, err)
			}
		}
	}
}

func TestReasoningWithoutSummaryIsRedactedBlockWithMaterial(t *testing.T) {
	item := reasoningItem("rs_4", "synthetic-encrypted-4")
	evs := runOK(t, []Event{
		added(0, `{"type":"reasoning","id":"rs_4"}`),
		done(0, item),
		completed(),
	}, Options{EmitThinking: true})
	if got := shape(evs); got != "start(3) stop STOP:end_turn" {
		t.Fatalf("shape = %s", got)
	}
	if !evs[0].Material.Present() {
		t.Fatal("redacted block has no material")
	}
	if got, err := seal.Decode(evs[0].Material.Encoded(), model); err != nil || string(got) != item {
		t.Fatalf("seal = %q, %v", got, err)
	}
}

func TestReasoningWithNeitherEmitsNothing(t *testing.T) {
	evs := runOK(t, []Event{
		added(0, `{"type":"reasoning","id":"rs_5"}`),
		done(0, `{"type":"reasoning","id":"rs_5","summary":[],"encrypted_content":""}`),
		completed(),
	}, Options{EmitThinking: true})
	if got := shape(evs); got != "STOP:end_turn" {
		t.Fatalf("shape = %s", got)
	}
}

// A seal failure (a model the seal refuses, or a bad item shape) forwards nothing
// unsealed: an open thinking block still stops, a would-be redacted block is skipped.
func TestSealFailureForwardsNoMaterial(t *testing.T) {
	summary := []Event{
		added(0, `{"type":"reasoning","id":"rs_6"}`), part(0, 0), think(0, "t"),
		done(0, reasoningItem("rs_6", "enc")), completed(),
	}
	redacted := []Event{
		added(0, `{"type":"reasoning","id":"rs_6"}`),
		done(0, reasoningItem("rs_6", "enc")), completed(),
	}
	// A model with a space fails the seal's model check; the opt.Model default of
	// runOK is bypassed by naming it.
	bad := Options{Model: "bad model", EmitThinking: true}
	out, err := run(&fakeSource{evs: summary}, bad)
	if err != io.EOF || shape(out) != "start(2) think stop STOP:end_turn" {
		t.Fatalf("thinking: %s, %v", shape(out), err)
	}
	out, err = run(&fakeSource{evs: redacted}, bad)
	if err != io.EOF || shape(out) != "STOP:end_turn" {
		t.Fatalf("redacted: %s, %v", shape(out), err)
	}
	// A reasoning item whose id is outside the seal's charset.
	oddID := []Event{
		added(0, `{"type":"reasoning","id":"a b"}`),
		done(0, reasoningItem("a b", "enc")), completed(),
	}
	out, err = run(&fakeSource{evs: oddID}, Options{Model: model, EmitThinking: true})
	if err != io.EOF || shape(out) != "STOP:end_turn" {
		t.Fatalf("odd id: %s, %v", shape(out), err)
	}
}

func TestEmitThinkingOffDropsAllReasoningKeepsTextAndTools(t *testing.T) {
	evs := runOK(t, []Event{
		added(0, `{"type":"reasoning","id":"rs_7"}`),
		part(0, 0),
		think(0, "hidden"),
		added(1, msgItem),
		text(1, "shown"),
		done(0, reasoningItem("rs_7", "enc")),
		added(2, callItem),
		args(2, "{}"),
		done(1, msgItem),
		done(2, callDone("{}")),
		added(3, `{"type":"reasoning","id":"rs_8"}`),
		done(3, reasoningItem("rs_8", "enc")),
		completed(),
	}, Options{EmitThinking: false})
	want := "start(1) text stop start(4) args stop STOP:tool_use"
	if got := shape(evs); got != want {
		t.Fatalf("shape = %s\nwant    %s", got, want)
	}
	if strings.Contains(strings.Join(texts(evs, stream.EvTextDelta), ""), "hidden") {
		t.Fatal("reasoning text leaked")
	}
}

func TestFunctionCallArgumentsOnlyAtDone(t *testing.T) {
	// Never started: opened at done, arguments as one delta.
	evs := runOK(t, []Event{done(0, callDone(`{"k":"v"}`)), completed()}, Options{})
	if got := shape(evs); got != "start(4) args stop STOP:tool_use" {
		t.Fatalf("shape = %s", got)
	}
	if got := texts(evs, stream.EvToolInputDelta); len(got) != 1 || got[0] != `{"k":"v"}` {
		t.Fatalf("args = %q", got)
	}
	// Started at added with empty arguments and no deltas: the arguments of the
	// done item are still delivered.
	evs = runOK(t, []Event{added(0, callItem), done(0, callDone(`{"k":"v"}`)), completed()}, Options{})
	if got := shape(evs); got != "start(4) args stop STOP:tool_use" {
		t.Fatalf("started: shape = %s", got)
	}
	// Started with deltas: the done arguments are not repeated.
	evs = runOK(t, []Event{added(0, callItem), args(0, `{"k"`), args(0, `:1}`), done(0, callDone(`{"k":1}`)), completed()}, Options{})
	if got := strings.Join(texts(evs, stream.EvToolInputDelta), ""); got != `{"k":1}` {
		t.Fatalf("with deltas: %q", got)
	}
	// An empty call (no arguments anywhere) has no delta.
	evs = runOK(t, []Event{added(0, callItem), done(0, callDone("")), completed()}, Options{})
	if got := shape(evs); got != "start(4) stop STOP:tool_use" {
		t.Fatalf("empty: shape = %s", got)
	}
}

func TestToolIDIsTheCallIDVerbatim(t *testing.T) {
	const callID = "call_Ab-9.x:Q"
	item := `{"type":"function_call","id":"fc_other","call_id":` + jstr(callID) + `,"name":"tool_b","arguments":""}`
	evs := runOK(t, []Event{added(0, item), args(0, "{}"), done(0, item), completed()}, Options{})
	if evs[0].ToolID != callID || evs[0].ToolName != "tool_b" {
		t.Fatalf("tool start = %q %q", evs[0].ToolID, evs[0].ToolName)
	}
}

func TestTextIsByteExactAfterUnescaping(t *testing.T) {
	want := "a\"b\\c\n\r\t\u0001 é世\U0001F600 </script>"
	raw := `{"type":"response.output_text.delta","output_index":0,"delta":"a\"b\\c\n\r\t\u0001 é世😀 </script>"}`
	evs := runOK(t, []Event{
		added(0, msgItem),
		ev("response.output_text.delta", raw),
		done(0, msgItem),
		completed(),
	}, Options{})
	if got := texts(evs, stream.EvTextDelta); len(got) != 1 || got[0] != want {
		t.Fatalf("text = %q, want %q", got, want)
	}
}

func TestStopReasonTable(t *testing.T) {
	msg := []Event{added(0, msgItem), text(0, "x"), done(0, msgItem)}
	call := []Event{added(0, callItem), done(0, callDone("{}"))}
	tests := []struct {
		name string
		evs  []Event
		want string // a stop reason, or "err"
	}{
		{"completed, text", append(append([]Event{}, msg...), completed()), "end_turn"},
		{"completed, call", append(append([]Event{}, call...), completed()), "tool_use"},
		{"completed, call in response output only", append(append([]Event{}, msg...), completedWith("", `[{"type":"message"},{"type":"function_call"}]`)), "tool_use"},
		{"incomplete max_output_tokens", append(append([]Event{}, msg...), incomplete("max_output_tokens")), "max_tokens"},
		{"incomplete content_filter", append(append([]Event{}, msg...), incomplete("content_filter")), "refusal"},
		{"incomplete other", append(append([]Event{}, msg...), incomplete("something_else")), "err"},
		{"incomplete no reason", append(append([]Event{}, msg...), ev("response.incomplete", `{"type":"response.incomplete","response":{}}`)), "err"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, err := run(&fakeSource{evs: tc.evs}, Options{Model: model})
			if tc.want == "err" {
				if err == io.EOF || err == nil || !sameRow(typedErr(t, err), apierr.FromIncomplete()) {
					t.Fatalf("err = %v, want the incomplete row", err)
				}
				for _, e := range out {
					if e.Type == stream.EvStop {
						t.Fatal("a Stop was emitted for an unmapped incomplete reason")
					}
				}
				return
			}
			if err != io.EOF || out[len(out)-1].StopReason != tc.want {
				t.Fatalf("stop = %v, %v; want %s", out[len(out)-1], err, tc.want)
			}
		})
	}
}

func TestUsage(t *testing.T) {
	get := func(usage string) (stream.Usage, bool) {
		evs := runOK(t, []Event{completedWith(usage, "")}, Options{})
		for _, e := range evs {
			if e.Type == stream.EvUsage {
				if evs[len(evs)-1].Type != stream.EvStop {
					t.Fatal("Stop is not last")
				}
				return e.Usage, true
			}
		}
		return stream.Usage{}, false
	}
	u, ok := get(`{"input_tokens":100,"input_tokens_details":{"cached_tokens":40},"output_tokens":30,"output_tokens_details":{"reasoning_tokens":12}}`)
	want := stream.Usage{InputTokens: 60, CacheReadInputTokens: 40, OutputTokens: 30, ReasoningTokens: 12,
		InputReported: true, OutputReported: true, CacheReadInputReported: true, ReasoningTokensReported: true}
	if !ok || u != want {
		t.Fatalf("usage = %+v (%v), want %+v", u, ok, want)
	}
	u, _ = get(`{"input_tokens":5,"input_tokens_details":{"cached_tokens":9},"output_tokens":1}`)
	if u.InputTokens != 0 || !u.InputReported || u.CacheReadInputTokens != 9 || u.ReasoningTokensReported {
		t.Fatalf("cached above input: %+v", u)
	}
	u, _ = get(`{"input_tokens":7,"input_tokens_details":{"cached_tokens":0}}`)
	if u.InputTokens != 7 || !u.CacheReadInputReported || u.OutputReported {
		t.Fatalf("zero cached: %+v", u)
	}
	u, _ = get(`{"output_tokens":4}`)
	if u.InputReported || u.CacheReadInputReported || u.ReasoningTokensReported || !u.OutputReported || u.OutputTokens != 4 {
		t.Fatalf("missing counts: %+v", u)
	}
	if u.CacheCreationInputTokens != 0 {
		t.Fatal("cache creation must be 0")
	}
	for _, none := range []string{``, `null`, `{}`, `{"input_tokens":"many"}`, `{"output_tokens":-3}`} {
		if u, ok := get(none); ok {
			t.Fatalf("usage %q reported %+v", none, u)
		}
	}
}

const sentinel = "SENTINEL-MESSAGE-TEXT-7"

func TestFailureEvents(t *testing.T) {
	tests := []struct {
		name       string
		ev         Event
		code, typ  string // the words the error must be built from
		wantCode   string // the typed error's Code
		prefixText bool   // put a text delta before the failure
	}{
		{"error name and type, flat code", ev("error", `{"type":"error","code":"rate_limit_exceeded","message":"`+sentinel+`"}`), "rate_limit_exceeded", "", "rate_limit_exceeded", false},
		{"event name only", ev("error", `{"code":"slow_down","message":"`+sentinel+`"}`), "slow_down", "", "slow_down", false},
		{"data type only", ev("", `{"type":"error","error":{"code":"context_length_exceeded","type":"invalid_request_error","message":"`+sentinel+`"}}`), "context_length_exceeded", "invalid_request_error", "context_length_exceeded", false},
		{"nested code, flat type is not taken", ev("error", `{"type":"error","error":{"code":"server_is_overloaded","message":"`+sentinel+`"}}`), "server_is_overloaded", "", "server_is_overloaded", false},
		{"flat code with nested type", ev("error", `{"type":"error","code":"insufficient_quota","error":{"type":"x_type","message":"`+sentinel+`"}}`), "insufficient_quota", "x_type", "insufficient_quota", false},
		{"response.failed by name", ev("response.failed", `{"type":"response.failed","response":{"error":{"code":"server_is_overloaded","type":"server_error","message":"`+sentinel+`"}}}`), "server_is_overloaded", "server_error", "server_is_overloaded", false},
		{"response.failed by data type", ev("", `{"type":"response.failed","response":{"error":{"code":"invalid_prompt","message":"`+sentinel+`"}}}`), "invalid_prompt", "", "invalid_prompt", false},
		{"numeric flat code falls to nested", ev("error", `{"type":"error","code":429,"error":{"code":"rate_limit_exceeded"}}`), "rate_limit_exceeded", "", "rate_limit_exceeded", false},
		{"numeric nested code is dropped, type kept", ev("error", `{"type":"error","error":{"code":429,"type":"insufficient_quota"}}`), "", "insufficient_quota", "", false},
		{"bad charset code dropped, type kept", ev("error", `{"type":"error","error":{"code":"Rate Limit!","type":"invalid_request_error"}}`), "", "invalid_request_error", "", false},
		{"bad charset type dropped", ev("error", `{"type":"error","error":{"code":"model_not_found","type":"UPPER"}}`), "model_not_found", "", "model_not_found", false},
		{"overlong word dropped", ev("error", `{"type":"error","code":"`+strings.Repeat("a", 65)+`"}`), "", "", "", false},
		{"message only", ev("error", `{"type":"error","error":{"message":"`+sentinel+`"}}`), "", "", "", false},
		{"after output", ev("response.failed", `{"type":"response.failed","response":{"error":{"code":"server_is_overloaded","message":"`+sentinel+`"}}}`), "server_is_overloaded", "", "server_is_overloaded", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			evs := []Event{ev("response.created", `{"type":"response.created"}`)}
			if tc.prefixText {
				evs = append(evs, added(0, msgItem), text(0, "partial"))
			}
			evs = append(evs, tc.ev, ev("response.output_text.delta", `{"delta":"after"}`))
			src := &fakeSource{evs: evs}
			out, err := run(src, Options{Model: model})
			if err == nil || err == io.EOF {
				t.Fatalf("err = %v", err)
			}
			ue := typedErr(t, err)
			if !sameRow(ue, apierr.FromFailure(tc.code, tc.typ)) {
				t.Fatalf("row = %s / %q, want the row of (%q, %q)", ue.MessageID(), ue.Code, tc.code, tc.typ)
			}
			if ue.Code != tc.wantCode {
				t.Fatalf("Code = %q, want %q", ue.Code, tc.wantCode)
			}
			if strings.Contains(err.Error(), sentinel) || strings.Contains(ue.Msg, sentinel) || strings.Contains(ue.Code, sentinel) {
				t.Fatal("event message text reached the returned error")
			}
			for _, e := range out {
				if e.Type == stream.EvError || strings.Contains(e.Text, sentinel) {
					t.Fatalf("unexpected event %+v", e)
				}
			}
			if tc.prefixText && shape(out) != "start(1) text" {
				t.Fatalf("events before the failure: %s", shape(out))
			}
			// The failure ends the stream: sticky, and nothing is read after it.
			reads := src.readCount()
			dec := New(&fakeSource{evs: evs}, Options{Model: model})
			var first error
			for {
				if _, e := dec.Next(); e != nil {
					first = e
					break
				}
			}
			for i := 0; i < 3; i++ {
				if _, e := dec.Next(); e != first {
					t.Fatalf("later Next = %v, want the same error", e)
				}
			}
			if want := len(evs) - 1; reads != want {
				t.Fatalf("source read %d events, want %d (nothing after the failure)", reads, want)
			}
		})
	}
}

func TestFailureAsFirstEvent(t *testing.T) {
	out, err := run(&fakeSource{evs: []Event{ev("error", `{"type":"error","code":"usage_limit_reached"}`)}}, Options{Model: model})
	if len(out) != 0 || err == nil || err == io.EOF {
		t.Fatalf("%v, %v", out, err)
	}
	if ue := typedErr(t, err); ue.Code != "usage_limit_reached" || ue.Class != upstream.ClassUpstreamUsageLimit {
		t.Fatalf("%+v", ue)
	}
}

func TestTruncatedStreamIsTypedNeverEOF(t *testing.T) {
	src := &fakeSource{evs: []Event{added(0, msgItem), text(0, "partial")}}
	out, err := run(src, Options{Model: model})
	if shape(out) != "start(1) text" {
		t.Fatalf("events = %s", shape(out))
	}
	if err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("err = %v, want a truncation error", err)
	}
	if ue := typedErr(t, err); ue.Class != upstream.ClassUpstreamTruncated || !sameRow(ue, apierr.FromKind(apierr.Truncated)) {
		t.Fatalf("class = %s", ue.Class)
	}
	// An empty stream is truncated too.
	if _, err := run(&fakeSource{}, Options{Model: model}); err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("empty stream: %v", err)
	}
	// And the error is sticky.
	dec := New(&fakeSource{}, Options{Model: model})
	e1, e2 := func() error { _, e := dec.Next(); return e }(), func() error { _, e := dec.Next(); return e }()
	if e1 == nil || e1 != e2 {
		t.Fatalf("not sticky: %v / %v", e1, e2)
	}
}

func TestEOFRightAfterStopWithoutReadingFurther(t *testing.T) {
	src := &fakeSource{evs: []Event{
		added(0, msgItem), text(0, "x"), done(0, msgItem), completed(),
		text(0, "never read"), // beyond the terminal event
	}}
	dec := New(src, Options{Model: model})
	var got []stream.Event
	for {
		e, err := dec.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, e)
	}
	if shape(got) != "start(1) text stop STOP:end_turn" {
		t.Fatalf("events = %s", shape(got))
	}
	if src.readCount() != 4 {
		t.Fatalf("source read %d events, want 4", src.readCount())
	}
	if _, err := dec.Next(); err != io.EOF {
		t.Fatalf("second Next = %v", err)
	}
	if src.readCount() != 4 {
		t.Fatal("read after the terminal event")
	}
}

func TestSourceErrorPassesThroughUnchanged(t *testing.T) {
	boom := errors.New("synthetic transport failure")
	out, err := run(&fakeSource{evs: []Event{added(0, msgItem), text(0, "x")}, final: boom}, Options{Model: model})
	if err != boom {
		t.Fatalf("err = %v, want the source's own error", err)
	}
	if shape(out) != "start(1) text" {
		t.Fatalf("events = %s", shape(out))
	}
	typed := apierr.FromKind(apierr.Timeout)
	if _, err := run(&fakeSource{final: typed}, Options{Model: model}); err != typed {
		t.Fatalf("typed source error changed: %v", err)
	}
}

func TestBufferingCap(t *testing.T) {
	big := strings.Repeat("z", 600)
	src := &fakeSource{evs: []Event{
		added(0, msgItem), text(0, "open"),
		added(1, msgItem), text(1, big), text(1, big), // held behind item 0
		done(0, msgItem), done(1, msgItem), completed(),
	}}
	out, err := run(src, Options{Model: model, MaxBuffered: 1000})
	if err == nil || err == io.EOF || !sameRow(typedErr(t, err), apierr.FromKind(apierr.Cap)) {
		t.Fatalf("err = %v, want the stream-cap row", err)
	}
	if typedErr(t, err).Class != upstream.ClassCapExceeded {
		t.Fatal("wrong class")
	}
	if shape(out) != "start(1) text" {
		t.Fatalf("events = %s", shape(out))
	}
	// The same stream under the cap passes, and drains in item order.
	evs := runOK(t, []Event{
		added(0, msgItem), text(0, "open"),
		added(1, msgItem), text(1, big),
		done(0, msgItem), done(1, msgItem), completed(),
	}, Options{MaxBuffered: 1000})
	if got := shape(evs); got != "start(1) text stop start(1) text stop STOP:end_turn" {
		t.Fatalf("shape = %s", got)
	}
	// The default bound is far above a small stream.
	runOK(t, []Event{
		added(0, msgItem), text(0, "open"),
		added(1, msgItem), text(1, big),
		done(0, msgItem), done(1, msgItem), completed(),
	}, Options{MaxBuffered: 0})
}

func TestCloseTwiceAndAfter(t *testing.T) {
	src := &fakeSource{evs: []Event{added(0, msgItem), text(0, "x")}}
	dec := New(src, Options{Model: model})
	if _, err := dec.Next(); err != nil {
		t.Fatal(err)
	}
	if err := dec.Close(); err != nil {
		t.Fatal(err)
	}
	if err := dec.Close(); err != nil {
		t.Fatal(err)
	}
	if src.closeCount() != 1 {
		t.Fatalf("source closed %d times", src.closeCount())
	}
	if _, err := dec.Next(); err == nil || err == io.EOF {
		t.Fatalf("Next after Close = %v", err)
	}
}

func TestCloseWhileNextIsBlocked(t *testing.T) {
	src := &fakeSource{block: make(chan struct{})}
	dec := New(src, Options{Model: model})
	res := make(chan error, 1)
	go func() {
		_, err := dec.Next()
		res <- err
	}()
	time.Sleep(20 * time.Millisecond)
	if err := dec.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-res:
		if err == nil || err == io.EOF {
			t.Fatalf("blocked Next returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Next did not unblock on Close")
	}
	if err := dec.Close(); err != nil {
		t.Fatal(err)
	}
	if src.closeCount() != 1 {
		t.Fatalf("source closed %d times", src.closeCount())
	}
}

func TestReleaseAfterTerminalCloseIsSafe(t *testing.T) {
	src := &fakeSource{evs: []Event{completed()}}
	if _, err := run(src, Options{Model: model}); err != io.EOF {
		t.Fatal(err)
	}
	if src.closeCount() != 1 {
		t.Fatalf("source closed %d times", src.closeCount())
	}
}

func TestUnregisteredEventsAndObfuscationAreIgnored(t *testing.T) {
	evs := runOK(t, []Event{
		ev("response.created", `{"type":"response.created","response":{"id":"r"}}`),
		ev("response.in_progress", `{"type":"response.in_progress"}`),
		ev("response.metadata", `{"type":"response.metadata","metadata":{}}`),
		ev("response.metadata", `not json at all`),
		ev("response.some_new_thing", `[1,2,3]`),
		ev("", `{"type":"response.another_new_thing"}`),
		ev("", ``),
		added(0, msgItem),
		ev("response.content_part.added", `{"type":"response.content_part.added","output_index":0}`),
		ev("response.output_text.delta", `{"type":"response.output_text.delta","output_index":0,"delta":"hi","obfuscation":"zzzz","logprobs":[]}`),
		ev("response.output_text.done", `{"type":"response.output_text.done","output_index":0,"text":"hi"}`),
		ev("response.function_call_arguments.done", `{"type":"response.function_call_arguments.done","output_index":0,"arguments":"{}"}`),
		done(0, msgItem),
		completed(),
	}, Options{})
	if got := shape(evs); got != "start(1) text stop STOP:end_turn" {
		t.Fatalf("shape = %s", got)
	}
}

func TestEventNameFallsBackToDataType(t *testing.T) {
	evs := runOK(t, []Event{
		ev("", `{"type":"response.output_item.added","output_index":0,"item":`+msgItem+`}`),
		ev("", `{"type":"response.output_text.delta","output_index":0,"delta":"hi"}`),
		ev("", `{"type":"response.output_item.done","output_index":0,"item":`+msgItem+`}`),
		ev("", `{"type":"response.completed","response":{}}`),
	}, Options{})
	if got := shape(evs); got != "start(1) text stop STOP:end_turn" {
		t.Fatalf("shape = %s", got)
	}
}

func TestProtocolViolations(t *testing.T) {
	proto := apierr.FromKind(apierr.Protocol)
	tests := map[string][]Event{
		"unparsable text delta":      {ev("response.output_text.delta", `{not json`)},
		"array as terminal":          {ev("response.completed", `[]`)},
		"null as item event":         {ev("response.output_item.added", `null`)},
		"empty failure payload":      {ev("error", ``)},
		"terminal with a block open": {added(0, msgItem), text(0, "x"), completed()},
		"terminal with a held item":  {added(0, msgItem), text(0, "x"), added(1, msgItem), text(1, "y"), completed()},
	}
	for name, evs := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := run(&fakeSource{evs: evs}, Options{Model: model})
			if err == nil || err == io.EOF || !sameRow(typedErr(t, err), proto) {
				t.Fatalf("err = %v, want the protocol row", err)
			}
		})
	}
	// Reasoning events are not read when emission is off, so their garbage is ignored.
	runOK(t, []Event{ev("response.reasoning_summary_text.delta", `{not json`), completed()}, Options{EmitThinking: false})
	if _, err := run(&fakeSource{evs: []Event{ev("response.reasoning_summary_text.delta", `{not json`), completed()}}, Options{Model: model, EmitThinking: true}); err == nil || err == io.EOF {
		t.Fatalf("garbage reasoning event with emission on: %v", err)
	}
}

// The thinking blocks and seals come only from what the upstream sent: every
// thinking text occurs verbatim in a delta of the raw stream, and every seal
// decodes to bytes that occur verbatim in the raw stream.
func TestOracleHoldsOnReasoningStream(t *testing.T) {
	item := reasoningItem("rs_11", "synthetic-encrypted-11")
	raw := []Event{
		added(0, `{"type":"reasoning","id":"rs_11"}`),
		part(0, 0), think(0, "first \"part\""),
		part(0, 1), think(0, "second\npart"),
		done(0, item),
		added(1, `{"type":"reasoning","id":"rs_12"}`),
		done(1, reasoningItem("rs_12", "synthetic-encrypted-12")),
		completed(),
	}
	rawBytes := renderSSE(raw)
	evs := runOK(t, raw, Options{EmitThinking: true})
	thinking := 0
	for _, e := range evs {
		switch e.Type {
		case stream.EvThinkingDelta:
			thinking++
			if !strings.Contains(string(rawBytes), jstr(e.Text)[1:len(jstr(e.Text))-1]) {
				t.Fatalf("thinking text %q is not in the upstream bytes", e.Text)
			}
		case stream.EvReasoningMaterial, stream.EvBlockStart:
			if !e.Material.Present() {
				continue
			}
			got, err := seal.Decode(e.Material.Encoded(), model)
			if err != nil || !strings.Contains(string(rawBytes), string(got)) {
				t.Fatalf("seal does not decode to upstream bytes: %v", err)
			}
		}
	}
	if thinking != 2 {
		t.Fatalf("thinking deltas = %d", thinking)
	}
	// A seal never carries text: the encoded value holds the item, and nothing the
	// decoder added.
	for _, e := range evs {
		if e.Type == stream.EvReasoningMaterial && strings.Contains(e.Material.Encoded(), "first") {
			t.Fatal("seal looks like text")
		}
	}
}
