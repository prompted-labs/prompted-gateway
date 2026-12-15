package gates

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ciPlant replaces old with repl in the workflow text and fails the test unless
// old occurs exactly want times, so a plant can never pass by matching nothing.
func ciPlant(t *testing.T, s, old, repl string, want int) string {
	t.Helper()
	if n := strings.Count(s, old); n != want {
		t.Fatalf("plant %q: occurs %d times, want %d", old, n, want)
	}
	return strings.ReplaceAll(s, old, repl)
}

// TestCIWiring: the closure-gating CI steps cannot be replaced by a
// pass-through, and the workflow keeps read-only permissions and pinned actions.
// The real workflow is clean, and every planted weakening is reported.
func TestCIWiring(t *testing.T) {
	root := repoRoot(t)
	real, err := RunCIWiring(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range real {
		t.Errorf("real workflow: %s", p)
	}

	raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(CIWorkflowPath)))
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	if p := CheckCIWiring(src); len(p) != 0 {
		t.Fatalf("clean workflow text reported %v", p)
	}

	cases := []struct {
		name string
		mut  func(string) string
		want string // substring of at least one reported problem
	}{
		{"secret-scan step replaced by true", func(s string) string {
			return ciPlant(t, s, "run: make secret-scan", "run: true", 1)
		}, `"make secret-scan"`},
		{"check step replaced by true", func(s string) string {
			return ciPlant(t, s, "run: make check\n", "run: true\n", 1)
		}, `"make check"`},
		{"check step suffixed with || true", func(s string) string {
			return ciPlant(t, s, "run: make check\n", "run: make check || true\n", 1)
		}, `"make check"`},
		{"secret-scan step suffixed with || true", func(s string) string {
			return ciPlant(t, s, "run: make secret-scan", "run: make secret-scan || true", 1)
		}, `"make secret-scan"`},
		{"check step removed", func(s string) string {
			return ciPlant(t, s, "      - name: Check (lint + vet + test + seal fuzz + content scan + fmt)\n        run: make check\n", "", 1)
		}, `"make check"`},
		{"continue-on-error on the check step", func(s string) string {
			return ciPlant(t, s, "run: make check\n", "run: make check\n        continue-on-error: true\n", 1)
		}, "continue-on-error"},
		{"continue-on-error on the secret-scan step", func(s string) string {
			return ciPlant(t, s, "run: make secret-scan\n", "run: make secret-scan\n        continue-on-error: true\n", 1)
		}, "continue-on-error"},
		{"if guard on the check step", func(s string) string {
			return ciPlant(t, s, "run: make check\n", "run: make check\n        if: false\n", 1)
		}, "carries a if key"},
		{"job-level if on the check job", func(s string) string {
			return ciPlant(t, s, "  check:\n", "  check:\n    if: false\n", 1)
		}, "job-level if"},
		{"job-level continue-on-error on the secret-scan job", func(s string) string {
			return ciPlant(t, s, "  secret-scan:\n", "  secret-scan:\n    continue-on-error: true\n", 1)
		}, "continue-on-error"},
		{"continue-on-error on a step that is not a required one", func(s string) string {
			return ciPlant(t, s, "run: go mod verify\n", "run: go mod verify\n        continue-on-error: true\n", 1)
		}, "continue-on-error"},
		{"permissions block removed", func(s string) string {
			return ciPlant(t, s, "permissions:\n  contents: read\n", "", 1)
		}, "no top-level permissions"},
		{"permissions grants write", func(s string) string {
			return ciPlant(t, s, "permissions:\n  contents: read\n", "permissions:\n  contents: read\n  packages: write\n", 1)
		}, "grants write"},
		{"permissions without contents read", func(s string) string {
			return ciPlant(t, s, "permissions:\n  contents: read\n", "permissions:\n  actions: read\n", 1)
		}, "does not set contents: read"},
		{"an action pinned by tag", func(s string) string {
			return ciPlant(t, s, "actions/upload-artifact@ea165f8d65b6e75b540449e92b4886f43607fa02", "actions/upload-artifact@v4", 1)
		}, "not pinned"},
		{"an action pinned by a short id", func(s string) string {
			return ciPlant(t, s, "actions/setup-go@40f1582b2485089dde7abd97c1529aa768e1baff", "actions/setup-go@40f1582", 3)
		}, "not pinned"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := CheckCIWiring(c.mut(src))
			if len(got) == 0 {
				t.Fatalf("planted weakening not reported")
			}
			if !strings.Contains(strings.Join(got, "\n"), c.want) {
				t.Errorf("want a problem containing %q, got %v", c.want, got)
			}
		})
	}

	t.Run("an unreadable shape fails closed", func(t *testing.T) {
		for _, s := range []string{"", "name: x\n", "jobs:\n  a:\n    runs-on: x\n"} {
			if len(CheckCIWiring(s)) == 0 {
				t.Errorf("workflow text %q passed", s)
			}
		}
	})

	t.Run("a comment is not a step", func(t *testing.T) {
		s := ciPlant(t, src, "run: make check\n", "run: true\n        # run: make check\n", 1)
		if len(CheckCIWiring(s)) == 0 {
			t.Error("a commented-out command satisfied the gate")
		}
	})
}
