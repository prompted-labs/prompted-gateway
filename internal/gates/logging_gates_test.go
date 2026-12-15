package gates

import (
	"strings"
	"testing"
)

// TestLoggingSourceGate is the standing check that no non-test Go carries an
// unstructured per-request or startup log line, the request-timing helper or the
// credential-shape log field. It also shows the gate trips on a planted violation,
// ignores a comment, and does not match its own source.
func TestLoggingSourceGate(t *testing.T) {
	t.Run("repo tree is clean", func(t *testing.T) {
		hits, err := RunLoggingSourceGate(repoRoot(t))
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range hits {
			t.Errorf("%s", h)
		}
	})

	plant := func(t *testing.T, body string) []Hit {
		t.Helper()
		tree := writeTree(t, map[string]string{"go.mod": "module planted\n", "internal/p/p.go": "package p\n\n" + body})
		hits, err := RunLoggingSourceGate(tree)
		if err != nil {
			t.Fatal(err)
		}
		return hits
	}

	t.Run("every forbidden text trips", func(t *testing.T) {
		for _, text := range forbiddenLogTexts() {
			body := "var _ = \"prefix " + strings.ToUpper(text[:1]) + text[1:] + " suffix\"\n"
			if h := plant(t, body); len(h) != 1 {
				t.Errorf("want one hit for %q, got %v", text, h)
			}
		}
	})
	t.Run("forbidden identifier and literal trip", func(t *testing.T) {
		if h := plant(t, "func "+forbiddenIdents()[0]+"() {}\n"); len(h) != 1 {
			t.Errorf("identifier: %v", h)
		}
		if h := plant(t, "var _ = \""+forbiddenLiterals()[0]+"\"\n"); len(h) != 1 {
			t.Errorf("literal: %v", h)
		}
	})
	t.Run("control and comments are clean", func(t *testing.T) {
		if h := plant(t, "// "+forbiddenLogTexts()[0]+" is forbidden\nvar _ = \"request\"\n"); len(h) != 0 {
			t.Errorf("control must be clean, got %v", h)
		}
	})
	t.Run("the gate does not match its own source", func(t *testing.T) {
		hits, err := Scan(repoRoot(t), Fold(strings.Join(forbiddenLogTexts(), "|")))
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range hits {
			if strings.HasPrefix(h.File, "internal/gates/logging_gates") {
				t.Errorf("gate source carries a watched token: %s", h)
			}
		}
	})
}
