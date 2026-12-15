//go:build live

package livetracer

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/internal/codexstore"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/tracer"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/transport"
)

// The proofs of ping body B in the ping phase. Body B is sent only when the plain
// pings are done with no stop set and none was accepted, once per id whose plain
// ping ended in a protocol refusal, in list order, never retried; every stop rule
// applies to it unchanged; an accepted B with no accepted plain ping ends the run
// after the ping phase (stop lite_body). Every request goes to a scripted
// stand-in opener; nothing is sent. An accepted ping needs a transport stream,
// which cannot be built outside the transport package, so an accepted ping is
// injected (liveDeps.ping and liveDeps.pingLite); the decision logic around it is
// the real code.

// acceptOnlyLite is acceptOnly for the second-arrangement ping.
func acceptOnlyLite(ids ...string) func(context.Context, *countingOpener, string) (pingRec, error) {
	return func(ctx context.Context, op *countingOpener, model string) (pingRec, error) {
		for _, id := range ids {
			if id == model {
				return pingRec{Model: model, Accepted: true, Events: 3, Body: liveBodyB}, nil
			}
		}
		return livePingLite(ctx, op, model)
	}
}

// liteReply answers by the body and the open number: plain opens by plain(n),
// body B opens by lite(model, n).
func liteReply(plain func(model string, n int) error, lite func(model string, n int) error) func(string, bool, int) error {
	return func(model string, isLite bool, n int) error {
		if isLite {
			return lite(model, n)
		}
		return plain(model, n)
	}
}

func protoReply() error { return refusalStub(302, "html", "Location") }

// allPlainRefused makes every plain ping a protocol refusal.
func allPlainRefused(model string, n int) error { return protoReply() }

func modelsOf(r pingRun, lite bool) []string {
	var out []string
	for i, m := range r.seen {
		if r.lites[i] == lite {
			out = append(out, m)
		}
	}
	return out
}

func sameList(a, b []string) bool { return sameStrings(a, b) }

// allModels is a copy of the list (the list itself is never sliced).
func allModels() []string {
	var out []string
	for _, m := range liveModels {
		out = append(out, m)
	}
	return out
}

// The trigger, the order and the count.
func TestProofLiteTriggerOrderAndCount(t *testing.T) {
	// all four plain pings refused by protocol: B for every id, in list order, once
	// each; at most 8 opens; no tracer case.
	refused := func(model string, n int) error { return protoReply() }
	r := runPingsWith(t, "lt1", &scriptOpener{replyB: liteReply(allPlainRefused, refused)}, 0, nil, nil)
	if got := modelsOf(r, true); !sameList(got, allModels()) {
		t.Errorf("body B went to %v, want every id once in list order", got)
	}
	if got := modelsOf(r, false); !sameList(got, allModels()) {
		t.Errorf("body A went to %v", got)
	}
	if len(r.seen) != 8 || r.opens != 8 || len(r.out.Results) != 0 || r.out.Stop != stopNoModel || r.out.LiteBody {
		t.Errorf("%d opens (counter %d), %d cases, stop %q, lite %t: want 8, 0 cases, no_model", len(r.seen), r.opens, len(r.out.Results), r.out.Stop, r.out.LiteBody)
	}
	for i := 0; i < 4; i++ {
		if r.lites[i] || !r.lites[4+i] {
			t.Errorf("open %d: the plain pings come first, then the B pings", i+1)
		}
		if r.out.Pings[i].Body != liveBodyA || r.out.Pings[4+i].Body != liveBodyB {
			t.Errorf("ping %d carries the wrong body token", i+1)
		}
	}
	// no B for an id whose plain ping was model_not_found or a counted failure; the
	// counted failure still counts: luna protocol, terra model_not_found, sol a 500,
	// astra protocol, then B for luna and astra only.
	plain := func(model string, n int) error {
		switch model {
		case liveModels[0], liveModels[3]:
			return protoReply()
		case liveModels[1]:
			return modelNotFound()
		}
		return serverError()
	}
	r2 := runPingsWith(t, "lt2", &scriptOpener{replyB: liteReply(plain, func(string, int) error { return modelNotFound() })}, 0, nil, nil)
	if got := modelsOf(r2, true); !sameList(got, []string{liveModels[0], liveModels[3]}) {
		t.Errorf("body B went to %v, want luna and astra only", got)
	}
	if len(r2.seen) != 6 || r2.out.Stop != stopNoModel {
		t.Errorf("%d opens, stop %q: want 6 and no_model", len(r2.seen), r2.out.Stop)
	}
	// no B at all when any plain ping was accepted, whatever the others were: the
	// tracer runs on the plain body.
	r3 := runPingsWith(t, "lt3", &scriptOpener{replyB: liteReply(allPlainRefused, allPlainRefused)}, 0, acceptOnly(liveModels[2]), nil)
	if got := modelsOf(r3, true); len(got) != 0 {
		t.Errorf("body B was sent although a plain ping was accepted: %v", got)
	}
	if r3.out.Chosen != liveModels[2] {
		t.Errorf("chosen %q, want the accepted plain id", r3.out.Chosen)
	}
	for _, l := range r3.lines {
		if strings.Contains(l, "body=b") {
			t.Errorf("a body=b line when no B was sent: %q", l)
		}
	}
	if len(r3.out.Results) == 0 {
		t.Error("the tracer did not run on the accepted plain ping")
	}
	// the accepted id is the last: the three refused ones and the tracer's own
	// requests make up the opens, and no tracer request carries body B.
	for i, isLite := range r3.lites {
		if isLite {
			t.Errorf("open %d carries body B", i+1)
		}
	}
}

