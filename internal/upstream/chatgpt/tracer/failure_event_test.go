package tracer_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/tracer"
)

// The runner over streams that carry a failure event. The real transport,
// authorizer and store run behind the recording seam; the seam answers 200 with a
// scripted stream. Every marker below is a synthetic sentinel: none of it may
// appear in a record, a string or an error.

const (
	markMsg   = "SENTINEL-MESSAGE-TEXT"
	markParam = "SENTINEL-PARAM-TEXT"
	markOut   = "SENTINEL-OUTPUT-TEXT"
	markRetry = "SENTINEL-RETRY-IN-5-S"
)

// created is an ordinary first event.
var created = ev("response.created", `{"type":"response.created","response":{"id":"resp_0123456789abcdef","status":"in_progress"}}`)

// runPing sends the T-1 ping over a stream script and returns the step and the run's
// error.
func runPing(t *testing.T, body string) (*tracer.StepResult, error) {
	t.Helper()
	r := newRig(t, true, func(int, seen) reply { return reply{status: 200, body: body} })
	res, err := r.runner.Run(context.Background(), tracer.T1)
	if res == nil || len(res.Steps) != 1 {
		t.Fatalf("run: %v", err)
	}
	return res.Steps[0], err
}

func TestFailureEventShapes(t *testing.T) {
	big := strings.Repeat("A", 100<<10)
	cases := []struct {
		name         string
		body         string
		failure      bool
		code, typ    string
		events       int // event names kept (everything before the failure event)
		objectEvents int
	}{
		{"response.failed first and only", ev("response.failed", `{"type":"response.failed","response":{"error":{"code":"server_is_overloaded","message":"`+markMsg+`"}}}`), true, "server_is_overloaded", "", 0, 0},
		{"response.created then response.failed", created + ev("response.failed", `{"type":"response.failed","response":{"error":{"code":"context_length_exceeded","type":"invalid_request_error"}}}`), true, "context_length_exceeded", "invalid_request_error", 1, 1},
		{"error after a content event", created + ev("response.output_text.delta", `{"type":"response.output_text.delta","delta":"`+markOut+`"}`) + ev("error", `{"type":"error","code":"flat_code","message":"`+markMsg+`"}`), true, "flat_code", "", 2, 2},
		{"error nested under error", ev("error", `{"type":"error","error":{"type":"invalid_request_error","code":"nested_code","message":"`+markMsg+`"}}`), true, "nested_code", "invalid_request_error", 0, 0},
		{"event-line error, data type response.created", ev("error", `{"type":"response.created","code":"line_code"}`), true, "line_code", "", 0, 0},
		{"event-line response.created, data type error (either name is enough)", ev("response.created", `{"type":"error","code":"mismatch_code"}`), true, "mismatch_code", "", 0, 0},
		{"data type error, no event line", "data: {\"type\":\"error\",\"code\":\"data_code\"}\n\n", true, "data_code", "", 0, 0},
		{"data type response.failed, no event line", "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"data_failed\"}}}\n\n", true, "data_failed", "", 0, 0},
		{"top-level code failing the charset does not fall through", ev("error", `{"type":"error","code":"BAD CODE","error":{"code":"fell_through"}}`), true, "", "", 0, 0},
		{"top-level code that is not a string falls to error.code", ev("error", `{"type":"error","code":42,"error":{"code":"nested_ok"}}`), true, "nested_ok", "", 0, 0},
		{"numeric code is dropped", ev("response.failed", `{"type":"response.failed","response":{"error":{"code":42,"type":7}}}`), true, "", "", 0, 0},
		{"null and object values are dropped", ev("error", `{"type":"error","code":null,"error":{"code":{"a":1},"type":["x"]}}`), true, "", "", 0, 0},
		{"the top-level type is never the error type", ev("error", `{"type":"error","code":"c1"}`), true, "c1", "", 0, 0},
		{"an error field that is not an object", ev("error", `{"type":"error","error":"`+markMsg+`"}`), true, "", "", 0, 0},
		{"non-JSON data in an error-named event", ev("error", "not json "+markMsg), true, "", "", 0, 0},
		{"a hostile code and type", ev("error", `{"type":"error","code":"<script>`+markMsg+`","error":{"type":"`+strings.Repeat("a", 65)+`"}}`), true, "", "", 0, 0},
		{"data above 64 KiB is not parsed (the event line decides)", ev("error", `{"type":"error","code":"big_code","pad":"`+big+`"}`), true, "", "", 0, 0},
		// The transport itself names an event that has no event line from its data type,
		// so a large failure event with no event line (which would escape the name check)
		// does not arise over the production path: the name decides, the fields stay empty.
		{"data above 64 KiB with no event line (the transport names it)", "data: {\"type\":\"error\",\"code\":\"big_code\",\"pad\":\"" + big + "\"}\n\n", true, "", "", 0, 0},
		{"only the first failure event counts", created + ev("error", `{"type":"error","code":"first_code"}`) + ev("error", `{"type":"error","code":"second_code"}`) + ev("response.completed", `{"type":"response.completed","response":{"output":[]}}`), true, "first_code", "", 1, 1},
		{"a normal completion only", streamOf([]string{messageItemJSON("hello")}, 100), false, "", "", 5, 5},
		{"a response.incomplete with content_filter is not a failure", created + ev("response.incomplete", `{"type":"response.incomplete","response":{"incomplete_details":{"reason":"content_filter"}}}`), false, "", "", 2, 2},
		{"a ping of [DONE] only", "data: [DONE]\n\n", false, "", "", 1, 0},
		{"a ping of an array and a string only", "data: [1,2]\n\ndata: \"x\"\n\n", false, "", "", 2, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sr, err := runPing(t, c.body)
			var stop *tracer.StopError
			if errors.As(err, &stop) {
				t.Fatalf("unexpected stop %q for code %q", stop.Reason, c.code)
			}
			if err != nil {
				t.Fatalf("err: %v", err)
			}
			if sr.FailureEvent != c.failure {
				t.Errorf("failure=%v, want %v", sr.FailureEvent, c.failure)
			}
			if sr.Code != c.code || sr.Type != c.typ {
				t.Errorf("code %q type %q, want %q %q", sr.Code, sr.Type, c.code, c.typ)
			}
			wantClass := ""
			if c.failure {
				wantClass = tracer.ClassFailureEvent
			}
			if sr.Class != wantClass {
				t.Errorf("class %q, want %q", sr.Class, wantClass)
			}
			if len(sr.Events) != c.events {
				t.Errorf("%d event names kept (%v), want %d", len(sr.Events), sr.Events, c.events)
			}
			if sr.ObjectEvents != c.objectEvents {
				t.Errorf("%d object events, want %d", sr.ObjectEvents, c.objectEvents)
			}
			if !sr.Accepted {
				t.Error("the open was a 200: the step stays opened; the live runner decides acceptance")
			}
			if strings.Contains(string(sr.Raw()), markMsg) || strings.Contains(sr.Code+sr.Type, "SENTINEL") {
				t.Error("a marker reached the capture, the code or the type")
			}
			if c.failure && strings.Contains(string(sr.Raw()), "first_code") {
				t.Error("a failure event reached the capture")
			}
		})
	}
}

