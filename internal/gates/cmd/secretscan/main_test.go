package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/gates"
)

// These tests run the built command, because the failure being pinned
// is the process exit status: a main that exits 0 on a hit leaves every library
// test green while `make secret-scan` stops gating.

func buildCommand(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "secretscan")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return bin
}

func runCommand(t *testing.T, bin, dir, stdin string, args ...string) (int, string) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(stdin)
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode(), buf.String()
	} else if err != nil {
		t.Fatal(err)
	}
	return 0, buf.String()
}

// plantedKey is a credential-shaped value assembled at run time (the self-match
// rule in doc.go): the source text of this file holds no whole shape.
func plantedKey() string {
	return gates.Join("s", "k-", "proj-") + "Ab3dE5gH7jK9mN2pQ4rS6tU8vW0x"
}

func diffAdding(line string) string {
	return "diff --git a/x.txt b/x.txt\n--- /dev/null\n+++ b/x.txt\n@@ -0,0 +1 @@\n+" + line + "\n"
}

// TestSecretScanCommandExitCodes pins the exit status of the built command: 0 on
// a clean input, 1 on a hit (the value is never printed whole), 2 on an error or
// a bad flag.
func TestSecretScanCommandExitCodes(t *testing.T) {
	bin := buildCommand(t)
	key := plantedKey()

	t.Run("a clean staged diff exits 0", func(t *testing.T) {
		code, out := runCommand(t, bin, t.TempDir(), diffAdding("nothing to see here"), "-diff")
		if code != 0 || !strings.Contains(out, "secret-scan PASSED") {
			t.Errorf("exit %d\n%s", code, out)
		}
	})
	t.Run("a staged diff adding a credential shape exits 1 and masks the value", func(t *testing.T) {
		code, out := runCommand(t, bin, t.TempDir(), diffAdding("token "+key), "-diff")
		if code != 1 || !strings.Contains(out, "secret-scan FAILED") || strings.Contains(out, key) {
			t.Errorf("exit %d\n%s", code, out)
		}
	})
	t.Run("a removed line is not scanned", func(t *testing.T) {
		d := "diff --git a/x.txt b/x.txt\n--- a/x.txt\n+++ b/x.txt\n@@ -1 +0,0 @@\n-" + key + "\n"
		if code, out := runCommand(t, bin, t.TempDir(), d, "-diff"); code != 0 {
			t.Errorf("exit %d\n%s", code, out)
		}
	})
	t.Run("a tree walk over a planted tree exits 1, over a clean one 0", func(t *testing.T) {
		dirty := t.TempDir()
		clean := t.TempDir()
		for dir, content := range map[string]string{dirty: "package x\n\nvar k = \"" + key + "\"\n", clean: "package x\n\nvar k = 1\n"} {
			if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module zz\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(dir, "internal", "x"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "internal", "x", "x.go"), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if code, out := runCommand(t, bin, dirty, ""); code != 1 || strings.Contains(out, key) {
			t.Errorf("dirty tree: exit %d\n%s", code, out)
		}
		if code, out := runCommand(t, bin, clean, ""); code != 0 {
			t.Errorf("clean tree: exit %d\n%s", code, out)
		}
	})
	t.Run("no go.mod above the working directory exits 2", func(t *testing.T) {
		if code, out := runCommand(t, bin, t.TempDir(), ""); code != 2 {
			t.Errorf("exit %d\n%s", code, out)
		}
	})
	t.Run("an unknown flag exits 2", func(t *testing.T) {
		if code, out := runCommand(t, bin, t.TempDir(), "", "-no-such-flag"); code != 2 {
			t.Errorf("exit %d\n%s", code, out)
		}
	})
	t.Run("print-ere exits 0 and prints a pattern", func(t *testing.T) {
		code, out := runCommand(t, bin, t.TempDir(), "", "-print-ere")
		if code != 0 || len(strings.TrimSpace(out)) == 0 {
			t.Errorf("exit %d\n%s", code, out)
		}
	})
}
