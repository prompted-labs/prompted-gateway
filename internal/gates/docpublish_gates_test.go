package gates

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// docPublishCase is one corpus case: the text of a file, and whether the gate
// must flag it.
type docPublishCase struct {
	name string
	text string
	hit  bool
}

// docPublishCorpus is the gate's corpus: 47 cases, 27 that must trip the gate and
// 20 that must not. The corpus lives under internal/gates/, outside the gate's
// scope. Every case must pass.
func docPublishCorpus() []docPublishCase {
	return []docPublishCase{
		// 27 expect a hit.
		{"hit dockerfile bare", "#   docker run --rm -p 8080:8080 \\\n", true},
		{"hit makefile echo bare", "\t@echo \"    $(DOCKER) run --rm -p 8080:8080 \\\\\"\n", true},
		{"hit readme bare", "```\ndocker run --rm -p 8080:8080 prompted-gateway\n```\n", true},
		{"hit bare port only", "docker run -p 8080 img\n", true},
		{"hit bare with proto", "docker run -p 8080:8080/tcp img\n", true},
		{"hit all interfaces", "docker run -p 0.0.0.0:8080:8080 img\n", true},
		{"hit lan address", "docker run -p 192.168.1.5:8080:8080 img\n", true},
		{"hit unbracketed ipv6", "docker run -p ::1:8080:8080 img\n", true},
		{"hit localhost name", "docker run -p localhost:8080:8080 img\n", true},
		{"hit capital p", "docker run -P img\n", true},
		{"hit publish-all", "docker run --publish-all img\n", true},
		{"hit publish equals", "docker run --publish=8080:8080 img\n", true},
		{"hit publish space", "docker run --publish 8080:8080 img\n", true},
		{"hit short equals", "docker run -p=8080:8080 img\n", true},
		{"hit glued", "docker run -p8080:8080 img\n", true},
		{"hit variable host", "docker run -p ${PORT}:8080 img\n", true},
		{"hit variable spec", "docker run -p $PORTSPEC img\n", true},
		{"hit quoted bare", "docker run -p \"8080:8080\" img\n", true},
		{"hit dangling", "docker run -p\n", true},
		{"hit continuation bare", "docker run \\\n  -p 8080:8080 \\\n  img\n", true},
		{"hit podman", "podman run -p 8080:8080 img\n", true},
		{"hit colon shape outside container", "run-it -p 8080:8080\n", true},
		{"hit compose short bare", "services:\n  gw:\n    ports:\n      - \"8080:8080\"\n", true},
		{"hit compose unquoted bare", "    ports:\n      - 8080:8080\n", true},
		{"hit compose single port", "    ports:\n      - 8080\n", true},
		{"hit compose long form", "    ports:\n      - target: 80\n        published: 8080\n", true},
		{"hit compose flow bare", "    ports: [\"8080:8080\"]\n", true},

		// 20 expect no hit.
		{"ok loopback", "docker run -p 127.0.0.1:8080:8080 img\n", false},
		{"ok loopback proto", "docker run -p 127.0.0.1:8080:8080/tcp img\n", false},
		{"ok bracketed ipv6", "docker run -p [::1]:8080:8080 img\n", false},
		{"ok ephemeral host port", "docker run -p 127.0.0.1::8080 img\n", false},
		{"ok placeholder text", "WARN: publish with -p 127.0.0.1:<port>:<port> only\ndocker run -p 127.0.0.1:<port>:<port> img\n", false},
		{"ok publish equals loopback", "docker run --publish=127.0.0.1:8080:8080 img\n", false},
		{"ok publish space loopback", "docker run --publish 127.0.0.1:8080:8080 img\n", false},
		{"ok makefile echo safe", "\t@echo \"    $(DOCKER) run --rm -p 127.0.0.1:8080:8080 \\\\\"\n", false},
		{"ok compose short safe", "    ports:\n      - \"127.0.0.1:8080:8080\"\n", false},
		{"ok compose flow safe", "    ports: [\"127.0.0.1:8080:8080\"]\n", false},
		{"ok compose block ends before other keys", "    ports:\n      - \"127.0.0.1:8080:8080\"\n    environment:\n      - 8080:8080\n", false},
		{"ok go test parallel", "go test -p 4 ./...\n", false},
		{"ok compose project name", "docker compose -p myproj up\n", false},
		{"ok mkdir make var", "mkdir -p $(BIN_DIR)\n", false},
		{"ok mkdir path", "mkdir -p /tmp/x\n", false},
		{"ok ssh port", "ssh -p 22 host\n", false},
		{"ok grep perl without container", "grep -P 'a+' file\n", false},
		{"ok cp preserve", "cp -p a b\n", false},
		{"ok prose", "The gateway listens on port 8080 of the loopback interface.\n", false},
		{"ok continuation safe", "docker run \\\n  -p 127.0.0.1:8080:8080 \\\n  img\n", false},
	}
}

