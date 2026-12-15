package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The two models the docs name for the Ollama degrade behaviour of assistant
// prefill. They are measured results, so the docs must agree on the names and on
// the role each played.
const (
	prefillContinuesModel = "qwen3:4b"   // continued a supplied assistant prefill
	prefillIgnoresModel   = "gemma4:e2b" // ignored it
)

func repoFile(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(b)
}

// lineWith returns the first line of text that contains marker.
func lineWith(t *testing.T, file, text, marker string) string {
	t.Helper()
	for _, l := range strings.Split(text, "\n") {
		if strings.Contains(l, marker) {
			return l
		}
	}
	t.Fatalf("%s has no line containing %q", file, marker)
	return ""
}

// TestPrefillModelNamesMatchDocs: the model names the docs give for the Ollama
// prefill result are read from the docs row itself and must be the two names
// above, each in its measured role (the first continues the prefill, the second
// ignores it). A rename in a docs row turns this red.
func TestPrefillModelNamesMatchDocs(t *testing.T) {
	contRE := regexp.MustCompile("`?([A-Za-z0-9][A-Za-z0-9._-]*:[A-Za-z0-9._-]+)`? continued")
	ignRE := regexp.MustCompile("`?([A-Za-z0-9][A-Za-z0-9._-]*:[A-Za-z0-9._-]+)`? ignored")

	docs := []struct{ file, marker string }{
		{"README.md", "**Assistant prefill.**"},
		{"docs/capabilities.md", "| Assistant prefill |"},
	}
	for _, d := range docs {
		line := lineWith(t, d.file, repoFile(t, d.file), d.marker)
		c, i := contRE.FindStringSubmatch(line), ignRE.FindStringSubmatch(line)
		if c == nil || i == nil {
			t.Errorf("%s: the prefill row no longer says which model continued and which ignored it: %q", d.file, line)
			continue
		}
		if c[1] != prefillContinuesModel || i[1] != prefillIgnoresModel {
			t.Errorf("%s: prefill row names %q (continued) and %q (ignored), want %q and %q",
				d.file, c[1], i[1], prefillContinuesModel, prefillIgnoresModel)
		}
	}
}