// The opens in each outcome stay inside the expected count.
func TestProofLiteOpensPerOutcome(t *testing.T) {
	// no plain ping accepted: at most 4 + 4
	r := runPingsWith(t, "lo1", &scriptOpener{replyB: liteReply(allPlainRefused, allPlainRefused)}, 0, nil, nil)
	if len(r.seen) > 8 {
		t.Errorf("%d opens with no plain ping accepted, want at most 8", len(r.seen))
	}
	// a plain ping accepted: 4 pings (one injected, no open) + the tracer's own, at
	// most 18; the ceiling constants are 18 and 19
	if liveMaxOpens != 18 || liveDNSCeiling != 19 {
		t.Errorf("ceiling %d, dns ceiling %d: want 18 and 19", liveMaxOpens, liveDNSCeiling)
	}
	r2 := runPingsWith(t, "lo2", &scriptOpener{replyB: liteReply(allPlainRefused, allPlainRefused)}, 0, acceptOnly(liveModels[0]), nil)
	if r2.opens > 18 {
		t.Errorf("%d opens with a plain ping accepted, want at most 18", r2.opens)
	}
}

// An accepted B with no accepted plain ping ends the run after the ping phase.
func TestProofLiteBodyAcceptedStopsTheRun(t *testing.T) {
	terra := liveModels[1]
	op := &scriptOpener{replyB: liteReply(allPlainRefused, allPlainRefused)}
	r := runPingsWith(t, "lb1", op, 0, nil, acceptOnlyLite(terra))
	if r.out.Stop != stopLiteBody || !r.out.LiteBody || r.out.Chosen != "" {
		t.Fatalf("stop %q lite %t chosen %q: want lite_body, no chosen model", r.out.Stop, r.out.LiteBody, r.out.Chosen)
	}
	if len(r.out.Results) != 0 {
		t.Errorf("%d tracer cases ran after a B-only acceptance", len(r.out.Results))
	}
	// all eligible B pings are sent even after one is accepted: luna, sol and astra
	// are sent for real, terra's accepted ping is the injected one (no open).
	if got := modelsOf(r, true); !sameList(got, []string{liveModels[0], liveModels[2], liveModels[3]}) {
		t.Errorf("body B went to %v after an accepted B", got)
	}
	if len(r.seen) != 7 {
		t.Errorf("%d opens, want 4 plain + 3 B (the accepted one is injected)", len(r.seen))
	}
	if !r.has("live: stopped lite_body") || !r.has("live: ping "+terra+" accepted=true status=0 class=none events=3 body=b") {
		t.Errorf("the stopped line or the accepted B ping line is missing: %v", r.lines)
	}
	if r.has("live: model " + terra) {
		t.Error("a model was chosen from a B ping")
	}
	// the run reports the failure to the test (exit non-zero): a stop is a failure
	if r.out.Stop == "" {
		t.Error("no stop")
	}
	// no request after the ping phase: the last open of the scripted opener is the
	// last B ping, and the counter agrees
	if r.opens != 7 {
		t.Errorf("the counter is %d, want 7", r.opens)
	}
	// the record keeps the body token per ping and per open
	rec, _ := readRecord(t, r)
	if len(rec.Pings) != 8 || rec.Chosen != "" {
		t.Errorf("%d ping records, chosen %q", len(rec.Pings), rec.Chosen)
	}
	for i, p := range rec.Pings {
		want := liveBodyA
		if i >= 4 {
			want = liveBodyB
		}
		if p.Body != want {
			t.Errorf("ping record %d has body %q, want %q", i+1, p.Body, want)
		}
	}
	for i, o := range rec.Opens {
		want := liveBodyA
		if i >= 4 {
			want = liveBodyB
		}
		if o.Body != want {
			t.Errorf("open record %d has body %q, want %q", i+1, o.Body, want)
		}
	}
}

