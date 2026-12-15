//go:build live

package livetracer

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/internal/codexstore"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/transport"
)

// The proofs of the protocol-refusal diagnostics. A protocol refusal is recorded
// in the ping phase, is not a stop there and neither counts toward nor resets the
// two-failures rule; every other stop applies unchanged; the facts it carries are
// re-validated here and feed no decision. Every request goes to a scripted
// stand-in opener; nothing is sent.

// protoStub is a stand-in for the transport's protocol refusal. It satisfies the
// accessor interface with whatever it is given, so hostile values can reach the
// boundary. The ping rule reads its Kind, never its class string.
type protoStub struct {
	kind   transport.Kind
	status int
	media  string
	names  []string
	class  string
}

func (e *protoStub) Error() string          { return "stub: refused" }
func (e *protoStub) ErrorClass() string     { return e.class }
func (e *protoStub) Kind() transport.Kind   { return e.kind }
func (e *protoStub) Status() int            { return e.status }
func (e *protoStub) Media() transport.Media { return transport.Media(e.media) }
func (e *protoStub) HeaderNames() []string  { return append([]string(nil), e.names...) }

func refusalStub(status int, media string, names ...string) error {
	return &protoStub{kind: transport.KindProtocol, status: status, media: media, names: names, class: "upstream_protocol"}
}

func serverError() error {
	return &transport.StatusError{Status: 500, Code: "upstream_error", Type: "server_error"}
}

// seq answers the nth open with the nth function of fs (the last one repeats).
func seq(fs ...func() error) func(string, int) error {
	return func(_ string, n int) error {
		i := n - 1
		if i >= len(fs) {
			i = len(fs) - 1
		}
		return fs[i]()
	}
}

func fn(err error) func() error { return func() error { return err } }

// sameStrings reports whether a and b hold the same elements in the same order
// (nil and empty are the same).
func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// lcg is a small deterministic generator, so the property test needs no random
// package: the same sequence on every run.
type lcg struct{ s uint64 }

func (g *lcg) intn(n int) int {
	g.s = g.s*6364136223846793005 + 1442695040888963407
	return int((g.s >> 33) % uint64(n))
}

func readRecord(t *testing.T, r pingRun) (liveRecord, []byte) {
	t.Helper()
	for _, rel := range r.out.Archived {
		if strings.HasSuffix(rel, "_tracer_record.json") {
			b, err := os.ReadFile(filepath.Join(r.root, filepath.FromSlash(rel)))
			if err != nil {
				t.Fatal(err)
			}
			var rec liveRecord
			if err := json.Unmarshal(b, &rec); err != nil {
				t.Fatal(err)
			}
			return rec, b
		}
	}
	t.Fatal("no tracer record was archived")
	return liveRecord{}, nil
}

// Four protocol refusals of the plain pings give four more opens (the
// second-arrangement pings, which the same stand-in refuses the same way) and the
// no_model stop, with the facts in the ping records, the per-open records and the
// terminal lines.
func TestProofProtocolFourRefusalsGiveNoModel(t *testing.T) {
	r := runPings(t, "four-refusals", seq(
		fn(refusalStub(302, "html", "Content-Type", "Location")),
		fn(refusalStub(200, "json", "Content-Type")),
		fn(refusalStub(200, "none")),
		fn(refusalStub(204, "event_stream", "A", "B", "C")),
	), nil)
	if r.out.Stop != stopNoModel || len(r.seen) != 8 || len(r.out.Pings) != 8 || len(r.out.Results) != 0 {
		t.Fatalf("stop %q, %d opens, %d pings, %d cases: want no_model after the four plain and the four second-arrangement pings", r.out.Stop, len(r.seen), len(r.out.Pings), len(r.out.Results))
	}
	want := []struct {
		status int
		media  string
		names  int
	}{{302, "html", 2}, {200, "json", 1}, {200, "none", 0}, {204, "event_stream", 3}}
	rec, _ := readRecord(t, r)
	for i, w := range want {
		p := r.out.Pings[i]
		if p.Accepted || p.Status != w.status || p.Media != w.media || len(p.HeaderNames) != w.names || p.Class != "upstream_protocol" {
			t.Errorf("ping %d: %+v", i+1, p)
		}
		o := rec.Opens[i]
		if o.Status != w.status || o.Media != w.media || len(o.HeaderNames) != w.names || o.Class != "upstream_protocol" {
			t.Errorf("open %d: %+v", i+1, o)
		}
		line := fmt.Sprintf("live: protocol ping status=%d media=%s names=%d body=a", w.status, w.media, w.names)
		if !r.has(line) {
			t.Errorf("a protocol line is missing: %q", line)
		}
	}
	for _, l := range r.lines {
		if strings.Contains(l, "Location") || strings.Contains(l, "Content-Type") {
			t.Errorf("a header name reached the terminal: %q", l)
		}
	}
}

