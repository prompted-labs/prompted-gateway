//go:build live

package livetracer

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/tracer"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/transport"
)

// The proofs for a failure event in a ping stream: a ping whose stream carries a
// failure event is not accepted, never chooses a model, never sends the tracer
// and never sends body B; its two bounded words go through the same
// classification as an HTTP error. The tracer's own reading of the events (the
// paths, the bounds, the stops it raises) is proved over the real transport in
// the tracer package (failure_event_test.go); an accepted stream cannot be built
// here (the runner holds no HTTP code), so these proofs hand the real decision
// and accounting code the step results the tracer produces, through
// liveDeps.ping, the stand-in the other ping proofs use. The stand-in below
// follows livePingCase's own sequence: one real counted open, then the real
// acceptance, class and note functions.

// shapePing builds a ping stand-in: it makes one counted open that the scripted
// opener accepts, then fills the record from the step result sr(model) exactly
// as livePingCase does, and ends with stop(model) as the run error when that is
// not nil.
func shapePing(pinging *atomic.Bool, sr func(model string) tracer.StepResult, stop func(model string) error) func(context.Context, *countingOpener, string) (pingRec, error) {
	return func(ctx context.Context, op *countingOpener, model string) (pingRec, error) {
		pinging.Store(true)
		_, _ = op.Open(ctx, []byte(`{"model":"`+model+`"}`))
		pinging.Store(false)
		s := sr(model)
		rec := pingRec{Model: model, Body: liveBodyA, Events: len(s.Events)}
		rec.Accepted = livePingAccepted(&s)
		rec.Code, rec.Type = liveOptWord(s.Code), liveOptWord(s.Type)
		rec.Class = livePingClass(&s, liveOptWord(s.Class))
		var runErr error
		if stop != nil {
			runErr = stop(model)
		}
		if runErr == nil {
			livePingNote(op, &s)
		}
		return rec, runErr
	}
}

// failedStep is what the tracer gives for a stream that carried a failure event:
// the open was a 200, the events before it are kept, the class and the two words
// are set.
func failedStep(code, typ string, events int) tracer.StepResult {
	names := make([]string, events)
	for i := range names {
		names[i] = "response.created"
	}
	return tracer.StepResult{Accepted: true, Events: names, ObjectEvents: events, FailureEvent: true, Class: tracer.ClassFailureEvent, Code: code, Type: typ}
}

// goodStep is a normal completion: events with object data and no failure.
func goodStep() tracer.StepResult {
	return tracer.StepResult{Accepted: true, Events: []string{"response.created", "response.completed"}, ObjectEvents: 2}
}

// doneOnlyStep is a ping of [DONE] only: one framed event, no object data.
func doneOnlyStep() tracer.StepResult {
	return tracer.StepResult{Accepted: true, Events: []string{"<other>"}}
}

// failureRun runs the composition over the stand-in. The scripted opener accepts
// the ping opens and refuses anything else (the tracer phase), so a model that is
// chosen shows as tracer opens after the pings.
func failureRun(t *testing.T, tag string, sr func(model string) tracer.StepResult, stop func(model string) error) (pingRun, *int) {
	t.Helper()
	var pinging atomic.Bool
	liteCalls := new(int)
	op := &scriptOpener{reply: func(string, int) error {
		if pinging.Load() {
			return nil
		}
		return &transport.StatusError{Status: 500, Code: "upstream_error", Type: "server_error"}
	}}
	lite := func(context.Context, *countingOpener, string) (pingRec, error) {
		*liteCalls++
		return pingRec{}, nil
	}
	return runPingsWith(t, tag, op, 0, shapePing(&pinging, sr, stop), lite), liteCalls
}

