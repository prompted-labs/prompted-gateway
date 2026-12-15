package gates

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// cscanLocation is a place a planted form is written for the content-scan run.
type cscanLocation struct{ rel string }

// cscanLocations are the places the column reaches. The testdata paths cover
// "every extension", including none and an arbitrary one.
func cscanLocations() []cscanLocation {
	var out []cscanLocation
	for _, ext := range []string{"json", "jsonl", "md", "log", "txt", "yaml", "html", "zzq", ""} {
		name := "plant"
		if ext != "" {
			name += "." + ext
		}
		out = append(out, cscanLocation{"testdata/plants/" + name})
	}
	out = append(out,
		cscanLocation{"testdata/plant.zzq"},
		cscanLocation{"internal/zz/testdata/plant.bin"},
		cscanLocation{"docs/plant.md"},
		cscanLocation{".env.example"},
		cscanLocation{"aliases.example.json"},
	)
	return out
}

// cscanPlantBodies are the bodies one form is planted in: alone, on a line with a
// placeholder (the placeholder must not hide it), and on line 3 of a file.
func cscanPlantBodies(text string) []struct {
	body string
	line int
} {
	return []struct {
		body string
		line int
	}{
		{text + "\n", 1},
		{"note <redacted> " + text + " <redacted>\n", 1},
		{"first line\nsecond line\n" + text + "\nlast line\n", 3},
	}
}

func cscanHits(t *testing.T, files map[string]string, paths ...string) []ContentScanHit {
	t.Helper()
	files["go.mod"] = "module zz\n"
	root := writeTree(t, files)
	hits, err := RunContentScan(root, paths)
	if err != nil {
		t.Fatal(err)
	}
	return hits
}

// cscanCaseCount is the number of (row, form) plants the column's covered cells
// name, counted straight from the matrix.
func cscanCaseCount(rows []Row) int {
	n := 0
	for _, r := range rows {
		if c := r.Cells[ColContentScan]; c.Covered {
			n += len(c.Forms)
		}
	}
	return n
}

// cscanRunPlants plants every covered content-scan cell's forms at every
// location and body, with the real engine, and returns, per (row/form), the
// pattern names that reported it. It records a problem for a plant that no
// pattern of its cell reports, at the right file and line.
func cscanRunPlants(t *testing.T, rows []Row) (reported map[string]map[string]bool, problems []string) {
	t.Helper()
	reported = map[string]map[string]bool{}
	for _, r := range rows {
		c := r.Cells[ColContentScan]
		if !c.Covered {
			continue
		}
		cited := map[string]bool{}
		for _, p := range c.Patterns {
			cited[p] = true
		}
		for _, fn := range c.Forms {
			form, _ := r.Form(fn)
			key := r.ID + "/" + fn
			reported[key] = map[string]bool{}
			for _, loc := range cscanLocations() {
				for _, b := range cscanPlantBodies(form.Text()) {
					hits := cscanHits(t, map[string]string{loc.rel: b.body})
					ok := false
					for _, h := range hits {
						if h.File != loc.rel {
							continue
						}
						if cited[h.Pattern] && h.N == b.line {
							ok = true
						}
						if h.N == b.line {
							reported[key][h.Pattern] = true
						}
						if strings.Contains(h.String(), form.Value()) {
							problems = append(problems, key+": a hit report carries the whole value")
						}
					}
					if !ok {
						problems = append(problems, key+" in "+loc.rel+": no hit from "+strings.Join(c.Patterns, ",")+" at the planted line")
					}
				}
			}
		}
	}
	return reported, problems
}

