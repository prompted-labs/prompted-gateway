package gates

import (
	"go/ast"
	"go/token"
	"strings"
)

// The response-header-names gate. The transport contract gate has a header
// allowlist rule (a Header selector is never assigned, replaced, cloned or
// ranged); this gate sits beside it and closes the way round that rule (a header
// map handed to a function as a parameter) while pinning the one function that
// may enumerate the names of a response's headers.
const (
	// tnDir is the transport package's directory.
	tnDir        = "internal/upstream/chatgpt/transport/"
	tnPinnedFunc = "responseHeaderNames"
	tnPinnedFile = tnDir + "stream.go"
)

// tnReadable are the only header names whose values the transport reads (the
// error mapping): Retry-After and Content-Type.
var tnReadable = map[string]bool{"retry-after": true, "content-type": true}

// tnIsHeaderType reports whether e is a header-carrying type expression.
func tnIsHeaderType(e ast.Expr) bool {
	switch x := e.(type) {
	case *ast.SelectorExpr:
		pkg, ok := x.X.(*ast.Ident)
		if !ok {
			return false
		}
		return (pkg.Name == "http" && x.Sel.Name == "Header") ||
			(pkg.Name == "textproto" && x.Sel.Name == "MIMEHeader") ||
			(pkg.Name == "url" && x.Sel.Name == "Values")
	case *ast.MapType:
		k, kok := x.Key.(*ast.Ident)
		a, aok := x.Value.(*ast.ArrayType)
		if kok && aok && k.Name == "string" && a.Len == nil {
			if v, ok := a.Elt.(*ast.Ident); ok && v.Name == "string" {
				return true
			}
		}
	}
	return false
}

func tnUnparen(e ast.Expr) ast.Expr {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok {
			return e
		}
		e = p.X
	}
}

// RunTransportHeaderNamesGate is the response-header-names rule of the transport
// contract, over the non-test Go files of the transport package:
//
//	types: no header-carrying type (http.Header, textproto.MIMEHeader,
//	       url.Values, map[string][]string) in any declaration or expression, except
//	       the one parameter of the pinned function;
//	selectors: a Header or Trailer selector, or a Header() call, appears only as the
//	       receiver of Get, Values, Set, Add or Del, as the argument of len, or as
//	       the sole argument of the pinned function (written with the identifier
//	       resp);
//	literal names: Get and Values on a header map take one string literal, Retry-After or
//	       Content-Type (compared without case);
//	pinned function: the pinned function, func responseHeaderNames(h http.Header) []string,
//	       is declared once in stream.go with one range, written for k := range h,
//	       h used only there and in len(h), k used only as the argument of
//	       http.CanonicalHeaderKey, and it is called exactly once.
//
// Syntactic only: it cannot see a header map reached through an interface or a
// field of a type from another package, nor a value read with Get of one of the two
// readable names and then logged (the sentinel tests cover that), and the
// identifier resp is a pinned convention, not a type check.
func RunTransportHeaderNamesGate(root string) ([]Hit, error) {
	fset, parsed, err := tportParse(root, func(rel string) bool { return strings.HasPrefix(rel, tnDir) })
	if err != nil {
		return nil, err
	}
	var hits []Hit
	pinnedDecls, pinnedCalls := 0, 0
	for _, pf := range parsed {
		add := func(pos token.Pos, what string) {
			hits = append(hits, Hit{File: pf.rel, N: fset.Position(pos).Line, Text: "response header names: " + what})
		}
		// The pinned function, found by name in any file (its file is checked below).
		var pinned *ast.FuncDecl
		for _, d := range pf.f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == tnPinnedFunc {
				pinned = fn
				pinnedDecls++
				tnCheckPinned(fn, pf.rel, add)
			}
		}
		// parent-aware walk
		var stack []ast.Node
		ast.Inspect(pf.f, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			parent := ast.Node(nil)
			if len(stack) > 0 {
				parent = stack[len(stack)-1]
			}
			stack = append(stack, n)
			// Header-typed declarations are banned, except the pinned parameter.
			if e, ok := n.(ast.Expr); ok && tnIsHeaderType(e) {
				if !(pinned != nil && tnInParams(pinned, e)) {
					add(e.Pos(), "a header-carrying type outside the pinned function's parameter")
				}
			}
			// Get and Values on a header map take a string literal.
			if c, ok := n.(*ast.CallExpr); ok {
				if sel, ok := c.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "Get" || sel.Sel.Name == "Values") && tnIsHdrExpr(sel.X) {
					if len(c.Args) != 1 {
						add(c.Pos(), sel.Sel.Name+" on a header map without exactly one argument")
					} else if name, lit := stringLit(c.Args[0]); !lit || !tnReadable[strings.ToLower(name)] {
						add(c.Pos(), sel.Sel.Name+" on a header map with a name outside the two readable response headers")
					}
				}
			}
			// Positions of a Header or Trailer selector (or a Header() call).
			var isHdr bool
			var hdrExpr ast.Expr
			switch x := n.(type) {
			case *ast.SelectorExpr:
				if (x.Sel.Name == "Header" || x.Sel.Name == "Trailer") && !tnIsPkgIdent(x.X) {
					isHdr, hdrExpr = true, x
				}
			case *ast.CallExpr:
				if sel, ok := x.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Header" && len(x.Args) == 0 {
					isHdr, hdrExpr = true, x
				}
			}
			if isHdr && !tnAllowedPosition(hdrExpr, parent, &pinnedCalls, add) {
				add(hdrExpr.Pos(), "a header map is used other than through Get or Values with a literal, Set, Add, Del, or the pinned function")
			}
			return true
		})
	}
	if pinnedDecls != 1 {
		hits = append(hits, Hit{File: tnPinnedFile, N: 0, Text: "response header names: the pinned function must be declared exactly once"})
	}
	if pinnedCalls != 1 {
		hits = append(hits, Hit{File: tnDir, N: 0, Text: "response header names: the pinned function must be called exactly once"})
	}
	return hits, nil
}

