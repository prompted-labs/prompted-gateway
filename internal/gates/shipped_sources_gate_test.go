package gates

import (
	"strings"
	"testing"
)

// TestShippedSourceSet: the shipped source set the credential gates read is
// exactly the non-test Go under cmd/ and internal/ minus internal/gates/, and no
// non-test Go file lies outside cmd/ and internal/.
func TestShippedSourceSet(t *testing.T) {
	t.Run("repo tree", func(t *testing.T) {
		problems, err := RunShippedSourceSet(repoRoot(t))
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range problems {
			t.Errorf("%s", p)
		}
	})
	good := map[string]string{
		"go.mod":               "module planted\n",
		"cmd/gateway/main.go":  "package main\n\nfunc main() {}\n",
		"internal/a/a.go":      "package a\n",
		"internal/a/a_test.go": "package a\n",
		"internal/gates/g.go":  "package gates\n",
	}
	with := func(extra map[string]string) map[string]string {
		m := map[string]string{}
		for k, v := range good {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	run := func(t *testing.T, tree map[string]string) []string {
		t.Helper()
		problems, err := RunShippedSourceSet(writeTree(t, tree))
		if err != nil {
			t.Fatal(err)
		}
		return problems
	}
	t.Run("a clean planted tree passes", func(t *testing.T) {
		if p := run(t, good); len(p) != 0 {
			t.Errorf("want none, got %v", p)
		}
	})
	for name, extra := range map[string]map[string]string{
		"a Go file at the root":            {"tools.go": "package tools\n"},
		"a Go file in another directory":   {"scripts/gen.go": "package main\n\nfunc main() {}\n"},
		"a Go file in a vendored-ish tree": {"third_party/x/x.go": "package x\n"},
	} {
		t.Run(name+" is reported", func(t *testing.T) {
			p := run(t, with(extra))
			if len(p) != 1 || !strings.Contains(p[0], "outside cmd/ and internal/") {
				t.Errorf("want the outside file reported, got %v", p)
			}
		})
	}
	t.Run("a test file outside cmd and internal is not a source", func(t *testing.T) {
		if p := run(t, with(map[string]string{"x_test.go": "package x\n"})); len(p) != 0 {
			t.Errorf("want none, got %v", p)
		}
	})
	t.Run("an empty tree scans nothing and fails closed", func(t *testing.T) {
		p := run(t, map[string]string{"go.mod": "module planted\n", "internal/gates/g.go": "package gates\n"})
		if len(p) != 1 || !strings.Contains(p[0], "scanned nothing") {
			t.Errorf("want scanned nothing, got %v", p)
		}
	})
}

// TestCodexstoreImportAllowlist: the login store's non-test files import only
// the closed list, and never alias os, syscall or unix.
func TestCodexstoreImportAllowlist(t *testing.T) {
	t.Run("repo tree", func(t *testing.T) {
		hits, err := RunCodexstoreImportAllowlist(repoRoot(t))
		if err != nil {
			t.Fatal(err)
		}
		cwireWant(t, hits, "")
	})
	dir := credCodexstoreDir
	store := func(imports string) map[string]string {
		return map[string]string{
			"go.mod":         "module planted\n",
			dir + "store.go": "package codexstore\n\nimport (\n" + imports + ")\n",
		}
	}
	run := func(t *testing.T, tree map[string]string) []Hit {
		t.Helper()
		hits, err := RunCodexstoreImportAllowlist(writeTree(t, tree))
		if err != nil {
			t.Fatal(err)
		}
		return hits
	}
	t.Run("the listed imports and the observability package pass", func(t *testing.T) {
		cwireWant(t, run(t, store("\t\"os\"\n\t\"net/http\"\n\t\"syscall\"\n\t\"planted/internal/observability\"\n")), "")
	})
	for name, tc := range map[string]struct{ imports, want string }{
		"a subprocess package":       {"\t\"" + Join("os/", "exec") + "\"\n", "not in the codexstore import allowlist"},
		"a raw network package":      {"\t\"net\"\n", "not in the codexstore import allowlist"},
		"unsafe":                     {"\t\"unsafe\"\n", "not in the codexstore import allowlist"},
		"another module package":     {"\t\"planted/internal/server\"\n", "not in the codexstore import allowlist"},
		"a third-party package":      {"\t\"example.test/x\"\n", "not in the codexstore import allowlist"},
		"an aliased os import":       {"\to \"os\"\n", "under the name o"},
		"a dot import of syscall":    {"\t. \"syscall\"\n", "under the name ."},
		"an aliased unix import":     {"\tu \"golang.org/x/sys/unix\"\n", "not in the codexstore import allowlist"},
		"an underscore import of os": {"\t_ \"os\"\n", "under the name _"},
	} {
		t.Run(name+" is reported", func(t *testing.T) {
			cwireWant(t, run(t, store(tc.imports)), tc.want)
		})
	}
	t.Run("a test file may import anything", func(t *testing.T) {
		tree := store("\t\"os\"\n")
		tree[dir+"store_test.go"] = "package codexstore\n\nimport _ \"" + Join("os/", "exec") + "\"\n"
		cwireWant(t, run(t, tree), "")
	})
	t.Run("no codexstore source fails closed", func(t *testing.T) {
		cwireWant(t, run(t, map[string]string{"go.mod": "module planted\n", "internal/x/x.go": "package x\n"}), "scanned nothing")
	})
}