// TestContentScanCellsTripOnPlants: one planted fixture per covered content-scan
// cell form, written under testdata/ at every extension (and the other places
// the column reaches), trips the content scan through the real engine. A form
// that shares its line with a placeholder still trips; the negatives,
// placeholders and the synthetic marker do not.
func TestContentScanCellsTripOnPlants(t *testing.T) {
	_, problems := cscanRunPlants(t, CoverageMatrix)
	for _, p := range problems {
		t.Error(p)
	}

	t.Run("negatives and placeholders do not trip", func(t *testing.T) {
		var lines []string
		for _, r := range CoverageMatrix {
			for _, n := range r.Negatives {
				for _, col := range n.Columns {
					if col == ColContentScan {
						lines = append(lines, n.Form.Text())
					}
				}
			}
		}
		lines = append(lines, placeholderLines()...)
		for _, loc := range cscanLocations() {
			for _, line := range lines {
				if hits := cscanHits(t, map[string]string{loc.rel: line + "\n"}); len(hits) > 0 {
					t.Errorf("%s: %q tripped %v", loc.rel, line, hits)
				}
			}
		}
	})

	t.Run("a secret next to a marker value on one line still trips", func(t *testing.T) {
		line := Join(`"encrypted_`, `content"`) + `: "` + SyntheticMarker + `QUJD", ` + skKey("mk")
		hits := cscanHits(t, map[string]string{"testdata/x/plant.json": line + "\n"})
		found := false
		for _, h := range hits {
			if h.Pattern == "PAT-SK" {
				found = true
			}
			if h.Pattern == "PAT-ENC" {
				t.Errorf("the marker value tripped PAT-ENC: %v", h)
			}
		}
		if !found {
			t.Errorf("want the sk- hit, got %v", hits)
		}
	})

	t.Run("a hit report never carries the whole value", func(t *testing.T) {
		v := skKey("rp")
		hits := cscanHits(t, map[string]string{"testdata/x/plant.log": "key " + v + "\n"})
		if len(hits) == 0 {
			t.Fatal("no hit")
		}
		for _, h := range hits {
			if strings.Contains(h.String(), v) || strings.Contains(h.Masked, v[8:]) {
				t.Errorf("report %q carries the value", h)
			}
		}
	})
}

// TestContentColumnCompleteness is the content-scan half of the matrix
// completeness check: the matrix is complete; removing a content cell's
// disposition fails the completeness check; every covered cell has one plant per
// named form, run by the table-driven test; and every pattern a cell cites is
// the reporter of at least one of its planted forms, so no cell cites a pattern
// that never fires.
func TestContentColumnCompleteness(t *testing.T) {
	if bad := CoverageCompleteness(CoverageMatrix); len(bad) > 0 {
		t.Fatalf("CoverageMatrix is incomplete:\n  %s", strings.Join(bad, "\n  "))
	}
	t.Run("removing one content cell fails the check", func(t *testing.T) {
		for i := range CoverageMatrix {
			rows := cloneRows(CoverageMatrix)
			delete(rows[i].Cells, ColContentScan)
			if len(CoverageCompleteness(rows)) == 0 {
				t.Errorf("row %s: dropping the content-scan cell did not fail", CoverageMatrix[i].ID)
			}
		}
	})
	t.Run("a cell citing an unknown content pattern fails the check", func(t *testing.T) {
		rows := cloneRows(CoverageMatrix)
		c := rows[0].Cells[ColContentScan]
		c.Patterns = []string{"PAT-NO-SUCH"}
		rows[0].Cells[ColContentScan] = c
		if len(CoverageCompleteness(rows)) == 0 {
			t.Error("an unknown pattern name was accepted")
		}
	})
	reported, problems := cscanRunPlants(t, CoverageMatrix)
	for _, p := range problems {
		t.Error(p)
	}
	t.Run("every covered cell has a plant per form", func(t *testing.T) {
		if got, want := len(reported), cscanCaseCount(CoverageMatrix); got != want {
			t.Errorf("ran %d (row, form) plants, the matrix names %d", got, want)
		}
		if cscanCaseCount(CoverageMatrix) == 0 {
			t.Fatal("the matrix has no covered content-scan cell")
		}
	})
	t.Run("every cited pattern fires on one of its cell's forms", func(t *testing.T) {
		for _, r := range CoverageMatrix {
			c := r.Cells[ColContentScan]
			if !c.Covered {
				continue
			}
			for _, p := range c.Patterns {
				fired := false
				for _, fn := range c.Forms {
					if reported[r.ID+"/"+fn][p] {
						fired = true
					}
				}
				if !fired {
					t.Errorf("%s: pattern %s is cited but reports none of the cell's forms", r.ID, p)
				}
			}
		}
	})
	t.Run("the cited names are the engine's names", func(t *testing.T) {
		engine := map[string]bool{KeyLayerName: true}
		for _, p := range ContentScanPatterns() {
			engine[p.Name] = true
		}
		for _, n := range CitedPatterns(CoverageMatrix, ColContentScan) {
			if !engine[n] {
				t.Errorf("the matrix cites %s, which the engine does not have", n)
			}
		}
		// the converse: no engine pattern is dead weight
		cited := map[string]bool{}
		for _, n := range CitedPatterns(CoverageMatrix, ColContentScan) {
			cited[n] = true
		}
		var unused []string
		for n := range engine {
			if !cited[n] {
				unused = append(unused, n)
			}
		}
		sort.Strings(unused)
		if len(unused) > 0 {
			t.Errorf("engine patterns no matrix cell cites: %v", unused)
		}
	})
}

