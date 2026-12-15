package tracer_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/gates"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/extract"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/fp"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/tracer"
)

// ---- host and header allowlist, offline ------------------------------------

// checkAllowlist checks what the recording seam saw against the allowlist rule: the host is
// the pinned one, over https, and the header names are the allowlist (the three
// the transport sets itself plus the two the authorizer stamps, the account name
// only when the store has an account). It returns one fixed-text problem per
// violation and never echoes a header value.
func checkAllowlist(reqs []seen, hasAccount bool) []string {
	var bad []string
	allowed := map[string]bool{"Content-Type": true, "Accept": true, "User-Agent": true, authName(): true}
	if hasAccount {
		allowed[accountName()] = true
	}
	if len(reqs) == 0 {
		return []string{"no request was recorded"}
	}
	for i, r := range reqs {
		if r.host != "chatgpt.com" {
			bad = append(bad, "request has a host other than chatgpt.com")
		}
		if r.scheme != "https" {
			bad = append(bad, "request is not https")
		}
		for name, vals := range r.headers {
			if !allowed[name] {
				bad = append(bad, "request carries a header name outside the allowlist")
			}
			for _, v := range vals {
				if strings.Contains(strings.ToLower(name+v), clientWord()) {
					bad = append(bad, "a header name or value names a CLI client")
				}
			}
		}
		if !strings.HasPrefix(r.headers.Get("User-Agent"), "prompted-gateway/") {
			bad = append(bad, "the user agent is not the honest gateway one")
		}
		if r.headers.Get(authName()) == "" {
			bad = append(bad, "the credential header is missing")
		}
		if hasAccount && r.headers.Get(accountName()) == "" {
			bad = append(bad, "the account header is missing from a store that has an account")
		}
		_ = i
	}
	return bad
}

// TestOfflineHostAndHeaderAllowlist is the offline allowlist check: it sends a
// tracer request through the tracer's OWN transport instance (the production
// constructor, the production authorizer, the recording seam) and asserts host
// chatgpt.com and allowlisted header names only.
func TestOfflineHostAndHeaderAllowlist(t *testing.T) {
	for _, withAccount := range []bool{true, false} {
		r := newRig(t, withAccount, scripted)
		res, err := r.runner.Run(context.Background(), tracer.T1)
		if err != nil || len(res.Steps) != 1 || !res.Steps[0].Accepted {
			t.Fatalf("account=%t: T-1 did not complete: %v", withAccount, err)
		}
		reqs := r.rec.requests()
		if len(reqs) != 1 {
			t.Fatalf("account=%t: the seam recorded %d requests, want 1", withAccount, len(reqs))
		}
		if bad := checkAllowlist(reqs, withAccount); len(bad) != 0 {
			t.Errorf("account=%t: allowlist: %v", withAccount, bad)
		}
		if reqs[0].method != http.MethodPost {
			t.Errorf("method %s", reqs[0].method)
		}
		// The credential reached the wire only in the credential header.
		if got := reqs[0].headers.Get(authName()); !strings.Contains(got, r.token) {
			t.Error("the credential header does not carry the store's token")
		}
		for name, vals := range reqs[0].headers {
			if name == authName() {
				continue
			}
			for _, v := range vals {
				if strings.Contains(v, r.token) {
					t.Error("the token appears in a header other than the credential header")
				}
			}
		}
		if bytes.Contains(reqs[0].body, []byte(r.token)) {
			t.Error("the token appears in the request body")
		}
		if withAccount && reqs[0].headers.Get(accountName()) != r.acct {
			t.Error("the account header does not carry the store's account id")
		}
		if !withAccount {
			if _, has := reqs[0].headers[accountName()]; has {
				t.Error("an account header was sent for a store with no account")
			}
		}
	}
}

