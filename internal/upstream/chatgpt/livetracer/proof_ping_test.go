//go:build live

package livetracer

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/tracer"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/transport"
)

// The proofs of the model ping phase: which id is chosen, which refusals are
// expected and which end the run, that the failing step's outcome survives a
// halt, and that the ceiling matches the request count. Every request here goes
// to a scripted stand-in opener; nothing is sent. An accepted response needs a
// transport stream, which cannot be built outside the transport package, so a
// ping that is accepted is injected through liveDeps.ping (the decision logic
// around it is the real code).

// scriptOpener answers by the model named in the request body.
type scriptOpener struct {
	mu     sync.Mutex
	models []string // the model of every request, in order
	bodies [][]byte // the body of every request, in order (the bytes the opener received)
	reply  func(model string, n int) error
	// replyB, when set, answers instead of reply and is told whether the request
	// carries body B (the second arrangement: a developer message and no top-level
	// instructions).
	replyB func(model string, lite bool, n int) error
}

// proofIsLite reports whether a request body is ping body B: it carries a
// developer message and no top-level instructions key.
func proofIsLite(body []byte) bool {
	var b map[string]json.RawMessage
	if json.Unmarshal(body, &b) != nil {
		return false
	}
	_, instr := b["instructions"]
	return !instr && strings.Contains(string(b["input"]), `"developer"`)
}

func (s *scriptOpener) Open(_ context.Context, body []byte) (*transport.Stream, error) {
	var b struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &b)
	s.mu.Lock()
	s.models = append(s.models, b.Model)
	s.bodies = append(s.bodies, append([]byte(nil), body...))
	n := len(s.models)
	s.mu.Unlock()
	if s.replyB != nil {
		return nil, s.replyB(b.Model, proofIsLite(body), n)
	}
	return nil, s.reply(b.Model, n)
}

func (s *scriptOpener) lites() []bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]bool, len(s.bodies))
	for i, b := range s.bodies {
		out[i] = proofIsLite(b)
	}
	return out
}

func (s *scriptOpener) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.models...)
}

func modelNotFound() error {
	return &transport.StatusError{Status: 400, Code: "model_not_found", Type: "invalid_request_error"}
}

// acceptOnly returns a ping step that reports the given models as accepted
// without an open, and sends every other one through the real ping code.
func acceptOnly(ids ...string) func(context.Context, *countingOpener, string) (pingRec, error) {
	return func(ctx context.Context, op *countingOpener, model string) (pingRec, error) {
		for _, id := range ids {
			if id == model {
				return pingRec{Model: model, Accepted: true, Events: 3, Body: liveBodyA}, nil
			}
		}
		return livePing(ctx, op, model)
	}
}

type pingRun struct {
	out    liveOutcome
	lines  []string
	root   string
	seen   []string
	bodies [][]byte
	lites  []bool
	opens  int64 // the shared counter after the run
}

// runPings runs the whole composition against a scripted opener and a synthetic
// store.
func runPings(t *testing.T, tag string, reply func(model string, n int) error, ping func(context.Context, *countingOpener, string) (pingRec, error)) pingRun {
	t.Helper()
	return runPingsWith(t, tag, &scriptOpener{reply: reply}, 0, ping, nil)
}

// runPingsWith is runPings with a caller-built opener, a preset value of the
// shared request counter, and an optional stand-in for the second-arrangement
// ping.
func runPingsWith(t *testing.T, tag string, op *scriptOpener, preOpens int64, ping, pingLite func(context.Context, *countingOpener, string) (pingRec, error)) pingRun {
	t.Helper()
	if realMode {
		t.Skip("live: skipped: this proof does not run in the live invocation")
	}
	liveSyntheticStore(t, tag)
	root := t.TempDir()
	lines := collect(t)
	var opens atomic.Int64
	opens.Store(preOpens)
	out := runLive(context.Background(), liveDeps{
		root: root, fixDir: filepath.Join(t.TempDir(), "fixtures"), opens: &opens,
		lookups: func() (int64, int64) { return 0, 0 },
		opener:  op, ping: ping, pingLite: pingLite,
	})
	for _, l := range *lines {
		if !isClosedLine(l) {
			t.Errorf("a line is off the closed list: %q", l)
		}
	}
	if out.Failed != "" {
		t.Fatalf("the run failed: %s", out.Failed)
	}
	return pingRun{out: out, lines: *lines, root: root, seen: op.seen(), bodies: op.bodies, lites: op.lites(), opens: opens.Load()}
}

