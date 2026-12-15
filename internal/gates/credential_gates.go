package gates

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// The credential source gates of the ChatGPT route: who may name an inbound
// credential header, who may name the API-key variable, and who may name the
// store location. Each reads the Go syntax tree of non-test sources, so a comment
// that mentions a name is not a hit but a string literal, an identifier or a
// selector is. Every watched token is assembled at run time (the self-match rule
// in doc.go).
//
// Scope. The gates read the shipped sources: non-test Go under cmd/ and internal/,
// except internal/gates/ itself. That package is tooling: nothing shipped imports
// it (TestGatesPackageIsNotShipped is the standing proof), and its matrix files
// must spell header and variable names to plant them. This is a scope statement,
// not an allowlist entry; the allowlists below are exactly the pinned ones.

// credCodexstoreDir is the one package that may hold the store location, the
// API-key field name and, as the first argument of Set, the two credential
// headers.
const credCodexstoreDir = "internal/upstream/chatgpt/internal/codexstore/"

// credChatGPTDir is the ChatGPT route's subtree (the credential gates read it).
const credChatGPTDir = "internal/upstream/chatgpt/"

// credToolingDir is the tooling package the credential gates do not read.
const credToolingDir = "internal/gates/"

// inboundAllowlist is the pinned allowlist: exactly these three entries
// and no other. Each entry matches by path; StaleInboundAllowances makes an
// entry that matches no file loud, so an allowance cannot outlive its files.
type credInboundAllowEntry struct {
	name  string
	match func(rel string) bool
}

var inboundAllowlist = []credInboundAllowEntry{
	{"internal/auth", func(rel string) bool { return strings.HasPrefix(rel, "internal/auth/") }},
	{"internal/observability/redact*.go", func(rel string) bool {
		return path.Dir(rel) == "internal/observability" && strings.HasPrefix(path.Base(rel), "redact")
	}},
	{"codexstore: first argument of Set", func(rel string) bool { return strings.HasPrefix(rel, credCodexstoreDir) }},
}

// StaleInboundAllowances returns the name of every allowlist entry that matches
// no shipped non-test Go file under root.
func StaleInboundAllowances(root string) ([]string, error) {
	files, err := credShippedGoSources(root)
	if err != nil {
		return nil, err
	}
	var stale []string
	for _, e := range inboundAllowlist {
		found := false
		for _, rel := range files {
			if e.match(rel) {
				found = true
				break
			}
		}
		if !found {
			stale = append(stale, e.name)
		}
	}
	return stale, nil
}

// credShippedGoSources is goSources without the tooling package.
func credShippedGoSources(root string) ([]string, error) {
	files, err := goSources(root)
	if err != nil {
		return nil, err
	}
	out := files[:0]
	for _, rel := range files {
		if !strings.HasPrefix(rel, credToolingDir) {
			out = append(out, rel)
		}
	}
	return out, nil
}

type credFile struct {
	rel string
	f   *ast.File
}

func credParseFiles(root string, files []string) (*token.FileSet, []credFile, error) {
	fset := token.NewFileSet()
	var out []credFile
	for _, rel := range files {
		f, err := parser.ParseFile(fset, filepath.Join(root, filepath.FromSlash(rel)), nil, 0)
		if err != nil {
			return nil, nil, fmt.Errorf("gates: parse %s: %w", rel, err)
		}
		out = append(out, credFile{rel: rel, f: f})
	}
	return fset, out, nil
}

// CredentialViolations returns the hits that carry no allowance.
func CredentialViolations(hits []Hit) []Hit {
	var bad []Hit
	for _, h := range hits {
		if h.Allowance == "" {
			bad = append(bad, h)
		}
	}
	return bad
}

// credFoldString evaluates a string expression made of literals joined by +, in
// parentheses or not. It reports false for anything else.
func credFoldString(e ast.Expr) (string, bool) {
	switch x := e.(type) {
	case *ast.BasicLit:
		return stringLit(x)
	case *ast.ParenExpr:
		return credFoldString(x.X)
	case *ast.BinaryExpr:
		if x.Op != token.ADD {
			return "", false
		}
		l, ok := credFoldString(x.X)
		if !ok {
			return "", false
		}
		r, ok := credFoldString(x.Y)
		return l + r, ok
	}
	return "", false
}