// TestAllowlistNegativeControls: the check fails on each planted violation, so a pass
// above means something.
func TestAllowlistNegativeControls(t *testing.T) {
	r := newRig(t, true, scripted)
	if _, err := r.runner.Run(context.Background(), tracer.T1); err != nil {
		t.Fatal(err)
	}
	good := r.rec.requests()
	if bad := checkAllowlist(good, true); len(bad) != 0 {
		t.Fatalf("the control request is already bad: %v", bad)
	}
	mutate := map[string]func(s *seen){
		"other host":      func(s *seen) { s.host = "example.invalid" },
		"subdomain host":  func(s *seen) { s.host = "api.chatgpt.com" },
		"plain http":      func(s *seen) { s.scheme = "http" },
		"extra header":    func(s *seen) { s.headers.Set("X-Extra", "1") },
		"cookie header":   func(s *seen) { s.headers.Set("Cookie", "a=b") },
		"client header":   func(s *seen) { s.headers.Set("X-"+clientWord()+"-Version", "1") },
		"client value":    func(s *seen) { s.headers.Set("Accept", "text/"+clientWord()) },
		"other agent":     func(s *seen) { s.headers.Set("User-Agent", "curl/8") },
		"no credential":   func(s *seen) { s.headers.Del(authName()) },
		"no account":      func(s *seen) { s.headers.Del(accountName()) },
		"proxy auth":      func(s *seen) { s.headers.Set("Proxy-Authorization", "x") },
		"api key header":  func(s *seen) { s.headers.Set(gates.Join("X-Api-", "Key"), "x") },
		"originator name": func(s *seen) { s.headers.Set(gates.Join("Origin", "ator"), "x") },
	}
	for name, f := range mutate {
		cp := make([]seen, len(good))
		for i, s := range good {
			s.headers = s.headers.Clone()
			f(&s)
			cp[i] = s
		}
		if bad := checkAllowlist(cp, true); len(bad) == 0 {
			t.Errorf("planted %q was not caught", name)
		}
	}
	if bad := checkAllowlist(nil, true); len(bad) == 0 {
		t.Error("an empty recording passed")
	}
	// An account header on a store without an account is also a violation.
	cp := []seen{good[0]}
	if bad := checkAllowlist(cp, false); len(bad) == 0 {
		t.Error("an account header outside the allowlist for a store with no account was not caught")
	}
}

// TestEveryCaseStaysOnTheAllowlist: the allowlist over the whole run, not one request.
func TestEveryCaseStaysOnTheAllowlist(t *testing.T) {
	r := newRig(t, true, scripted)
	if _, err := r.runner.RunAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	reqs := r.rec.requests()
	if len(reqs) < 12 {
		t.Fatalf("only %d requests were sent", len(reqs))
	}
	if bad := checkAllowlist(reqs, true); len(bad) != 0 {
		t.Errorf("allowlist over %d requests: %v", len(reqs), bad)
	}
}

// TestSeamIsNilByDefault asserts the seam's initial state, captured in TestMain
// before any test ran: it fails if the package-level default were non-nil. It does
// not assign the seam first, so it proves the default and not its own setup.
func TestSeamIsNilByDefault(t *testing.T) {
	if !seamNilAtStart {
		t.Error("the transport seam is non-nil at package start; production would run through a test round tripper")
	}
}

// ---- the cases ----------------------------------------------------------------

func runAll(t *testing.T) (*rig, map[tracer.ID]*tracer.Result) {
	t.Helper()
	r := newRig(t, true, scripted)
	all, err := r.runner.RunAll(context.Background())
	if err != nil {
		t.Fatalf("RunAll: %v", err)
	}
	by := map[tracer.ID]*tracer.Result{}
	for _, x := range all {
		by[x.ID] = x
	}
	return r, by
}

func TestEveryCaseRunsOfflineAndIsRecorded(t *testing.T) {
	r, by := runAll(t)
	for _, id := range tracer.IDs() {
		res := by[id]
		if res == nil || len(res.Steps) == 0 {
			t.Fatalf("%s: no result", id)
		}
		if tracer.Title(id) == "" {
			t.Errorf("%s has no title", id)
		}
		for _, s := range res.Steps {
			if s.Skipped || !s.Accepted || !s.Terminated {
				t.Errorf("%s/%s: skipped=%t accepted=%t terminated=%t (%s)", id, s.Label, s.Skipped, s.Accepted, s.Terminated, s.Why)
			}
			if len(s.Events) == 0 || s.NeutralLen == 0 || len(s.Raw()) == 0 {
				t.Errorf("%s/%s: nothing recorded", id, s.Label)
			}
			if s.Usage == nil || s.Usage.Input < 0 {
				t.Errorf("%s/%s: no usage", id, s.Label)
			}
		}
	}
	if len(by[tracer.T2].Steps) != 2 || len(by[tracer.T10].Steps) != 2 {
		t.Error("T-2 and T-10 are two-request cases")
	}
	// 12 cases, T-2 and T-10 hold two requests each.
	if got := len(r.rec.requests()); got != 14 {
		t.Errorf("%d requests sent, want 14", got)
	}
	// The raw capture of a step goes through the independent extractor the same way.
	s := by[tracer.T3].Steps[0]
	ex, err := extract.Extract(s.Raw())
	if err != nil || len(ex.Events) != s.NeutralLen || !ex.Terminated {
		t.Errorf("re-extracting the capture: %v", err)
	}
	if len(extract.Parity(ex.Events, s.Neutral)) != 0 {
		t.Error("the recorded neutral sequence differs from a fresh extraction")
	}
}

