package ollama

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/observability"
	"github.com/prompted-labs/prompted-gateway/internal/observability/obstest"
	"github.com/prompted-labs/prompted-gateway/internal/stream"
)

// truncStream is a complete stream whose LAST message_delta reports usage. The
// message_start usage (28769 in evMsgStart) is an estimate the detector must
// never read.
func truncStream(usage string) string {
	return msgStart() + textStart(0) + textDelta(0, "ok") + blockStop(0) + msgDelta("end_turn", usage) + msgStop()
}

// TestTruncationDetector runs the five truncation-detector fixtures.
func TestTruncationDetector(t *testing.T) {
	for _, tc := range []struct {
		name     string
		estimate int
		usage    string
		loaded   int // ps at request start; 0: not loaded
		wantWarn bool
		psAfter  int // what /api/ps says after the call
	}{
		{"not loaded, est 10000, reported 2050", 10000, `{"input_tokens":2050,"output_tokens":3}`, 0, true, 2048},
		{"reported 9000", 10000, `{"input_tokens":9000,"output_tokens":3}`, 0, false, 0},
		{"est 4000 is under the floor", 4000, `{"input_tokens":100,"output_tokens":3}`, 0, false, 0},
		{"context known at start", 10000, `{"input_tokens":100,"output_tokens":3}`, 262144, false, 0},
		{"cache read counts", 10000, `{"input_tokens":4,"cache_read_input_tokens":9000,"output_tokens":3}`, 0, false, 0},
		{"floor is exclusive", 4096, `{"input_tokens":100,"output_tokens":3}`, 0, false, 0},
		{"half is exclusive", 10000, `{"input_tokens":5000,"output_tokens":3}`, 0, false, 0},
		{"just under half", 10000, `{"input_tokens":4999,"output_tokens":3}`, 0, true, 2048},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDaemon(t)
			d.setTags(tagsOf(tagEntry("m:latest", "completion")))
			if tc.loaded > 0 {
				d.setPS(psOf("m:latest", tc.loaded))
			}
			d.setInfer(func(w http.ResponseWriter, r *http.Request) {
				if tc.psAfter > 0 {
					d.setPS(psOf("m:latest", tc.psAfter)) // the runner is up once the call is served
				}
				sseHandler(truncStream(tc.usage))(w, r)
			})
			a, _, lb := daemonAdapter(t, d, nil)
			acc := observability.NewAccumulator(time.Now())
			ctx := observability.WithAccumulator(context.Background(), acc)
			src, err := a.Open(ctx, reqFor("m", tc.estimate))
			if err != nil {
				t.Fatal(err)
			}
			evs, err := drain(src)
			src.Close()
			if err != nil {
				t.Fatal(err)
			}
			if textOf(evs, stream.EvTextDelta) != "ok" {
				t.Errorf("the detector must not touch the stream: %v", types(evs))
			}
			recs := obstest.Events(lb.String(), observability.EventWarnTruncation)
			if !tc.wantWarn {
				if len(recs) != 0 {
					t.Fatalf("unexpected warning: %v", recs[0].Pairs)
				}
				return
			}
			if len(recs) != 1 {
				t.Fatalf("got %d warnings, want 1\n%s", len(recs), lb.String())
			}
			r := recs[0]
			if r.Val("level") != "WARN" || r.Val("ollama_truncation_suspected") != "true" ||
				r.Val("estimate_input_tokens") != strconv.Itoa(tc.estimate) ||
				r.Val("upstream_input_tokens") == "" || r.Val("ollama_context_length") != strconv.Itoa(tc.psAfter) {
				t.Errorf("fields: %v", r.Pairs)
			}
			if got := a.Capabilities("m").Overlay.ContextLength; got != 0 {
				t.Errorf("the post-call ps read fed the cache: context_length=%d", got)
			}
		})
	}
}

// TestPostCallPSFailureOmitsContext: when the one post-call /api/ps read
// fails the warning still goes out, without ollama_context_length.
func TestPostCallPSFailureOmitsContext(t *testing.T) {
	d := newDaemon(t)
	d.setTags(tagsOf(tagEntry("m:latest", "completion")))
	d.setInfer(func(w http.ResponseWriter, r *http.Request) {
		d.setPS(`not json`)
		sseHandler(truncStream(`{"input_tokens":2050,"output_tokens":3}`))(w, r)
	})
	a, _, lb := daemonAdapter(t, d, nil)
	openOK(t, a, reqFor("m", 10000))
	recs := obstest.Events(lb.String(), observability.EventWarnTruncation)
	if len(recs) != 1 {
		t.Fatalf("got %d warnings\n%s", len(recs), lb.String())
	}
	if _, has := recs[0].Get("ollama_context_length"); has {
		t.Errorf("context length present after a failed read: %v", recs[0].Pairs)
	}
}

// TestTruncationSuspectedPredicate pins the pure condition (mutation guard).
func TestTruncationSuspectedPredicate(t *testing.T) {
	for _, tc := range []struct {
		est, total int
		want       bool
	}{
		{4097, 2048, true}, {4097, 2049, false}, {4096, 0, false}, {10000, 4999, true}, {10000, 5000, false},
	} {
		if got := TruncationSuspected(tc.est, tc.total); got != tc.want {
			t.Errorf("TruncationSuspected(%d,%d) = %v", tc.est, tc.total, got)
		}
	}
}