// credStringExprs calls fn for each maximal string expression in f: a literal, or a
// + chain of literals folded to one value. A struct tag is a literal too and is
// passed with isTag set.
func credStringExprs(f *ast.File, fn func(e ast.Expr, value string, isTag bool)) {
	tags := map[*ast.BasicLit]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		if fld, ok := n.(*ast.Field); ok && fld.Tag != nil {
			tags[fld.Tag] = true
		}
		return true
	})
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.BinaryExpr:
			if v, ok := credFoldString(x); ok {
				fn(x, v, false)
				return false
			}
		case *ast.BasicLit:
			if v, ok := stringLit(x); ok {
				fn(x, v, tags[x])
			}
		}
		return true
	})
}

// ---------------------------------------------------------------------------
// The inbound-credential AST gate.

func credInboundLiterals() []string {
	return []string{
		Join("author", "ization"), Join("x-api", "-key"), Join("proxy-", "authorization"),
		Join("coo", "kie"), Join("chatgpt-", "account-id"),
	}
}

func credInboundSelectors() []string {
	return []string{Join("Basic", "Auth"), Join("Coo", "kie"), Join("Coo", "kies")}
}

// RunInboundCredentialGate is the inbound-credential gate: no non-test Go
// outside three places names an inbound credential header or reads one by a
// credential selector. The forbidden string expressions (compared whole, case-insensitively)
// are the five header names, and a compile-time + chain of literals is folded
// before the comparison, so a name split across literals is caught; the forbidden
// selectors are BasicAuth, Cookie and Cookies. The allowed places are exactly
// the entries of inboundAllowlist:
//
//   - internal/auth/, all non-test files;
//   - internal/observability/redact*.go;
//   - the codexstore package, and there only an expression that is the first
//     argument of a Set call (a Get, Values, Del, Add or index use is a
//     violation).
//
// Every hit is returned; the ones with an Allowance are allowed. A name built at
// run time is outside this gate.
func RunInboundCredentialGate(root string) ([]Hit, error) {
	files, err := credShippedGoSources(root)
	if err != nil {
		return nil, err
	}
	fset, parsed, err := credParseFiles(root, files)
	if err != nil {
		return nil, err
	}
	lits, sels := credInboundLiterals(), credInboundSelectors()
	var hits []Hit
	for _, pf := range parsed {
		allowance, storeOnly := "", false
		for i, e := range inboundAllowlist {
			if e.match(pf.rel) {
				allowance, storeOnly = e.name, i == len(inboundAllowlist)-1
				break
			}
		}
		add := func(pos token.Pos, what string, ok bool) {
			h := Hit{File: pf.rel, N: fset.Position(pos).Line, Text: what}
			if !storeOnly || ok {
				h.Allowance = allowance
			}
			hits = append(hits, h)
		}
		// The first argument of every Set call, parentheses removed.
		setFirstArg := map[ast.Expr]bool{}
		ast.Inspect(pf.f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.CallExpr:
				if sel, ok := x.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Set" && len(x.Args) > 0 {
					setFirstArg[credUnparen(x.Args[0])] = true
				}
			case *ast.SelectorExpr:
				for _, s := range sels {
					if x.Sel.Name == s {
						add(x.Sel.Pos(), "inbound credential selector "+s, false)
					}
				}
			}
			return true
		})
		credStringExprs(pf.f, func(e ast.Expr, v string, _ bool) {
			for _, l := range lits {
				if strings.EqualFold(v, l) {
					add(e.Pos(), "inbound credential literal "+l, setFirstArg[e])
				}
			}
		})
	}
	return hits, nil
}

// credUnparen strips any enclosing parentheses.
func credUnparen(e ast.Expr) ast.Expr {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok {
			return e
		}
		e = p.X
	}
}

// ---------------------------------------------------------------------------
// The API-key variable is never read.

func credAPIKeyName() string { return Join("OPENAI_", "API_KEY") }

