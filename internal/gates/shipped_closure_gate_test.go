package gates

import (
	"errors"
	"strings"
	"testing"
)

// shippedTree plants a module with cmd/gateway, the six blocked tooling packages
// and one intermediate package, and returns its root. gateway is the source of
// cmd/gateway; extra adds or overrides files.
func shippedTree(t *testing.T, gateway string, extra map[string]string) string {
	t.Helper()
	files := map[string]string{
		"go.mod":                 "module planted\n\ngo 1.22\n",
		"cmd/gateway/main.go":    gateway,
		"internal/clean/c.go":    "package clean\n\nvar C = 1\n",
		"internal/mid/mid.go":    "package mid\n\nimport _ \"planted/internal/clean\"\n",
		"internal/upstream/x.go": "package upstream\n",
	}
	for _, b := range shippedBlocked {
		name := b[strings.LastIndex(b, "/")+1:]
		files[b+"/"+name+".go"] = "package " + name + "\n\nvar X = 1\n"
	}
	for k, v := range extra {
		files[k] = v
	}
	return writeTree(t, files)
}

func shippedHits(t *testing.T, root string) []ShippedHit {
	t.Helper()
	hits, err := CheckShippedImportBoundary(root)
	if errors.Is(err, ErrNoGoTool) {
		t.Fatal("the go tool is not on PATH; the shipped-closure gate cannot run and must not pass silently")
	}
	if err != nil {
		t.Fatal(err)
	}
	return hits
}

func blockedName(b string) string { return b[strings.LastIndex(b, "/")+1:] }