// Every stop rule applies to a B ping unchanged.
func TestProofLiteStopRules(t *testing.T) {
	// the plain pings are the first four opens, all protocol refusals; liteN
	// answers the B pings by their position (1 to 4).
	run := func(tag string, liteN func(n int) error) pingRun {
		reply := func(model string, isLite bool, n int) error {
			if !isLite {
				return protoReply()
			}
			return liteN(n - 4)
		}
		return runPingsWith(t, tag, &scriptOpener{replyB: reply}, 0, nil, nil)
	}
	for _, c := range []struct {
		name  string
		liteN func(n int) error
		stop  string
		opens int
	}{
		{"a 403 on a B ping stops identity", func(int) error { return &transport.StatusError{Status: 403} }, stopIdentity, 5},
		{"a client-naming field on a B ping stops identity", func(int) error { return &transport.StatusError{Status: 400, Code: "bad_client"} }, stopIdentity, 5},
		{"a 429 on a B ping stops rate_limited", func(int) error { return &transport.StatusError{Status: 429} }, stopRateLimited, 5},
		{"a store error on a B ping stops store", func(int) error { return codexstore.ErrStoreExpired }, stopStore, 5},
		{"two counted B failures stop consecutive_failures", func(int) error {
			return &transport.StatusError{Status: 400, Code: "invalid_request_error", Type: "invalid_request_error", Param: "tool_choice"}
		}, stopConsecutive, 6},
		{"model_not_found and protocol on B pings neither count nor reset", func(n int) error {
			if n%2 == 1 {
				return modelNotFound()
			}
			return protoReply()
		}, stopNoModel, 8},
		{"a counted failure, then model_not_found, then a counted failure stops on the third B", func(n int) error {
			if n == 2 {
				return modelNotFound()
			}
			return serverError()
		}, stopConsecutive, 7},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := run("ls", c.liteN)
			if r.out.Stop != c.stop || len(r.seen) != c.opens {
				t.Fatalf("stop %q after %d opens, want %q after %d", r.out.Stop, len(r.seen), c.stop, c.opens)
			}
			if len(r.out.Results) != 0 {
				t.Error("a tracer case ran")
			}
			if c.stop == stopIdentity || c.stop == stopRateLimited || c.stop == stopStore {
				lites := 0
				for _, p := range r.out.Pings {
					if p.Body == liveBodyB {
						lites++
					}
				}
				if lites != 1 {
					t.Errorf("%d body B pings were attempted, want exactly the one that stopped the run", lites)
				}
			}
		})
	}
	// B failures share the two-failures counter with the plain pings: a counted
	// plain failure before the B phase counts with the first counted B failure.
	plain := func(model string, n int) error {
		if model == liveModels[1] {
			return serverError() // one counted failure
		}
		return protoReply()
	}
	r := runPingsWith(t, "ls2", &scriptOpener{replyB: liteReply(plain, func(string, int) error { return serverError() })}, 0, nil, nil)
	if r.out.Stop != stopConsecutive || len(r.seen) != 5 {
		t.Errorf("stop %q after %d opens: want consecutive_failures on the first B ping (one plain failure plus one B failure)", r.out.Stop, len(r.seen))
	}
	// B is never sent after a stop in the plain phase
	for _, c := range []struct {
		name  string
		plain func(model string, n int) error
		stop  string
	}{
		{"429 in the plain phase", func(m string, n int) error {
			if n == 2 {
				return &transport.StatusError{Status: 429}
			}
			return protoReply()
		}, stopRateLimited},
		{"403 in the plain phase", func(m string, n int) error {
			if n == 3 {
				return &transport.StatusError{Status: 403}
			}
			return protoReply()
		}, stopIdentity},
		{"two counted failures in the plain phase", func(m string, n int) error { return serverError() }, stopConsecutive},
		{"store error in the plain phase", func(m string, n int) error {
			if n == 4 {
				return codexstore.ErrStoreInvalid
			}
			return protoReply()
		}, stopStore},
	} {
		r := runPingsWith(t, "ls3", &scriptOpener{replyB: liteReply(c.plain, c.plain)}, 0, nil, nil)
		if r.out.Stop != c.stop {
			t.Errorf("%s: stop %q, want %q", c.name, r.out.Stop, c.stop)
		}
		if got := modelsOf(r, true); len(got) != 0 {
			t.Errorf("%s: body B was sent after a stop: %v", c.name, got)
		}
		// not even attempted: no body B ping record exists, whatever the opener would do
		for _, p := range r.out.Pings {
			if p.Body == liveBodyB {
				t.Errorf("%s: a body B ping was attempted after a stop", c.name)
			}
		}
	}
	// the ceiling is the one shared counter: with the counter preset so that the
	// four plain pings take it to the ceiling, the first B ping is refused by the
	// wrapper.
	r4 := runPingsWith(t, "ls4", &scriptOpener{replyB: liteReply(allPlainRefused, allPlainRefused)}, liveMaxOpens-4, nil, nil)
	if r4.out.Stop != stopCeiling || len(r4.seen) != 4 || len(modelsOf(r4, true)) != 0 {
		t.Errorf("stop %q after %d opens: want the ceiling stop before any B ping reaches the transport", r4.out.Stop, len(r4.seen))
	}
}