// The ordering of the other stops is unchanged by a protocol refusal.
func TestProofProtocolPingStopPrecedence(t *testing.T) {
	proto := fn(refusalStub(302, "html", "Location"))
	for _, c := range []struct {
		name  string
		reply func(string, int) error
		stop  string
		opens int
	}{
		{"protocol, 500, protocol, 500 stops after four", seq(proto, fn(serverError()), proto, fn(serverError())), stopConsecutive, 4},
		{"500, protocol, 500 stops on the third: the refusal neither counts nor resets", seq(fn(serverError()), proto, fn(serverError())), stopConsecutive, 3},
		{"protocol then 429 stops rate_limited", seq(proto, fn(&transport.StatusError{Status: 429, Code: "rate_limit_exceeded"})), stopRateLimited, 2},
		{"protocol then a store error stops store", seq(proto, fn(codexstore.ErrStoreExpired)), stopStore, 2},
		{"protocol then a 403 stops identity", seq(proto, fn(&transport.StatusError{Status: 403})), stopIdentity, 2},
		{"a 403 first stops identity at once", seq(fn(&transport.StatusError{Status: 403})), stopIdentity, 1},
		{"protocol then a client-naming field stops identity", seq(proto, fn(&transport.StatusError{Status: 400, Code: "bad_client"})), stopIdentity, 2},
		{"protocol and model refusals mixed: no counting (the two protocol ids get a second-arrangement ping)", seq(proto, fn(modelNotFound()), proto, fn(modelNotFound())), stopNoModel, 6},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := runPings(t, "prec", c.reply, nil)
			if r.out.Stop != c.stop || len(r.seen) != c.opens {
				t.Fatalf("stop %q after %d opens, want %q after %d", r.out.Stop, len(r.seen), c.stop, c.opens)
			}
		})
	}
}

// The kind is tested, never the class string.
func TestProofProtocolPingTestsTheKindNotTheClass(t *testing.T) {
	// A timeout kind that carries the protocol class string is an ordinary failure.
	r := runPings(t, "kindA", seq(fn(&protoStub{kind: transport.KindTimeout, status: 302, media: "html", class: "upstream_protocol"})), nil)
	if r.out.Stop != stopConsecutive || len(r.seen) != 2 {
		t.Fatalf("stop %q after %d opens: a non-protocol kind with the protocol class string must count", r.out.Stop, len(r.seen))
	}
	// A protocol kind that carries another class string is still a protocol refusal.
	r2 := runPings(t, "kindB", seq(fn(&protoStub{kind: transport.KindProtocol, status: 302, media: "html", class: "something_else"})), nil)
	if r2.out.Stop != stopNoModel || len(r2.seen) != 8 {
		t.Fatalf("stop %q after %d opens: a protocol kind must not count", r2.out.Stop, len(r2.seen))
	}
}

// Outside the ping phase a protocol refusal is an ordinary failure. Unit level,
// and through the whole composition (phase 2).
func TestProofProtocolOutsidePingPhaseCounts(t *testing.T) {
	var ctr atomic.Int64
	stub := &stubOpener{err: func(int64) error { return refusalStub(302, "html", "Location") }}
	o := newCountingOpener(stub, liveMaxOpens, &ctr, nil)
	o.setPinging(false)
	_, _ = o.Open(context.Background(), nil)
	if o.stopped() != "" {
		t.Fatal("one protocol refusal must not stop")
	}
	_, _ = o.Open(context.Background(), nil)
	if o.stopped() != stopConsecutive {
		t.Fatalf("two protocol refusals outside the ping phase stopped %q, want consecutive_failures", o.stopped())
	}
	// In the ping phase the same two do not.
	var ctr2 atomic.Int64
	o2 := newCountingOpener(&stubOpener{err: func(int64) error { return refusalStub(302, "html") }}, liveMaxOpens, &ctr2, nil)
	o2.setPinging(true)
	_, _ = o2.Open(context.Background(), nil)
	_, _ = o2.Open(context.Background(), nil)
	if o2.stopped() != "" {
		t.Fatalf("two protocol refusals in the ping phase stopped %q", o2.stopped())
	}

	// Through runLive: luna is accepted (injected), the other pings are refused by
	// protocol, then every tracer-phase request is refused by protocol: phase 2 counts.
	luna := liveModels[0]
	r := runPings(t, "phase2", seq(fn(refusalStub(302, "html", "Location", "Set-Cookie"))), acceptOnly(luna))
	if r.out.Chosen != luna || r.out.Stop != stopConsecutive || len(r.seen) != 5 {
		t.Fatalf("chosen %q stop %q after %d opens, want luna, consecutive_failures after 3 pings + 2 tracer opens", r.out.Chosen, r.out.Stop, len(r.seen))
	}
	steps := 0
	for _, c := range r.out.Results {
		for _, sr := range c.Steps {
			steps++
			if sr.Media != "html" || sr.Status != 302 || len(sr.HeaderNames) != 2 {
				t.Errorf("a phase-2 step lost its protocol facts (the halted one is restored from the opener): %+v", sr)
			}
		}
	}
	if steps != 2 {
		t.Fatalf("%d steps, want 2", steps)
	}
	n := 0
	for _, l := range r.lines {
		if l == "live: protocol step status=302 media=html names=2 body=a" {
			n++
		}
	}
	if n != 2 {
		t.Errorf("%d protocol step lines, want 2", n)
	}
}