func bodyOf(t *testing.T, r *rig, n int) parsedBody {
	t.Helper()
	reqs := r.rec.requests()
	if n >= len(reqs) {
		t.Fatalf("only %d requests", len(reqs))
	}
	return parseBody(t, reqs[n].body)
}

func TestRequestBodiesHaveTheExpectedShape(t *testing.T) {
	r, _ := runAll(t)
	reqs := r.rec.requests()
	for i := range reqs {
		p := bodyOf(t, r, i)
		var store, stream bool
		_ = json.Unmarshal(p.raw["store"], &store)
		_ = json.Unmarshal(p.raw["stream"], &stream)
		if p.raw["store"] == nil || store || !stream {
			t.Errorf("request %d: store must be false and stream true", i)
		}
		var model string
		_ = json.Unmarshal(p.raw["model"], &model)
		if model != "synthetic-model-x1" {
			t.Errorf("request %d: model %q", i, model)
		}
		// include rides only with reasoning, and only the one word.
		if p.has("include") != p.has("reasoning") {
			t.Errorf("request %d: include and reasoning must travel together", i)
		}
		if p.has("include") {
			var inc []string
			_ = json.Unmarshal(p.raw["include"], &inc)
			if len(inc) != 1 || inc[0] != "reasoning.encrypted_content" {
				t.Errorf("request %d: include %v", i, inc)
			}
		}
		// strict false on every function tool, no additionalProperties false anywhere.
		if p.has("tools") {
			var tools []map[string]json.RawMessage
			_ = json.Unmarshal(p.raw["tools"], &tools)
			for _, tl := range tools {
				if string(tl["strict"]) != "false" {
					t.Errorf("request %d: a function tool lacks strict:false", i)
				}
			}
		}
		if bytes.Contains(reqs[i].body, []byte("additionalProperties")) {
			t.Errorf("request %d: the loose schema must stay loose", i)
		}
		// Nothing of another client's identity in any body.
		lower := strings.ToLower(string(reqs[i].body))
		for _, w := range []string{clientWord(), "originator", "you are a", "system"} {
			if strings.Contains(lower, w) {
				t.Errorf("request %d: the body contains %q", i, w)
			}
		}
		// Only the instruction field carries instructions; no system role.
		for _, ro := range p.role {
			if ro == "system" {
				t.Errorf("request %d: a system-role item", i)
			}
		}
	}
	// T-8 is the one body with an inline developer message.
	dev := 0
	for i := range reqs {
		for _, ro := range bodyOf(t, r, i).role {
			if ro == "developer" {
				dev++
			}
		}
	}
	if dev != 1 {
		t.Errorf("%d developer messages across the run, want exactly 1 (T-8)", dev)
	}
}

func TestReplayCasesVaryTheTwoIdsAsDocumented(t *testing.T) {
	r, by := runAll(t)
	_ = by
	// Request order: T-1, T-2 (x2), T-3, T-4, T-5, T-6, T-7, T-8, T-9, T-10 (x2), T-11a, T-11b.
	idx := map[string]int{"T-4": 4, "T-5": 5, "T-6": 6, "T-7": 7}
	type want struct{ rid, cid bool }
	for name, w := range map[string]want{"T-4": {true, true}, "T-5": {false, true}, "T-6": {true, false}, "T-7": {false, false}} {
		p := bodyOf(t, r, idx[name])
		var rs, fc map[string]json.RawMessage
		for i, ty := range p.typ {
			switch ty {
			case "reasoning":
				rs = p.in[i]
			case "function_call":
				fc = p.in[i]
			}
		}
		if rs == nil || fc == nil {
			t.Fatalf("%s: replay lacks the reasoning item or the function_call item", name)
		}
		if _, has := rs["id"]; has != w.rid {
			t.Errorf("%s: reasoning id present=%t, want %t", name, has, w.rid)
		}
		if _, has := fc["id"]; has != w.cid {
			t.Errorf("%s: function_call item id present=%t, want %t", name, has, w.cid)
		}
		if _, has := rs["encrypted_content"]; !has {
			t.Errorf("%s: the replayed reasoning item lost its encrypted payload", name)
		}
		if !p.hasType("function_call_output") {
			t.Errorf("%s: the call has no output item", name)
		}
	}
}

