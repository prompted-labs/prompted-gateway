//go:build live

package livetracer

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/gates"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/fp"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/harness"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/internal/codexstore"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/tracer"
)

// The one live test and the composition it runs. Everything here stays on the
// production path: tracer.OpenStore reads the login store the way the gateway
// does (read-only), tracer.NewTransport builds the production transport over the
// production authorizer, and the Runner sends the cases. This file sets no
// header, builds no request and holds no HTTP client. The ids T-1, T-1b and so on
// are tracer case ids, defined in the tracer package.

const (
	// liveMaxOpens is the hard request ceiling: the 18 requests a full run sends
	// (one ping per model of the list, four, then 14: one request per step of T-1
	// to T-10 and the two orphan variants, counted by the tracer's own offline
	// check), never above 20 (RunLiveRunnerGate).
	// TestProofCeilingMatchesTheRequestCount ties it to the list.
	liveMaxOpens = 18

	// liveDeadline bounds the whole run. The transport's own total timer is 30
	// minutes per request, so without this a stall could hold the run for hours.
	liveDeadline = 30 * time.Minute

	// liveFixDirVar names the fixture directory; the second and last
	// environment variable this package reads.
	liveFixDirVar = "GATEWAY_LIVE_FIXTURE_DIR"

	// liveVersion is the gateway version of the honest user agent, so the request
	// carries the gateway's own identity ("prompted-gateway/dev", what the
	// gateway's default build sends) and nothing shaped like another client.
	liveVersion = "dev"

	// The two ping bodies. a is the plain hello of case T-1; b is the same hello
	// in the second arrangement (case T-1b), sent only to an id whose plain ping
	// ended in a protocol refusal and only when no plain ping was accepted. The
	// words label records and terminal lines; they select nothing.
	liveBodyA = "a"
	liveBodyB = "b"
)

// liveModels is the fixed, ordered list of model ids the ping phase tries
// (spelled as the public catalog spells the ids). It is the only place a model
// id appears. Nothing reads an environment variable, a flag or a file to change
// the list, its order or the choice: the full tracer runs on the first id, in
// this order, that the backend accepted. RunLiveRunnerGate pins the literal.
var liveModels = [...]string{"gpt-6-luna", "gpt-6.1-terra", "gpt-6.2-sol", "gpt-6.3-astra"}

// pingRec is what one ping showed: names, enum words and numbers only, never an
// error's text.
type pingRec struct {
	Model    string `json:"model"`
	Accepted bool   `json:"accepted"`
	Status   int    `json:"status,omitempty"`
	Code     string `json:"error_code,omitempty"`
	Type     string `json:"error_type,omitempty"`
	Class    string `json:"error_class,omitempty"`
	Events   int    `json:"events"`
	// Body is the ping body of this ping: "a" or "b".
	Body string `json:"body"`
	// Media and HeaderNames are set only for a protocol refusal: the closed
	// media word and the bounded header names, names only. They are evidence for
	// whoever reads the record and feed no decision.
	Media       string   `json:"media,omitempty"`
	HeaderNames []string `json:"header_names,omitempty"`
	// protocol is true when the ping's open failed with a transport protocol refusal,
	// by the typed kind (copied from the opener's observation). It is not archived.
	// It decides whether a body B is sent for this id; nothing else reads it.
	protocol bool
}

// liveRecord is the archived record: the ping results, the chosen model, what every
// open showed (taken before any stop cancelled the run), and the tracer's own
// record of the cases that ran.
type liveRecord struct {
	Version int             `json:"record_version"`
	Pings   []pingRec       `json:"pings"`
	Chosen  string          `json:"chosen_model"`
	Opens   []openObs       `json:"opens"`
	Tracer  json.RawMessage `json:"tracer"`
}

// liveOptWord bounds a word that may be empty: empty stays empty.
func liveOptWord(s string) string {
	if s == "" {
		return ""
	}
	return liveWord(s)
}

// livePing sends one minimal request naming model: the T-1 hello shape, no tools,
// through the counting opener and so through the production transport. It is one
// Open.
func livePing(ctx context.Context, op *countingOpener, model string) (pingRec, error) {
	return livePingCase(ctx, op, model, tracer.T1, liveBodyA)
}

