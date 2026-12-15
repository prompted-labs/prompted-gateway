package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/gates"
)

// TestVerbatimScanFailsAndRemovesTheFile checks that a synthetic token,
// account id or encrypted_content value that survives into an archive and
// matches verbatim makes the harness fail and remove the file it just wrote.
// The controls show the same records are kept when clean, and that a token the
// redactor does see is redacted rather than left behind.
func TestVerbatimScanFailsAndRemovesTheFile(t *testing.T) {
	store := pinStore(t, "verbatim")
	h := newHarness(t)
	if err := h.LoadCredentials(context.Background(), store.open(t)); err != nil {
		t.Fatal(err)
	}
	dir := archiveDir(h)

	// positive control: a clean record is kept, under the pinned name shape
	rel, err := h.Archive("clean_control", "txt", []byte("nothing sensitive here\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^test-output/live/2026-12-13/204107Z_clean_control\.txt$`).MatchString(rel) {
		t.Errorf("archive path %q", rel)
	}

	refuse := func(name, text string, wantKind string) {
		t.Helper()
		before := dirNames(t, dir)
		_, err := h.Archive("plant_"+name, "log", []byte(text))
		var le *LeakError
		if !errors.As(err, &le) || !errors.Is(err, ErrLeak) {
			t.Fatalf("%s: want a *LeakError, got %v", name, err)
		}
		if !le.Removed {
			t.Errorf("%s: the file was not removed", name)
		}
		found := false
		for _, k := range le.Kinds {
			if k == wantKind {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: kinds %v lack %q", name, le.Kinds, wantKind)
		}
		for _, v := range []string{store.token, store.account} {
			if contains(err.Error(), v) {
				t.Errorf("%s: the error carries a value", name)
			}
		}
		if got := dirNames(t, dir); strings.Join(got, ",") != strings.Join(before, ",") {
			t.Errorf("%s: directory is %v, want %v", name, got, before)
		}
	}

	// the account id is a bare UUID in free text: no shape rule sees it, the
	// verbatim scan does
	refuse("account", "request made for acct "+store.account+"\n", kindAccount)
	refuse("account_escaped_slash", `a\/b `+store.account+"\n", kindAccount)

	// the token, with the redactor off: the verbatim scan alone holds
	h.redactFn = func(_ *Harness, b []byte) []byte { return b }
	refuse("token_no_redactor", "got "+store.token+" back\n", kindToken)
	refuse("token_json_escaped", `{"note":"`+store.token+`"}`+"\n", kindToken)
	h.redactFn = nil

	// the token with the redactor on: it is redacted, nothing is left on disk
	rel, err = h.Archive("token_redacted", "log", []byte("got "+store.token+" back\n"))
	if err != nil {
		t.Fatalf("a token the redactor sees is redacted, not refused: %v", err)
	}
	if body := mustRead(t, filepath.Join(h.root, rel)); contains(body, store.token) || !contains(body, redactedText) {
		t.Errorf("redacted record: %q", body)
	}

	// an encrypted_content value seen this run is registered, then must never
	// reappear verbatim
	enc := opaqueVal("en", 64)
	if _, err := h.Archive("enc_seen", "json", []byte(`{"encrypted_`+`content":"`+enc+`"}`+"\n")); err != nil {
		t.Fatal(err)
	}
	refuse("enc_reappears", "later line carrying "+enc+"\n", kindEncrypt)

	// a registered value of no shape at all
	h.AddSecret("", "zq"+opaqueVal("os", 30))
	refuse("opaque", "x zq"+opaqueVal("os", 30)+" y\n", kindOther)
}

// TestLoadCredentialsRegistersTokenAndAccountAndSendsNothing shows the harness
// gets the credential through the store's authorizer without a network, and
// that it never renders it.
func TestLoadCredentialsRegistersTokenAndAccountAndSendsNothing(t *testing.T) {
	store := pinStore(t, "load")
	h := newHarness(t)
	if err := h.LoadCredentials(context.Background(), store.open(t)); err != nil {
		t.Fatal(err)
	}
	for name, v := range map[string]string{"token": store.token, "account": store.account} {
		if got := h.Findings("x", []byte("a "+v+" b")); len(got) == 0 {
			t.Errorf("%s was not registered", name)
		}
	}
	// the bearer value with its scheme and the bare token are both found
	if len(h.Findings("x", []byte("Bearer "+store.token))) == 0 {
		t.Error("bearer form not found")
	}

	t.Run("never rendered", func(t *testing.T) {
		var sb strings.Builder
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d", "%T"} {
			fmt.Fprintf(&sb, verb+"|", h)
		}
		j, _ := json.Marshal(struct{ H *Harness }{h})
		sb.Write(j)
		var logs strings.Builder
		slog.New(slog.NewJSONHandler(&logs, nil)).Info("x", "h", h)
		sb.WriteString(logs.String())
		out := sb.String()
		for _, v := range []string{store.token, store.account, h.homes[0]} {
			if contains(out, v) {
				t.Errorf("a rendering carries %q-shaped content", v[:4])
			}
		}
	})

	t.Run("an expired store gives its own error and registers nothing", func(t *testing.T) {
		exp := pinStore(t, "expd")
		exp.write(t, synthJWT("expd", time.Now().Add(-2*time.Hour)), exp.account)
		h2 := newHarness(t)
		if err := h2.LoadCredentials(context.Background(), exp.open(t)); err == nil {
			t.Fatal("an expired store loaded")
		}
		if len(h2.secrets) != 0 {
			t.Error("a failed load registered something")
		}
	})
}

// TestHomePrefixPlantIsReplaced checks that a plant built at run time from every
// spelling of the home directory the process can learn is replaced by a tilde,
// the account name is replaced, and Archive writes neither.
func TestHomePrefixPlantIsReplaced(t *testing.T) {
	pinStore(t, "home")
	h := newHarness(t)

	spellings := map[string]string{}
	if d, err := os.UserHomeDir(); err == nil {
		spellings["UserHomeDir"] = d
		if ev, err := filepath.EvalSymlinks(d); err == nil {
			spellings["UserHomeDir resolved"] = ev
		}
	}
	if u, err := user.Current(); err == nil && u.HomeDir != "" {
		spellings["user.Current"] = u.HomeDir
	}
	if len(spellings) == 0 {
		t.Fatal("no spelling of the home directory could be learned")
	}
	for name, home := range spellings {
		t.Run(name, func(t *testing.T) {
			plant := "cwd " + home + "/work/project/main.go and " + strings.ReplaceAll(home, "/", `\/`) + `\/x` + "\n"
			if len(h.Findings("x", []byte(plant))) == 0 {
				t.Fatal("the plant is not seen as a leak before redaction")
			}
			out := string(h.Redact([]byte(plant)))
			if contains(out, home) || contains(out, strings.ReplaceAll(home, "/", `\/`)) {
				t.Errorf("the home prefix survived: %q", out)
			}
			if !contains(out, "~/work/project/main.go") {
				t.Errorf("not replaced by a tilde: %q", out)
			}
			// The escaped spelling must become a tilde too. The absence check above
			// cannot tell: without its own replacement the account-name rule would
			// still mask the escaped home's last segment.
			if !contains(out, `~\/x`) {
				t.Errorf("the escaped home is not replaced by a tilde: %q", out)
			}
			if got := h.Findings("x", []byte(out)); len(got) != 0 {
				t.Errorf("findings after redaction: %v", got)
			}
			rel, err := h.Archive("home_plant", "md", []byte(plant))
			if err != nil {
				t.Fatalf("archive: %v", err)
			}
			if body := mustRead(t, filepath.Join(h.root, rel)); contains(body, home) || !contains(body, "~/work/project/main.go") {
				t.Errorf("archived body %q", body)
			}
		})
	}

	t.Run("the account name is replaced", func(t *testing.T) {
		d, _ := os.UserHomeDir()
		name := filepath.Base(d)
		out := string(h.Redact([]byte("branch of " + name + "-work and path -" + name + "-x")))
		if contains(out, name) {
			t.Errorf("the account name survived: %q", out)
		}
	})

	t.Run("a short name is replaced as a whole word only", func(t *testing.T) {
		h2, err := New(Config{Root: t.TempDir(), Scan: scanWithGates, AccountNames: []string{"ann"}})
		if err != nil {
			t.Fatal(err)
		}
		out := string(h2.Redact([]byte("channel ann, ann: (ann) planner")))
		if out != "channel "+userText+", "+userText+": ("+userText+") planner" {
			t.Errorf("got %q", out)
		}
		if k := h2.Findings("x", []byte("channel planner")); len(k) != 0 {
			t.Errorf("ordinary words flagged: %v", k)
		}
		if k := h2.Findings("x", []byte("by ann")); len(k) == 0 {
			t.Error("a whole-word name was not flagged")
		}
	})
}

// TestNewRefusesBadConfig covers the fail-closed construction.
func TestNewRefusesBadConfig(t *testing.T) {
	pinStore(t, "cfg")
	good := Config{Root: t.TempDir(), Scan: scanWithGates}
	if _, err := New(good); err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(c *Config){
		"no scan":         func(c *Config) { c.Scan = nil },
		"no root":         func(c *Config) { c.Root = "" },
		"root is a file":  func(c *Config) { c.Root = filepath.Join(c.Root, "nofile") },
		"thing traversal": func(c *Config) { c.Thing = "../x" },
		"thing upper":     func(c *Config) { c.Thing = "Live" },
	}
	for name, mut := range cases {
		c := good
		mut(&c)
		if _, err := New(c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestArchivePathRule pins the archive name shape, UTC, never overwriting, and
// the refusal of any slug or extension that could leave the directory.
func TestArchivePathRule(t *testing.T) {
	pinStore(t, "path")
	root := t.TempDir()
	// a clock that is not UTC: the name uses the UTC date and time
	zone := time.FixedZone("far", 14*3600)
	h, err := New(Config{Root: root, Thing: "evidence", Scan: scanWithGates,
		Clock: func() time.Time { return time.Date(2026, 12, 14, 6, 41, 7, 0, zone) }})
	if err != nil {
		t.Fatal(err)
	}
	first, err := h.Archive("run", "md", []byte("one\n"))
	if err != nil {
		t.Fatal(err)
	}
	if first != "test-output/evidence/2026-12-13/164107Z_run.md" {
		t.Errorf("first path %q", first)
	}
	second, _ := h.Archive("run", "md", []byte("two\n"))
	third, _ := h.Archive("run", "md", []byte("three\n"))
	if second != "test-output/evidence/2026-12-13/164107Z_run-2.md" || third != "test-output/evidence/2026-12-13/164107Z_run-3.md" {
		t.Errorf("collision names %q %q", second, third)
	}
	for rel, want := range map[string]string{first: "one\n", second: "two\n", third: "three\n"} {
		if got := mustRead(t, filepath.Join(root, filepath.FromSlash(rel))); got != want {
			t.Errorf("%s was overwritten: %q", rel, got)
		}
	}
	for _, bad := range [][2]string{{"../x", "md"}, {"a/b", "md"}, {"Run", "md"}, {"", "md"}, {"run", "MD"}, {"run", "m.d"}, {"run", ""}, {"run", "toolongext"}, {".hidden", "md"}} {
		if _, err := h.Archive(bad[0], bad[1], []byte("x")); err == nil {
			t.Errorf("accepted slug %q ext %q", bad[0], bad[1])
		}
	}
	if got := dirNames(t, filepath.Join(root, "test-output", "evidence", "2026-12-13")); len(got) != 3 {
		t.Errorf("directory holds %v", got)
	}
}

// TestPostWriteScanRunsTheInjectedContentScan shows the content-scan hook
// removes a file on a hit, names the pattern, and that nothing else is kept.
func TestPostWriteScanRunsTheInjectedContentScan(t *testing.T) {
	pinStore(t, "scan")
	h := newHarness(t)
	h.redactFn = func(_ *Harness, b []byte) []byte { return b }
	key := gates.Join("s", "k-", "proj-") + opaqueVal("sk", 28)
	_, err := h.Archive("scan_plant", "log", []byte("leaked "+key+"\n"))
	var le *LeakError
	if !errors.As(err, &le) || !le.Removed {
		t.Fatalf("want a removing LeakError, got %v", err)
	}
	if !contains(strings.Join(le.Kinds, ","), kindScanned+"PAT-SK") || contains(err.Error(), key) {
		t.Errorf("kinds %v err %q", le.Kinds, err)
	}
	if got := dirNames(t, archiveDir(h)); len(got) != 0 {
		t.Errorf("the file remains: %v", got)
	}

	t.Run("a scan that reports nothing keeps the file", func(t *testing.T) {
		h2, _ := New(Config{Root: t.TempDir(), Scan: func(string, []byte) []string { return nil }, Clock: func() time.Time { return fixedNow }})
		if _, err := h2.Archive("ok", "log", []byte("fine\n")); err != nil {
			t.Fatal(err)
		}
	})
}

// TestRedactionPassesTheContentScan is a table over the credential coverage
// matrix: for every covered content-scan cell form, the harness's redacted text
// passes the real content scan and no longer carries the value; the negatives and
// placeholders come through unchanged. The same forms are also tried inside an
// escaped JSON string, the way a transcript carries them.
func TestRedactionPassesTheContentScan(t *testing.T) {
	pinStore(t, "red")
	h := newHarness(t)
	cases := 0
	for _, r := range gates.CoverageMatrix {
		c := r.Cells[gates.ColContentScan]
		if !c.Covered {
			continue
		}
		for _, fn := range c.Forms {
			form, _ := r.Form(fn)
			text, value := form.Text(), form.Value()
			wrapped := map[string]string{
				"plain":   text,
				"escaped": strings.NewReplacer(`"`, `\"`).Replace(text),
				"in-line": "prefix words " + text + " suffix words",
				"jsonl":   `{"type":"x","content":"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(text) + `"}`,
			}
			for kind, in := range wrapped {
				out := string(h.Redact([]byte(in)))
				cases++
				if names := gates.ContentScanPatternNames([]byte(out)); len(names) > 0 {
					t.Errorf("%s/%s (%s): the redacted text still trips %v: %q", r.ID, fn, kind, names, out)
				}
				if contains(out, value) {
					t.Errorf("%s/%s (%s): the value survived", r.ID, fn, kind)
				}
			}
		}
		for _, n := range r.Negatives {
			for _, col := range n.Columns {
				if col == gates.ColContentScan {
					if out := string(h.Redact([]byte(n.Form.Text()))); out != n.Form.Text() {
						t.Errorf("%s: negative %s changed: %q", r.ID, n.Form.Name, out)
					}
				}
			}
		}
	}
	if cases == 0 {
		t.Fatal("no cell was exercised")
	}
	t.Logf("%d (form, wrapping) cases", cases)
	for _, line := range []string{
		`"access_` + `token": "<redacted>"`, "Authorization: <redacted>", `"stream": true`, `"max_tokens": 4096`,
		"email: <redacted>", `"encrypted_` + `content": "<redacted>"`, "risk-management-queue-handler-name-x",
		`"encrypted_` + `content": "` + syntheticMarker + `QUJDRA"`, "ordinary prose with a bearer passthrough",
	} {
		if out := string(h.Redact([]byte(line))); out != line {
			t.Errorf("unchanged line was altered: %q -> %q", line, out)
		}
	}
	// idempotent
	in := "a " + gates.Join("s", "k-", "proj-") + opaqueVal("id", 28) + " b"
	once := h.Redact([]byte(in))
	if twice := h.Redact(once); string(twice) != string(once) {
		t.Errorf("not idempotent: %q -> %q", once, twice)
	}
}

// TestEncryptedContentValuesAreRegisteredAndRedacted covers both JSON
// spellings and the synthetic marker.
func TestEncryptedContentValuesAreRegisteredAndRedacted(t *testing.T) {
	pinStore(t, "enc")
	h := newHarness(t)
	plain, escaped, short := opaqueVal("e1", 64), opaqueVal("e2", 64), "abc"
	in := `{"encrypted_` + `content":"` + plain + `"} ` +
		`{\"encrypted_` + `content\":\"` + escaped + `\"} ` +
		`{"encrypted_` + `content":"` + short + `"} ` +
		`{"encrypted_` + `content":"` + syntheticMarker + opaqueVal("", 20) + `"}`
	out := string(h.Redact([]byte(in)))
	for _, v := range []string{plain, escaped, short} {
		if contains(out, v) {
			t.Errorf("a value survived: %.6s...", v)
		}
	}
	if !contains(out, syntheticMarker) {
		t.Error("the synthetic marker value was redacted")
	}
	for _, v := range []string{plain, escaped} {
		if len(h.Findings("x", []byte("later "+v))) == 0 {
			t.Errorf("value %.6s... was not registered for the verbatim scan", v)
		}
	}
	if len(h.Findings("x", []byte("later "+short))) != 0 {
		t.Error("a value under the registration floor was registered")
	}
}

func TestHarnessSourceInvariants(t *testing.T) {
	assertNoNetworkOrEnvInSource(t)
}