func TestDocPublishCorpus(t *testing.T) {
	cases := docPublishCorpus()
	hits, oks := 0, 0
	for _, c := range cases {
		if c.hit {
			hits++
		} else {
			oks++
		}
	}
	if len(cases) != 47 || hits != 27 || oks != 20 {
		t.Fatalf("corpus drifted: %d cases (%d hit, %d ok), want 47 (27, 20)", len(cases), hits, oks)
	}
	for _, c := range cases {
		got := DocPublishScanText("corpus.md", c.text)
		if c.hit && len(got) == 0 {
			t.Errorf("%s: expected a hit, got none", c.name)
		}
		if !c.hit && len(got) != 0 {
			t.Errorf("%s: expected no hit, got %v", c.name, got)
		}
	}
}

// TestDocPublishRuleNamesAndLines pins which rule fires on which line for one
// case of each rule, so a rule cannot silently change into another.
func TestDocPublishRuleNamesAndLines(t *testing.T) {
	cases := []struct {
		text string
		want []DocPublishHit
	}{
		{"x\ndocker run --publish-all img\n", []DocPublishHit{{"f", 2, DocPublishRulePublishAll}}},
		{"docker run -P img\n", []DocPublishHit{{"f", 1, DocPublishRuleCapitalP}}},
		{"docker run -p 0.0.0.0:8080:8080 img\n", []DocPublishHit{{"f", 1, DocPublishRuleUnsafeValue}}},
		{"docker run -p\n", []DocPublishHit{{"f", 1, DocPublishRuleDangling}}},
		{"ports:\n  - 8080:8080\n", []DocPublishHit{{"f", 2, DocPublishRuleComposeItem}}},
		{"ports:\n  - target: 80\n    published: 8080\n", []DocPublishHit{{"f", 2, DocPublishRuleComposeLong}, {"f", 3, DocPublishRuleComposeLong}}},
		{"ports: [\"127.0.0.1:1:1\", \"8080:8080\"]\n", []DocPublishHit{{"f", 1, DocPublishRuleComposeInline}}},
		{"docker run -p 8080:8080 -p 127.0.0.1:9:9 -p 7:7 img\n", []DocPublishHit{{"f", 1, DocPublishRuleUnsafeValue}, {"f", 1, DocPublishRuleUnsafeValue}}},
		{"docker run -p 8080:8080 img\r\n", []DocPublishHit{{"f", 1, DocPublishRuleUnsafeValue}}},
		// Container context from the previous physical line (a bare port has no colon shape).
		{"docker run \\\n  -p 8080 \\\n  img\n", []DocPublishHit{{"f", 2, DocPublishRuleUnsafeValue}}},
		{"go test \\\n  -p 4 ./...\n", nil},
		// A value left on the next physical line is a dangling flag, backslash or not.
		{"docker run -p \\\n  127.0.0.1:8080:8080 img\n", []DocPublishHit{{"f", 1, DocPublishRuleDangling}}},
		// The container-tool name alone sets the context, for the second tool too.
		{"podman run -p 8080 img\n", []DocPublishHit{{"f", 1, DocPublishRuleUnsafeValue}}},
		// The long publish flag counts as container context on its own.
		{"run-it --pub" + "lish 8080 img\n", []DocPublishHit{{"f", 1, DocPublishRuleUnsafeValue}}},
	}
	for _, c := range cases {
		got := DocPublishScanText("f", c.text)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("text %q: got %v, want %v", c.text, got, c.want)
		}
	}
}