func (r pingRun) has(line string) bool {
	for _, l := range r.lines {
		if l == line {
			return true
		}
	}
	return false
}

func TestProofModelListIsFixed(t *testing.T) {
	want := []string{"gpt-6-luna", "gpt-6.1-terra", "gpt-6.2-sol", "gpt-6.3-astra"}
	if len(liveModels) != len(want) {
		t.Fatalf("%d models, want %d", len(liveModels), len(want))
	}
	for i, w := range want {
		if liveModels[i] != w {
			t.Errorf("model %d is not the pinned id", i+1)
		}
	}
}

// TestProofCeilingMatchesTheRequestCount: the ceiling is one ping per model plus
// the 14 tracer requests, and never above the hard cap of 20.
func TestProofCeilingMatchesTheRequestCount(t *testing.T) {
	const tracerRequests = 14
	if got := len(liveModels) + tracerRequests; liveMaxOpens != got {
		t.Fatalf("the ceiling is %d, want %d pings + 14 = %d", liveMaxOpens, len(liveModels), got)
	}
	if want := 18; liveMaxOpens != want {
		t.Fatalf("the ceiling is %d, want %d", liveMaxOpens, want)
	}
	if liveMaxOpens > 20 || liveDNSCeiling != liveMaxOpens+1 {
		t.Fatalf("the ceiling %d or the DNS ceiling %d is off the rule", liveMaxOpens, liveDNSCeiling)
	}
}

// TestProofOpenNineteenIsRefusedBeforeTheTransport: open 19 never reaches the
// transport, the counter or the network.
func TestProofOpenNineteenIsRefusedBeforeTheTransport(t *testing.T) {
	var ctr atomic.Int64
	stub := &stubOpener{}
	o := newCountingOpener(stub, liveMaxOpens, &ctr, nil)
	for i := 1; i <= liveMaxOpens; i++ {
		if _, err := o.Open(context.Background(), nil); err != nil {
			t.Fatalf("open %d was refused below the ceiling", i)
		}
	}
	if _, err := o.Open(context.Background(), nil); !errors.Is(err, errRunStopped) {
		t.Fatal("open 19 was not refused")
	}
	if stub.calls.Load() != 18 || ctr.Load() != 18 || o.stopped() != stopCeiling {
		t.Fatalf("transport calls %d, counter %d, stop %q: open 19 must be refused before the transport", stub.calls.Load(), ctr.Load(), o.stopped())
	}
}

// TestProofPingChoosesTheFirstAcceptedModel: some ids are refused with the
// model-not-found shape and two are accepted; the refusals are recorded and do
// not stop or count, all four are pinged, and the tracer runs on the first
// accepted id in list order.
func TestProofPingChoosesTheFirstAcceptedModel(t *testing.T) {
	luna, terra, sol, astra := liveModels[0], liveModels[1], liveModels[2], liveModels[3]
	r := runPings(t, "pickfirst", func(model string, n int) error {
		if model == luna || model == sol {
			return modelNotFound()
		}
		return &transport.StatusError{Status: 500, Code: "upstream_error", Type: "server_error"}
	}, acceptOnly(terra, astra))
	if r.out.Chosen != terra {
		t.Fatalf("the chosen model is not the first accepted in list order")
	}
	if len(r.out.Pings) != 4 {
		t.Fatalf("%d pings, want 4: every id is pinged", len(r.out.Pings))
	}
	for i, p := range r.out.Pings {
		if p.Model != liveModels[i] {
			t.Errorf("ping %d is out of list order", i+1)
		}
	}
	for _, p := range []pingRec{r.out.Pings[0], r.out.Pings[2]} {
		if p.Accepted || p.Status != 400 || p.Code != "model_not_found" || p.Type != "invalid_request_error" {
			t.Errorf("a refused ping is not recorded with its status, code and type: %+v", p)
		}
	}
	if !r.out.Pings[1].Accepted || !r.out.Pings[3].Accepted {
		t.Error("an accepted ping is not recorded as accepted")
	}
	// The run continued on the chosen model: every tracer-phase request names it.
	tracerPhase := r.seen[2:] // the two refused pings were the first two opens
	if len(tracerPhase) == 0 {
		t.Fatal("the tracer did not run after a model was chosen")
	}
	for _, m := range tracerPhase {
		if m != terra {
			t.Fatalf("a tracer request names a model other than the chosen one")
		}
	}
	// Two refusals in a row would have stopped the run had they counted.
	if r.out.Stop != stopConsecutive || len(r.seen) != 4 {
		t.Fatalf("stop %q after %d opens: want the tracer's own two-failure stop after 2 pings + 2 tracer opens", r.out.Stop, len(r.seen))
	}
	for _, want := range []string{
		"live: ping gpt-6-luna accepted=false status=400 class=model_not_found events=0 body=a",
		"live: ping gpt-6.1-terra accepted=true status=0 class=none events=3 body=a",
		"live: model gpt-6.1-terra",
		"live: stopped consecutive_failures",
	} {
		if !r.has(want) {
			t.Errorf("a required terminal line is missing: %q", want)
		}
	}
}