// TestShippedImportBoundary: no package linked into the shipped binary (the
// non-test import closure of cmd/gateway) may be one of the six tooling
// packages. It is red on a blank, aliased, dot and transitive import, and green
// on test-only and build-tagged imports, which are not linked.
func TestShippedImportBoundary(t *testing.T) {
	t.Run("the blocked list and the target list are pinned", func(t *testing.T) {
		want := []string{"fixmin", "extract", "fp", "harness", "livetracer", "tracer"}
		have := map[string]bool{}
		for _, b := range shippedBlocked {
			if !strings.HasPrefix(b, "internal/upstream/chatgpt/") {
				t.Errorf("blocked entry %q is not a chatgpt subpackage", b)
			}
			have[blockedName(b)] = true
		}
		if len(shippedBlocked) != len(want) {
			t.Errorf("blocked list has %d entries, pinned %d: %v", len(shippedBlocked), len(want), shippedBlocked)
		}
		for _, w := range want {
			if !have[w] {
				t.Errorf("blocked list lacks %s", w)
			}
		}
		// the build matrix is pinned: 12 distinct builds, every combination of
		// linux, darwin, windows x amd64, arm64 x cgo 0, 1
		seen := map[ShippedTarget]bool{}
		for _, tg := range shippedTargets {
			seen[tg] = true
		}
		if len(shippedTargets) != 12 || len(seen) != 12 {
			t.Errorf("want 12 distinct builds, got %d (%d distinct)", len(shippedTargets), len(seen))
		}
		for _, goos := range []string{"linux", "darwin", "windows"} {
			for _, arch := range []string{"amd64", "arm64"} {
				for _, cgo := range []string{"0", "1"} {
					if !seen[ShippedTarget{GOOS: goos, GOARCH: arch, CGO: cgo}] {
						t.Errorf("the build matrix lacks %s/%s cgo=%s", goos, arch, cgo)
					}
				}
			}
		}
	})

	t.Run("the real tree links none of them, on every target", func(t *testing.T) {
		root := repoRoot(t)
		if hits := shippedHits(t, root); len(hits) != 0 {
			t.Errorf("shipped closure links a tooling package: %v", hits)
		}
		for _, goos := range shippedTargets {
			pkgs, err := ShippedClosure(root, goos)
			if err != nil {
				t.Fatal(err)
			}
			have := map[string]bool{}
			for _, p := range pkgs {
				have[p] = true
			}
			// The closure is not vacuous: the server, the ChatGPT adapter and
			// its credential store are linked, and the gate sees them.
			for _, want := range []string{"cmd/gateway", "internal/server", "internal/upstream/chatgpt", "internal/upstream/chatgpt/internal/codexstore"} {
				if !have[want] {
					t.Errorf("%s: closure lacks %s (%d packages)", goos, want, len(pkgs))
				}
			}
		}
	})

	t.Run("a clean planted tree passes", func(t *testing.T) {
		src := "package main\n\nimport _ \"planted/internal/mid\"\n\nfunc main() {}\n"
		if hits := shippedHits(t, shippedTree(t, src, nil)); len(hits) != 0 {
			t.Errorf("clean tree reported %v", hits)
		}
	})

	for _, b := range shippedBlocked {
		name := blockedName(b)
		imp := "planted/" + b
		forms := map[string]string{
			"blank":   "package main\n\nimport _ \"" + imp + "\"\n\nfunc main() {}\n",
			"aliased": "package main\n\nimport zz \"" + imp + "\"\n\nvar _ = zz.X\n\nfunc main() {}\n",
			"dot":     "package main\n\nimport . \"" + imp + "\"\n\nvar _ = X\n\nfunc main() {}\n",
		}
		for form, src := range forms {
			t.Run(name+" "+form+" import is red", func(t *testing.T) {
				hits := shippedHits(t, shippedTree(t, src, nil))
				if len(hits) == 0 || hits[0].Pkg != b {
					t.Errorf("want %s reported, got %v", b, hits)
				}
			})
		}
		t.Run(name+" transitive import is red", func(t *testing.T) {
			root := shippedTree(t, "package main\n\nimport _ \"planted/internal/mid\"\n\nfunc main() {}\n",
				map[string]string{"internal/mid/mid.go": "package mid\n\nimport _ \"planted/internal/clean\"\nimport _ \"" + imp + "\"\n"})
			hits := shippedHits(t, root)
			if len(hits) == 0 || hits[0].Pkg != b {
				t.Errorf("want %s reported through the intermediate package, got %v", b, hits)
			}
		})
	}

	t.Run("a sub-package of a blocked package is red", func(t *testing.T) {
		root := shippedTree(t, "package main\n\nimport _ \"planted/internal/upstream/chatgpt/fixmin/cmd/minimize\"\n\nfunc main() {}\n",
			map[string]string{"internal/upstream/chatgpt/fixmin/cmd/minimize/m.go": "package minimize\n"})
		hits := shippedHits(t, root)
		if len(hits) == 0 || !strings.HasSuffix(hits[0].Pkg, "fixmin/cmd/minimize") {
			t.Errorf("want the nested package reported, got %v", hits)
		}
	})

	t.Run("a platform-specific import is red on that platform only", func(t *testing.T) {
		root := shippedTree(t, "package main\n\nfunc main() {}\n", map[string]string{
			"cmd/gateway/only_windows.go": "package main\n\nimport _ \"planted/internal/upstream/chatgpt/harness\"\n",
		})
		hits := shippedHits(t, root)
		if len(hits) != 4 {
			t.Fatalf("want four windows hits (2 architectures x 2 cgo settings), got %v", hits)
		}
		for _, h := range hits {
			if h.Target.GOOS != "windows" {
				t.Errorf("hit on %s, want windows only", h.Target)
			}
		}
	})

	// A file selected by architecture or by the cgo setting. Each plant
	// blank-imports the tracer; the hits must be exactly the builds the
	// constraint selects, whatever the host that runs the gate.
	constraints := []struct {
		name, constraint string
		selects          func(ShippedTarget) bool
	}{
		{"amd64", "amd64", func(t ShippedTarget) bool { return t.GOARCH == "amd64" }},
		{"arm64", "arm64", func(t ShippedTarget) bool { return t.GOARCH == "arm64" }},
		{"linux and not cgo", "linux && !cgo", func(t ShippedTarget) bool { return t.GOOS == "linux" && t.CGO == "0" }},
		{"not cgo", "!cgo", func(t ShippedTarget) bool { return t.CGO == "0" }},
		{"cgo", "cgo", func(t ShippedTarget) bool { return t.CGO == "1" }},
		{"windows and arm64 and cgo", "windows && arm64 && cgo", func(t ShippedTarget) bool {
			return t.GOOS == "windows" && t.GOARCH == "arm64" && t.CGO == "1"
		}},
	}
	hostile := map[string][]string{
		"ambient amd64 with cgo": {"GOARCH=amd64", "CGO_ENABLED=1"},
		"ambient arm64 no cgo":   {"GOARCH=arm64", "CGO_ENABLED=0"},
	}
	for _, c := range constraints {
		root := shippedTree(t, "package main\n\nfunc main() {}\n", map[string]string{
			"cmd/gateway/tagged.go": "//go:build " + c.constraint + "\n\npackage main\n\nimport _ \"planted/internal/upstream/chatgpt/tracer\"\n",
		})
		check := func(t *testing.T) {
			t.Helper()
			want := 0
			for _, tg := range shippedTargets {
				if c.selects(tg) {
					want++
				}
			}
			got := map[ShippedTarget]bool{}
			for _, h := range shippedHits(t, root) {
				got[h.Target] = true
			}
			if len(got) != want {
				t.Errorf("want the %d builds that %q selects, got %d: %v", want, c.constraint, len(got), got)
			}
			for tg := range got {
				if !c.selects(tg) {
					t.Errorf("hit on %s, which %q does not select", tg, c.constraint)
				}
			}
		}
		t.Run("a "+c.name+" constraint file is red exactly where it is built", check)
		for hn, env := range hostile {
			t.Run("a "+c.name+" constraint file is red under "+hn, func(t *testing.T) {
				for _, kv := range env {
					k, v, _ := strings.Cut(kv, "=")
					t.Setenv(k, v)
				}
				check(t)
			})
		}
	}

	t.Run("test-only and build-tagged imports are not linked and pass", func(t *testing.T) {
		root := shippedTree(t, "package main\n\nfunc main() {}\n", map[string]string{
			"cmd/gateway/main_test.go": "package main\n\nimport _ \"planted/internal/upstream/chatgpt/tracer\"\n",
			"cmd/gateway/live.go":      "//go:build live\n\npackage main\n\nimport _ \"planted/internal/upstream/chatgpt/harness\"\n",
		})
		if hits := shippedHits(t, root); len(hits) != 0 {
			t.Errorf("test-only or tagged import reported %v", hits)
		}
	})

	t.Run("fails closed on an unloadable import and on a missing main", func(t *testing.T) {
		bad := shippedTree(t, "package main\n\nimport _ \"planted/internal/nowhere\"\n\nfunc main() {}\n", nil)
		if _, err := CheckShippedImportBoundary(bad); err == nil {
			t.Error("an unloadable import passed")
		}
		none := writeTree(t, map[string]string{"go.mod": "module planted\n\ngo 1.22\n", "internal/clean/c.go": "package clean\n"})
		if _, err := CheckShippedImportBoundary(none); err == nil {
			t.Error("a tree with no cmd/gateway passed")
		}
	})
}
