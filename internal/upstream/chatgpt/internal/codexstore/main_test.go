package codexstore

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testRoot is the one temporary tree every test in this package lives in. It is
// where HOME, TMPDIR and the unset-CODEX_HOME guard path point, and the only
// place the store opener may touch (see TestMain).
var testRoot string

// TestMain pins the process before any test runs, so no test can reach a real
// login store even by accident:
//
//   - HOME is a temporary directory, so the "$HOME/.codex" fallback of an unset
//     CODEX_HOME lands in the fixture tree, never in the real home;
//   - CODEX_HOME is a guard path that does not exist;
//   - TMPDIR is inside the same tree, so t.TempDir fixtures are too;
//   - the opener is wrapped: a path outside the tree stops the run, loudly.
//
// Nothing here reads, stats or opens anything outside the tree.
func TestMain(m *testing.M) {
	root, err := os.MkdirTemp("", "codexstore-test-")
	if err == nil {
		root, err = filepath.EvalSymlinks(root)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "codexstore tests: cannot make the temporary tree")
		os.Exit(2)
	}
	testRoot = root
	for _, d := range []string{"home", "tmp"} {
		if err := os.Mkdir(filepath.Join(root, d), 0o700); err != nil {
			fmt.Fprintln(os.Stderr, "codexstore tests: cannot make the temporary tree")
			os.Exit(2)
		}
	}
	os.Setenv("HOME", filepath.Join(root, "home"))
	os.Setenv("TMPDIR", filepath.Join(root, "tmp"))
	os.Setenv(envName, filepath.Join(root, "unset-guard"))

	real := openStore
	openStore = func(name string) (*os.File, error) {
		if !withinRoot(name) {
			fmt.Fprintln(os.Stderr, "codexstore tests: the opener was asked for a path outside the temporary tree")
			os.Exit(3)
		}
		return real(name)
	}
	code := m.Run()
	os.RemoveAll(root)
	os.Exit(code)
}

func withinRoot(name string) bool {
	return strings.HasPrefix(filepath.Clean(name)+string(filepath.Separator), testRoot+string(filepath.Separator))
}
