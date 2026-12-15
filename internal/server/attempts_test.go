package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/observability/obstest"
	"github.com/prompted-labs/prompted-gateway/internal/stream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// Attempt accounting. An attempt is an inference request handed to the upstream's
// round trip. A refusal an adapter makes before that hand-off is marked not sent
// (upstream.MarkNotSent): upstream_attempts is 0, no upstream_call is written, and
// the three upstream timing values are not reported (-1). This file is the
// server half: the adapters' own marker tests are in the Ollama and ChatGPT
// packages.

func notSentOpen(id upstream.MessageID, args ...string) stubOpen {
	return func(context.Context, *upstream.Request) (stream.Source, error) {
		return nil, upstream.MarkNotSent(upstream.NewError(id, args...))
	}
}

// TestNotSentRefusalsRecordZeroAttempts covers every refusal the adapters
// mark, stream and non-stream, and checks that the count of inference upstream_call records
// equals upstream_attempts (0 and 0 here).
func TestNotSentRefusalsRecordZeroAttempts(t *testing.T) {
	rows := []struct {
		id   upstream.MessageID
		args []string
	}{
		{upstream.MsgMCPUnsupported, nil},
		{upstream.MsgPDFUnsupported, nil},
		{upstream.MsgURLImageUnsupported, nil},
		{upstream.MsgCitationsUnsupported, nil},
		{upstream.MsgSourceUnsupported, nil},
		{upstream.MsgImagesUnsupportedModel, []string{"stub-model"}},
		{upstream.MsgOllamaNotChat, []string{"stub-model"}},
		{upstream.MsgOllamaNoTools, []string{"stub-model"}},
		{upstream.MsgPromptTooLong, nil},
		{upstream.MsgChatGPTLoginExpired, nil},
		{upstream.MsgChatGPTLoginUnusable, nil},
	}
	for _, row := range rows {
		for _, body := range []string{lgBody, lgStreamBody} {
			t.Run(fmt.Sprintf("%s stream=%v", row.id, body == lgStreamBody), func(t *testing.T) {
				l := newLG(t, stubOf(notSentOpen(row.id, row.args...)))
				want := upstream.NewError(row.id, row.args...)
				rec := l.do("POST", "/v1/messages", body, nil)
				if rec.Code != want.Status {
					t.Errorf("status = %d, want %d", rec.Code, want.Status)
				}
				r := l.only(t, "request")
				if r.Val("upstream_attempts") != "0" || r.Val("upstream_status") != "-1" ||
					r.Val("upstream_ttfb_ms") != "-1" || r.Val("upstream_duration_ms") != "-1" ||
					r.Val("stream_outcome") != "refused" || r.Val("error_class") != string(want.Class) {
					t.Errorf("request record: %v", r.Pairs)
				}
				if r.Val("route_upstream") == "" || r.Val("route_model") == "" || r.Val("upstream_protocol") == "" {
					t.Errorf("route fields are not set on a refusal: %v", r.Pairs)
				}
				calls := obstest.Events(l.buf.String(), "upstream_call")
				if len(calls) != 0 {
					t.Errorf("%d upstream_call records for a request that was never sent", len(calls))
				}
				if got := countInference(calls); got != 0 {
					t.Errorf("inference upstream_call count %d != upstream_attempts 0", got)
				}
			})
		}
	}
}

func countInference(calls []obstest.Record) int {
	n := 0
	for _, c := range calls {
		if c.Val("call_kind") == "inference" {
			n++
		}
	}
	return n
}

// TestNotSentMarkerSurvivesWrapping: AsError and the server's own mapping see through
// the marker whether it wraps a typed error, a plain error, a context error, or is
// itself wrapped.
func TestNotSentMarkerSurvivesWrapping(t *testing.T) {
	typed := upstream.NewError(upstream.MsgPDFUnsupported)
	for name, err := range map[string]error{
		"a typed error":              upstream.MarkNotSent(typed),
		"a typed error, wrapped":     fmt.Errorf("outer: %w", upstream.MarkNotSent(typed)),
		"a plain error":              upstream.MarkNotSent(io.ErrUnexpectedEOF),
		"a plain error, wrapped":     fmt.Errorf("outer: %w", upstream.MarkNotSent(io.ErrUnexpectedEOF)),
		"a cancelled context":        upstream.MarkNotSent(context.Canceled),
		"marked twice":               upstream.MarkNotSent(upstream.MarkNotSent(io.ErrUnexpectedEOF)),
		"an untyped error in typed ": upstream.MarkNotSent(errors.Join(io.ErrUnexpectedEOF, typed)),
	} {
		if !upstream.IsNotSent(err) {
			t.Errorf("%s: not reported as not sent", name)
		}
	}
	if !errors.Is(upstream.MarkNotSent(context.Canceled), context.Canceled) {
		t.Error("errors.Is no longer sees the cancellation through the marker")
	}
	if ue, ok := upstream.AsError(fmt.Errorf("outer: %w", upstream.MarkNotSent(typed))); !ok || ue.MessageID() != upstream.MsgPDFUnsupported || !ue.NotSent {
		t.Errorf("AsError through the marker: %v %v", ue, ok)
	}
	// An untyped marked error is still the fixed internal answer, not sent.
	l := newLG(t, stubOf(func(context.Context, *upstream.Request) (stream.Source, error) {
		return nil, upstream.MarkNotSent(io.ErrUnexpectedEOF)
	}))
	rec := l.do("POST", "/v1/messages", lgBody, nil)
	r := l.only(t, "request")
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), io.ErrUnexpectedEOF.Error()) ||
		r.Val("error_class") != "internal" || r.Val("upstream_attempts") != "0" {
		t.Errorf("untyped marked error: %d %s %v", rec.Code, rec.Body, r.Pairs)
	}
	if n := len(obstest.Events(l.buf.String(), "upstream_call")); n != 0 {
		t.Errorf("%d upstream_call records", n)
	}
	// A cancelled context marked not sent is still the cancellation, not a typed refusal.
	l = newLG(t, stubOf(func(context.Context, *upstream.Request) (stream.Source, error) {
		return nil, upstream.MarkNotSent(context.Canceled)
	}))
	l.do("POST", "/v1/messages", lgBody, nil)
	if r := l.only(t, "request"); r.Val("upstream_attempts") != "0" {
		t.Errorf("cancelled before the hand-off: %v", r.Pairs)
	}
}