func TestForcedToolCallAndRoundTrip(t *testing.T) {
	r, by := runAll(t)
	if p := bodyOf(t, r, 1); p.forcedTool() != "lookup_unit" {
		t.Errorf("T-2 first request does not force the tool: %q", p.forcedTool())
	}
	if p := bodyOf(t, r, 2); !p.hasType("function_call") || !p.hasType("function_call_output") {
		t.Errorf("T-2 round trip lacks the call or its output: %v", p.typ)
	}
	if by[tracer.T2].Steps[0].OutputItemTypes[0] != "function_call" {
		t.Errorf("T-2 item types: %v", by[tracer.T2].Steps[0].OutputItemTypes)
	}
}

func TestReasoningCaseRecordsContextSizesAndItems(t *testing.T) {
	_, by := runAll(t)
	s := by[tracer.T3].Steps[0]
	if s.ReasoningContext != "all" {
		t.Errorf("reasoning context %q", s.ReasoningContext)
	}
	if len(s.EncryptedSizes) != 1 || s.EncryptedSizes[0] != encPayloadLen {
		t.Errorf("encrypted sizes %v, want one of %d", s.EncryptedSizes, encPayloadLen)
	}
	if strings.Join(s.OutputItemTypes, ",") != "reasoning,function_call" {
		t.Errorf("item types %v", s.OutputItemTypes)
	}
	if s.Usage.Reasoning != 12 || s.Usage.Cached != 0 || s.Usage.Output != 30 {
		t.Errorf("usage %+v", *s.Usage)
	}
}

func TestLooseSchemaRecordsAbsentOrNull(t *testing.T) {
	_, by := runAll(t)
	s := by[tracer.T9].Steps[0]
	want := map[string]string{"offset": "null", "limit": "absent", "pattern": "absent"}
	for k, w := range want {
		if s.ArgShapes[k] != w {
			t.Errorf("argument %s: %q, want %q (%v)", k, s.ArgShapes[k], w, s.ArgShapes)
		}
	}
	if len(s.ArgShapes) != 3 {
		t.Errorf("shapes %v", s.ArgShapes)
	}
	// A call to the other tool records no shapes.
	if sh := by[tracer.T3].Steps[0].ArgShapes; len(sh) != 0 {
		t.Errorf("the other tool's call gave shapes %v", sh)
	}
}

func TestCarriedTestDecidesOnInputTokens(t *testing.T) {
	_, by := runAll(t)
	res := by[tracer.T10]
	if res.Verdict != tracer.VerdictCarried {
		t.Errorf("verdict %q; the scripted upstream charges the reasoning item", res.Verdict)
	}
	with, without := res.Steps[0], res.Steps[1]
	if with.Usage.Input <= without.Usage.Input {
		t.Errorf("input %d vs %d", with.Usage.Input, without.Usage.Input)
	}
}