// TestProofFailureEventPingIsNotAccepted: a ping with a failure event is
// recorded not accepted with the failure-event class word and its two bounded
// words, chooses no model, sends no tracer case and no body B.
func TestProofFailureEventPingIsNotAccepted(t *testing.T) {
	// model_not_found in-stream is recorded and neither counts nor resets, so all
	// four ids are pinged; the run ends as no_model.
	r, lite := failureRun(t, "fe-mnf", func(string) tracer.StepResult {
		return failedStep("model_not_found", "invalid_request_error", 1)
	}, nil)
	if r.out.Chosen != "" || len(r.out.Results) != 0 || r.out.Stop != stopNoModel {
		t.Fatalf("chosen %q, %d cases, stop %q: a failing stream chose a model or sent the tracer", r.out.Chosen, len(r.out.Results), r.out.Stop)
	}
	if len(r.out.Pings) != 4 || *lite != 0 {
		t.Fatalf("%d pings, %d body B pings: every id is pinged once and a failure event sends no body B", len(r.out.Pings), *lite)
	}
	for i, p := range r.out.Pings {
		if p.Accepted || p.Class != tracer.ClassFailureEvent || p.Code != "model_not_found" || p.Type != "invalid_request_error" || p.Body != liveBodyA || p.protocol {
			t.Errorf("ping %d: %+v", i, p)
		}
	}
	for _, want := range []string{
		"live: ping gpt-6-luna accepted=false status=0 class=stream_error_event events=1 body=a",
		"live: failure ping code=model_not_found type=invalid_request_error body=a",
		"live: stopped no_model",
	} {
		if !r.has(want) {
			t.Errorf("a required terminal line is missing: %q", want)
		}
	}
	// the archive carries the same words and nothing else of the event
	rec := readLiveRecord(t, r)
	if len(rec.Pings) != 4 || rec.Pings[0].Class != tracer.ClassFailureEvent || rec.Pings[0].Code != "model_not_found" || rec.Version != 3 {
		t.Errorf("the archived ping record: version %d, %+v", rec.Version, rec.Pings)
	}
}

// TestProofFailureEventCounting: the two-in-a-row rule on a failure event in the
// ping phase, and the model refusal that neither counts nor resets.
func TestProofFailureEventCounting(t *testing.T) {
	seq := func(steps ...tracer.StepResult) func(string) tracer.StepResult {
		i := -1
		return func(string) tracer.StepResult { i++; return steps[i] }
	}
	t.Run("two ordinary failure events in a row stop the run and choose nothing", func(t *testing.T) {
		r, lite := failureRun(t, "fe-two", seq(failedStep("server_is_overloaded", "", 1), failedStep("server_is_overloaded", "", 1)), nil)
		if r.out.Stop != stopConsecutive || r.out.Chosen != "" || len(r.out.Pings) != 2 || len(r.out.Results) != 0 || *lite != 0 {
			t.Errorf("stop %q chosen %q pings %d cases %d lite %d", r.out.Stop, r.out.Chosen, len(r.out.Pings), len(r.out.Results), *lite)
		}
		if !r.has("live: stopped consecutive_failures") || !r.has("live: failure ping code=server_is_overloaded type=none body=a") {
			t.Errorf("terminal lines: %v", r.lines)
		}
	})
	t.Run("a model refusal between two failures neither counts nor resets", func(t *testing.T) {
		r, _ := failureRun(t, "fe-mid", seq(failedStep("server_is_overloaded", "", 1), failedStep("model_not_found", "", 1), failedStep("unknown_word", "", 1)), nil)
		if r.out.Stop != stopConsecutive || len(r.out.Pings) != 3 {
			t.Errorf("stop %q after %d pings: the refusal must not reset the count", r.out.Stop, len(r.out.Pings))
		}
	})
	t.Run("a model refusal does not count", func(t *testing.T) {
		r, _ := failureRun(t, "fe-nocount", seq(failedStep("model_not_found", "", 1), failedStep("model_not_found", "", 1), failedStep("model_not_found", "", 1), failedStep("server_is_overloaded", "", 1)), nil)
		if r.out.Stop != stopNoModel && r.out.Stop != "" || len(r.out.Pings) != 4 {
			t.Errorf("stop %q after %d pings: three refusals must not stop the run", r.out.Stop, len(r.out.Pings))
		}
	})
	t.Run("an accepted ping between two failures resets the count and is chosen", func(t *testing.T) {
		r, _ := failureRun(t, "fe-reset", seq(failedStep("server_is_overloaded", "", 1), goodStep(), failedStep("server_is_overloaded", "", 1), failedStep("server_is_overloaded", "", 1)), nil)
		if r.out.Chosen != liveModels[1] || !r.out.Pings[1].Accepted || r.out.Pings[0].Accepted {
			t.Errorf("chosen %q, pings %+v", r.out.Chosen, r.out.Pings)
		}
	})
}

