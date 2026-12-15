package harness

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/gates"
)

func writeIn(t *testing.T, root, rel, body string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestCheckModeCleansAndScansFilesArchivedByOtherMeans covers check mode: a
// transcript with the home directory and a credential shape is cleaned in place;
// a file holding a registered secret verbatim is reported and left untouched;
// report-only mode changes nothing.
func TestCheckModeCleansAndScansFilesArchivedByOtherMeans(t *testing.T) {
	store := pinStore(t, "chk")
	h := newHarness(t)
	if err := h.LoadCredentials(context.Background(), store.open(t)); err != nil {
		t.Fatal(err)
	}
	home := h.homes[0]
	jwtShape := gates.Join("ey", "Jh", "bGciOiJIUzI1NiJ9") + "." + opaqueVal("jw", 30) + "." + opaqueVal("sg", 30)
	transcript := `{"cwd":"` + home + `/repo","msg":"token ` + jwtShape + `"}` + "\n" + `{"cwd":"` + home + `/repo","msg":"ok"}` + "\n"

	t.Run("clean in place, mode kept", func(t *testing.T) {
		p := writeIn(t, h.root, "evidence/live/2026-12-13/transcript.jsonl", transcript, 0o640)
		res, err := h.Check([]string{"evidence/live/2026-12-13/transcript.jsonl"}, true)
		if err != nil {
			t.Fatalf("check: %v", err)
		}
		if len(res) != 1 || !res[0].Cleaned || len(res[0].Findings) != 0 {
			t.Fatalf("result %+v", res)
		}
		body := mustRead(t, p)
		if contains(body, home) || contains(body, jwtShape) || !contains(body, `"cwd":"~/repo"`) {
			t.Errorf("cleaned body %q", body)
		}
		if runtime.GOOS != "windows" {
			if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o640 {
				t.Errorf("mode %v", fi.Mode().Perm())
			}
		}
		// idempotent, and no temporary file is left behind
		res, err = h.Check([]string{"evidence/live/2026-12-13"}, true)
		if err != nil || len(res) != 1 || res[0].Cleaned {
			t.Errorf("second run %+v %v", res, err)
		}
		for _, n := range dirNames(t, filepath.Dir(p)) {
			if strings.HasPrefix(n, ".harness-check-") {
				t.Errorf("leftover %s", n)
			}
		}
	})

	t.Run("a verbatim secret is reported and the file is left as found", func(t *testing.T) {
		body := "line one\nleak " + store.account + " here\nhome " + home + "\n"
		p := writeIn(t, h.root, "evidence/live/2026-12-13/leaky.log", body, 0o644)
		res, err := h.Check([]string{"evidence/live/2026-12-13/leaky.log"}, true)
		var ce *CheckError
		if !errors.As(err, &ce) || !errors.Is(err, ErrLeak) {
			t.Fatalf("want a *CheckError, got %v", err)
		}
		if len(res) != 1 || res[0].Cleaned || !contains(strings.Join(res[0].Findings, ","), kindAccount) {
			t.Errorf("result %+v", res)
		}
		if got := mustRead(t, p); got != body {
			t.Error("the file was modified")
		}
		if contains(err.Error(), store.account) || contains(err.Error(), home) {
			t.Error("the error carries a value")
		}
	})

	t.Run("report-only changes nothing and still reports the home path", func(t *testing.T) {
		p := writeIn(t, h.root, "evidence/live/2026-12-13/report.log", "at "+home+"/x\n", 0o644)
		res, err := h.Check([]string{"evidence/live/2026-12-13/report.log"}, false)
		if !errors.Is(err, ErrLeak) || len(res) != 1 || !contains(strings.Join(res[0].Findings, ","), kindHome) {
			t.Fatalf("res %+v err %v", res, err)
		}
		if mustRead(t, p) != "at "+home+"/x\n" {
			t.Error("report-only rewrote the file")
		}
	})

	t.Run("the content scan runs on the cleaned file", func(t *testing.T) {
		h2 := newHarness(t)
		h2.redactFn = func(_ *Harness, b []byte) []byte { return b } // a redactor that misses it
		key := gates.Join("s", "k-", "proj-") + opaqueVal("ck", 28)
		writeIn(t, h2.root, "evidence/live/a.log", "x "+key+"\n", 0o644)
		_, err := h2.Check([]string{"evidence"}, true)
		if !errors.Is(err, ErrLeak) || !contains(err.Error(), kindScanned+"PAT-SK") || contains(err.Error(), key) {
			t.Errorf("err %v", err)
		}
	})
}

func TestCheckModePaths(t *testing.T) {
	pinStore(t, "chkp")
	h := newHarness(t)
	outside := t.TempDir()
	writeIn(t, outside, "secret.txt", "outside\n", 0o644)
	writeIn(t, h.root, "evidence/x/in.txt", "inside\n", 0o644)

	for name, paths := range map[string][]string{
		"none":                   nil,
		"a missing file":         {"evidence/none.txt"},
		"a dot-dot escape":       {"../" + filepath.Base(outside) + "/secret.txt"},
		"an absolute path":       {filepath.Join(outside, "secret.txt")},
		"the parent of the root": {filepath.Dir(h.root)},
	} {
		if _, err := h.Check(paths, true); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(h.root, "evidence/x/link.txt")); err == nil {
			if _, err := h.Check([]string{"evidence/x/link.txt"}, true); err == nil {
				t.Error("a link out of the root, named directly, was accepted")
			}
			res, err := h.Check([]string{"evidence/x"}, true)
			if err != nil || len(res) != 1 || res[0].Path != "evidence/x/in.txt" {
				t.Errorf("a link met in a walk must be skipped: %+v %v", res, err)
			}
		}
	}
	res, err := h.Check([]string{filepath.Join(h.root, "evidence/x/in.txt")}, true)
	if err != nil || len(res) != 1 {
		t.Errorf("an absolute path under the root: %+v %v", res, err)
	}
}
