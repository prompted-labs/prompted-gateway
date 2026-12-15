package extract

import (
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

// TestSourceIsIndependentAndInert: the extractor is the independent half of the
// parity pair. Its shipped source imports no repository package (so it shares
// no code with the decoder it checks), no network or process package, and reads
// no file or environment.
func TestSourceIsIndependentAndInert(t *testing.T) {
	ents, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range ents {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		n++
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			p := strings.Trim(imp.Path.Value, `"`)
			if strings.Contains(p, "prompted-gateway") || strings.HasPrefix(p, "net") || p == "os" || p == "os/exec" || p == "io/ioutil" {
				t.Errorf("%s imports %s", name, p)
			}
		}
	}
	if n < 2 {
		t.Fatalf("found only %d non-test files", n)
	}
}
