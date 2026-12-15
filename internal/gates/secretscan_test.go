package gates

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// plantLocation is a place a planted form is written for the secret-scan walk.
type plantLocation struct {
	rel      string
	goSource bool
}

var plantLocations = []plantLocation{
	{".env.example", false},
	{"aliases.example.json", false},
	{"testdata/plant.zzq", false}, // an arbitrary extension
	{"internal/zz/testdata/plant.bin", false},
	{"docs/plant.md", false},
	{"internal/zz/plant.go", true},
}

func hitsFor(t *testing.T, rel, body string) []SecretScanHit {
	t.Helper()
	root := writeTree(t, map[string]string{rel: body, "go.mod": "module zz\n"})
	hits, err := RunSecretScan(root)
	if err != nil {
		t.Fatal(err)
	}
	return hits
}

func patternApplies(p *Pattern, loc plantLocation) bool {
	return p.Scope == ScopeAll || loc.goSource
}

// TestSecretScanCellsTripOnPlants: the planted forms of every covered
// secret-scan cell of the coverage matrix trip the scan when placed in temp
// copies of .env.example, aliases.example.json and a testdata/ file of an
// arbitrary extension (and docs/, and Go source for the patterns that apply
// there). A form that shares its line with a placeholder still trips; a
// synthetic-marker value, a placeholder and a negative do not.
func TestSecretScanCellsTripOnPlants(t *testing.T) {
	byName := map[string]*Pattern{}
	for _, p := range SecretScanPatterns() {
		byName[p.Name] = p
	}
	planted := 0
	for _, r := range CoverageMatrix {
		c := r.Cells[ColSecretScan]
		if !c.Covered {
			continue
		}
		for _, fn := range c.Forms {
			form, _ := r.Form(fn)
			tripped := 0
			for _, loc := range plantLocations {
				// the location exercises the form when a cell pattern that
				// matches this form applies in that place
				var applicable bool
				for _, pn := range c.Patterns {
					if patternApplies(byName[pn], loc) && len(byName[pn].Find(form.Text(), ConsumerSecretScan)) > 0 {
						applicable = true
					}
				}
				if !applicable {
					continue
				}
				for _, body := range []string{
					form.Text() + "\n",
					"note <redacted> " + form.Text() + " <redacted>\n", // a placeholder on the same line does not hide it
				} {
					hits := hitsFor(t, loc.rel, body)
					ok := false
					for _, h := range hits {
						for _, pn := range c.Patterns {
							if h.Pattern == pn && h.File == loc.rel {
								ok = true
							}
						}
					}
					if !ok {
						t.Errorf("%s/%s in %s: no hit from %v (got %v)", r.ID, fn, loc.rel, c.Patterns, hits)
					}
					for _, h := range hits {
						if strings.Contains(h.String(), form.Value()) {
							t.Errorf("%s/%s: a hit report carries the whole value", r.ID, fn)
						}
					}
				}
				tripped++
				planted++
			}
			if tripped == 0 {
				t.Errorf("%s/%s: no location exercises the cell", r.ID, fn)
			}
		}
	}
	t.Logf("planted %d (form, location) cases", planted)

	t.Run("negatives, placeholders and synthetic marker do not trip", func(t *testing.T) {
		var lines []string
		for _, r := range CoverageMatrix {
			for _, n := range r.Negatives {
				for _, col := range n.Columns {
					if col == ColSecretScan {
						lines = append(lines, n.Form.Text())
					}
				}
			}
		}
		lines = append(lines, placeholderLines()...)
		for _, loc := range plantLocations {
			for _, line := range lines {
				if hits := hitsFor(t, loc.rel, line+"\n"); len(hits) > 0 {
					t.Errorf("%s: %q tripped %v", loc.rel, line, hits)
				}
			}
		}
	})

	t.Run("a secret next to a marker value on one line still trips", func(t *testing.T) {
		marker := Join(`"encrypted_`, `content"`) + `: "` + SyntheticMarker + `QUJD", ` + skKey("mk")
		if hits := hitsFor(t, "testdata/plant.zzq", marker+"\n"); len(hits) != 1 || hits[0].Pattern != "PAT-SK" {
			t.Errorf("want exactly the sk- hit, got %v", hits)
		}
		// a value that merely contains the marker, not starting with it, trips
		inside := Join(`"encrypted_`, `content"`) + `: "` + opaque("zz", 10) + SyntheticMarker + `"`
		if hits := hitsFor(t, "testdata/plant.zzq", inside+"\n"); len(hits) != 1 || hits[0].Pattern != "PAT-ENC" {
			t.Errorf("a marker inside a value must not exempt it, got %v", hits)
		}
	})
}