// TestProofPingNoModelIsAFixedStop: all four refused, the fixed stop, the ping
// record archived, and nothing of the tracer sent.
func TestProofPingNoModelIsAFixedStop(t *testing.T) {
	r := runPings(t, "nomodel", func(string, int) error { return modelNotFound() }, nil)
	if r.out.Stop != stopNoModel || r.out.Chosen != "" {
		t.Fatalf("stop %q chosen %q, want the no_model stop", r.out.Stop, r.out.Chosen)
	}
	if len(r.seen) != 4 || len(r.out.Results) != 0 {
		t.Fatalf("%d opens and %d cases: exactly the four pings and nothing of the tracer", len(r.seen), len(r.out.Results))
	}
	for i, id := range liveModels {
		if r.seen[i] != id {
			t.Errorf("ping %d did not name the list's model", i+1)
		}
	}
	for _, want := range []string{"live: model no_model", "live: stopped no_model"} {
		if !r.has(want) {
			t.Errorf("a required terminal line is missing: %q", want)
		}
	}
	// the archived record carries the four pings
	var rec liveRecord
	var found bool
	for _, rel := range r.out.Archived {
		if strings.HasSuffix(rel, "_tracer_record.json") {
			b, err := os.ReadFile(filepath.Join(r.root, filepath.FromSlash(rel)))
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(b, &rec); err != nil {
				t.Fatal(err)
			}
			found = true
		}
	}
	if !found || len(rec.Pings) != 4 || rec.Chosen != "" || len(rec.Opens) != 4 {
		t.Fatalf("the archived record is wrong: found=%v pings=%d opens=%d", found, len(rec.Pings), len(rec.Opens))
	}
	for _, p := range rec.Pings {
		if p.Accepted || p.Status != 400 || p.Code != "model_not_found" || p.Type != "invalid_request_error" {
			t.Errorf("an archived ping is not recorded with status, code and type: %+v", p)
		}
	}
}

// TestProofPingIdentityStopsAtOnce: a 403 on a ping is the identity stop; no
// further ping and no tracer request.
func TestProofPingIdentityStopsAtOnce(t *testing.T) {
	r := runPings(t, "pingid", func(string, int) error { return &transport.StatusError{Status: 403, Code: "forbidden"} }, nil)
	if r.out.Stop != stopIdentity || len(r.seen) != 1 || len(r.out.Pings) != 1 {
		t.Fatalf("stop %q after %d opens and %d pings, want identity after one", r.out.Stop, len(r.seen), len(r.out.Pings))
	}
	if p := r.out.Pings[0]; p.Status != 403 {
		t.Errorf("the 403 of the stopped ping was blanked: %+v", p)
	}
	// a field naming the client is the same stop
	r2 := runPings(t, "pingfield", func(string, int) error {
		return &transport.StatusError{Status: 400, Code: "invalid_client_identity"}
	}, nil)
	if r2.out.Stop != stopIdentity || len(r2.seen) != 1 {
		t.Fatalf("stop %q after %d opens on a client-naming field", r2.out.Stop, len(r2.seen))
	}
}

