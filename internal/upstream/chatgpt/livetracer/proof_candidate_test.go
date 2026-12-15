//go:build live

package livetracer

import (
	"context"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/tracer"
)

// The proofs for the ping acceptance rule: in the ping phase a ping counts as
// accepted only if the stream opened AND at least one complete event was read;
// one that opened and yielded none is recorded not accepted with the closed class
// word of a truncated stream. An accepted stream cannot be built outside the
// transport package, so the two decision functions are proved on hand-built step
// results, and the composition (an accepted-but-empty ping chooses no model and
// sends no tracer case; a ping with an event does) through liveDeps.ping, the
// stand-in the other ping proofs use. An event counts only if its data is a JSON
// object, so the step results here carry ObjectEvents; the proofs of that rule
// are in proof_failure_event_test.go. The step shapes a real no-content-type
// reply produces (opened with no event, opened with an event, refused) are
// proved with the real transport in the tracer package (candidate_stream_test.go
// there).

func TestProofPingAcceptedNeedsAnEvent(t *testing.T) {
	ev := []string{"response.created"}
	for _, c := range []struct {
		name   string
		sr     tracer.StepResult
		accept bool
		class  string // the class given to livePingClass, and the one it must return
		inCls  string
		want   string
	}{
		{"opened, one event", tracer.StepResult{Accepted: true, Events: ev, ObjectEvents: 1}, true, "", "", ""},
		{"opened, no event, no class (a clean end after comment lines)", tracer.StepResult{Accepted: true}, false, "", "", "upstream_truncated"},
		{"opened, no event, empty capture word", tracer.StepResult{Accepted: true}, false, "", "capture_malformed", "upstream_truncated"},
		{"opened, no event, a transport class is kept", tracer.StepResult{Accepted: true}, false, "", "cap_exceeded", "cap_exceeded"},
		{"opened, one event, a class is kept", tracer.StepResult{Accepted: true, Events: ev, ObjectEvents: 1}, true, "", "upstream_truncated", "upstream_truncated"},
		{"not opened", tracer.StepResult{}, false, "", "", ""},
		{"not opened, an event list (cannot happen)", tracer.StepResult{Events: ev}, false, "", "", ""},
		{"not opened, protocol class kept", tracer.StepResult{Status: 200}, false, "", "upstream_protocol", "upstream_protocol"},
	} {
		t.Run(c.name, func(t *testing.T) {
			sr := c.sr
			if got := livePingAccepted(&sr); got != c.accept {
				t.Errorf("accepted=%v, want %v", got, c.accept)
			}
			if got := livePingClass(&sr, c.inCls); got != c.want {
				t.Errorf("class %q, want %q", got, c.want)
			}
		})
	}
	if liveClassTruncated != "upstream_truncated" {
		t.Errorf("the truncation word is %q", liveClassTruncated)
	}
}

// TestProofAcceptedButEmptyPingChoosesNoModel: through the whole composition, a
// ping that opened and yielded no event is recorded not accepted with the
// truncation word and chooses no model; the tracer is not run; with an event it
// is accepted and chosen. The ping step is the real decision code over a step
// result the stand-in builds, so a change of the decision in livePingCase makes
// this fail.
func TestProofAcceptedButEmptyPingChoosesNoModel(t *testing.T) {
	step := func(events []string) func(context.Context, *countingOpener, string) (pingRec, error) {
		return func(_ context.Context, _ *countingOpener, model string) (pingRec, error) {
			sr := &tracer.StepResult{Accepted: true, Events: events, ObjectEvents: len(events)}
			rec := pingRec{Model: model, Body: liveBodyA, Events: len(sr.Events)}
			rec.Accepted = livePingAccepted(sr)
			rec.Class = livePingClass(sr, "")
			return rec, nil
		}
	}
	r := runPings(t, "cand-empty", func(string, int) error { return modelNotFound() }, step(nil))
	if r.out.Chosen != "" || len(r.out.Results) != 0 {
		t.Fatalf("chosen %q, %d cases: an accepted-but-empty ping chose a model or sent the tracer", r.out.Chosen, len(r.out.Results))
	}
	for i, p := range r.out.Pings {
		if p.Accepted || p.Events != 0 || p.Class != "upstream_truncated" {
			t.Errorf("ping %d: accepted=%v events=%d class=%q", i, p.Accepted, p.Events, p.Class)
		}
	}
	if len(r.out.Pings) != 4 || r.opens != 0 {
		t.Errorf("%d pings, %d opens", len(r.out.Pings), r.opens)
	}
	r = runPings(t, "cand-event", func(model string, n int) error { return modelNotFound() }, step([]string{"response.created"}))
	if r.out.Chosen != liveModels[0] || !r.out.Pings[0].Accepted {
		t.Errorf("chosen %q, ping 1 accepted=%v", r.out.Chosen, r.out.Pings[0].Accepted)
	}
}