// The bytes the opener actually receives for a B ping.
func TestProofLiteBodyBytesReceivedByTheOpener(t *testing.T) {
	r := runPingsWith(t, "lbody", &scriptOpener{replyB: liteReply(allPlainRefused, allPlainRefused)}, 0, nil, nil)
	if len(r.bodies) != 8 {
		t.Fatalf("%d bodies", len(r.bodies))
	}
	for i, id := range liveModels {
		got := r.bodies[4+i]
		want, err := tracer.PingBodyLite(id)
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s: the bytes received are not the body function's bytes", id)
		}
		// keys and values compared recursively against an independent tree
		var dec any
		if err := json.Unmarshal(got, &dec); err != nil {
			t.Fatal(err)
		}
		msg := func(role, text string) map[string]any {
			return map[string]any{"type": "message", "role": role, "content": []any{map[string]any{"type": "input_text", "text": text}}}
		}
		tree := map[string]any{
			"model": id, "stream": true,
			"input":               []any{msg("developer", "Answer in one short sentence."), msg("user", "hello")},
			"tool_choice":         "auto",
			"parallel_tool_calls": false,
			"reasoning":           map[string]any{"effort": "low", "summary": "auto"},
			"store":               false,
			"include":             []any{"reasoning.encrypted_content"},
		}
		a, _ := json.Marshal(dec)
		b, _ := json.Marshal(tree)
		if !bytes.Equal(a, b) {
			t.Errorf("%s: the body received differs from the pinned tree", id)
		}
		var top map[string]json.RawMessage
		_ = json.Unmarshal(got, &top)
		if len(top) != 8 {
			t.Errorf("%s: %d top-level keys, want 8", id, len(top))
		}
		for _, banned := range []string{"instructions", "tools", "metadata", "user", "service_tier", "prompt_cache_key", "client_metadata"} {
			if _, has := top[banned]; has {
				t.Errorf("%s: the key %q is present", id, banned)
			}
		}
		if strings.Contains(string(got), "additional_tools") || strings.Contains(string(got), "namespace") {
			t.Errorf("%s: a tool item is present", id)
		}
		// the plain body for the same id differs and holds an instructions key
		if bytes.Equal(r.bodies[i], got) || !strings.Contains(string(r.bodies[i]), `"instructions"`) {
			t.Errorf("%s: the plain ping is not the T-1 body", id)
		}
	}
}