// TestFailureEventStopsAndKinds: the classification of the two words, in a fixed
// order, and the stop each kind raises in the tracer (identity and rate only).
func TestFailureEventStopsAndKinds(t *testing.T) {
	rate := []string{"rate_limit_exceeded", "slow_down", "insufficient_quota", "credit_balance_exhausted", "usage_not_included", "budget_reached", "api_key_spend_limit_exceeded", "project_spend_limit_exceeded", "organization_spend_limit_exceeded"}
	either := []string{"usage_limit_reached", "route_rate_limit_exceeded"}
	auth := []string{"runtime_assertion_invalid", "runtime_instance_paused", "runtime_instance_revoked", "invalid_agent_instance_assertion"}
	ident := []string{"invalid_client", "client_not_supported", "bad_identity", "user_agent_rejected", "bad_user-agent"}
	other := []string{"server_is_overloaded", "policy_capacity_unavailable", "flex_unavailable", "context_length_exceeded", "invalid_prompt", "server_error", "unknown_word", ""}
	kind := func(code, typ string) tracer.FailureKind { return tracer.ClassifyFailure(code, typ) }
	for _, w := range rate {
		if k := kind(w, ""); k != tracer.FailureRate {
			t.Errorf("rate/quota code %q: kind %v", w, k)
		}
		if k := kind("", w); k == tracer.FailureRate {
			t.Errorf("rate/quota word %q as a type must not match (code only)", w)
		}
	}
	for _, w := range either {
		if kind(w, "") != tracer.FailureRate || kind("", w) != tracer.FailureRate {
			t.Errorf("defensive word %q must match on code and on type", w)
		}
	}
	for _, w := range auth {
		if k := kind(w, ""); k != tracer.FailureIdentity {
			t.Errorf("auth-denial code %q: kind %v", w, k)
		}
		if k := kind("", w); k == tracer.FailureIdentity {
			t.Errorf("auth-denial word %q as a type must not match (code only)", w)
		}
	}
	for _, w := range ident {
		if k := kind(w, ""); k != tracer.FailureIdentity {
			t.Errorf("identity-class code %q: kind %v", w, k)
		}
		if k := kind("x", w); k != tracer.FailureIdentity {
			t.Errorf("identity-class type %q: kind %v", w, k)
		}
	}
	for _, w := range other {
		if k := kind(w, "invalid_request_error"); k != tracer.FailureOther {
			t.Errorf("ordinary code %q: kind %v", w, k)
		}
	}
	if kind("model_not_found", "") != tracer.FailureModelRefused {
		t.Error("model_not_found is the model refusal")
	}
	if kind("model_not_found_x", "") == tracer.FailureModelRefused || kind("Model_Not_Found", "") == tracer.FailureModelRefused {
		t.Error("the model refusal is the exact literal only")
	}
	// precedence: identity, then rate and quota, then model_not_found, then other
	if kind("invalid_client", "usage_limit_reached") != tracer.FailureIdentity {
		t.Error("identity must win over a rate word")
	}
	if kind("runtime_assertion_invalid", "route_rate_limit_exceeded") != tracer.FailureIdentity {
		t.Error("an auth-denial word must win over a rate word")
	}
	if kind("insufficient_quota", "invalid_request_error") != tracer.FailureRate {
		t.Error("a quota word is the rate kind")
	}
	if kind("model_not_found", "usage_limit_reached") != tracer.FailureRate {
		t.Error("a rate word must win over model_not_found")
	}

	// the stops, through the whole run path
	stopFor := func(code, typ string) (*tracer.StepResult, error) {
		body := ev("error", `{"type":"error","code":`+jstr(code)+`,"error":{"type":`+jstr(typ)+`}}`)
		return runPing(t, body)
	}
	for _, w := range append(append([]string{}, rate...), either...) {
		sr, err := stopFor(w, "")
		var stop *tracer.StopError
		if !errors.As(err, &stop) || stop.Reason != tracer.StopRateLimited {
			t.Errorf("code %q: err %v, want a rate stop", w, err)
		}
		if sr.Code != w || sr.Class != tracer.ClassFailureEvent {
			t.Errorf("code %q: record code %q class %q", w, sr.Code, sr.Class)
		}
		if strings.Contains(fmt.Sprint(err), w) {
			t.Errorf("the stop text names the word %q", w)
		}
	}
	for _, w := range append(append([]string{}, auth...), "invalid_client") {
		_, err := stopFor(w, "")
		var stop *tracer.StopError
		if !errors.As(err, &stop) || stop.Reason != tracer.StopIdentity {
			t.Errorf("code %q: err %v, want an identity stop", w, err)
		}
	}
	for _, w := range append([]string{"model_not_found"}, other[:len(other)-1]...) {
		if _, err := stopFor(w, ""); err != nil {
			t.Errorf("code %q must raise no stop in the tracer, got %v", w, err)
		}
	}
	// a rate word as the type only (not in the either list) is not a stop
	if _, err := stopFor("x_code", "insufficient_quota"); err != nil {
		t.Errorf("a quota word as the type must not stop: %v", err)
	}
	if _, err := stopFor("x_code", "usage_limit_reached"); err == nil {
		t.Error("usage_limit_reached as the type must stop")
	}
}