// RunOpenAIKeyGate is the never-read gate for the API-key variable. No shipped
// non-test Go may hold the name in any string expression (a + chain of literals is
// folded, so a split name is caught), with one exception: the codexstore package
// may carry it as a struct tag, because the store's own field of that name is
// presence-checked there. An environment read of the name would need the name as
// a string, so this closes the read; environment enumeration is closed in the
// ChatGPT subtree by RunChatGPTFormatGate.
func RunOpenAIKeyGate(root string) ([]Hit, error) {
	files, err := credShippedGoSources(root)
	if err != nil {
		return nil, err
	}
	fset, parsed, err := credParseFiles(root, files)
	if err != nil {
		return nil, err
	}
	name := credAPIKeyName()
	var hits []Hit
	for _, pf := range parsed {
		credStringExprs(pf.f, func(e ast.Expr, v string, isTag bool) {
			if !strings.Contains(v, name) {
				return
			}
			h := Hit{File: pf.rel, N: fset.Position(e.Pos()).Line, Text: "the API-key variable name appears in a string"}
			if isTag && strings.HasPrefix(pf.rel, credCodexstoreDir) {
				h.Allowance = "codexstore: struct tag of the store field"
			}
			hits = append(hits, h)
		})
	}
	return hits, nil
}

// ---------------------------------------------------------------------------
// The store location literals live in codexstore only.

func credCodexLiterals() []string {
	return []string{Join("CODEX", "_HOME"), Join("auth", ".json"), Join(".co", "dex")}
}

// RunCodexLiteralGate is the AST allowlist for the store location:
// the literals for the location variable, the store file name and the store
// directory name appear in shipped non-test Go only inside codexstore. A literal
// that merely contains one of them counts.
func RunCodexLiteralGate(root string) ([]Hit, error) {
	files, err := credShippedGoSources(root)
	if err != nil {
		return nil, err
	}
	fset, parsed, err := credParseFiles(root, files)
	if err != nil {
		return nil, err
	}
	var hits []Hit
	for _, pf := range parsed {
		if strings.HasPrefix(pf.rel, credCodexstoreDir) {
			continue
		}
		credStringExprs(pf.f, func(e ast.Expr, v string, _ bool) {
			for _, l := range credCodexLiterals() {
				if strings.Contains(v, l) {
					hits = append(hits, Hit{File: pf.rel, N: fset.Position(e.Pos()).Line, Text: "store location literal " + l + " outside codexstore"})
				}
			}
		})
	}
	return hits, nil
}

func credRefreshLiterals() []string {
	return []string{Join("auth.", "openai.com"), Join("oauth", "/token"), Join("grant_type", "=refresh_token")}
}

// RunRefreshLiteralGate is the refresh literal gate: no shipped non-test Go
// names the OAuth host, the token endpoint or the refresh grant. The gateway is a
// read-only consumer and never refreshes.
func RunRefreshLiteralGate(root string) ([]Hit, error) {
	files, err := credShippedGoSources(root)
	if err != nil {
		return nil, err
	}
	fset, parsed, err := credParseFiles(root, files)
	if err != nil {
		return nil, err
	}
	var hits []Hit
	for _, pf := range parsed {
		credStringExprs(pf.f, func(e ast.Expr, v string, _ bool) {
			for _, l := range credRefreshLiterals() {
				if strings.Contains(strings.ToLower(v), l) {
					hits = append(hits, Hit{File: pf.rel, N: fset.Position(e.Pos()).Line, Text: "refresh-flow literal " + l})
				}
			}
		})
	}
	return hits, nil
}

// GatesImportedByShipped returns every non-test file outside internal/gates/
// that imports a package of internal/gates/. The credential gates exclude that
// package from their scope; this is the proof the exclusion hides nothing that
// ships.
func GatesImportedByShipped(root string) ([]Hit, error) {
	files, err := credShippedGoSources(root)
	if err != nil {
		return nil, err
	}
	mod, err := credModulePath(root)
	if err != nil {
		return nil, err
	}
	fset, parsed, err := credParseFiles(root, files)
	if err != nil {
		return nil, err
	}
	prefix := mod + "/" + strings.TrimSuffix(credToolingDir, "/")
	var hits []Hit
	for _, pf := range parsed {
		for _, imp := range pf.f.Imports {
			p, ok := stringLit(imp.Path)
			if ok && (p == prefix || strings.HasPrefix(p, prefix+"/")) {
				hits = append(hits, Hit{File: pf.rel, N: fset.Position(imp.Pos()).Line, Text: "imports " + p})
			}
		}
	}
	return hits, nil
}

// credModulePath reads the module path from root's go.mod.
func credModulePath(root string) (string, error) {
	b, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
			return strings.Trim(strings.TrimSpace(rest), `"`), nil
		}
	}
	return "", fmt.Errorf("gates: no module line in %s", filepath.Join(root, "go.mod"))
}