// TestProofFailureEventStops: an identity word, a rate or quota word and an
// auth-denial word stop the run at once in the ping phase, as the tracer's stop
// errors; the stop words are the same ones the opener uses elsewhere, nothing
// further is pinged, no tracer case runs.
func TestProofFailureEventStops(t *testing.T) {
	for _, c := range []struct {
		code, reason, stop string
	}{
		{"invalid_client", tracer.StopIdentity, stopIdentity},
		{"runtime_instance_revoked", tracer.StopIdentity, stopIdentity},
		{"insufficient_quota", tracer.StopRateLimited, stopRateLimited},
		{"slow_down", tracer.StopRateLimited, stopRateLimited},
	} {
		t.Run(c.code, func(t *testing.T) {
			r, lite := failureRun(t, "fe-stop-"+c.code, func(string) tracer.StepResult { return failedStep(c.code, "", 1) },
				func(string) error { return &tracer.StopError{Case: tracer.T1, Step: "x", Reason: c.reason} })
			if r.out.Stop != c.stop || r.out.Chosen != "" || len(r.out.Pings) != 1 || len(r.out.Results) != 0 || *lite != 0 {
				t.Fatalf("stop %q chosen %q pings %d cases %d: want %q at once after one ping", r.out.Stop, r.out.Chosen, len(r.out.Pings), len(r.out.Results), c.stop)
			}
			for _, want := range []string{"live: stopped " + c.stop, "live: failure ping code=" + c.code + " type=none body=a"} {
				if !r.has(want) {
					t.Errorf("a required terminal line is missing: %q", want)
				}
			}
			if len(r.seen) != 1 {
				t.Errorf("%d opens, want 1", len(r.seen))
			}
		})
	}
}

// TestProofFinalStopWords: the stop word a tracer stop error ends the run as, in
// the tracer phase too: the rate reason is rate_limited, anything else is
// identity.
func TestProofFinalStopWords(t *testing.T) {
	var ctr atomic.Int64
	op := newCountingOpener(&stubOpener{}, liveMaxOpens, &ctr, nil)
	for _, c := range []struct{ reason, want string }{
		{tracer.StopRateLimited, "rate_limited"}, {tracer.StopIdentity, "identity"}, {"", "identity"},
	} {
		err := &tracer.StopError{Case: tracer.T1, Step: "s", Reason: c.reason}
		if got := finalStop(op, err, context.Background()); got != c.want {
			t.Errorf("reason %q ends as %q, want %q", c.reason, got, c.want)
		}
		if strings.Contains(err.Error(), "SENTINEL") {
			t.Error("a stop text carries a marker")
		}
	}
	if stopRateLimited != "rate_limited" || stopIdentity != "identity" {
		t.Error("a stop word changed")
	}
}

// TestProofObjectlessPing: a ping of [DONE] only (or any non-object data only)
// is not accepted, carries the protocol class word as text, is one counted
// failure, is not a typed refusal (no body B) and chooses no model; a ping of
// only a normal completion is still chosen.
func TestProofObjectlessPing(t *testing.T) {
	r, lite := failureRun(t, "fe-done", func(string) tracer.StepResult { return doneOnlyStep() }, nil)
	if r.out.Chosen != "" || r.out.Stop != stopConsecutive || len(r.out.Pings) != 2 || *lite != 0 || len(r.out.Results) != 0 {
		t.Fatalf("chosen %q stop %q pings %d lite %d cases %d", r.out.Chosen, r.out.Stop, len(r.out.Pings), *lite, len(r.out.Results))
	}
	for i, p := range r.out.Pings {
		if p.Accepted || p.Class != tracer.ClassNoObject || p.protocol || p.Code != "" {
			t.Errorf("ping %d: %+v", i, p)
		}
	}
	if !r.has("live: ping gpt-6-luna accepted=false status=0 class=upstream_protocol events=1 body=a") {
		t.Errorf("terminal lines: %v", r.lines)
	}
	if tracer.ClassNoObject != "upstream_protocol" || tracer.ClassFailureEvent != "stream_error_event" {
		t.Error("a class word changed")
	}
	// a ping with only a normal completion is still chosen
	r, _ = failureRun(t, "fe-good", func(string) tracer.StepResult { return goodStep() }, nil)
	if r.out.Chosen != liveModels[0] || !r.out.Pings[0].Accepted || r.out.Pings[0].Class != "" {
		t.Errorf("chosen %q ping %+v", r.out.Chosen, r.out.Pings[0])
	}
}