func TestSecretScanScope(t *testing.T) {
	line := skKey("sc") + "\n"
	cases := []struct {
		rel string
		hit bool
	}{
		{"internal/x/code.go", true},
		{"cmd/gateway/main.go", true},
		{"internal/x/code_test.go", false}, // tests plant shapes on purpose; assembled at run time
		{"internal/x/notes.txt", false},
		{"internal/x/ci.yml", true},
		{"Dockerfile", true},
		{"README.md", true},
		{"go.mod", true},
		{".env.example", true},
		{"aliases.example.json", true},
		{"docs/guide.md", true},
		{"docs/deep/dir/file.anything", true},
		{"testdata/a.zzq", true},
		{"internal/upstream/chatgpt/testdata/a.json", true},
		{"internal/x/testdata/code_test.go", true},
		{".github/workflows/ci.yml", true},
		{".github/CODEOWNERS", false},
		{"Makefile", false},
		{"other/place.go", false},
		{"other.env.example", false},
	}
	for _, c := range cases {
		hits := hitsFor(t, c.rel, line)
		if got := len(hits) > 0; got != c.hit {
			t.Errorf("%s: hit=%v, want %v", c.rel, got, c.hit)
		}
	}
}

func TestSecretScanGoOnlyAndCommentRules(t *testing.T) {
	acct := Join("ChatGPT-", "Account-ID")
	lit := `h.Set("` + acct + `", "` + uuid("go") + `")` + "\n"
	if hits := hitsFor(t, "internal/x/a.go", lit); len(hits) != 1 || hits[0].Pattern != "PAT-ACCT-GREP" {
		t.Errorf("Go literal assignment: %v", hits)
	}
	for _, rel := range []string{".env.example", "docs/a.md", "testdata/a.zzq"} {
		if hits := hitsFor(t, rel, lit); len(hits) != 0 {
			t.Errorf("%s: PAT-ACCT-GREP applies to non-test Go only, got %v", rel, hits)
		}
	}
	ph := `h.Set("` + acct + `", "<account id>")` + "\n"
	if hits := hitsFor(t, "internal/x/a.go", ph); len(hits) != 0 {
		t.Errorf("placeholder literal: %v", hits)
	}

	bearer := Join("Bear", "er ")
	cases := []struct {
		name, body string
		hit        bool
	}{
		{"short literal in code", `x := "` + bearer + `abc"`, true},
		{"header built by concatenation", `h := "` + bearer + `" + token`, false},
		{"placeholder", `x := "` + bearer + `<token>"`, false},
		{"comment line", `// uses ` + bearer + `value in the header`, false},
		{"indented comment line", "\t\t// " + bearer + "abc", false},
	}
	for _, c := range cases {
		hits := hitsFor(t, "internal/x/b.go", c.body+"\n")
		if got := len(hits) > 0; got != c.hit {
			t.Errorf("%s: hit=%v, want %v (%v)", c.name, got, c.hit, hits)
		}
	}
	// the source-scope rule does not reach docs, where the word is prose
	if hits := hitsFor(t, "README.md", "Send "+bearer+"abc to log in\n"); len(hits) != 0 {
		t.Errorf("README prose: %v", hits)
	}
}