// TestFailureEventInAStep: a failure event in a tracer step. A quota word in
// step 3 stops the run and the later steps are not opened; an identity word stops it
// too; the model refusal and any other word are recorded and the run goes on.
func TestFailureEventInAStep(t *testing.T) {
	failing := func(code string) func(n int, s seen) reply {
		return func(n int, s seen) reply {
			if n == 3 {
				return reply{status: 200, body: ev("error", `{"type":"error","code":`+jstr(code)+`}`)}
			}
			return scripted(n, s)
		}
	}
	for _, tc := range []struct {
		code   string
		reason string
	}{{"insufficient_quota", tracer.StopRateLimited}, {"slow_down", tracer.StopRateLimited}, {"runtime_instance_paused", tracer.StopIdentity}, {"invalid_client", tracer.StopIdentity}} {
		r := newRig(t, true, failing(tc.code))
		res, err := r.runner.RunAll(context.Background())
		var stop *tracer.StopError
		if !errors.As(err, &stop) || stop.Reason != tc.reason {
			t.Errorf("%s: err %v, want a %s stop", tc.code, err, tc.reason)
		}
		if n := len(r.rec.requests()); n != 3 {
			t.Errorf("%s: %d requests, want 3 (the later steps are not opened)", tc.code, n)
		}
		last := res[len(res)-1]
		sr := last.Steps[len(last.Steps)-1]
		if sr.Class != tracer.ClassFailureEvent || sr.Code != tc.code {
			t.Errorf("%s: the stopped step records class %q code %q", tc.code, sr.Class, sr.Code)
		}
		if _, err := r.runner.Run(context.Background(), tracer.T1); !errors.Is(err, tracer.ErrStopped) {
			t.Errorf("%s: a stopped runner must not resume: %v", tc.code, err)
		}
	}
	for _, code := range []string{"model_not_found", "server_is_overloaded"} {
		r := newRig(t, true, failing(code))
		res, err := r.runner.RunAll(context.Background())
		if err != nil {
			t.Errorf("%s: err %v: a non-stop word must not end the run", code, err)
		}
		if n := len(r.rec.requests()); n != 14 {
			t.Errorf("%s: %d requests, want all 14", code, n)
		}
		found := 0
		for _, rr := range res {
			for _, sr := range rr.Steps {
				if sr.Class == tracer.ClassFailureEvent && sr.Code == code {
					found++
				}
			}
		}
		if found != 1 {
			t.Errorf("%s: %d steps recorded the failure, want 1", code, found)
		}
	}
}