// TestSentThenFailedKeepsOneAttemptAndOneCall: the equality holds for the
// existing cases too (1 and 1), so no existing assertion flips.
func TestSentThenFailedKeepsOneAttemptAndOneCall(t *testing.T) {
	for _, body := range []string{lgBody, lgStreamBody} {
		l := newLG(t, stubOf(failOpen(upstream.MsgOllama5xx)))
		l.do("POST", "/v1/messages", body, nil)
		r := l.only(t, "request")
		calls := obstest.Events(l.buf.String(), "upstream_call")
		if r.Val("upstream_attempts") != "1" || countInference(calls) != 1 {
			t.Errorf("attempts=%s calls=%d", r.Val("upstream_attempts"), countInference(calls))
		}
	}
	l := newLG(t, okUpstream(t, "fine"))
	l.do("POST", "/v1/messages", lgBody, nil)
	if r := l.only(t, "request"); r.Val("upstream_attempts") != "1" || countInference(obstest.Events(l.buf.String(), "upstream_call")) != 1 {
		t.Errorf("a clean call: %v", r.Pairs)
	}
}

// TestAttemptSink_AdapterNotesOverrideTheDefault: an adapter that notes its own
// round trips (the ChatGPT store's 401 re-read makes two) is counted by its notes:
// n attempts are n-1 superseded records (status 401, store_expired, timing not
// reported) and one final record, all carrying their attempt number.
func TestAttemptSink_AdapterNotesOverrideTheDefault(t *testing.T) {
	l := newLG(t, stubOf(func(ctx context.Context, _ *upstream.Request) (stream.Source, error) {
		upstream.NoteAttempt(ctx)
		upstream.NoteAttempt(ctx)
		return &stream.SliceSource{Events: textEvents("fine")}, nil
	}))
	if rec := l.do("POST", "/v1/messages", lgBody, nil); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	r := l.only(t, "request")
	calls := obstest.Events(l.buf.String(), "upstream_call")
	if r.Val("upstream_attempts") != "2" || len(calls) != 2 {
		t.Fatalf("attempts=%s calls=%d", r.Val("upstream_attempts"), len(calls))
	}
	first, last := calls[0], calls[1]
	if first.Val("attempt") != "1" || first.Val("upstream_status") != "401" || first.Val("error_class") != "store_expired" ||
		first.Val("upstream_ttfb_ms") != "-1" || last.Val("attempt") != "2" || last.Val("upstream_status") == "401" {
		t.Errorf("superseded %v, final %v", first.Pairs, last.Pairs)
	}
}

// TestBatchItemRefusedBeforeSend: a batch item the adapter refuses before any
// hand-off records upstream_attempts=0 on its batch_item record and writes no
// upstream_call for its batch id and index; the item that is sent keeps one.
func TestBatchItemRefusedBeforeSend(t *testing.T) {
	l := newLG(t, stubOf(func(ctx context.Context, req *upstream.Request) (stream.Source, error) {
		if firstText(req) == "item-refused" {
			return nil, upstream.MarkNotSent(upstream.NewError(upstream.MsgChatGPTLoginExpired))
		}
		return &stream.SliceSource{Events: textEvents("fine")}, nil
	}))
	item := func(id, text string) string {
		return fmt.Sprintf(`{"custom_id":%q,"params":{"model":"claude-sonnet-4-5","max_tokens":16,"messages":[{"role":"user","content":%q}]}}`, id, text)
	}
	rec := l.do("POST", "/v1/messages/batches", `{"requests":[`+item("a", "item-refused")+`,`+item("b", "item-ok")+`]}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	var b struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil || b.ID == "" {
		t.Fatalf("batch create body: %s", rec.Body)
	}
	waitBatchTerminal(t, l.h, b.ID, 1, 1)
	items := obstest.Events(l.buf.String(), "batch_item")
	if len(items) != 2 {
		t.Fatalf("%d batch_item records", len(items))
	}
	refusedIdx := ""
	for _, it := range items {
		switch it.Val("result_type") {
		case "errored":
			refusedIdx = it.Val("batch_item_index")
			if it.Val("upstream_attempts") != "0" || it.Val("error_class") != "store_expired" {
				t.Errorf("refused item: %v", it.Pairs)
			}
		case "succeeded":
			if it.Val("upstream_attempts") != "1" {
				t.Errorf("sent item: %v", it.Pairs)
			}
		}
	}
	for _, c := range obstest.Events(l.buf.String(), "upstream_call") {
		if c.Val("batch_id") == b.ID && c.Val("batch_item_index") == refusedIdx {
			t.Errorf("an upstream_call was written for the refused item: %v", c.Pairs)
		}
	}
}