// livePingLite sends the second-arrangement hello (case T-1b) the same way: the one
// Runner step code, the one counting opener, one Open.
func livePingLite(ctx context.Context, op *countingOpener, model string) (pingRec, error) {
	return livePingCase(ctx, op, model, tracer.T1B, liveBodyB)
}

// livePingAccepted is the whole acceptance rule for a ping: the step opened, at
// least one complete event was read, at least one event had data that is a JSON
// object, and no event was a failure event.
func livePingAccepted(sr *tracer.StepResult) bool {
	return sr.Accepted && len(sr.Events) > 0 && sr.ObjectEvents > 0 && !sr.FailureEvent
}

// livePingClass is the class word a ping record carries. A step that opened and
// read no event ends as a truncated stream, whatever the step itself reported
// (nothing, for a stream that ended cleanly after comment lines, or the empty
// capture's word). A step that read events but none with object data carries the
// existing protocol class word as text: it is not a typed refusal and sends no
// ping body B.
func livePingClass(sr *tracer.StepResult, class string) string {
	if sr.Accepted && len(sr.Events) == 0 && (class == "" || class == liveClassMalformed) {
		return liveClassTruncated
	}
	if sr.Accepted && len(sr.Events) > 0 && sr.ObjectEvents == 0 && !sr.FailureEvent && (class == "" || class == liveClassMalformed) {
		return tracer.ClassNoObject
	}
	return class
}

// livePingNote tells the counting opener how a ping's stream ended, when it ended
// in a failure the open itself could not show. A failure event naming the model
// refusal is recorded and neither counts nor resets; any other failure event, and
// a stream whose events had no object data, is one counted failure under the
// two-in-a-row rule. An identity or rate word never gets here: the tracer ended
// the run with a stop error first.
func livePingNote(op *countingOpener, sr *tracer.StepResult) {
	switch {
	case sr.FailureEvent && tracer.ClassifyFailure(sr.Code, sr.Type) == tracer.FailureModelRefused:
		op.noteModelRefused()
	case sr.FailureEvent:
		op.noteCounted()
	case sr.Accepted && len(sr.Events) > 0 && sr.ObjectEvents == 0:
		op.noteCounted()
	}
}

// The two class words a zero-event ping can end with: the transport's closed word
// for a truncated stream, and the capture's word for an empty capture that the
// truncation replaces.
const (
	liveClassTruncated = "upstream_truncated"
	liveClassMalformed = "capture_malformed"
)

// livePingCase runs one single-step ping case through the Runner. A failed step is
// filled from what the opener observed when the step came back blank because a stop
// cancelled the run first.
func livePingCase(ctx context.Context, op *countingOpener, model string, id tracer.ID, body string) (pingRec, error) {
	rec := pingRec{Model: model, Body: body}
	r, err := tracer.NewRunner(tracer.Config{Model: model}, op)
	if err != nil {
		return rec, err
	}
	seen := len(op.observations())
	res, runErr := r.Run(ctx, id)
	if res != nil && len(res.Steps) > 0 {
		sr := res.Steps[0]
		rec.Status, rec.Events = sr.Status, len(sr.Events)
		// A ping counts as accepted only if the stream opened AND at least one
		// complete event was read: a 200 that opened and yielded nothing proves
		// nothing about the id, so it must not choose a model or send the tracer.
		rec.Accepted = livePingAccepted(sr)
		rec.Code, rec.Type = liveOptWord(sr.Code), liveOptWord(sr.Type)
		rec.Class = livePingClass(sr, liveOptWord(sr.Class))
		if sr.Media != "" {
			rec.Status, rec.Media, rec.HeaderNames = liveStatus(sr.Status), liveMedia(sr.Media), liveNames(sr.HeaderNames)
		}
		if runErr == nil {
			livePingNote(op, sr)
		}
	}
	if obs := op.observations(); len(obs) > seen {
		o := obs[seen]
		rec.protocol = o.protocol
		if !rec.Accepted && rec.Status == 0 && rec.Class == "" {
			rec.Status, rec.Code, rec.Type, rec.Class = o.Status, o.Code, o.Type, o.Class
			rec.Media, rec.HeaderNames = o.Media, o.HeaderNames
		}
	}
	return rec, runErr
}

