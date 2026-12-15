package gates

import (
	"bufio"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// goSources returns the non-test Go files of the population under cmd/ and
// internal/, slash-separated and repository-relative.
func goSources(root string) ([]string, error) {
	files, err := Population(root)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, rel := range files {
		if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
			continue
		}
		if strings.HasPrefix(rel, "cmd/") || strings.HasPrefix(rel, "internal/") {
			out = append(out, rel)
		}
	}
	return out, nil
}

// envReadFuncs are the call names that read the process environment: the
// standard library pair and the injectable wrapper field the credential package
// uses (compared case-insensitively on the final name).
var envReadFuncs = map[string]bool{"getenv": true, "lookupenv": true}

// EnvReport is the result of RunEnvKeys: the environment names non-test Go reads
// against the keys .env.example documents.
type EnvReport struct {
	Reads      []string // names read by non-test Go under cmd/ and internal/
	Documented []string // keys found in .env.example
	// Undocumented are names read by code but absent from .env.example.
	Undocumented []string
	// Unread are keys documented in .env.example that no code reads.
	Unread []string
	// Unresolved are read calls whose name argument is neither a string literal
	// nor a constant of the same package, as "file:line". The gate fails closed
	// on them: a name it cannot see is a name it cannot compare.
	Unresolved []string
}

// OK reports whether the two sets are equal and every read resolved.
func (r EnvReport) OK() bool {
	return len(r.Undocumented) == 0 && len(r.Unread) == 0 && len(r.Unresolved) == 0
}

// exampleKey matches an .env.example key row, active or commented out.
var exampleKey = regexp.MustCompile(`^#?\s*([A-Z][A-Z0-9_]*)=`)

// RunEnvKeys collects the literal and named-constant arguments of every
// environment read in non-test Go under cmd/ and internal/ (a standard-library
// AST pass), parses the keys of .env.example, and compares the two sets in both
// directions.
func RunEnvKeys(root string) (EnvReport, error) {
	var rep EnvReport
	files, err := goSources(root)
	if err != nil {
		return rep, err
	}
	// package-level string constants, per directory
	consts := map[string]map[string]string{}
	fset := token.NewFileSet()
	parsed := map[string]*ast.File{}
	for _, rel := range files {
		f, err := parser.ParseFile(fset, filepath.Join(root, filepath.FromSlash(rel)), nil, 0)
		if err != nil {
			return rep, fmt.Errorf("gates: parse %s: %w", rel, err)
		}
		parsed[rel] = f
		dir := path.Dir(rel)
		if consts[dir] == nil {
			consts[dir] = map[string]string{}
		}
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, sp := range gd.Specs {
				vs := sp.(*ast.ValueSpec)
				for i, n := range vs.Names {
					if i < len(vs.Values) {
						if s, ok := stringLit(vs.Values[i]); ok {
							consts[dir][n.Name] = s
						}
					}
				}
			}
		}
	}
	reads := map[string]bool{}
	for _, rel := range files {
		dir := path.Dir(rel)
		ast.Inspect(parsed[rel], func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			var name string
			switch fn := call.Fun.(type) {
			case *ast.SelectorExpr:
				name = fn.Sel.Name
			case *ast.Ident:
				name = fn.Name
			}
			if !envReadFuncs[strings.ToLower(name)] {
				return true
			}
			if s, ok := stringLit(call.Args[0]); ok {
				reads[s] = true
			} else if id, ok := call.Args[0].(*ast.Ident); ok && consts[dir][id.Name] != "" {
				reads[consts[dir][id.Name]] = true
			} else {
				pos := fset.Position(call.Pos())
				rep.Unresolved = append(rep.Unresolved, fmt.Sprintf("%s:%d", rel, pos.Line))
			}
			return true
		})
	}

	doc := map[string]bool{}
	f, err := os.Open(filepath.Join(root, ".env.example"))
	if err != nil {
		return rep, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if m := exampleKey.FindStringSubmatch(sc.Text()); m != nil {
			doc[m[1]] = true
		}
	}
	if err := sc.Err(); err != nil {
		return rep, err
	}

	rep.Reads, rep.Documented = keys(reads), keys(doc)
	for _, k := range rep.Reads {
		if !doc[k] {
			rep.Undocumented = append(rep.Undocumented, k)
		}
	}
	for _, k := range rep.Documented {
		if !reads[k] {
			rep.Unread = append(rep.Unread, k)
		}
	}
	sort.Strings(rep.Unresolved)
	return rep, nil
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// stringLit returns the unquoted value of a string literal expression.
func stringLit(e ast.Expr) (string, bool) {
	bl, ok := e.(*ast.BasicLit)
	if !ok || bl.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(bl.Value)
	return s, err == nil
}
