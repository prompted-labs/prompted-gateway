//go:build live

package livetracer

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/gates"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/extract"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/fp"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/harness"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/tracer"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/transport"
)

// The proofs that run the whole composition (the dry run, the archive leak and
// the fixture projection) with a synthetic login store in a temporary directory,
// under the refusing resolver. Every request fails at name resolution, so nothing
// is ever sent, and the run stops by the consecutive-failure rule. Every
// credential value below is synthetic and assembled at run time.

func b64s(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }

// liveSyntheticStore writes a synthetic login store into a temporary directory,
// points the store location at it and returns the synthetic token and account id.
func liveSyntheticStore(t *testing.T, tag string) (token, account string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "login-home-"+tag)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(liveStoreVar(), dir)
	exp := time.Now().Add(2 * time.Hour).Unix()
	token = b64s(`{"alg":"none"}`) + "." + b64s(fmt.Sprintf(`{"exp":%d,"marker":"payload-%s"}`, exp, tag)) + "." + b64s("signature-"+tag+"-sentinel")
	account = "acct-" + tag + "-0000-sentinel"
	doc, err := json.Marshal(map[string]any{"auth_mode": "chatgpt", "tokens": map[string]any{"access_token": token, "account_id": account}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, gates.Join("auth", ".json")), doc, 0o600); err != nil {
		t.Fatal(err)
	}
	return token, account
}

// closedLine is each line the live run may print, as the closed list of
// report_test.go states it.
var closedLine = []*regexp.Regexp{
	regexp.MustCompile(`^live: step [A-Za-z0-9_. -]{1,48} [A-Za-z0-9_. -]{1,48} accepted=(true|false) status=-?[0-9]+ class=[A-Za-z0-9_. -]{1,48} events=-?[0-9]+$`),
	regexp.MustCompile(`^live: ping [A-Za-z0-9_. -]{1,48} accepted=(true|false) status=-?[0-9]+ class=[A-Za-z0-9_. -]{1,48} events=-?[0-9]+ body=(a|b)$`),
	regexp.MustCompile(`^live: protocol (ping|step) status=-?[0-9]+ media=(event_stream|json|html|text|other|none|malformed) names=[0-9]+ body=(a|b)$`),
	regexp.MustCompile(`^live: failure ping code=[A-Za-z0-9_. -]{1,48} type=[A-Za-z0-9_. -]{1,48} body=(a|b)$`),
	regexp.MustCompile(`^live: failure step code=[A-Za-z0-9_. -]{1,48} type=[A-Za-z0-9_. -]{1,48}$`),
	regexp.MustCompile(`^live: model [A-Za-z0-9_. -]{1,48}$`),
	regexp.MustCompile(`^live: opens=[0-9]+ ceiling=[0-9]+ allowed_lookups=-?[0-9]+ refused_lookups=-?[0-9]+$`),
	regexp.MustCompile(`^live: store (unchanged|inconclusive)$`),
	regexp.MustCompile(`^live: archived test-output/[a-z0-9_-]+/[0-9]{4}-[0-9]{2}-[0-9]{2}/[0-9A-Za-z_.-]+$`),
	regexp.MustCompile(`^live: stopped (identity|rate_limited|consecutive_failures|ceiling|store|deadline|cancelled|no_model|lite_body)$`),
	regexp.MustCompile(`^live: failed: [a-z_]{1,32}$`),
	regexp.MustCompile(`^live: skipped: [a-z ]{1,64}$`),
}