// liveRestoreSteps fills a failed step that came back blank (a stop cancelled the
// run before the Runner classified the error) from the opener's own observation
// of the same open. The match is by order and only when the counts agree, so a
// step is never given another open's outcome. It returns how many it filled.
func liveRestoreSteps(results []*tracer.Result, obs []openObs) int {
	var sent []*tracer.StepResult
	for _, r := range results {
		for _, sr := range r.Steps {
			if !sr.Skipped {
				sent = append(sent, sr)
			}
		}
	}
	if len(sent) != len(obs) {
		return 0
	}
	n := 0
	for i, sr := range sent {
		o := obs[i]
		if sr.Accepted || sr.Status != 0 || sr.Class != "" || o.Accepted {
			continue
		}
		sr.Status, sr.Code, sr.Type, sr.Class = o.Status, o.Code, o.Type, o.Class
		sr.Media, sr.HeaderNames = o.Media, o.HeaderNames
		n++
	}
	return n
}

// liveDeps are what one run needs. The live test fills them from the process; the
// offline proofs fill them with temporary directories and a fresh counter.
type liveDeps struct {
	root    string // repository root: archives go under its test-output directory
	fixDir  string // fixture directory
	opens   *atomic.Int64
	lookups func() (allowed, refused int64)

	// opener and ping stand in for the production transport and for the ping step
	// in the offline proofs only. The live test sets neither (RunLiveRunnerGate).
	opener tracer.Opener
	ping   func(ctx context.Context, op *countingOpener, model string) (pingRec, error)
	// pingLite stands in for the second-arrangement ping in the offline proofs only.
	pingLite func(ctx context.Context, op *countingOpener, model string) (pingRec, error)
}

// liveOutcome is what a run reports to its caller; none of it is printed except
// through the closed list.
type liveOutcome struct {
	Opens    int64
	Stop     string // a stop word, "" when the run completed
	Failed   string // a fixed word when a setup or archive step failed
	Store    string // "unchanged" or "inconclusive"
	Archived []string
	Fixtures int
	Results  []*tracer.Result
	Pings    []pingRec
	Chosen   string
	LiteBody bool // a body B was accepted
	Restored int  // failed steps whose record was filled from the opener's observation
}