func TestContentScanScope(t *testing.T) {
	cases := map[string]bool{
		"testdata/a.bin":                      true,
		"testdata/plants/x.json":              true,
		"internal/zz/testdata/deep/a.zzq":     true,
		"docs/readme.md":                      true,
		".env.example":                        true,
		"aliases.example.json":                true,
		"internal/upstream/chatgpt/x.go":      false,
		"cmd/gateway/main.go":                 false,
		"README.md":                           false,
		"sub/.env.example":                    false,
		"testdata/../internal/x.go":           false,
		"/testdata/x":                         false,
		"":                                    false,
		"testdatax/a.txt":                     false,
		"internal/testdata":                   false, // the file named testdata, not a directory
		"nottestdata/x.json":                  false,
		"internal/zz/testdata/../../x/y.json": false,
		"docs":                                false,
		"aliases.example.json/x":              false,
		"testdata/plants/no_ext":              true,
		"testdata/plants/a.b.c.json":          true,
	}
	for rel, want := range cases {
		if got := ContentScanInScope(rel); got != want {
			t.Errorf("ContentScanInScope(%q) = %v, want %v", rel, got, want)
		}
	}
}

func TestContentScanDefaultScopeAndExplicitPaths(t *testing.T) {
	line := skKey("sp") + "\n"
	files := map[string]string{
		"testdata/plants/a.zzq": line,
		"testdata/runs/r/b":     line,
		"testdata/c.bin":        line,
		"docs/d.md":             line,
		".env.example":          line,
		"aliases.example.json":  line,
		"internal/zz/x.go":      "package zz // " + skKey("go") + "\n", // out of the default scope
		"README.md":             line,                                  // out of the default scope
	}
	t.Run("default scope", func(t *testing.T) {
		hits := cscanHits(t, cscanCopyMap(files))
		got := map[string]bool{}
		for _, h := range hits {
			got[h.File] = true
		}
		want := []string{"testdata/plants/a.zzq", "testdata/runs/r/b", "testdata/c.bin", "docs/d.md", ".env.example", "aliases.example.json"}
		for _, w := range want {
			if !got[w] {
				t.Errorf("default scope missed %s", w)
			}
		}
		for _, out := range []string{"internal/zz/x.go", "README.md"} {
			if got[out] {
				t.Errorf("default scope reached %s", out)
			}
		}
	})
	t.Run("explicit paths reach what they name, in or out of the default scope", func(t *testing.T) {
		hits := cscanHits(t, cscanCopyMap(files), "README.md", "testdata/runs")
		got := map[string]bool{}
		for _, h := range hits {
			got[h.File] = true
		}
		if !got["README.md"] || !got["testdata/runs/r/b"] || got["testdata/plants/a.zzq"] || got[".env.example"] {
			t.Errorf("explicit paths scanned %v", got)
		}
	})
	t.Run("an absolute path under the root is accepted", func(t *testing.T) {
		root := writeTree(t, map[string]string{"go.mod": "module zz\n", "testdata/x/a.log": line})
		hits, err := RunContentScan(root, []string{filepath.Join(root, "testdata", "x", "a.log")})
		if err != nil || len(hits) == 0 || hits[0].File != "testdata/x/a.log" {
			t.Errorf("hits %v err %v", hits, err)
		}
	})
	t.Run("fail closed: outside the root, missing, and the root itself", func(t *testing.T) {
		root := writeTree(t, map[string]string{"go.mod": "module zz\n", "testdata/x/a.log": "ok\n"})
		for _, p := range []string{"../escape", "testdata/../../escape", "testdata/none.log", ".", filepath.Dir(root)} {
			if _, err := RunContentScan(root, []string{p}); err == nil {
				t.Errorf("path %q was accepted", p)
			}
		}
	})
	t.Run("a binary file is scanned whole", func(t *testing.T) {
		body := "\x00\x00\x00binary head\n" + skKey("bn") + "\n"
		hits := cscanHits(t, map[string]string{"testdata/x/blob.bin": body})
		if len(hits) == 0 {
			t.Error("a NUL in the head hid a credential")
		}
	})
	t.Run("a symbolic link is not followed", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks")
		}
		root := writeTree(t, map[string]string{"go.mod": "module zz\n"})
		outside := writeTree(t, map[string]string{"secret.txt": line})
		if err := os.MkdirAll(filepath.Join(root, "testdata", "x"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "testdata", "x", "link.txt")); err != nil {
			t.Skip("cannot symlink here")
		}
		hits, err := RunContentScan(root, []string{"testdata"})
		if err != nil || len(hits) != 0 {
			t.Errorf("a link out of the root was followed: %v %v", hits, err)
		}
	})
	t.Run("CRLF lines are scanned", func(t *testing.T) {
		hits := cscanHits(t, map[string]string{"testdata/x/a.log": "a\r\nkey " + skKey("cr") + "\r\n"})
		if len(hits) == 0 || hits[0].N != 2 {
			t.Errorf("hits %v", hits)
		}
	})
}

func cscanCopyMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func TestContentScanPatternNames(t *testing.T) {
	data := []byte("x\n" + skKey("pn") + "\n" + oatKey("pm") + "\n")
	got := ContentScanPatternNames(data)
	have := map[string]bool{}
	for _, n := range got {
		have[n] = true
	}
	if !have["PAT-SK"] || !have["PAT-OAT"] || !sort.StringsAreSorted(got) {
		t.Errorf("names %v", got)
	}
	for _, n := range got {
		if strings.Contains(n, "sk-") {
			t.Errorf("a name carries a value: %q", n)
		}
	}
	if len(ContentScanPatternNames([]byte("nothing here\n"))) != 0 {
		t.Error("a clean text reported names")
	}
}

// TestContentScanCommand runs the built command: exit 0 on a clean tree, 1 on a
// planted hit (and the value is not printed), 2 on a path that is not there.
func TestContentScanCommand(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "contentscan")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	build := exec.Command("go", "build", "-o", bin, "./cmd/contentscan")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	run := func(root string, args ...string) (int, string) {
		cmd := exec.Command(bin, args...)
		cmd.Dir = root
		var buf bytes.Buffer
		cmd.Stdout, cmd.Stderr = &buf, &buf
		err := cmd.Run()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return code, buf.String()
	}
	v := skKey("cm")
	clean := writeTree(t, map[string]string{"go.mod": "module zz\n", "testdata/x/a.log": "nothing\n"})
	if code, out := run(clean); code != 0 || !strings.Contains(out, "PASSED") {
		t.Errorf("clean tree: exit %d\n%s", code, out)
	}
	dirty := writeTree(t, map[string]string{"go.mod": "module zz\n", "testdata/x/a.log": "key " + v + "\n"})
	code, out := run(dirty)
	if code != 1 || !strings.Contains(out, "FAILED") || !strings.Contains(out, "PAT-SK") || strings.Contains(out, v) {
		t.Errorf("dirty tree: exit %d\n%s", code, out)
	}
	if code, _ := run(dirty, "testdata/x/a.log"); code != 1 {
		t.Errorf("explicit path: exit %d", code)
	}
	if code, _ := run(dirty, "testdata/none"); code != 2 {
		t.Errorf("missing path: exit %d", code)
	}
}
