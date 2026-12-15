package tracer_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

// The source guard. It is keyed on the import PATH, not on an identifier: each
// file's local name for "net/http" (the default name, an alias, a dot or a blank
// import) is resolved from its import declarations, and every use is checked
// through that name. A request built through `import h "net/http"` is therefore
// caught the same as one built through `http`.

const (
	pathHTTP = "net/http"
	pathOS   = "os"
)

// localNames returns the identifiers file f binds to the package at path: the
// package's default name when the import has no alias, the alias when it has one.
// dot reports a dot import (its names are in scope unqualified); a blank import
// binds no name and has no uses.
func localNames(f *ast.File, path, def string) (names map[string]bool, dot bool) {
	names = map[string]bool{}
	for _, imp := range f.Imports {
		if strings.Trim(imp.Path.Value, `"`) != path {
			continue
		}
		switch {
		case imp.Name == nil:
			names[def] = true
		case imp.Name.Name == ".":
			dot = true
		case imp.Name.Name == "_":
			// no uses possible
		default:
			names[imp.Name.Name] = true
		}
	}
	return names, dot
}

// sourceProblems applies the source properties to one parsed file: no banned import, no
// request built, no header written, no client, dialer or environment read, and the
// one thing taken from net/http is the round tripper type.
func sourceProblems(name string, f *ast.File) []string {
	bannedImports := map[string]bool{"os": true, "os/exec": true, "net": true, "net/url": true, "crypto/tls": true, "net/http/httputil": true, "net/http/httptest": true}
	bannedSel := map[string]bool{
		"NewRequest": true, "NewRequestWithContext": true, "Client": true, "DefaultClient": true, "Transport": true,
		"Get": true, "Post": true, "Do": true, "Dial": true, "DialContext": true, "ProxyFromEnvironment": true,
	}
	var out []string
	for _, imp := range f.Imports {
		p := strings.Trim(imp.Path.Value, `"`)
		if bannedImports[p] {
			out = append(out, name+" imports "+p)
		}
		if strings.Contains(p, "/fp") || strings.HasSuffix(p, "/gates") {
			out = append(out, name+" imports "+p)
		}
	}
	httpNames, httpDot := localNames(f, pathHTTP, "http")
	osNames, _ := localNames(f, pathOS, "os")
	if httpDot {
		// Unqualified uses cannot be attributed to the package; refuse the form.
		out = append(out, name+" dot-imports "+pathHTTP)
	}
	httpUses := map[string]bool{}
	ast.Inspect(f, func(x ast.Node) bool {
		sel, ok := x.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if id, ok := sel.X.(*ast.Ident); ok {
			if httpNames[id.Name] {
				httpUses[sel.Sel.Name] = true
			}
			if bannedSel[sel.Sel.Name] && (httpNames[id.Name] || osNames[id.Name]) {
				out = append(out, name+" uses "+id.Name+"."+sel.Sel.Name)
			}
		}
		if sel.Sel.Name == "Header" || sel.Sel.Name == "Set" || sel.Sel.Name == "Add" {
			// A header write would be a selector on something named header/Header.
			if id, ok := sel.X.(*ast.Ident); ok && strings.EqualFold(id.Name, "header") {
				out = append(out, name+" touches a header")
			}
		}
		return true
	})
	// The one thing this package takes from net/http is the round tripper type.
	for use := range httpUses {
		if use != "RoundTripper" {
			out = append(out, name+" uses net/http "+use+"; only RoundTripper (the seam type) is allowed")
		}
	}
	return out
}

func parseSrc(t *testing.T, name, src string) *ast.File {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), name, src, 0)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// TestSourceBuildsNoRequestAndReadsNoEnvironment keeps the request-building properties of the
// shipped source true: the only request path is the production transport (this
// package builds no request, sets no header, holds no client, dials nothing) and
// no environment variable is read (the store location is codexstore's job).
func TestSourceBuildsNoRequestAndReadsNoEnvironment(t *testing.T) {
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
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range sourceProblems(name, f) {
			t.Error(p)
		}
	}
	if n < 5 {
		t.Fatalf("found only %d non-test files", n)
	}
}

// TestSourceGuardIsKeyedOnTheImportPath plants sources: a request built through an
// aliased net/http import must fail, as must the other ways round the identifier
// `http`; the shapes the shipped source really uses must pass.
func TestSourceGuardIsKeyedOnTheImportPath(t *testing.T) {
	const aliased = "package p\n\nimport h \"net/http\"\n\n"
	cases := []struct {
		name string
		src  string
		want string // a substring of a problem; "" means the source must pass
	}{
		{"aliased import builds a request", aliased + "func f() { _, _ = h.NewRequest(\"POST\", \"x\", nil) }\n", "uses net/http NewRequest"},
		{"aliased import builds a request with context", aliased + "func f() { _, _ = h.NewRequestWithContext(nil, \"POST\", \"x\", nil) }\n", "NewRequestWithContext"},
		{"aliased import holds a client", aliased + "var c h.Client\n", "uses h.Client"},
		{"aliased import uses the default client", aliased + "func f() { _ = h.DefaultClient }\n", "DefaultClient"},
		{"aliased import posts", aliased + "func f() { _, _ = h.Post(\"x\", \"\", nil) }\n", "Post"},
		{"aliased import takes any other symbol", aliased + "var _ = h.StatusOK\n", "StatusOK"},
		{"aliased import under an odd name", "package p\n\nimport netpkg \"net/http\"\n\nfunc f() { _, _ = netpkg.NewRequest(\"POST\", \"x\", nil) }\n", "NewRequest"},
		{"dot import", "package p\n\nimport . \"net/http\"\n\nvar _ RoundTripper\n", "dot-imports net/http"},
		{"plain import builds a request", "package p\n\nimport \"net/http\"\n\nfunc f() { _, _ = http.NewRequest(\"POST\", \"x\", nil) }\n", "NewRequest"},
		{"aliased os read of a banned import", "package p\n\nimport o \"os\"\n\nfunc f() { _ = o.Getenv(\"A\") }\n", "imports os"},
		{"banned import under an alias", "package p\n\nimport u \"net/url\"\n\nvar _ = u.Values{}\n", "imports net/url"},
		{"plain import, the seam type only", "package p\n\nimport \"net/http\"\n\nvar seam http.RoundTripper\n", ""},
		{"aliased import, the seam type only", aliased + "var seam h.RoundTripper\n", ""},
		{"blank import binds nothing", "package p\n\nimport _ \"net/http\"\n", ""},
		{"a local named http is not the import when net/http is aliased", aliased + "type L struct{ NewRequest int }\n\nfunc f() { http := L{}; _ = http.NewRequest }\nvar _ h.RoundTripper\n", ""},
		{"a local alias h for another package is not net/http", "package p\n\nimport h \"strings\"\n\nvar _ = h.NewReader\nvar _ = h.Builder{}\n", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			probs := sourceProblems("planted.go", parseSrc(t, "planted.go", c.src))
			if c.want == "" {
				if len(probs) != 0 {
					t.Fatalf("a clean source was refused: %v", probs)
				}
				return
			}
			for _, p := range probs {
				if strings.Contains(p, c.want) {
					return
				}
			}
			t.Fatalf("no problem containing %q; got %v", c.want, probs)
		})
	}
}