// runLive runs the tracer once. It is the only composition; the live test and the
// dry run call it. It makes no request on its own: requests go through the
// counting wrapper into the production transport.
func runLive(parent context.Context, d liveDeps) liveOutcome {
	var out liveOutcome
	fail := func(word string) liveOutcome {
		out.Failed = word
		return out
	}
	dir, err := checkLiveFixDir(d.fixDir, d.root)
	if err != nil {
		liveEmit("live: failed: fixture_dir")
		return fail("fixture_dir")
	}
	ctx, cancel := context.WithTimeout(parent, liveDeadline)
	defer cancel()

	store, err := tracer.OpenStore(ctx)
	if err != nil {
		liveEmit("live: stopped %s", liveWord(stopStore))
		out.Stop = stopStore
		return out
	}
	h, err := harness.New(harness.Config{Root: d.root, Scan: func(_ string, data []byte) []string { return gates.ContentScanPatternNames(data) }})
	if err != nil {
		liveEmit("live: failed: harness")
		return fail("harness")
	}
	if err := h.LoadCredentials(ctx, store); err != nil {
		if errors.Is(err, codexstore.ErrStoreExpired) || errors.Is(err, codexstore.ErrStoreInvalid) {
			liveEmit("live: stopped %s", liveWord(stopStore))
			out.Stop = stopStore
			return out
		}
		liveEmit("live: failed: credentials")
		return fail("credentials")
	}
	before, berr := harness.AttestStore(store.Path())

	tr, err := tracer.NewTransport(store, liveVersion)
	if err != nil {
		liveEmit("live: failed: transport")
		return fail("transport")
	}
	var next tracer.Opener = tr
	if d.opener != nil {
		next = d.opener
	}
	op := newCountingOpener(next, liveMaxOpens, d.opens, cancel)

	// Phase 1: one ping per model of the list, in list order, always all of them.
	// A refusal of the model is recorded and goes on; every other stop rule applies
	// at once. The bound of the loop is the length of the list.
	send := d.ping
	if send == nil {
		send = livePing
	}
	op.setPinging(true)
	var runErr error
	for _, id := range liveModels {
		if op.stopped() != "" || ctx.Err() != nil {
			break
		}
		p, perr := send(ctx, op, id)
		out.Pings = append(out.Pings, p)
		if perr != nil {
			runErr = perr
			break
		}
		if p.Accepted && out.Chosen == "" {
			out.Chosen = id
		}
	}

	// Phase 1b: the second-arrangement hello, only when the plain pings are done
	// with no stop set and none was accepted, once per id whose plain ping ended in
	// a protocol refusal, in list order, never retried. All eligible ids are sent
	// even after one is accepted. Every stop rule of phase 1 applies to it
	// unchanged.
	aPings := append([]pingRec(nil), out.Pings...)
	if runErr == nil && ctx.Err() == nil && op.stopped() == "" && out.Chosen == "" {
		sendLite := d.pingLite
		if sendLite == nil {
			sendLite = livePingLite
		}
		op.setBody(liveBodyB)
		for i, id := range liveModels {
			if i >= len(aPings) || !aPings[i].protocol {
				continue
			}
			if op.stopped() != "" || ctx.Err() != nil {
				break
			}
			p, perr := sendLite(ctx, op, id)
			out.Pings = append(out.Pings, p)
			if perr != nil {
				runErr = perr
				break
			}
			if p.Accepted {
				out.LiteBody = true
			}
		}
		op.setBody(liveBodyA)
	}
	op.setPinging(false)
	pingOpens := len(op.observations())
	if runErr == nil && ctx.Err() != nil {
		runErr = ctx.Err()
	}

	// Phase 2: the full tracer, once, on the first accepted model. No accepted
	// model, or any stop in phase 1, and nothing more is sent.
	var results []*tracer.Result
	if op.stopped() == "" && runErr == nil && out.Chosen != "" {
		runner, err := tracer.NewRunner(tracer.Config{Model: out.Chosen}, op)
		if err != nil {
			liveEmit("live: failed: runner")
			return fail("runner")
		}
		// The one call. No loop, no re-run after an error, no second body.
		results, runErr = runner.RunAll(ctx)
	}

	after, aerr := harness.AttestStore(store.Path())
	out.Results = results
	out.Opens = d.opens.Load()
	out.Stop = finalStop(op, runErr, ctx)
	if out.Stop == "" && out.Chosen == "" {
		out.Stop = stopNoModel
		if out.LiteBody {
			out.Stop = stopLiteBody // a body B was accepted and no body A: the tracer's cases are not run
		}
	}
	obs := op.observations()
	if pingOpens <= len(obs) {
		out.Restored = liveRestoreSteps(results, obs[pingOpens:])
	}

	for _, p := range out.Pings {
		class := p.Class
		if class == "" {
			class = p.Code
		}
		if class == "" {
			class = "none"
		}
		liveEmit("live: ping %s accepted=%t status=%d class=%s events=%d body=%s",
			liveWord(p.Model), liveBool(p.Accepted), liveInt(p.Status), liveWord(class), liveInt(p.Events), liveBody(p.Body))
		if p.Media != "" {
			liveEmit("live: protocol ping status=%d media=%s names=%d body=%s", liveInt(p.Status), liveMedia(p.Media), liveInt(len(p.HeaderNames)), liveBody(p.Body))
		}
		if p.Class == tracer.ClassFailureEvent {
			code, typ := liveNone(p.Code), liveNone(p.Type)
			liveEmit("live: failure ping code=%s type=%s body=%s", liveWord(code), liveWord(typ), liveBody(p.Body))
		}
	}
	chosenWord := out.Chosen
	if chosenWord == "" {
		chosenWord = stopNoModel
	}
	liveEmit("live: model %s", liveWord(chosenWord))
	for _, r := range results {
		for _, sr := range r.Steps {
			class := sr.Class
			switch {
			case sr.Skipped:
				class = "skipped"
			case class == "":
				class = "none"
			}
			liveEmit("live: step %s %s accepted=%t status=%d class=%s events=%d",
				liveWord(string(sr.Case)), liveWord(sr.Label), liveBool(sr.Accepted), liveInt(sr.Status), liveWord(class), liveInt(len(sr.Events)))
			if sr.Media != "" {
				liveEmit("live: protocol step status=%d media=%s names=%d body=%s", liveInt(sr.Status), liveMedia(sr.Media), liveInt(len(sr.HeaderNames)), liveBody(liveBodyA))
			}
			if sr.Class == tracer.ClassFailureEvent {
				code, typ := liveNone(sr.Code), liveNone(sr.Type)
				liveEmit("live: failure step code=%s type=%s", liveWord(code), liveWord(typ))
			}
		}
	}
	allowed, refused := d.lookups()
	liveEmit("live: opens=%d ceiling=%d allowed_lookups=%d refused_lookups=%d",
		liveInt(int(out.Opens)), liveInt(liveMaxOpens), liveInt(int(allowed)), liveInt(int(refused)))

	ev := harness.Evidence{Route: "chatgpt", AuthorizedVia: harness.AuthorizedViaOperator, Requests: int(out.Opens)}
	if berr == nil && aerr == nil {
		ev.StoreBefore, ev.StoreAfter = &before, &after
	}
	out.Store = "inconclusive"
	if ev.Verdict() == "unchanged" {
		out.Store = "unchanged"
	}
	liveEmit("live: store %s", liveWord(out.Store))

	keep := func(slug, ext string, data []byte, err error) bool {
		if err != nil {
			liveEmit("live: failed: archive")
			out.Failed = "archive"
			return false
		}
		rel, err := h.Archive(slug, ext, data)
		if err != nil {
			liveEmit("live: failed: archive")
			out.Failed = "archive"
			return false
		}
		out.Archived = append(out.Archived, rel)
		liveEmit("live: archived %s", livePath(rel))
		return true
	}
	tracerRec, rerr := tracer.Record(results)
	var rec []byte
	if rerr == nil {
		rec, rerr = json.MarshalIndent(liveRecord{Version: 3, Pings: out.Pings, Chosen: out.Chosen, Opens: op.observations(), Tracer: tracerRec}, "", "  ")
	}
	keep("tracer_record", "json", rec, rerr)
	neutral, nerr := liveNeutralJSON(results)
	keep("tracer_neutral", "json", neutral, nerr)

	proj := fp.New(fp.Config{ArgKeys: tracer.ArgKeys()})
	var outs []fixtureOutcome
	parityFailed := false
	for _, r := range results {
		for i, sr := range r.Steps {
			if !sr.Accepted || len(sr.Raw()) == 0 {
				continue
			}
			fo := liveProject(proj, dir, liveFixtureName(sr.Case, i+1), sr.Raw(), sr.Neutral)
			fo.Case, fo.Step = string(sr.Case), sr.Label
			if fo.Fixture != "" {
				out.Fixtures++
			}
			if fo.ParityDifferences != 0 || fo.Error != "" {
				parityFailed = true
			}
			outs = append(outs, fo)
		}
	}
	par, perr := liveParityJSON(outs)
	keep("tracer_parity", "json", par, perr)
	if parityFailed {
		liveEmit("live: failed: parity")
		if out.Failed == "" {
			out.Failed = "parity"
		}
	}

	rel, eerr := h.ArchiveEvidence("tracer_evidence", ev)
	if eerr != nil {
		liveEmit("live: failed: archive")
		out.Failed = "archive"
	} else {
		out.Archived = append(out.Archived, rel)
		liveEmit("live: archived %s", livePath(rel))
	}
	if out.Stop != "" {
		liveEmit("live: stopped %s", liveWord(out.Stop))
	}
	return out
}

// TestLiveTracer is the one live test: the sanctioned send. It runs only in real
// mode (main_test.go), and in real mode only this test is selected.
func TestLiveTracer(t *testing.T) {
	if !realMode {
		t.Skip("live: skipped: not the sanctioned live invocation")
	}
	liveSink = t.Logf
	defer func() { liveSink = nil }()

	root, err := gates.FindRoot(".")
	if err != nil {
		t.Fatal("live: failed: root")
	}
	out := runLive(context.Background(), liveDeps{
		root:   root,
		fixDir: os.Getenv(liveFixDirVar),
		opens:  &liveOpens,
		lookups: func() (int64, int64) {
			return liveDNS.allowedCount(), liveDNS.refusedCount()
		},
	})
	if out.Failed != "" || out.Stop != "" {
		t.Fail()
	}
}