func TestScanAddedLines(t *testing.T) {
	diff := strings.Join([]string{
		"diff --git a/notes/x.md b/notes/x.md",
		"--- a/notes/x.md",
		"+++ b/notes/x.md",
		"@@ -3,0 +4,3 @@",
		"+clean line",
		"+leaked " + skKey("df"),
		"+" + Join(`"encrypted_`, `content"`) + `: "` + SyntheticMarker + `QUJD"`,
		"-" + skKey("rm"),  // a removed line is not scanned
		" " + skKey("cx"),  // a context line is not scanned
		"+++ b/second.txt", // file header form
		"@@ -0,0 +1 @@",
		"+" + Join("-----", "BEGIN PRIVATE KEY-----"),
		"",
	}, "\n")
	hits, err := ScanAddedLines(strings.NewReader(diff))
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 {
		t.Fatalf("want 2 hits, got %v", hits)
	}
	if hits[0].File != "notes/x.md" || hits[0].N != 5 || hits[0].Pattern != "PAT-SK" {
		t.Errorf("first hit: %v", hits[0])
	}
	if hits[1].File != "second.txt" || hits[1].N != 1 || hits[1].Pattern != "PAT-PEM" {
		t.Errorf("second hit: %v", hits[1])
	}
	if hits, _ := ScanAddedLines(strings.NewReader("")); len(hits) != 0 {
		t.Error("an empty diff must pass")
	}
}

// TestSecretPatternERE keeps the Makefile's SECRET_PATTERN (the line-level
// rendering the staged scan may use with grep -E) equal to the engine's table,
// and proves the rendering is a valid extended regular expression that trips on
// every planted secret-scan form.
func TestSecretPatternERE(t *testing.T) {
	root, err := FindRoot(".")
	if err != nil {
		t.Fatal(err)
	}
	mk, err := os.ReadFile(filepath.Join(root, "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	var def string
	for _, l := range strings.Split(string(mk), "\n") {
		if strings.HasPrefix(l, "SECRET_PATTERN") {
			def = strings.TrimSpace(strings.SplitN(l, ":=", 2)[1])
		}
	}
	if def == "" {
		t.Fatal("Makefile has no SECRET_PATTERN definition")
	}
	// make reads $$ as one $
	if got, want := strings.ReplaceAll(def, "$$", "$"), SecretPatternERE(); got != want {
		t.Errorf("Makefile SECRET_PATTERN differs from the CoverageMatrix secret-scan patterns:\n  makefile: %s\n  engine:   %s", got, want)
	}
	if strings.Contains(def, "'") {
		t.Error("SECRET_PATTERN holds a single quote and would break the shell quoting it is used under")
	}

	grep, err := exec.LookPath("grep")
	if err != nil {
		t.Skip("no grep on PATH")
	}
	run := func(line string) bool {
		cmd := exec.Command(grep, "-E", "-q", "--", SecretPatternERE())
		cmd.Stdin = strings.NewReader(line + "\n")
		err := cmd.Run()
		if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() == 1 {
			return false
		} else if err != nil {
			t.Fatalf("grep -E rejected the rendering: %v", err)
		}
		return true
	}
	for _, r := range CoverageMatrix {
		c := r.Cells[ColSecretScan]
		if !c.Covered {
			continue
		}
		for _, fn := range c.Forms {
			form, _ := r.Form(fn)
			if !run(form.Text()) {
				t.Errorf("%s/%s: grep -E on the rendering does not trip", r.ID, fn)
			}
		}
		for _, n := range r.Negatives {
			if n.Form.Name == "hyphenated-word" && run(n.Form.Text()) {
				t.Errorf("grep -E rendering trips on the hyphenated word")
			}
		}
	}
}

// TestSecretScanRepoTree runs the real gate over this repository: the shipped
// scope has zero hits. It is `make secret-scan` as a test.
func TestSecretScanRepoTree(t *testing.T) {
	root, err := FindRoot(".")
	if err != nil {
		t.Fatal(err)
	}
	if HasGit(root) {
		if _, err := exec.LookPath("git"); err != nil {
			t.Skip("git not on PATH")
		}
	}
	hits, err := RunSecretScan(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		t.Errorf("secret-scan hit: %s", h)
	}
}
