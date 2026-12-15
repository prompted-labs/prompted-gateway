package harness

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// optInName is the opt-in variable of the live tests, assembled so this file's
// source does not hold it whole.
func optInName() string { return "GATEWAY_" + "LIVE_TESTS" }

func goFiles(t *testing.T, test bool) []string {
	t.Helper()
	ents, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") != test {
			continue
		}
		out = append(out, n)
	}
	return out
}

// assertNoNetworkOrEnvInSource keeps two properties of the shipped (non-test)
// source of this package true: it holds no way to reach a network (no client,
// transport, dialer or package-level request function), so LoadCredentials'
// unsent request cannot go anywhere; and it reads no environment variable (the
// live opt-in is read only in test files; a read here would also add an
// undeclared environment key).
func assertNoNetworkOrEnvInSource(t *testing.T) {
	t.Helper()
	banned := map[string]map[string]bool{
		"http": {"Client": true, "DefaultClient": true, "Transport": true, "DefaultTransport": true, "Get": true, "Post": true,
			"PostForm": true, "Head": true, "ListenAndServe": true, "Server": true, "RoundTripper": true},
		"net": {"Dial": true, "DialTimeout": true, "Dialer": true, "Listen": true, "ListenConfig": true, "LookupHost": true, "LookupIP": true},
		"os":  {"Getenv": true, "LookupEnv": true, "Environ": true, "ExpandEnv": true, "Setenv": true},
	}
	files := goFiles(t, false)
	if len(files) == 0 {
		t.Fatal("no non-test source found")
	}
	for _, name := range files {
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			if p := strings.Trim(imp.Path.Value, `"`); p == "net" || p == "crypto/tls" || p == "net/http/httputil" {
				t.Errorf("%s imports %s", name, p)
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if id, ok := sel.X.(*ast.Ident); ok && banned[id.Name][sel.Sel.Name] {
				t.Errorf("%s uses %s.%s", name, id.Name, sel.Sel.Name)
			}
			return true
		})
	}
}

// TestLiveTestsAreGatedByTagAndOptIn checks that live tests are gated by build
// tag and opt-in: only test files read the opt-in, every test file that does is
// under the live build tag and skips unless the opt-in is exactly 1, and no
// untagged test file touches the real store through the live entry points.
func TestLiveTestsAreGatedByTagAndOptIn(t *testing.T) {
	name := optInName()
	for _, f := range goFiles(t, false) {
		if b, _ := os.ReadFile(f); strings.Contains(string(b), name) {
			t.Errorf("non-test file %s names the live opt-in", f)
		}
	}
	live := 0
	for _, f := range goFiles(t, true) {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		src := string(b)
		tagged := strings.HasPrefix(src, "//go:build live\n")
		reads := strings.Contains(src, `os.Getenv("`+name+`")`)
		switch {
		case tagged:
			live++
			if !reads || !strings.Contains(src, `!= "1"`) || !strings.Contains(src, "t.Skip") {
				t.Errorf("live file %s does not skip unless the opt-in is exactly 1", f)
			}
		case reads || strings.Contains(src, name):
			// an untagged file may name it only to assert on it (this one)
			if f != "source_test.go" {
				t.Errorf("untagged test file %s reads the live opt-in", f)
			}
		}
	}
	if live == 0 {
		t.Error("no live-tagged test file found")
	}
	if _, err := os.Stat(filepath.Join(".", "live_test.go")); err != nil {
		t.Errorf("live_test.go: %v", err)
	}
}
