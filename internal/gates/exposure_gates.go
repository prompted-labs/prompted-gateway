package gates

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"strings"
)

// The source gates of the exposure surface. Each is a standing check over the
// non-test Go of cmd/ and internal/; each pattern is built with Join or Bracket
// (the self-match rule in doc.go) so this file does not match it.

// corsPattern: no CORS response header name, no options-method constant
// and no options-method string in non-test Go.
func corsPattern() *regexp.Regexp {
	return Fold(Join("access", "-control", "-"), "|", Join("http\\.Method", "Opt", "ions"), "|", `"`+Join("OPT", "IONS")+`"`)
}

// cleartextH2Pattern: HTTP/2 stays off. No cleartext HTTP/2 package, no
// unencrypted-HTTP/2 switch and no protocol-set field in non-test Go.
func cleartextH2Pattern() *regexp.Regexp {
	return regexp.MustCompile(Join("http2/", "h2c") + "|" + Join("Unencrypted", "HTTP2") + `|\b` + Join("Proto", "cols") + `\b`)
}

// SourceHits groups the findings of the exposure source gates.
type SourceHits struct {
	CORS          []Hit // CORS names, options method
	CleartextH2   []Hit // cleartext HTTP/2 enablement
	HostHeaderMap []Hit // reads of the Host header through the header map
}

// OK reports whether every gate is clean.
func (s SourceHits) OK() bool {
	return len(s.CORS) == 0 && len(s.CleartextH2) == 0 && len(s.HostHeaderMap) == 0
}

// RunExposureSourceGates runs the three gates over root.
func RunExposureSourceGates(root string) (SourceHits, error) {
	var out SourceHits
	files, err := goSources(root)
	if err != nil {
		return out, err
	}
	cors, h2 := corsPattern(), cleartextH2Pattern()
	err = Walk(root, files, func(l Line) error {
		if cors.MatchString(l.Text) {
			out.CORS = append(out.CORS, Hit{File: l.File, N: l.N, Text: l.Text})
		}
		if h2.MatchString(l.Text) {
			out.CleartextH2 = append(out.CleartextH2, Hit{File: l.File, N: l.N, Text: l.Text})
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	fset := token.NewFileSet()
	for _, rel := range files {
		f, err := parser.ParseFile(fset, filepath.Join(root, filepath.FromSlash(rel)), nil, 0)
		if err != nil {
			return out, fmt.Errorf("gates: parse %s: %w", rel, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if pos, ok := hostHeaderRead(n); ok {
				p := fset.Position(pos)
				out.HostHeaderMap = append(out.HostHeaderMap, Hit{File: rel, N: p.Line, Text: "Host read through the header map"})
			}
			return true
		})
	}
	return out, nil
}

// hostHeaderRead reports a read of the Host header through a header map: a
// Get or Values call, or an index expression, on a selector named Header whose
// key is the literal host (any case). net/http removes Host from the header map,
// so such a read is always empty; the request's own Host field is the source.
func hostHeaderRead(n ast.Node) (token.Pos, bool) {
	isHostLit := func(e ast.Expr) bool {
		s, ok := stringLit(e)
		return ok && strings.EqualFold(s, "host")
	}
	isHeaderSel := func(e ast.Expr) bool {
		sel, ok := e.(*ast.SelectorExpr)
		return ok && sel.Sel.Name == "Header"
	}
	switch x := n.(type) {
	case *ast.CallExpr:
		sel, ok := x.Fun.(*ast.SelectorExpr)
		if ok && (sel.Sel.Name == "Get" || sel.Sel.Name == "Values") && isHeaderSel(sel.X) && len(x.Args) > 0 && isHostLit(x.Args[0]) {
			return x.Pos(), true
		}
	case *ast.IndexExpr:
		if isHeaderSel(x.X) && isHostLit(x.Index) {
			return x.Pos(), true
		}
	}
	return token.NoPos, false
}