// The model refusal is exact (status 400 or 404 AND code model_not_found), and
// only in the ping phase.
func TestProofModelRefusalIsExact(t *testing.T) {
	run := func(pinging bool, err error) *countingOpener {
		var ctr atomic.Int64
		o := newCountingOpener(&stubOpener{err: func(int64) error { return err }}, liveMaxOpens, &ctr, nil)
		o.setPinging(pinging)
		_, _ = o.Open(context.Background(), nil)
		_, _ = o.Open(context.Background(), nil)
		return o
	}
	for _, c := range []struct {
		name string
		err  error
		want string // the stop after two identical failures in the ping phase
	}{
		{"400 model_not_found is not counted", &transport.StatusError{Status: 400, Code: "model_not_found"}, ""},
		{"404 model_not_found is not counted", &transport.StatusError{Status: 404, Code: "model_not_found"}, ""},
		{"500 model_not_found counts", &transport.StatusError{Status: 500, Code: "model_not_found"}, stopConsecutive},
		{"422 model_not_found counts", &transport.StatusError{Status: 422, Code: "model_not_found"}, stopConsecutive},
		{"400 with another code counts", &transport.StatusError{Status: 400, Code: "model_not_found_x"}, stopConsecutive},
		{"400 with no code counts", &transport.StatusError{Status: 400}, stopConsecutive},
		{"400 with the code in the type only counts", &transport.StatusError{Status: 400, Type: "model_not_found"}, stopConsecutive},
		{"403 with model_not_found is the identity stop", &transport.StatusError{Status: 403, Code: "model_not_found"}, stopIdentity},
		{"429 with model_not_found is the rate stop", &transport.StatusError{Status: 429, Code: "model_not_found"}, stopRateLimited},
	} {
		if got := run(true, c.err).stopped(); got != c.want {
			t.Errorf("%s: stop %q, want %q", c.name, got, c.want)
		}
	}
	// With the ping phase off (phase 2) the same refusal counts.
	if got := run(false, &transport.StatusError{Status: 400, Code: "model_not_found"}).stopped(); got != stopConsecutive {
		t.Errorf("a model refusal outside the ping phase gave stop %q, want consecutive_failures", got)
	}
}