func isClosedLine(s string) bool {
	for _, re := range closedLine {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

// collect installs a sink that records the formatted lines, and returns them.
func collect(t *testing.T) *[]string {
	t.Helper()
	var lines []string
	liveSink = func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	t.Cleanup(func() { liveSink = nil })
	return &lines
}

// TestProofDryRun is the dry run: the whole composition, a synthetic store, the
// production transport and authorizer, the refusing resolver. The first request
// fails at name resolution (counted), nothing connects, the run stops by the
// rules, the terminal output is the closed list, the archives carry no synthetic
// credential, and the store is unchanged.
func TestProofDryRun(t *testing.T) {
	if realMode {
		t.Skip("live: skipped: this proof does not run in the live invocation")
	}
	token, account := liveSyntheticStore(t, "dry")
	root := t.TempDir()
	fix := filepath.Join(t.TempDir(), "fixtures")
	lines := collect(t)
	var opens atomic.Int64
	before := nameLookups.Load()
	out := runLive(context.Background(), liveDeps{
		root: root, fixDir: fix, opens: &opens,
		lookups: func() (int64, int64) { return 0, nameLookups.Load() - before },
	})
	made := nameLookups.Load() - before
	nameLookups.Add(-made) // the code under test made these; the proof owns them

	if out.Failed != "" {
		t.Fatalf("the run failed: %s", out.Failed)
	}
	if out.Stop != stopConsecutive {
		t.Fatalf("the run stopped with %q, want %q", out.Stop, stopConsecutive)
	}
	if out.Opens != 2 || opens.Load() != 2 {
		t.Fatalf("%d requests were opened, want 2 (two non-accepted pings in a row)", out.Opens)
	}
	if len(out.Pings) != 2 || out.Chosen != "" || len(out.Results) != 0 {
		t.Fatalf("pings=%d chosen=%q cases=%d: the run must stop in the ping phase", len(out.Pings), out.Chosen, len(out.Results))
	}
	if made < 2 {
		t.Fatalf("%d counted lookups, want at least one per request: the first request must fail at name resolution", made)
	}
	for _, r := range out.Results {
		for _, sr := range r.Steps {
			if sr.Accepted {
				t.Fatalf("a step was accepted although nothing could connect: %s", sr.Label)
			}
		}
	}
	if out.Store != "unchanged" {
		t.Fatalf("store verdict %q, want unchanged", out.Store)
	}
	if out.Fixtures != 0 {
		t.Fatalf("%d fixtures written with no accepted step", out.Fixtures)
	}

	// Every terminal line is on the closed list, and no line carries a value.
	var sawPing, sawModel, sawOpens, sawStore, sawStop bool
	for _, l := range *lines {
		if !isClosedLine(l) {
			t.Errorf("a line is off the closed list: %q", l)
		}
		for _, secret := range []string{token, account, os.TempDir(), root, fix} {
			if secret != "" && strings.Contains(l, secret) {
				t.Errorf("a line carries a synthetic credential or a path")
			}
		}
		sawPing = sawPing || strings.HasPrefix(l, "live: ping ")
		sawModel = sawModel || l == "live: model no_model"
		sawOpens = sawOpens || strings.HasPrefix(l, "live: opens=2 ceiling=18 ")
		sawStore = sawStore || l == "live: store unchanged"
		sawStop = sawStop || l == "live: stopped consecutive_failures"
	}
	if !sawPing || !sawModel || !sawOpens || !sawStore || !sawStop {
		t.Errorf("a required line is missing (ping=%v model=%v opens=%v store=%v stop=%v)", sawPing, sawModel, sawOpens, sawStore, sawStop)
	}

	// The archives: record, neutral sequences, parity, evidence; none holds a
	// synthetic credential, and every one is under test-output/live/.
	if len(out.Archived) != 4 {
		t.Fatalf("%d archives, want 4: %v", len(out.Archived), out.Archived)
	}
	for _, rel := range out.Archived {
		if !strings.HasPrefix(rel, "test-output/live/") {
			t.Errorf("an archive is outside test-output/live/")
		}
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{token, account} {
			if strings.Contains(string(b), secret) {
				t.Errorf("an archive carries a synthetic credential")
			}
		}
		if hits := gates.ContentScanPatternNames(b); len(hits) != 0 {
			t.Errorf("an archive trips the content scan: %v", hits)
		}
	}
	var evidence struct {
		Requests int    `json:"requests"`
		Verdict  string `json:"store_verdict"`
		Via      string `json:"authorized_via"`
	}
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(out.Archived[len(out.Archived)-1])))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &evidence); err != nil || evidence.Requests != 2 || evidence.Verdict != "unchanged" || evidence.Via != harness.AuthorizedViaOperator {
		t.Fatalf("the evidence record is wrong: %+v", evidence)
	}
	if ents, err := os.ReadDir(fix); err != nil || len(ents) != 0 {
		t.Fatalf("the fixture directory is not empty")
	}
	if fi, err := os.Stat(fix); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatal("the fixture directory was not created with mode 0700")
	}
}

// TestProofRefusedFixDirStopsBeforeTheStore: a bad directory ends the run before
// the store is opened or anything is built (no lookup, no open).
func TestProofRefusedFixDirStopsBeforeTheStore(t *testing.T) {
	if realMode {
		t.Skip("live: skipped: this proof does not run in the live invocation")
	}
	liveSyntheticStore(t, "fix")
	lines := collect(t)
	var opens atomic.Int64
	before := nameLookups.Load()
	out := runLive(context.Background(), liveDeps{
		root: t.TempDir(), fixDir: "relative/dir", opens: &opens,
		lookups: func() (int64, int64) { return 0, 0 },
	})
	if out.Failed != "fixture_dir" || opens.Load() != 0 || nameLookups.Load() != before {
		t.Fatalf("failed=%q opens=%d lookups=%d", out.Failed, opens.Load(), nameLookups.Load()-before)
	}
	if len(*lines) != 1 || (*lines)[0] != "live: failed: fixture_dir" {
		t.Fatalf("unexpected output: %v", *lines)
	}
}