// TestProofPingRateLimitStops: a 429 on a ping ends the run.
func TestProofPingRateLimitStops(t *testing.T) {
	r := runPings(t, "ping429", func(model string, n int) error {
		if n == 1 {
			return modelNotFound()
		}
		return &transport.StatusError{Status: 429, Code: "rate_limit_exceeded"}
	}, nil)
	if r.out.Stop != stopRateLimited || len(r.seen) != 2 || len(r.out.Pings) != 2 {
		t.Fatalf("stop %q after %d opens and %d pings, want rate_limited after the second", r.out.Stop, len(r.seen), len(r.out.Pings))
	}
	if r.out.Pings[1].Status != 429 {
		t.Errorf("the 429 of the stopped ping was blanked: %+v", r.out.Pings[1])
	}
}

// TestProofPingFailuresStillCount: other failures in the ping phase follow the
// usual rule, and a model refusal between them neither counts nor resets the
// count.
func TestProofPingFailuresStillCount(t *testing.T) {
	r := runPings(t, "pingfail", func(model string, n int) error {
		if n == 2 {
			return modelNotFound()
		}
		return &transport.StatusError{Status: 500, Code: "upstream_error"}
	}, nil)
	if r.out.Stop != stopConsecutive || len(r.seen) != 3 {
		t.Fatalf("stop %q after %d opens, want consecutive_failures on the third (the refusal between does not count or reset)", r.out.Stop, len(r.seen))
	}
}

// TestProofFailingStepSurvivesAHalt: the second consecutive failure halts the
// run and cancels its context before the Runner classifies the error; the step's
// status and code are still in the results and in the archived record.
func TestProofFailingStepSurvivesAHalt(t *testing.T) {
	luna := liveModels[0]
	r := runPings(t, "halted", func(_ string, n int) error {
		if n <= 3 {
			return modelNotFound() // the three pings that are not injected
		}
		return &transport.StatusError{Status: 502, Code: "bad_gateway", Type: "server_error"}
	}, acceptOnly(luna))
	if r.out.Stop != stopConsecutive || r.out.Chosen != luna {
		t.Fatalf("stop %q chosen %q", r.out.Stop, r.out.Chosen)
	}
	var steps []*tracer.StepResult
	for _, c := range r.out.Results {
		steps = append(steps, c.Steps...)
	}
	if len(steps) != 2 {
		t.Fatalf("%d steps, want the two that failed", len(steps))
	}
	for i, sr := range steps {
		if sr.Status != 502 || sr.Code != "bad_gateway" || sr.Type != "server_error" {
			t.Errorf("step %d lost its outcome: status %d code %q type %q", i+1, sr.Status, sr.Code, sr.Type)
		}
	}
	if r.out.Restored != 1 {
		t.Errorf("%d steps were restored from the opener's observation, want exactly the halted one", r.out.Restored)
	}
	var rec liveRecord
	for _, rel := range r.out.Archived {
		if strings.HasSuffix(rel, "_tracer_record.json") {
			b, err := os.ReadFile(filepath.Join(r.root, filepath.FromSlash(rel)))
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(b, &rec); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(rec.Opens) != 5 || rec.Opens[4].N != 5 || rec.Opens[4].Status != 502 || rec.Opens[4].Code != "bad_gateway" {
		t.Fatalf("the archived per-open observation is wrong: %+v", rec.Opens)
	}
	if !strings.Contains(string(mustJSON(t, rec.Tracer)), "bad_gateway") {
		t.Error("the tracer record does not carry the halted step's code")
	}
	if !r.has("live: step T-2 call accepted=false status=502 class=none events=0") {
		t.Errorf("the halted step's terminal line is blank: %v", r.lines)
	}
}

func mustJSON(t *testing.T, v json.RawMessage) []byte {
	t.Helper()
	return []byte(v)
}

// TestProofRestoreRefusesAMismatch: with the counts out of step, no step is given
// another open's outcome.
func TestProofRestoreRefusesAMismatch(t *testing.T) {
	res := []*tracer.Result{{ID: tracer.T1, Steps: []*tracer.StepResult{{Case: tracer.T1, Label: "hello"}}}}
	if n := liveRestoreSteps(res, []openObs{{N: 1, Status: 500}, {N: 2, Status: 500}}); n != 0 || res[0].Steps[0].Status != 0 {
		t.Fatal("a step was filled although the counts disagree")
	}
	if n := liveRestoreSteps(res, []openObs{{N: 1, Status: 500, Code: "x"}}); n != 1 || res[0].Steps[0].Status != 500 {
		t.Fatal("a blank step was not filled from its own open")
	}
}