// TestFailureEventSentinel: markers in the message, the param, the output text and the
// retry-in text, over every path, never reach a record, a rendered string or an error.
func TestFailureEventSentinel(t *testing.T) {
	msg := markMsg + " please " + markRetry
	bodies := []string{
		created + ev("error", `{"type":"error","code":"flat_code","message":"`+msg+`","param":"`+markParam+`","error":{"type":"nested_type","code":"nested_code","message":"`+msg+`","param":"`+markParam+`"}}`) +
			ev("response.output_text.delta", `{"type":"response.output_text.delta","delta":"`+markOut+`"}`),
		created + ev("response.failed", `{"type":"response.failed","response":{"error":{"code":"fail_code","type":"fail_type","message":"`+msg+`","param":"`+markParam+`"},"output":[{"type":"message","content":[{"type":"output_text","text":"`+markOut+`"}]}]}}`) +
			ev("response.output_text.delta", `{"type":"response.output_text.delta","delta":"`+markOut+`"}`),
		ev("error", `{"type":"error","code":"insufficient_quota","message":"`+msg+`","param":"`+markParam+`"}`),
		ev("error", `{"type":"error","code":"runtime_instance_revoked","message":"`+msg+`","param":"`+markParam+`"}`),
		"data: {\"type\":\"error\",\"message\":\"" + msg + "\",\"param\":\"" + markParam + "\"}\n\n",
		ev("error", "not json "+msg+markParam+markOut),
	}
	for i, body := range bodies {
		sr, err := runPing(t, body)
		res := &tracer.Result{ID: tracer.T1, Title: "t", Steps: []*tracer.StepResult{sr}}
		rec, rerr := tracer.Record([]*tracer.Result{res})
		if rerr != nil {
			t.Fatal(rerr)
		}
		all := string(rec) + sr.String() + fmt.Sprintf("%v %+v %#v %s", sr, sr, sr, sr.Code+sr.Type+sr.Class) + fmt.Sprint(err) + string(sr.Raw())
		for _, m := range []string{markMsg, markParam, markOut, markRetry, "SENTINEL"} {
			if strings.Contains(all, m) {
				t.Errorf("body %d: the marker %q reached a record, a string, an error or the capture", i, m)
			}
		}
	}
}