func tnInParams(fn *ast.FuncDecl, e ast.Expr) bool {
	for _, f := range fn.Type.Params.List {
		if f.Type == e {
			return true
		}
	}
	return false
}

// tnAllowedPosition: the use of a header map is a receiver of Get/Values (literal
// first argument) or Set/Add/Del, or the sole argument of the pinned call
// (resp.Header), or of len.
func tnAllowedPosition(h ast.Expr, parent ast.Node, pinnedCalls *int, add func(token.Pos, string)) bool {
	switch p := parent.(type) {
	case *ast.SelectorExpr:
		if p.X != h {
			return false
		}
		switch p.Sel.Name {
		case "Get", "Values", "Set", "Add", "Del":
			return true // the transport contract gate checks the arguments of Set, Add and Del
		}
		return false
	case *ast.CallExpr:
		if len(p.Args) == 1 && tnUnparen(p.Args[0]) == h {
			if id, ok := p.Fun.(*ast.Ident); ok {
				if id.Name == "len" {
					return true
				}
				if id.Name == tnPinnedFunc {
					*pinnedCalls++
					sel, ok := h.(*ast.SelectorExpr)
					if !ok || sel.Sel.Name != "Header" {
						return false
					}
					base, ok := sel.X.(*ast.Ident)
					return ok && base.Name == "resp"
				}
			}
		}
	}
	return false
}

// tnCheckPinned holds the pinned function to its shape: one parameter h of type
// http.Header, result []string, one range over h with a key and no value, h used
// only there and in len(h), and the key used only as the argument of
// http.CanonicalHeaderKey.
func tnCheckPinned(fn *ast.FuncDecl, rel string, add func(token.Pos, string)) {
	if rel != tnPinnedFile {
		add(fn.Pos(), "the pinned function is not in stream.go")
	}
	ps := fn.Type.Params.List
	if len(ps) != 1 || len(ps[0].Names) != 1 || ps[0].Names[0].Name != "h" || !tnIsHeaderType(ps[0].Type) || fn.Type.Results == nil || len(fn.Type.Results.List) != 1 {
		add(fn.Pos(), "the pinned function is not func(h http.Header) []string")
		return
	}
	if at, ok := fn.Type.Results.List[0].Type.(*ast.ArrayType); !ok || at.Len != nil || !tportIsIdent(at.Elt, "string") {
		add(fn.Pos(), "the pinned function is not func(h http.Header) []string")
	}
	ranges := 0
	var key string
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if r, ok := n.(*ast.RangeStmt); ok {
			ranges++
			id, isId := tnUnparen(r.X).(*ast.Ident)
			kid, kOk := r.Key.(*ast.Ident)
			if !isId || id.Name != "h" || r.Value != nil || !kOk {
				add(r.Pos(), "the pinned function's range must be `for k := range h` with no value")
			} else {
				key = kid.Name
			}
		}
		return true
	})
	if ranges != 1 {
		add(fn.Pos(), "the pinned function must hold exactly one range statement")
	}
	// uses of h and of the key
	var stack []ast.Node
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		var parent ast.Node
		if len(stack) > 0 {
			parent = stack[len(stack)-1]
		}
		stack = append(stack, n)
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		switch {
		case id.Name == "h":
			switch p := parent.(type) {
			case *ast.RangeStmt:
				if p.X == id {
					return true
				}
			case *ast.CallExpr:
				if f, ok := p.Fun.(*ast.Ident); ok && f.Name == "len" {
					return true
				}
			}
			add(id.Pos(), "h is used other than as the range expression or in len(h)")
		case key != "" && id.Name == key:
			switch p := parent.(type) {
			case *ast.RangeStmt:
				if p.Key == id {
					return true
				}
			case *ast.CallExpr:
				if sel, ok := p.Fun.(*ast.SelectorExpr); ok {
					if x, ok := sel.X.(*ast.Ident); ok && x.Name == "http" && sel.Sel.Name == "CanonicalHeaderKey" {
						return true
					}
				}
			}
			add(id.Pos(), "the key is used other than as the argument of http.CanonicalHeaderKey")
		}
		return true
	})
}

// tnIsHdrExpr reports whether e is a Header or Trailer selector or a Header() call.
func tnIsHdrExpr(e ast.Expr) bool {
	switch x := e.(type) {
	case *ast.SelectorExpr:
		return (x.Sel.Name == "Header" || x.Sel.Name == "Trailer") && !tnIsPkgIdent(x.X)
	case *ast.CallExpr:
		if sel, ok := x.Fun.(*ast.SelectorExpr); ok {
			return sel.Sel.Name == "Header" && len(x.Args) == 0
		}
	}
	return false
}

// tnIsPkgIdent reports whether e names the net/http or net/textproto package, so
// that the selector is a type (http.Header), not a header map.
func tnIsPkgIdent(e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	return ok && (id.Name == "http" || id.Name == "textproto")
}