func TestCarriedHelperTruthTable(t *testing.T) {
	mk := func(acc, skip bool, in int) *tracer.StepResult {
		s := &tracer.StepResult{Accepted: acc, Skipped: skip}
		if in >= 0 {
			s.Usage = &tracer.Usage{Input: in}
		}
		return s
	}
	cases := []struct {
		name          string
		with, without *tracer.StepResult
		want          string
	}{
		{"more tokens with the item", mk(true, false, 200), mk(true, false, 100), tracer.VerdictCarried},
		{"equal tokens", mk(true, false, 100), mk(true, false, 100), tracer.VerdictAcceptedNotCarried},
		{"fewer tokens", mk(true, false, 90), mk(true, false, 100), tracer.VerdictAcceptedNotCarried},
		{"with rejected", mk(false, false, -1), mk(true, false, 100), tracer.VerdictRejected},
		{"without rejected", mk(true, false, 100), mk(false, false, -1), tracer.VerdictRejected},
		{"no usage", mk(true, false, -1), mk(true, false, 100), tracer.VerdictIncomplete},
		{"skipped", mk(true, true, 200), mk(true, false, 100), tracer.VerdictIncomplete},
		{"nil", nil, mk(true, false, 100), tracer.VerdictIncomplete},
	}
	for _, c := range cases {
		if got := tracer.Carried(c.with, c.without); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// TestAcceptedItemIsNotCountedAsCarried: an upstream that accepts the item
// without counting it must not read as carried.
func TestAcceptedItemIsNotCountedAsCarried(t *testing.T) {
	flat := func(n int, s seen) reply {
		rp := scripted(n, s)
		rp.body = strings.ReplaceAll(rp.body, `"input_tokens":140`, `"input_tokens":100`)
		return rp
	}
	r := newRig(t, true, flat)
	if _, err := r.runner.RunAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	res := r.runner.Session(tracer.T10)
	if len(res) != 2 || tracer.Carried(res[0], res[1]) != tracer.VerdictAcceptedNotCarried {
		t.Errorf("verdict %q", tracer.Carried(res[0], res[1]))
	}
}

func TestOrphanVariantsSendTheTwoShapes(t *testing.T) {
	r, by := runAll(t)
	a, b := bodyOf(t, r, 12), bodyOf(t, r, 13)
	if strings.Join(a.typ, ",") != "message,reasoning,message,message" || a.role[2] != "assistant" {
		t.Errorf("T-11a input: %v %v", a.typ, a.role)
	}
	if strings.Join(b.typ, ",") != "message,reasoning,message" || b.role[2] != "user" {
		t.Errorf("T-11b input: %v %v", b.typ, b.role)
	}
	for _, id := range []tracer.ID{tracer.T11a, tracer.T11b} {
		if !by[id].Steps[0].Accepted {
			t.Errorf("%s not recorded as accepted", id)
		}
	}
}

func TestOrphanRejectionRecordsOnlyStructuredFields(t *testing.T) {
	script := func(n int, s seen) reply {
		p, _ := readBody(s.body)
		if p.hasType("reasoning") && !p.hasType("function_call") && n > 5 {
			return reply{status: 400, header: http.Header{"Content-Type": {"application/json"}},
				body: `{"error":{"message":"SENTINEL-MESSAGE-TEXT should never be kept","type":"invalid_request_error","code":"orphan_reasoning","param":"input[1]"}}`}
		}
		return scripted(n, s)
	}
	r := newRig(t, true, script)
	all, err := r.runner.RunAll(context.Background())
	if err != nil {
		t.Fatalf("a 400 must be recorded, not end the run: %v", err)
	}
	var rejected int
	for _, res := range all {
		for _, s := range res.Steps {
			if !s.Accepted && s.Status == 400 {
				rejected++
				if s.Code != "orphan_reasoning" || s.Type != "invalid_request_error" || s.Param != "input[1]" {
					t.Errorf("%s: structured fields %q %q %q", res.ID, s.Code, s.Type, s.Param)
				}
			}
		}
	}
	if rejected == 0 {
		t.Fatal("the script never rejected")
	}
	rec, err := tracer.Record(all)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(rec, []byte("SENTINEL-MESSAGE-TEXT")) {
		t.Error("the upstream's message text reached the record")
	}
}

// ---- stop rules -----------------------------------------------------------------

func TestIdentityStopEndsTheRun(t *testing.T) {
	for name, rp := range map[string]reply{
		"403":              {status: 403, header: http.Header{"Content-Type": {"application/json"}}, body: `{"error":{"type":"forbidden","code":"denied"}}`},
		"client code":      {status: 400, header: http.Header{"Content-Type": {"application/json"}}, body: `{"error":{"type":"invalid_request_error","code":"unsupported_client"}}`},
		"originator param": {status: 400, header: http.Header{"Content-Type": {"application/json"}}, body: `{"error":{"type":"invalid_request_error","code":"bad","param":"originator"}}`},
	} {
		rp := rp
		r := newRig(t, true, func(int, seen) reply { return rp })
		all, err := r.runner.RunAll(context.Background())
		var stop *tracer.StopError
		if !errors.As(err, &stop) || stop.Reason != tracer.StopIdentity {
			t.Errorf("%s: err=%v, want a StopError", name, err)
			continue
		}
		if len(all) != 1 || len(r.rec.requests()) != 1 {
			t.Errorf("%s: the run went on after the stop (%d results, %d requests)", name, len(all), len(r.rec.requests()))
		}
		if _, err2 := r.runner.Run(context.Background(), tracer.T1); !errors.Is(err2, tracer.ErrStopped) {
			t.Errorf("%s: a stopped runner ran again: %v", name, err2)
		}
		if strings.Contains(stop.Error(), "SENTINEL") || !strings.Contains(stop.Error(), "stopped, not retrying") {
			t.Errorf("%s: stop text %q", name, stop.Error())
		}
	}
}

func TestOrdinaryRejectionDoesNotStop(t *testing.T) {
	r := newRig(t, true, func(n int, s seen) reply {
		if n == 1 {
			return reply{status: 429, header: http.Header{"Content-Type": {"application/json"}, "Retry-After": {"7"}}, body: `{"error":{"type":"rate_limit","code":"slow_down"}}`}
		}
		return scripted(n, s)
	})
	all, err := r.runner.RunAll(context.Background())
	if err != nil {
		t.Fatalf("err %v", err)
	}
	if len(all) != 12 || all[0].Steps[0].Accepted || all[0].Steps[0].Status != 429 {
		t.Errorf("the 429 was not recorded and passed over")
	}
	// Cases that replay the rejected capture are skipped, not guessed.
	t3 := r.runner.Session(tracer.T3)
	if len(t3) != 1 || !t3[0].Accepted {
		t.Errorf("T-3 should have run normally")
	}
}

func TestMissingCaptureSkipsReplayCasesWithAFixedWord(t *testing.T) {
	r := newRig(t, true, func(n int, s seen) reply {
		p, _ := readBody(s.body)
		if p.has("reasoning") && !p.hasType("function_call") {
			return reply{status: 500, header: http.Header{"Content-Type": {"application/json"}}, body: `{}`}
		}
		return scripted(n, s)
	})
	all, err := r.runner.RunAll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, res := range all {
		switch res.ID {
		case tracer.T4, tracer.T5, tracer.T6, tracer.T7, tracer.T11a, tracer.T11b:
			s := res.Steps[0]
			if !s.Skipped || s.Why == "" {
				t.Errorf("%s: skipped=%t why=%q", res.ID, s.Skipped, s.Why)
			}
		}
	}
	if len(r.rec.requests()) != 6 {
		t.Errorf("%d requests: replay cases should have sent nothing", len(r.rec.requests()))
	}
}

func TestCancellationEndsTheRun(t *testing.T) {
	r := newRig(t, true, scripted)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.runner.RunAll(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("err %v, want context.Canceled", err)
	}
}

func TestExpiredStoreEndsTheRunBeforeAnyRequest(t *testing.T) {
	token, acct := pinStore(t, "old", time.Now().Add(-time.Hour), true)
	r := newRigWith(t, token, acct, scripted)
	_, err := r.runner.RunAll(context.Background())
	if err == nil || len(r.rec.requests()) != 0 {
		t.Errorf("err=%v requests=%d: an expired login must stop the run with no request", err, len(r.rec.requests()))
	}
}

// ---- no leak ---------------------------------------------------------------------

func TestRecordHoldsNoCaptureTextOrCredential(t *testing.T) {
	r, _ := runAll(t)
	var all []*tracer.Result
	for _, id := range tracer.IDs() {
		all = append(all, &tracer.Result{ID: id, Title: tracer.Title(id), Steps: r.runner.Session(id)})
	}
	rec, err := tracer.Record(all)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"SENTINEL", r.token, r.acct, encPayload(), "QUJDREVG", "kilogram"} {
		if bytes.Contains(rec, []byte(bad)) {
			t.Errorf("the record holds %q", bad)
		}
	}
	if hits := gates.ContentScanBytes("record.json", rec); len(hits) != 0 {
		t.Errorf("the record has %d content-scan hits", len(hits))
	}
	var parsed map[string]any
	if json.Unmarshal(rec, &parsed) != nil {
		t.Error("the record is not JSON")
	}
	// The default string forms do not print a capture.
	s := r.runner.Session(tracer.T3)[0]
	for _, out := range []string{s.String(), strings.TrimSpace(fmt.Sprintf("%v %+v %#v %s", s, s, s, s))} {
		if strings.Contains(out, "SENTINEL") || strings.Contains(out, "QUJDREVG") {
			t.Error("a formatting verb printed capture text")
		}
	}
	// The response header names come through the production transport: every
	// step reports them (names only).
	for _, id := range tracer.IDs() {
		for _, st := range r.runner.Session(id) {
			if !st.HeaderNamesKnown || len(st.ResponseHeaderNames) == 0 {
				t.Errorf("%s/%s: header names not reported through the production transport", id, st.Label)
			}
		}
	}
}

// TestTurnStateHeaderIsReportedByPresenceOnly: a response that carries the
// turn-state header (and other headers with sentinel values) is recorded by name;
// no value reaches the step result, the record or any formatting verb
// (never echoed).
func TestTurnStateHeaderIsReportedByPresenceOnly(t *testing.T) {
	const sentinel = "SENTINEL-header-value-5e9c"
	name := gates.Join("X-Co", "dex-Turn-State")
	r := newRig(t, true, func(n int, s seen) reply {
		rp := scripted(n, s)
		rp.header = http.Header{name: {sentinel}, "X-Request-Id": {sentinel + "-req"}}
		return rp
	})
	res, err := r.runner.Run(context.Background(), tracer.T1)
	if err != nil {
		t.Fatal(err)
	}
	st := res.Steps[0]
	if !st.HeaderNamesKnown {
		t.Fatal("header names not known through the production transport")
	}
	found := false
	for _, n := range st.ResponseHeaderNames {
		if n == http.CanonicalHeaderKey(name) {
			found = true
		}
	}
	if !found {
		t.Errorf("the turn-state header was returned and is not named in %v", st.ResponseHeaderNames)
	}
	rec, err := tracer.Record([]*tracer.Result{res})
	if err != nil {
		t.Fatal(err)
	}
	for _, out := range []string{string(rec), fmt.Sprintf("%v %+v %#v", st, st, st)} {
		if strings.Contains(out, sentinel) {
			t.Error("a header value reached the record or a formatted result")
		}
	}
	if !bytes.Contains(rec, []byte(http.CanonicalHeaderKey(name))) {
		t.Error("the record does not carry the turn-state header name")
	}
}

// TestRawCapturesProjectWithParityAndNoSentinelLeft: The three halves meet. The
// tracer's raw capture goes through the projector with the tracer's own argument
// keys; the projection reads as the same neutral event sequence (parity) and
// holds none of the upstream's text.
func TestRawCapturesProjectWithParityAndNoSentinelLeft(t *testing.T) {
	r, _ := runAll(t)
	p := fp.New(fp.Config{ArgKeys: tracer.ArgKeys()})
	n := 0
	for _, id := range tracer.IDs() {
		for _, s := range r.runner.Session(id) {
			if !bytes.Contains(s.Raw(), []byte("SENTINEL-")) && s.OutputItemTypes[0] != "function_call" {
				t.Fatalf("%s: the raw capture is not the upstream's bytes", id)
			}
			res, err := p.Project(s.Raw())
			if err != nil {
				t.Fatalf("%s/%s: %v", id, s.Label, err)
			}
			for _, bad := range []string{"SENTINEL-", encPayload(), "kilogram"} {
				if bytes.Contains(res.Fixture, []byte(bad)) {
					t.Errorf("%s/%s: %q survived projection", id, s.Label, bad)
				}
			}
			ex, err := extract.Extract(res.Fixture)
			if err != nil {
				t.Fatalf("%s/%s: extract: %v", id, s.Label, err)
			}
			if d := extract.Parity(s.Neutral, ex.Events); len(d) != 0 {
				t.Errorf("%s/%s: parity differences: %v", id, s.Label, d)
			}
			if hits := gates.ContentScanBytes("fixture", res.Fixture); len(hits) != 0 {
				t.Errorf("%s/%s: artifact scan hit", id, s.Label)
			}
			n++
		}
	}
	if n != 14 {
		t.Errorf("projected %d captures, want 14", n)
	}
}

func TestNewRunnerNeedsAModelAndAnOpener(t *testing.T) {
	r := newRig(t, true, scripted)
	_ = r
	if _, err := tracer.NewRunner(tracer.Config{}, nil); !errors.Is(err, tracer.ErrNoModel) {
		t.Errorf("err %v, want ErrNoModel", err)
	}
	if _, err := tracer.NewRunner(tracer.Config{Model: "m"}, nil); err == nil {
		t.Error("a nil opener was accepted")
	}
	if got := tracer.ArgKeys(); len(got) != 6 {
		t.Errorf("ArgKeys %v", got)
	}
}
