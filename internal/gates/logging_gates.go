package gates

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
)

// The logging source gate. Per-request and startup logging goes through named
// structured events, so this gate forbids the unstructured one-line messages, the
// request-timing helper and the credential-shape log field. It reads the Go
// syntax tree of the non-test sources of cmd/ and internal/, so a comment that
// names a forbidden line is not a hit but a string literal or an identifier is.
// Every watched token is assembled at run time (the self-match rule in doc.go),
// so this file does not match itself.

// forbiddenLogTexts are the unstructured log message texts that no non-test Go may carry.
func forbiddenLogTexts() []string {
	return []string{
		Join("client auth ", "failed"),
		Join("beta header and body ", "pairing reconciled"),
		Join("upstream call ", "failed"),
		Join("streaming ", "synthesis failed"),
		Join("request ", "completed"),
		Join("gateway ", "starting"),
		Join("shutdown signal ", "received"),
		Join("graceful shutdown ", "failed"),
		Join("listen ", "failed"),
	}
}

// forbiddenIdents are identifiers that no non-test Go may declare or call.
func forbiddenIdents() []string {
	return []string{Join("LogRequest", "Timing")}
}

// forbiddenLiterals are exact string literals (a credential-related log field name).
func forbiddenLiterals() []string {
	return []string{Join("oauth", "_shape")}
}

// RunLoggingSourceGate returns every forbidden log text, identifier or literal in the
// non-test Go of cmd/ and internal/ under root.
func RunLoggingSourceGate(root string) ([]Hit, error) {
	files, err := goSources(root)
	if err != nil {
		return nil, err
	}
	texts, idents, lits := forbiddenLogTexts(), forbiddenIdents(), forbiddenLiterals()
	var hits []Hit
	fset := token.NewFileSet()
	for _, rel := range files {
		f, err := parser.ParseFile(fset, filepath.Join(root, filepath.FromSlash(rel)), nil, 0)
		if err != nil {
			return hits, fmt.Errorf("gates: parse %s: %w", rel, err)
		}
		add := func(pos token.Pos, what string) {
			hits = append(hits, Hit{File: rel, N: fset.Position(pos).Line, Text: what})
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.Ident:
				for _, id := range idents {
					if x.Name == id {
						add(x.Pos(), "forbidden identifier "+id)
					}
				}
			case *ast.BasicLit:
				s, ok := stringLit(x)
				if !ok {
					return true
				}
				low := strings.ToLower(s)
				for _, t := range texts {
					if strings.Contains(low, t) {
						add(x.Pos(), "forbidden log text "+t)
					}
				}
				for _, l := range lits {
					if s == l {
						add(x.Pos(), "forbidden literal "+l)
					}
				}
			}
			return true
		})
	}
	return hits, nil
}