// Hostile values from a stand-in are re-validated, the terminal line is the
// closed one, and the archive holds only the closed key set and charset.
func TestProofProtocolBoundaryAndArchive(t *testing.T) {
	const marker = "SENTINEL-hostile-9f3c"
	r := runPings(t, "hostile", seq(
		fn(refusalStub(99999, "text/html; charset="+marker, "Bad Name "+marker, "ok-name", strings.Repeat("N", 70))),
		fn(refusalStub(-4, "", "X-"+marker+"\n")),
		fn(refusalStub(302, "HTML")),
		fn(refusalStub(600, "none", "A")),
	), nil)
	want := []struct {
		status int
		media  string
		names  []string
	}{{0, "other", []string{"ok-name", "(other)"}}, {0, "other", []string{"(other)"}}, {302, "other", nil}, {0, "none", []string{"A"}}}
	rec, raw := readRecord(t, r)
	for i, w := range want {
		p, o := r.out.Pings[i], rec.Opens[i]
		if p.Status != w.status || p.Media != w.media || !sameStrings(p.HeaderNames, w.names) {
			t.Errorf("ping %d: %+v", i+1, p)
		}
		if o.Status != w.status || o.Media != w.media || !sameStrings(o.HeaderNames, w.names) {
			t.Errorf("open %d: %+v", i+1, o)
		}
	}
	for _, l := range r.lines {
		if strings.Contains(l, "SENTINEL") || strings.Contains(l, "ok-name") {
			t.Errorf("hostile or name text reached the terminal: %q", l)
		}
	}
	if !r.has("live: protocol ping status=0 media=other names=2 body=a") || !r.has("live: protocol ping status=302 media=other names=0 body=a") {
		t.Errorf("the protocol lines are not the bounded ones: %v", r.lines)
	}
	if strings.Contains(string(raw), "SENTINEL") {
		t.Error("hostile text reached the archive")
	}
	// The archive's key set and string charset are closed.
	allowed := map[string]bool{
		"record_version": true, "pings": true, "chosen_model": true, "opens": true, "tracer": true,
		"model": true, "accepted": true, "status": true, "error_code": true, "error_type": true, "error_class": true,
		"events": true, "media": true, "header_names": true, "open": true, "cases": true, "body": true,
	}
	charset := regexp.MustCompile(`^[A-Za-z0-9_.()\- ]{0,64}$`)
	var walk func(v any, path string)
	walk = func(v any, path string) {
		switch x := v.(type) {
		case map[string]any:
			for k, val := range x {
				if !allowed[k] {
					t.Errorf("a key outside the closed set: %s.%s", path, k)
				}
				walk(val, path+"."+k)
			}
		case []any:
			for _, e := range x {
				walk(e, path+"[]")
			}
		case string:
			if !charset.MatchString(x) {
				t.Errorf("a string outside the closed charset at %s", path)
			}
		}
	}
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	walk(doc, "$")
}

// The recorded facts feed no decision. Two runs that differ only in status,
// media and names make the same stops, the same opens and the same choice.
func TestProofProtocolFactsFeedNoDecision(t *testing.T) {
	a := runPings(t, "nodecA", seq(fn(refusalStub(302, "html", "Location", "Set-Cookie"))), nil)
	b := runPings(t, "nodecB", seq(fn(refusalStub(200, "json"))), nil)
	c := runPings(t, "nodecC", seq(fn(refusalStub(99999, "garbage", "bad name"))), nil)
	for _, x := range []pingRun{b, c} {
		if x.out.Stop != a.out.Stop || len(x.seen) != len(a.seen) || x.out.Chosen != a.out.Chosen || len(x.out.Pings) != len(a.out.Pings) {
			t.Fatalf("the run depends on the protocol facts: %q/%d vs %q/%d", x.out.Stop, len(x.seen), a.out.Stop, len(a.seen))
		}
	}
	if a.out.Stop != stopNoModel || len(a.seen) != 8 {
		t.Fatalf("stop %q after %d opens", a.out.Stop, len(a.seen))
	}
}

// The three bounds, as properties.
func TestProofProtocolBoundsAreClosed(t *testing.T) {
	rng := &lcg{s: 11}
	alpha := "abcXYZ019-_. ()/;=\"\n\x00\xff<>%"
	words := map[string]bool{"event_stream": true, "json": true, "html": true, "text": true, "other": true, "none": true, "malformed": true}
	nameRE := regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
	for i := 0; i < 3000; i++ {
		b := make([]byte, rng.intn(90))
		for j := range b {
			b[j] = alpha[rng.intn(len(alpha))]
		}
		s := string(b)
		if m := liveMedia(s); !words[m] {
			t.Fatalf("liveMedia returned a word outside the seven")
		}
		if n := rng.intn(5000) - 1000; liveStatus(n) != 0 && (liveStatus(n) != n || n < 100 || n > 599) {
			t.Fatalf("liveStatus(%d) = %d", n, liveStatus(n))
		}
		in := make([]string, rng.intn(200))
		for k := range in {
			in[k] = s[:rng.intn(len(s)+1)]
			if rng.intn(3) == 0 {
				in[k] = fmt.Sprintf("X-%d", k)
			}
		}
		out := liveNames(in)
		if len(out) > 64 {
			t.Fatalf("%d names", len(out))
		}
		for _, n := range out {
			if n != "(other)" && !nameRE.MatchString(n) {
				t.Fatalf("a name outside the charset")
			}
		}
	}
	for _, m := range []string{"event_stream", "json", "html", "text", "other", "none", "malformed"} {
		if liveMedia(m) != m {
			t.Errorf("liveMedia changed the word %q", m)
		}
	}
	for _, m := range []string{"", "HTML", "html ", "text/html", "x"} {
		if liveMedia(m) != "other" {
			t.Errorf("liveMedia(%q) is not other", m)
		}
	}
}