// TestProofArchiveLeakIsCaught plants a credential: a value printed into an
// archive by a mutation is caught by the harness, the file is removed, and the
// harness knew the value because the live run loads the credential into it.
func TestProofArchiveLeakIsCaught(t *testing.T) {
	if realMode {
		t.Skip("live: skipped: this proof does not run in the live invocation")
	}
	token, account := liveSyntheticStore(t, "leak")
	store, err := tracer.OpenStore(context.Background())
	if err != nil {
		t.Fatal("the synthetic store did not open")
	}
	root := t.TempDir()
	h, err := harness.New(harness.Config{Root: root, Scan: func(_ string, data []byte) []string { return gates.ContentScanPatternNames(data) }})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.LoadCredentials(context.Background(), store); err != nil {
		t.Fatal("the credential did not load")
	}
	for name, planted := range map[string]string{"token": token, "account": account} {
		rel, err := h.Archive("planted_"+name, "json", []byte(`{"value":"`+planted+`"}`))
		// Either the redactor replaced the value before it was written (a token
		// shape) or the read-back scan caught it and removed the file (a value of
		// no known shape, such as the account id). Never is the value on disk.
		if rel != "" {
			b, rerr := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
			if rerr == nil && strings.Contains(string(b), planted) {
				t.Errorf("%s: the planted value is on disk", name)
			}
		}
		if err != nil && !errors.Is(err, harness.ErrLeak) {
			t.Errorf("%s: an unexpected error", name)
		}
		if name == "account" && !errors.Is(err, harness.ErrLeak) {
			t.Errorf("account: the verbatim scan did not catch the planted account id")
		}
	}
	if rel, err := h.Archive("clean_probe", "json", []byte(`{"requests":2}`)); err != nil || rel == "" {
		t.Fatal("a clean record was refused")
	}
}

// ---- the post-run helpers ----------------------------------------------------

const liveSyntheticCapture = "event: response.created\n" +
	`data: {"type":"response.created","response":{"id":"resp_abc","status":"in_progress"}}` + "\n\n" +
	"event: response.output_item.added\n" +
	`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"message"}}` + "\n\n" +
	"event: response.output_text.delta\n" +
	`data: {"type":"response.output_text.delta","output_index":0,"delta":"hello there"}` + "\n\n" +
	"event: response.output_item.done\n" +
	`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message"}}` + "\n\n" +
	"event: response.completed\n" +
	`data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":10,"input_tokens_details":{"cached_tokens":0},"output_tokens":3,"output_tokens_details":{"reasoning_tokens":0}}}}` + "\n\n"

func TestProofFixtureProjection(t *testing.T) {
	raw := []byte(liveSyntheticCapture)
	ex, err := extract.Extract(raw)
	if err != nil {
		t.Fatalf("the synthetic capture does not extract: %v", err)
	}
	dir := filepath.Join(t.TempDir(), "fix")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := fp.New(fp.Config{ArgKeys: tracer.ArgKeys()})
	fo := liveProject(p, dir, liveFixtureName(tracer.T1, 1), raw, ex.Events)
	if fo.Error != "" || fo.ParityDifferences != 0 || fo.Events == 0 || fo.Events != fo.FixtureEvents || fo.Fixture != "t-1_1.sse" {
		t.Fatalf("projection outcome: %+v", fo)
	}
	b, err := os.ReadFile(filepath.Join(dir, fo.Fixture))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "hello there") {
		t.Fatal("the fixture carries the response text")
	}
	if fi, _ := os.Stat(filepath.Join(dir, fo.Fixture)); fi.Mode().Perm() != 0o600 {
		t.Fatal("the fixture is not mode 0600")
	}
	// A fixture is never overwritten.
	if again := liveProject(p, dir, liveFixtureName(tracer.T1, 1), raw, ex.Events); again.Error != "fixture_not_written" {
		t.Fatalf("a second write to the same name: %+v", again)
	}
	// Parity bites: a neutral sequence that differs by one length is reported.
	changed := append([]extract.Event(nil), ex.Events...)
	for i := range changed {
		if changed[i].Kind == extract.TextDelta {
			changed[i].Len++
		}
	}
	if bad := liveProject(p, dir, liveFixtureName(tracer.T1, 2), raw, changed); bad.ParityDifferences == 0 {
		t.Fatal("a planted difference in the neutral sequence was not reported")
	}
	// A capture that cannot be projected is a fixed word and no file.
	if junk := liveProject(p, dir, liveFixtureName(tracer.T1, 3), []byte("event: response.created\ndata: {\"a\":\"\xff\"}\n\n"), nil); junk.Error == "" || junk.Fixture != "" {
		t.Fatalf("a malformed capture was projected: %+v", junk)
	}
}

func TestProofIdentityWordsAreCounted(t *testing.T) {
	word := strings.Join([]string{"origin", "ator"}, "")
	if liveIdentityHits([]byte("no hint here")) != 0 || liveIdentityHits([]byte("X-"+strings.ToUpper(word)+": y")) == 0 {
		t.Fatal("identity words are not counted case-insensitively")
	}
	se := func(status int, code, typ, param string) *transport.StatusError {
		return &transport.StatusError{Status: status, Code: code, Type: typ, Param: param}
	}
	if !liveIdentityPoint(se(403, "", "", "")) || !liveIdentityPoint(se(400, "", "", "client_id")) || liveIdentityPoint(se(400, "bad_request", "invalid_request_error", "input[0]")) {
		t.Fatal("the identity point rule is wrong")
	}
}