// The records and the terminal for B pings: the body token everywhere, nothing else.
func TestProofLiteRecordAndTerminalCarryTheBodyToken(t *testing.T) {
	r := runPingsWith(t, "lrec", &scriptOpener{replyB: liteReply(allPlainRefused, func(model string, n int) error {
		return refusalStub(200, "json", "Content-Type", "X-Trace")
	})}, 0, nil, nil)
	for i, id := range liveModels {
		a := "live: ping " + id + " accepted=false status=302 class=upstream_protocol events=0 body=a"
		b := "live: ping " + id + " accepted=false status=200 class=upstream_protocol events=0 body=b"
		if !r.has(a) || !r.has(b) {
			t.Errorf("%s: a ping line is missing: %v", id, r.lines)
		}
		if i == 0 && (!r.has("live: protocol ping status=302 media=html names=1 body=a") || !r.has("live: protocol ping status=200 media=json names=2 body=b")) {
			t.Errorf("the protocol lines carry no body token: %v", r.lines)
		}
	}
	for _, l := range r.lines {
		if strings.Contains(l, "X-Trace") || strings.Contains(l, "Location") {
			t.Errorf("a header name reached the terminal: %q", l)
		}
	}
	rec, raw := readRecord(t, r)
	if !strings.Contains(string(raw), `"body": "b"`) || !strings.Contains(string(raw), `"body": "a"`) {
		t.Error("the archive lacks the body token")
	}
	if len(rec.Pings) != 8 || r.out.Pings[4].Media != "json" || len(r.out.Pings[4].HeaderNames) != 2 {
		t.Errorf("the B ping records lost their protocol facts: %+v", r.out.Pings[4])
	}
	// the token set is closed
	for _, bad := range []string{"", "A", "ab", "c", "a "} {
		if liveBody(bad) != "x" {
			t.Errorf("liveBody(%q) is not x", bad)
		}
	}
	if liveBody("a") != "a" || liveBody("b") != "b" {
		t.Error("liveBody changed a closed value")
	}
}

// The trigger for body B is the typed kind, not the recorded facts. Two runs
// whose refusals differ only in status, media and names make the same B pings;
// and a refusal that is not a protocol kind (whatever its class string) gets no
// B.
func TestProofLiteTriggerIsTheKindNotTheFacts(t *testing.T) {
	a := runPingsWith(t, "ltk1", &scriptOpener{replyB: liteReply(func(string, int) error { return refusalStub(302, "html", "Location") }, allPlainRefused)}, 0, nil, nil)
	b := runPingsWith(t, "ltk2", &scriptOpener{replyB: liteReply(func(string, int) error { return refusalStub(99999, "garbage", "bad name") }, allPlainRefused)}, 0, nil, nil)
	if len(a.seen) != 8 || len(b.seen) != 8 || a.out.Stop != b.out.Stop {
		t.Fatalf("the B pings depend on the protocol facts: %d/%q vs %d/%q", len(a.seen), a.out.Stop, len(b.seen), b.out.Stop)
	}
	timeoutWithProtocolClass := func(string, int) error {
		return &protoStub{kind: transport.KindTimeout, status: 302, media: "html", class: "upstream_protocol"}
	}
	c := runPingsWith(t, "ltk3", &scriptOpener{replyB: liteReply(timeoutWithProtocolClass, allPlainRefused)}, 0, nil, nil)
	if got := modelsOf(c, true); len(got) != 0 {
		t.Errorf("a non-protocol kind with the protocol class string got body B: %v", got)
	}
}
