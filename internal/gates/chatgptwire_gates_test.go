package gates

import (
	"regexp"
	"strings"
	"testing"
)

// cwireRun runs gate over a planted tree and returns the hits.
func cwireRun(t *testing.T, tree map[string]string, gate func(string) ([]Hit, error)) []Hit {
	t.Helper()
	hits, err := gate(writeTree(t, credPlanted(tree)))
	if err != nil {
		t.Fatal(err)
	}
	return hits
}

func cwireWant(t *testing.T, hits []Hit, want string) {
	t.Helper()
	if want == "" {
		if len(hits) != 0 {
			t.Errorf("expected no hit, got %v", hits)
		}
		return
	}
	for _, h := range hits {
		if strings.Contains(h.Text, want) {
			return
		}
	}
	t.Errorf("expected a hit containing %q, got %v", want, hits)
}

// cwireRoot is a planted ChatGPT root package file.
func cwireRoot(body string) map[string]string {
	return map[string]string{cwireRootDir + "a.go": "package chatgpt\n\n" + body}
}

func TestCodexstoreImporterGate(t *testing.T) {
	t.Run("repo tree", func(t *testing.T) {
		hits, err := RunCodexstoreImporterGate(repoRoot(t))
		if err != nil {
			t.Fatal(err)
		}
		cwireWant(t, hits, "")
	})
	imp := func(file, body string) map[string]string {
		return map[string]string{
			"go.mod": "module example.test\n",
			file:     "package p\n\nimport _ \"example.test/" + cwireChatGPTDir + "internal/" + Join("co", "dex") + "store\"\n" + body,
		}
	}
	t.Run("root package import passes", func(t *testing.T) {
		cwireWant(t, cwireRun(t, imp(cwireRootDir+"a.go", ""), RunCodexstoreImporterGate), "")
	})
	t.Run("transport import passes", func(t *testing.T) {
		cwireWant(t, cwireRun(t, imp(cwireRootDir+"transport/a.go", ""), RunCodexstoreImporterGate), "")
	})
	for _, bad := range []string{"internal/server/a.go", "cmd/gateway/a.go", "internal/upstream/ollama/a.go", "internal/auth/a.go"} {
		t.Run("import from "+bad, func(t *testing.T) {
			tree := imp(cwireRootDir+"a.go", "")
			other := imp(bad, "")
			tree[bad] = other[bad]
			cwireWant(t, cwireRun(t, tree, RunCodexstoreImporterGate), "outside the ChatGPT subtree")
		})
	}
	t.Run("no importer fails closed", func(t *testing.T) {
		tree := map[string]string{"go.mod": "module example.test\n", "x/x.go": "package x\n"}
		cwireWant(t, cwireRun(t, tree, RunCodexstoreImporterGate), "scanned nothing")
	})
}

func TestChatGPTReplayOffGate(t *testing.T) {
	t.Run("repo tree", func(t *testing.T) {
		hits, err := RunChatGPTReplayOffGate(repoRoot(t))
		if err != nil {
			t.Fatal(err)
		}
		cwireWant(t, hits, "")
	})
	const decl = "type A struct{ replay bool }\n"
	cases := []struct {
		name string
		body string
		want string
	}{
		{"declaration only", decl, ""},
		{"a read is fine", decl + "func f(a *A) bool { return a.replay }\n", ""},
		{"assignment", decl + "func f(a *A) { a.replay = true }\n", "assigned"},
		{"tuple assignment", decl + "func f(a *A) { var b bool; a.replay, b = true, false; _ = b }\n", "assigned"},
		{"address-of", decl + "func f(a *A) *bool { return &a.replay }\n", "address of"},
		{"composite literal key", decl + "func f() *A { return &A{replay: true} }\n", "composite literal"},
		{"missing declaration is a hit", "type A struct{ other bool }\n", "declared 0 times"},
		{"declared twice", decl + "type B struct{ replay bool }\n", "declared 2 times"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cwireWant(t, cwireRun(t, cwireRoot(tc.body), RunChatGPTReplayOffGate), tc.want)
		})
	}
	t.Run("a test file may assign it", func(t *testing.T) {
		tree := cwireRoot(decl)
		tree[cwireRootDir+"export_test.go"] = "package chatgpt\n\nfunc init() { (&A{}).replay = true }\n"
		cwireWant(t, cwireRun(t, tree, RunChatGPTReplayOffGate), "")
	})
	t.Run("a subpackage is not the root package", func(t *testing.T) {
		tree := cwireRoot(decl)
		tree[cwireRootDir+"sub/b.go"] = "package sub\n\nfunc f(a *struct{ replay bool }) { a.replay = true }\n"
		cwireWant(t, cwireRun(t, tree, RunChatGPTReplayOffGate), "")
	})
	t.Run("an empty tree scans nothing and fails closed", func(t *testing.T) {
		cwireWant(t, cwireRun(t, map[string]string{"x/x.go": "package x\n"}, RunChatGPTReplayOffGate), "scanned nothing")
	})
}

// TestChatGPTReplayOffGateOnRealSource mutates the real root package source: each
// mutation must trip the gate, and the unmutated copy must not.
func TestChatGPTReplayOffGateOnRealSource(t *testing.T) {
	files := tportRealSources(t, cwireRootDir)
	cwireWant(t, cwireRun(t, credCopyOf(files), RunChatGPTReplayOffGate), "")
	mut := tportMutate(t, files, regexp.MustCompile(`return &Adapter\{store: st, tr: tr, log: cfg\.Logger\}, nil`), "return &Adapter{store: st, tr: tr, log: cfg.Logger, replay: true}, nil")
	cwireWant(t, cwireRun(t, mut, RunChatGPTReplayOffGate), "composite literal")
	mut = tportMutate(t, files, regexp.MustCompile(`res, err := translate\.Build\(`), "a.replay = true\n\tres, err := translate.Build(")
	cwireWant(t, cwireRun(t, mut, RunChatGPTReplayOffGate), "assigned")
	mut = tportMutate(t, files, regexp.MustCompile(`\treplay bool`), "\treplayOn bool")
	cwireWant(t, cwireRun(t, mut, RunChatGPTReplayOffGate), "declared 0 times")
}