// docPublishCopyScope copies the files the gate covers from the real tree into a new
// directory with no .git, so the gate walks it by directory. It returns the
// copy and the copied relative paths.
func docPublishCopyScope(t *testing.T, root string) (string, []string) {
	t.Helper()
	files, err := docPublishFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	for _, rel := range files {
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dst, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dst, files
}

// docPublishAppend appends line to the file at rel in root and returns the
// 1-based line number of the appended line.
func docPublishAppend(t *testing.T, root, rel, line string) int {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if s != "" && !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	before := strings.Count(s, "\n")
	if err := os.WriteFile(p, []byte(s+line+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return before + 1
}

// docPublishDelta returns the hits in after that are not in before.
func docPublishDelta(before, after []DocPublishHit) []DocPublishHit {
	have := map[DocPublishHit]int{}
	for _, h := range before {
		have[h]++
	}
	var out []DocPublishHit
	for _, h := range after {
		if have[h] > 0 {
			have[h]--
			continue
		}
		out = append(out, h)
	}
	return out
}

// TestDocPublishTempCopyPlants: in temp copies of the real in-scope files, a
// planted bare publish flag and a planted all-interfaces publish flag each trip
// the gate in README.md and Makefile, and in every other in-scope place; the
// loopback form does not; the same plants outside the scope do not. The check is
// a delta against the copy's own starting hits, so it measures the plant and not
// whatever the copied text already holds.
func TestDocPublishTempCopyPlants(t *testing.T) {
	root := repoRoot(t)
	plants := map[string]string{
		"bare -p":                  "docker run --rm -p 8080:8080 prompted-gateway",
		"all-interfaces --publish": "docker run --publish 0.0.0.0:8080:8080 prompted-gateway",
	}
	safe := "docker run --rm -p 127.0.0.1:8080:8080 prompted-gateway"

	// Targets: the root files, and a new file under docs/ (created in the copy,
	// so it need not exist in the real tree).
	targets := []string{"README.md", "Makefile", "Dockerfile", ".env.example", "docs/plant_check.md"}

	for _, target := range targets {
		for name, plant := range plants {
			t.Run(target+" "+name, func(t *testing.T) {
				dst, _ := docPublishCopyScope(t, root)
				if _, err := os.Stat(filepath.Join(dst, filepath.FromSlash(target))); err != nil {
					if err := os.MkdirAll(filepath.Dir(filepath.Join(dst, filepath.FromSlash(target))), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(dst, filepath.FromSlash(target)), nil, 0o644); err != nil {
						t.Fatal(err)
					}
				}
				base, err := RunDocPublish(dst)
				if err != nil {
					t.Fatal(err)
				}
				line := docPublishAppend(t, dst, target, plant)
				got, err := RunDocPublish(dst)
				if err != nil {
					t.Fatal(err)
				}
				d := docPublishDelta(base.Hits, got.Hits)
				if len(d) != 1 || d[0].File != target || d[0].Line != line {
					t.Fatalf("plant at %s:%d: delta = %v, want exactly that line", target, line, d)
				}
			})
		}
		t.Run(target+" loopback control", func(t *testing.T) {
			dst, _ := docPublishCopyScope(t, root)
			if _, err := os.Stat(filepath.Join(dst, filepath.FromSlash(target))); err != nil {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(dst, filepath.FromSlash(target))), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dst, filepath.FromSlash(target)), nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			base, err := RunDocPublish(dst)
			if err != nil {
				t.Fatal(err)
			}
			docPublishAppend(t, dst, target, safe)
			got, err := RunDocPublish(dst)
			if err != nil {
				t.Fatal(err)
			}
			if d := docPublishDelta(base.Hits, got.Hits); len(d) != 0 {
				t.Fatalf("the loopback form tripped the gate in %s: %v", target, d)
			}
		})
	}

	// Controls outside the scope: the same plant is not read.
	t.Run("out of scope plants are not scanned", func(t *testing.T) {
		dst, _ := docPublishCopyScope(t, root)
		base, err := RunDocPublish(dst)
		if err != nil {
			t.Fatal(err)
		}
		for _, rel := range []string{
			"notes/other.md",
			"internal/gates/note.md",
			"docs_other/note.md",
			"notes/README.md",
		} {
			p := filepath.Join(dst, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(plants["bare -p"]+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		got, err := RunDocPublish(dst)
		if err != nil {
			t.Fatal(err)
		}
		if d := docPublishDelta(base.Hits, got.Hits); len(d) != 0 {
			t.Fatalf("a plant outside the scope was scanned: %v", d)
		}
	})
}

// TestDocPublishRealTree: the gate passes on the tree as it stands. It fails
// closed: the gate must have scanned the four named root files, and a missing
// one is an error, never a clean result.
func TestDocPublishRealTree(t *testing.T) {
	root := repoRoot(t)
	rep, err := RunDocPublish(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range docPublishRootFiles() {
		found := false
		for _, s := range rep.Scanned {
			if s == f {
				found = true
			}
		}
		if !found {
			t.Errorf("real tree: %s was not scanned", f)
		}
	}
	for _, h := range rep.Hits {
		t.Errorf("doc publish-flag hit on the real tree: %s", h)
	}
}

func TestDocPublishFailsClosed(t *testing.T) {
	full := map[string]string{
		"README.md":    "ok\n",
		"Dockerfile":   "FROM x\n",
		"Makefile":     "all:\n",
		".env.example": "A=1\n",
	}
	if _, err := RunDocPublish(writeTree(t, full)); err != nil {
		t.Fatalf("a complete clean tree must pass: %v", err)
	}
	for _, drop := range docPublishRootFiles() {
		files := map[string]string{}
		for k, v := range full {
			if k != drop {
				files[k] = v
			}
		}
		if _, err := RunDocPublish(writeTree(t, files)); err == nil {
			t.Errorf("a tree without %s returned no error", drop)
		}
	}
	// A missing root file is an error even when other in-scope files bring the
	// scanned count up to the number of root files.
	more := map[string]string{"Dockerfile": "FROM x\n", "Makefile": "all:\n", ".env.example": "A=1\n", "docs/a.md": "a\n", "docs/b.md": "b\n"}
	if _, err := RunDocPublish(writeTree(t, more)); err == nil {
		t.Error("a tree without README.md but with other docs returned no error")
	}
	// A root file that holds a NUL byte is skipped as binary; the gate must not
	// then report a clean result over fewer files than it was required to read.
	bin := map[string]string{}
	for k, v := range full {
		bin[k] = v
	}
	bin["README.md"] = "a\x00b\n"
	if _, err := RunDocPublish(writeTree(t, bin)); err == nil {
		t.Error("a binary README.md returned a clean result")
	}
	if _, err := RunDocPublish(t.TempDir()); err == nil {
		t.Error("an empty directory returned no error")
	}
}

// TestDocPublishScopePin pins the scope: the four root files and docs/, with the
// directory constant ending in "/".
func TestDocPublishScopePin(t *testing.T) {
	if got, want := docPublishRootFiles(), []string{"README.md", "Dockerfile", "Makefile", ".env.example"}; !reflect.DeepEqual(got, want) {
		t.Errorf("root files = %v, want %v", got, want)
	}
	if !strings.HasSuffix(docPublishDocsDir, "/") {
		t.Errorf("directory constant %q does not end in a slash", docPublishDocsDir)
	}
	in := []string{"README.md", "Dockerfile", "Makefile", ".env.example", "docs/a.md", "docs/x/y/z.md"}
	out := []string{"README.md.bak", "sub/README.md", "docs", "docs_other/a.md", "internal/gates/docpublish_gates.go", ".env"}
	for _, p := range in {
		if !docPublishInScope(p) {
			t.Errorf("%s should be in scope", p)
		}
	}
	for _, p := range out {
		if docPublishInScope(p) {
			t.Errorf("%s should be out of scope", p)
		}
	}
	dst := writeTree(t, map[string]string{
		"README.md":         "ok\n",
		"Dockerfile":        "FROM x\n",
		"Makefile":          "all:\n",
		".env.example":      "A=1\n",
		"docs/deep/er/d.md": "ports: [\"8080:8080\"]\n",
	})
	rep, err := RunDocPublish(dst)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Hits) != 1 {
		t.Errorf("hits = %v, want one in docs/", rep.Hits)
	}
}

// TestDocPublishGitModeAgrees runs the gate over the scope of the real tree (git
// mode in a checkout, the walk otherwise) and over a no-git copy of the same
// files: both must list the same scanned files and the same hits.
func TestDocPublishGitModeAgrees(t *testing.T) {
	root := repoRoot(t)
	a, err := RunDocPublish(root)
	if err != nil {
		t.Fatal(err)
	}
	dst, _ := docPublishCopyScope(t, root)
	b, err := RunDocPublish(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(a.Scanned, b.Scanned) || !reflect.DeepEqual(a.Hits, b.Hits) {
		t.Errorf("git and walk modes disagree:\n git:  %v %v\n walk: %v %v", a.Scanned, a.Hits, b.Scanned, b.Hits)
	}
}

// TestDocPublishSelfMatch: the gate applied to its own source file reports
// nothing (the self-match rule in doc.go).
func TestDocPublishSelfMatch(t *testing.T) {
	b, err := os.ReadFile("docpublish_gates.go")
	if err != nil {
		t.Fatal(err)
	}
	if len(b) == 0 {
		t.Fatal("docpublish_gates.go is empty")
	}
	for _, h := range DocPublishScanText("internal/gates/docpublish_gates.go", string(b)) {
		t.Errorf("the gate matches its own source: %s", h)
	}
}
