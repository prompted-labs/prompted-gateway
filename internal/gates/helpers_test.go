package gates

import (
	"os"
	"path/filepath"
	"testing"
)

// writeTree writes files (slash-separated relative path -> content) under a new
// temporary directory and returns it. The directory has no .git, so the gates
// scan it by directory walk.
func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, content := range files {
		putFile(t, root, rel, content)
	}
	return root
}

// putFile writes one file under root, creating its directory.
func putFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// repoRoot returns the module root. It is a git checkout in every supported
// run (local and CI), which is what lets a gate scan its own definitions
// through the same population the closure gate uses.
func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := FindRoot(".")
	if err != nil {
		t.Fatal(err)
	}
	return root
}
