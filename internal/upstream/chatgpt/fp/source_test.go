package fp

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

// TestSourceHoldsNoNetworkAndNoEnvironment keeps two properties of the shipped
// (non-test) source true: it has no way to reach a network, and it reads no
// environment variable (a live opt-in is read only in test files).
func TestSourceHoldsNoNetworkAndNoEnvironment(t *testing.T) {
	ents, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	banned := map[string]map[string]bool{
		"os": {"Getenv": true, "LookupEnv": true, "Environ": true, "ExpandEnv": true, "Setenv": true},
	}
	n := 0
	for _, e := range ents {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		n++
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			if p := strings.Trim(imp.Path.Value, `"`); strings.HasPrefix(p, "net") || p == "crypto/tls" || strings.Contains(p, "/gates") || strings.Contains(p, "/extract") {
				t.Errorf("%s imports %s", name, p)
			}
		}
		ast.Inspect(f, func(x ast.Node) bool {
			if sel, ok := x.(*ast.SelectorExpr); ok {
				if id, ok := sel.X.(*ast.Ident); ok && banned[id.Name][sel.Sel.Name] {
					t.Errorf("%s uses %s.%s", name, id.Name, sel.Sel.Name)
				}
			}
			return true
		})
	}
	if n < 8 {
		t.Fatalf("found only %d non-test files", n)
	}
}