// TestProofFailureEventAcceptanceFunctions: the acceptance and class functions
// over every shape of step result, and the note's accounting on the opener.
func TestProofFailureEventAcceptanceFunctions(t *testing.T) {
	for _, c := range []struct {
		name   string
		sr     tracer.StepResult
		accept bool
		class  string
	}{
		{"a normal completion", goodStep(), true, ""},
		{"one object event", tracer.StepResult{Accepted: true, Events: []string{"x"}, ObjectEvents: 1}, true, ""},
		{"a failure event after a content event", failedStep("x", "", 2), false, tracer.ClassFailureEvent},
		{"a failure event first and only", func() tracer.StepResult { s := failedStep("x", "", 0); return s }(), false, tracer.ClassFailureEvent},
		{"a failure event whose step also has object events and no class", tracer.StepResult{Accepted: true, Events: []string{"x"}, ObjectEvents: 1, FailureEvent: true}, false, ""},
		{"events without object data", doneOnlyStep(), false, "upstream_protocol"},
		{"events without object data, empty capture word", tracer.StepResult{Accepted: true, Events: []string{"<other>"}, Class: "capture_malformed"}, false, "upstream_protocol"},
		{"events without object data, a transport class is kept", tracer.StepResult{Accepted: true, Events: []string{"<other>"}, Class: "cap_exceeded"}, false, "cap_exceeded"},
		{"no event at all", tracer.StepResult{Accepted: true}, false, "upstream_truncated"},
		{"not opened", tracer.StepResult{}, false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			sr := c.sr
			if got := livePingAccepted(&sr); got != c.accept {
				t.Errorf("accepted=%v, want %v", got, c.accept)
			}
			if got := livePingClass(&sr, sr.Class); got != c.class {
				t.Errorf("class %q, want %q", got, c.class)
			}
		})
	}
	// the opener's accounting
	var ctr atomic.Int64
	op := newCountingOpener(&scriptOpener{reply: func(string, int) error { return nil }}, liveMaxOpens, &ctr, nil)
	op.setPinging(true)
	open := func() { _, _ = op.Open(context.Background(), []byte(`{"model":"m"}`)) }
	fail := failedStep("unknown_word", "", 1)
	refused := failedStep("model_not_found", "", 1)
	open()
	livePingNote(op, &fail)
	if op.failures != 1 || op.stopped() != "" {
		t.Fatalf("after one counted failure: %d, stop %q", op.failures, op.stopped())
	}
	open()
	livePingNote(op, &refused)
	if op.failures != 1 || op.stopped() != "" {
		t.Fatalf("a model refusal changed the count to %d", op.failures)
	}
	open()
	good := goodStep()
	livePingNote(op, &good)
	if op.failures != 0 {
		t.Fatalf("an accepted ping left the count at %d", op.failures)
	}
	open()
	livePingNote(op, &fail)
	open()
	livePingNote(op, &fail)
	if op.stopped() != stopConsecutive {
		t.Fatalf("two counted failures in a row: stop %q", op.stopped())
	}
	// an HTTP failure and a stream failure add up under the one rule
	op2 := newCountingOpener(&scriptOpener{reply: func(string, int) error { return &transport.StatusError{Status: 500, Code: "upstream_error"} }}, liveMaxOpens, &ctr, nil)
	op2.setPinging(true)
	_, _ = op2.Open(context.Background(), nil)
	if op2.failures != 1 {
		t.Fatalf("an HTTP failure counts %d", op2.failures)
	}
}

// TestProofFailureLinesAreBounded: hostile words in a step result never reach a
// line or the archive; the failure line prints "none" for an empty word.
func TestProofFailureLinesAreBounded(t *testing.T) {
	hostile := "<SENTINEL-CODE> " + strings.Repeat("x", 80)
	r, _ := failureRun(t, "fe-hostile", func(string) tracer.StepResult {
		s := failedStep(hostile, hostile, 1)
		return s
	}, nil)
	for _, l := range r.lines {
		if strings.Contains(l, "SENTINEL") {
			t.Errorf("a marker reached a terminal line: %q", l)
		}
	}
	if !r.has("live: failure ping code=other type=other body=a") {
		t.Errorf("terminal lines: %v", r.lines)
	}
	raw, err := os.ReadFile(filepath.Join(r.root, r.out.Archived[0]))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "SENTINEL") {
		t.Error("a marker reached the archive")
	}
	r, _ = failureRun(t, "fe-empty", func(string) tracer.StepResult { return failedStep("", "", 1) }, nil)
	if !r.has("live: failure ping code=none type=none body=a") {
		t.Errorf("terminal lines: %v", r.lines)
	}
}

// readLiveRecord reads the archived live record of a run.
func readLiveRecord(t *testing.T, r pingRun) liveRecord {
	t.Helper()
	for _, rel := range r.out.Archived {
		if !strings.Contains(rel, "tracer_record") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(r.root, rel))
		if err != nil {
			t.Fatal(err)
		}
		var rec liveRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			t.Fatal(err)
		}
		return rec
	}
	t.Fatal(errors.New("no tracer record archived"))
	return liveRecord{}
}
