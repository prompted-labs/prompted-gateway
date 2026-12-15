package gates

import (
	"go/ast"
	"go/token"
	"strings"
)

// The ChatGPT transport source gates: the test-seam gate, the transport contract
// gate and the identity-string gate. Each reads the Go syntax tree of non-test
// sources, so a comment that mentions a name is not a hit but an identifier, a
// selector or a string literal is. They are syntactic: they see names, not types,
// so an import alias, a value that reaches a call through a variable, or a header
// written by a callee are outside them (each gate's comment says what it cannot
// see). Every watched token is assembled at run time (the self-match rule, see
// doc.go). Everything unexported here is prefixed tport so it cannot collide with
// another gate file's helpers.

// tportChatGPTDir is the ChatGPT route's subtree and tportCodexstoreDir the
// store package inside it (repo-relative, ending in "/", compared by HasPrefix).
const (
	tportChatGPTDir    = "internal/upstream/chatgpt/"
	tportCodexstoreDir = "internal/upstream/chatgpt/internal/codexstore/"
)

// tportDir is the transport package's directory.
const tportDir = tportChatGPTDir + "transport/"

// tportSeamField is the name of the test seam, the field of transport.Config.
const tportSeamField = "TestRoundTripper"

// tportSeamVar is the only name a package outside the transport may use to feed
// the seam.
const tportSeamVar = "transportSeam"

// tportWalk calls fn for every node of f with its ancestors (the file first, the
// parent last). The slice is reused: copy it to keep it.
func tportWalk(f *ast.File, fn func(n ast.Node, ancestors []ast.Node)) {
	var stack []ast.Node
	ast.Inspect(f, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		fn(n, stack)
		stack = append(stack, n)
		return true
	})
}

// tportIsIdent reports whether e is the identifier name.
func tportIsIdent(e ast.Expr, name string) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == name
}

// tportParse parses the non-test sources of root whose path passes keep.
func tportParse(root string, keep func(rel string) bool) (*token.FileSet, []credFile, error) {
	files, err := credShippedGoSources(root)
	if err != nil {
		return nil, nil, err
	}
	var own []string
	for _, rel := range files {
		if keep(rel) {
			own = append(own, rel)
		}
	}
	return credParseFiles(root, own)
}

// ---------------------------------------------------------------------------
// The test-seam gate.

// tportSeamWrites returns the seam selectors of f that are written: the target of
// an assignment, an op-assignment, a short declaration, an increment, a range
// clause, or an address-of.
func tportSeamWrites(f *ast.File) map[*ast.SelectorExpr]bool {
	written := map[*ast.SelectorExpr]bool{}
	mark := func(e ast.Expr) {
		if e == nil {
			return
		}
		ast.Inspect(e, func(n ast.Node) bool {
			if s, ok := n.(*ast.SelectorExpr); ok && s.Sel.Name == tportSeamField {
				written[s] = true
			}
			return true
		})
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			for _, l := range x.Lhs {
				mark(l)
			}
		case *ast.IncDecStmt:
			mark(x.X)
		case *ast.RangeStmt:
			if x.Tok == token.ASSIGN || x.Tok == token.DEFINE {
				mark(x.Key)
				mark(x.Value)
			}
		case *ast.UnaryExpr:
			if x.Op == token.AND {
				mark(x.X)
			}
		}
		return true
	})
	return written
}

// tportSeamKeyOK reports whether kv, a key: value element, is the one form that
// may feed the seam from outside the transport package: a key of a composite
// literal of type pkg.Config, valued exactly with the seam variable.
func tportSeamKeyOK(rel string, kv *ast.KeyValueExpr, parent ast.Node) bool {
	if strings.HasPrefix(rel, tportDir) {
		return false
	}
	lit, ok := parent.(*ast.CompositeLit)
	if !ok {
		return false
	}
	sel, ok := lit.Type.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Config" {
		return false
	}
	return tportIsIdent(kv.Value, tportSeamVar)
}

// RunTransportSeamGate is the test-seam gate: no shipped non-test Go references the
// transport test seam beyond its declaration and use. The identifier
// TestRoundTripper is allowed only as the field of the Config struct declared in
// the transport package, as an rvalue read in that package, and as the key of a
// composite literal of a type spelled pkg.Config outside it, valued exactly with
// the package-level variable transportSeam. The identifier transportSeam is
// allowed only as a package-level var with no initializer (or nil) and as that
// literal's value. Anything else is a hit: an assignment, op-assignment, short
// declaration, increment or address-of of the field; a literal key with any other
// value or type, or inside the transport package; a read outside it; any use of
// the variable.
//
// It cannot see a write through a reflect call, a field copied by a whole-struct
// assignment (cfg = other), or a differently named variable holding the seam.
func RunTransportSeamGate(root string) ([]Hit, error) {
	fset, parsed, err := tportParse(root, func(string) bool { return true })
	if err != nil {
		return nil, err
	}
	var hits []Hit
	for _, pf := range parsed {
		rel := pf.rel
		inTransport := strings.HasPrefix(rel, tportDir)
		written := tportSeamWrites(pf.f)
		add := func(pos token.Pos, what string) {
			hits = append(hits, Hit{File: rel, N: fset.Position(pos).Line, Text: what})
		}
		tportWalk(pf.f, func(n ast.Node, anc []ast.Node) {
			id, ok := n.(*ast.Ident)
			if !ok || (id.Name != tportSeamField && id.Name != tportSeamVar) {
				return
			}
			if len(anc) == 0 {
				return
			}
			parent := anc[len(anc)-1]
			if id.Name == tportSeamField {
				switch p := parent.(type) {
				case *ast.SelectorExpr:
					if p.Sel != id {
						add(id.Pos(), "test seam "+id.Name+" used as a selector operand")
						return
					}
					switch {
					case written[p]:
						add(id.Pos(), "test seam "+id.Name+" is written")
					case !inTransport:
						add(id.Pos(), "test seam "+id.Name+" read outside the transport package")
					}
				case *ast.Field:
					// A struct field declaration: only Config's, in the transport package.
					// Ancestors, nearest last: Field, FieldList, StructType, TypeSpec.
					ok := inTransport && len(anc) >= 4
					if ok {
						ts, isTS := anc[len(anc)-4].(*ast.TypeSpec)
						_, isStruct := anc[len(anc)-3].(*ast.StructType)
						ok = isTS && isStruct && ts.Name.Name == "Config"
					}
					if !ok {
						add(id.Pos(), "test seam name declared as a field outside transport.Config")
					}
				case *ast.KeyValueExpr:
					if p.Key != id {
						add(id.Pos(), "test seam name used as a value")
						return
					}
					if len(anc) < 2 || !tportSeamKeyOK(rel, p, anc[len(anc)-2]) {
						add(id.Pos(), "test seam set in a composite literal other than pkg.Config valued transportSeam")
					}
				default:
					add(id.Pos(), "test seam name "+id.Name+" used outside its declaration")
				}
				return
			}
			// The seam variable.
			switch p := parent.(type) {
			case *ast.ValueSpec:
				ok := false
				for _, nm := range p.Names {
					if nm == id {
						ok = true
					}
				}
				if ok && len(anc) >= 3 {
					gd, isGD := anc[len(anc)-2].(*ast.GenDecl)
					_, atTop := anc[len(anc)-3].(*ast.File)
					ok = isGD && atTop && gd.Tok == token.VAR
				} else {
					ok = false
				}
				for _, v := range p.Values {
					if !tportIsIdent(v, "nil") {
						ok = false
					}
				}
				if !ok {
					add(id.Pos(), "seam variable "+id.Name+" declared other than a package-level var without initializer")
				}
			case *ast.KeyValueExpr:
				ok := p.Value == ast.Expr(id) && tportIsIdent(p.Key, tportSeamField) &&
					len(anc) >= 2 && tportSeamKeyOK(rel, p, anc[len(anc)-2])
				if !ok {
					add(id.Pos(), "seam variable "+id.Name+" used other than as the TestRoundTripper value of a pkg.Config literal")
				}
			default:
				add(id.Pos(), "seam variable "+id.Name+" used outside its declaration")
			}
		})
	}
	return hits, nil
}

// ---------------------------------------------------------------------------
// The transport contract gate.

// tportHeaderAllowlist is the whole set of header names the transport may set.
func tportHeaderAllowlist() []string { return []string{"Content-Type", "Accept", "User-Agent"} }

// tportEnvFuncs are the os functions that read the process environment.
var tportEnvFuncs = map[string]bool{"Getenv": true, "LookupEnv": true, "Environ": true, "ExpandEnv": true}

// tportAmbientSelectors are the net/http values that carry ambient behaviour.
var tportAmbientSelectors = map[string]bool{
	"DefaultClient": true, "DefaultTransport": true, "ProxyFromEnvironment": true, "ProxyURL": true,
}

// tportAmbientCalls are the net/http package-level request helpers, which use the
// default client.
var tportAmbientCalls = map[string]bool{"Get": true, "Post": true, "PostForm": true, "Head": true}

// tportPkgSel returns the member name when e is pkg.Name for the identifier pkg.
func tportPkgSel(e ast.Expr, pkg string) (string, bool) {
	s, ok := e.(*ast.SelectorExpr)
	if !ok || !tportIsIdent(s.X, pkg) {
		return "", false
	}
	return s.Sel.Name, true
}

// tportHost is the pinned host.
func tportHost() string { return Join("chatgpt", ".com") }

// tportPinnedPath is the pinned endpoint's path prefix; it is the one place the
// word codex may appear in a transport string, and only inside the pinned URL
// constant.
func tportPinnedPath() string { return Join("/backend-api/", "co", "dex") }

// tportHonestUA is the prefix of the one User-Agent the transport sends.
const tportHonestUA = "prompted-gateway/"

// tportConstRanges returns the source ranges of the const declarations of f.
func tportConstRanges(f *ast.File) [][2]token.Pos {
	var out [][2]token.Pos
	ast.Inspect(f, func(n ast.Node) bool {
		if gd, ok := n.(*ast.GenDecl); ok && gd.Tok == token.CONST {
			out = append(out, [2]token.Pos{gd.Pos(), gd.End()})
		}
		return true
	})
	return out
}

func tportIn(ranges [][2]token.Pos, p token.Pos) bool {
	for _, r := range ranges {
		if p >= r[0] && p < r[1] {
			return true
		}
	}
	return false
}

// tportKeys returns the keys of a composite literal that carry a name and their
// values.
func tportKeys(lit *ast.CompositeLit) map[string]ast.Expr {
	m := map[string]ast.Expr{}
	for _, el := range lit.Elts {
		if kv, ok := el.(*ast.KeyValueExpr); ok {
			if id, ok := kv.Key.(*ast.Ident); ok {
				m[id.Name] = kv.Value
			}
		}
	}
	return m
}

// RunTransportContractGate holds the transport package's non-test source to the
// pinned contract. Rules, each named by the label its hit text carries:
//
//	no env: no environment read (os.Getenv, LookupEnv, Environ, ExpandEnv).
//	ambient network: no ambient default (http.DefaultClient, DefaultTransport,
//	    ProxyFromEnvironment, ProxyURL, and the calls http.Get, Post, PostForm,
//	    Head); every http.Transport literal (and new(http.Transport), and a var of
//	    that type) carries Proxy: nil and DisableCompression: true; every
//	    http.Client literal carries a CheckRedirect key.
//	header allowlist: the first argument of Set or Add (two arguments) and Del
//	    (one) is a string literal naming Content-Type, Accept or User-Agent; a
//	    Header selector is never assigned, replaced in a literal, ranged over or
//	    cloned.
//	identity: no string holds the words for the client brand or the originator
//	    field (the pinned URL constant's path is the one exemption), and at least
//	    one string starts with the honest User-Agent prefix.
//	compile-time host: every string holding the pinned host sits in a const
//	    declaration, at least one does, and no string beginning http:// or
//	    https:// sits outside one.
//
// Syntactic only: it cannot see a header set by a callee (the credential
// authorizer sets its own, by design), a value reaching Set through a call, a
// package imported under another name, or a connection layer swapped by a field
// it does not name.
func RunTransportContractGate(root string) ([]Hit, error) {
	fset, parsed, err := tportParse(root, func(rel string) bool { return strings.HasPrefix(rel, tportDir) })
	if err != nil {
		return nil, err
	}
	allow := map[string]bool{}
	for _, h := range tportHeaderAllowlist() {
		allow[strings.ToLower(h)] = true
	}
	banned := []string{Join("co", "dex"), Join("origi", "nator")}
	host, pinnedPath := tportHost(), tportPinnedPath()
	var hits []Hit
	sawUA, sawHostConst := false, false
	for _, pf := range parsed {
		rel := pf.rel
		add := func(pos token.Pos, what string) {
			hits = append(hits, Hit{File: rel, N: fset.Position(pos).Line, Text: what})
		}
		// Environment, ambient network defaults and header allowlist.
		ast.Inspect(pf.f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.SelectorExpr:
				if name, ok := tportPkgSel(x, "os"); ok && tportEnvFuncs[name] {
					add(x.Pos(), "no env: os."+name)
				}
				if name, ok := tportPkgSel(x, "http"); ok && tportAmbientSelectors[name] {
					add(x.Pos(), "ambient network default: http."+name)
				}
			case *ast.CallExpr:
				if name, ok := tportPkgSel(x.Fun, "http"); ok && tportAmbientCalls[name] {
					add(x.Pos(), "ambient network default: call of http."+name)
				}
				if tportIsIdent(x.Fun, "new") && len(x.Args) == 1 {
					if name, ok := tportPkgSel(x.Args[0], "http"); ok && name == "Transport" {
						add(x.Pos(), "ambient network transport literal: new(http.Transport) carries no Proxy or DisableCompression")
					}
				}
				if sel, ok := x.Fun.(*ast.SelectorExpr); ok {
					switch {
					case (sel.Sel.Name == "Set" || sel.Sel.Name == "Add") && len(x.Args) == 2,
						sel.Sel.Name == "Del" && len(x.Args) == 1:
						name, isLit := stringLit(x.Args[0])
						if !isLit || !allow[strings.ToLower(name)] {
							add(x.Pos(), "header allowlist: "+sel.Sel.Name+" with a first argument that is not an allowlisted string literal")
						}
					case sel.Sel.Name == "Clone":
						if hs, ok := sel.X.(*ast.SelectorExpr); ok && hs.Sel.Name == "Header" {
							add(x.Pos(), "header allowlist: Header cloned")
						}
					}
				}
			case *ast.AssignStmt:
				for _, l := range x.Lhs {
					target := l
					if ix, ok := l.(*ast.IndexExpr); ok {
						target = ix.X
					}
					if s, ok := target.(*ast.SelectorExpr); ok && s.Sel.Name == "Header" {
						add(l.Pos(), "header allowlist: Header assigned")
					}
				}
			case *ast.RangeStmt:
				ast.Inspect(x.X, func(m ast.Node) bool {
					if s, ok := m.(*ast.SelectorExpr); ok && s.Sel.Name == "Header" {
						add(s.Pos(), "header allowlist: range over Header")
					}
					return true
				})
			case *ast.ValueSpec:
				if name, ok := tportPkgSel(x.Type, "http"); ok && name == "Transport" {
					add(x.Pos(), "ambient network transport literal: a var of type http.Transport carries no Proxy or DisableCompression")
				}
			case *ast.CompositeLit:
				if name, ok := tportPkgSel(x.Type, "http"); ok {
					keys := tportKeys(x)
					switch name {
					case "Transport":
						if v, ok := keys["Proxy"]; !ok || !tportIsIdent(v, "nil") {
							add(x.Pos(), "ambient network transport literal: http.Transport without Proxy: nil")
						}
						if v, ok := keys["DisableCompression"]; !ok || !tportIsIdent(v, "true") {
							add(x.Pos(), "ambient network transport literal: http.Transport without DisableCompression: true")
						}
					case "Client":
						if _, ok := keys["CheckRedirect"]; !ok {
							add(x.Pos(), "ambient network redirects: http.Client without a CheckRedirect")
						}
					}
				}
				if tportIsHeaderLit(x) {
					add(x.Pos(), "header allowlist: Header replaced in a composite literal")
				}
			}
			return true
		})
		// Identity and compile-time host.
		imports := map[ast.Expr]bool{}
		for _, imp := range pf.f.Imports {
			imports[imp.Path] = true
		}
		consts := tportConstRanges(pf.f)
		credStringExprs(pf.f, func(e ast.Expr, v string, isTag bool) {
			if imports[e] {
				return
			}
			inConst := tportIn(consts, e.Pos())
			if strings.HasPrefix(v, tportHonestUA) {
				sawUA = true
			}
			low := strings.ToLower(v)
			if inConst && strings.Contains(v, host) {
				sawHostConst = true
				// The pinned URL's own path is the one place the word appears.
				low = strings.ToLower(strings.Replace(v, pinnedPath, "", 1))
			}
			for _, b := range banned {
				if strings.Contains(low, b) {
					add(e.Pos(), "identity: a string holds the word "+b)
				}
			}
			if strings.Contains(v, host) && !inConst {
				add(e.Pos(), "compile-time host: the pinned host outside a const declaration")
			}
			if (strings.HasPrefix(v, "http://") || strings.HasPrefix(v, "https://")) && !inConst {
				add(e.Pos(), "compile-time host: a URL outside a const declaration")
			}
		})
	}
	if !sawUA {
		hits = append(hits, Hit{File: strings.TrimSuffix(tportDir, "/"), N: 0, Text: "identity: no honest user-agent literal"})
	}
	if !sawHostConst {
		hits = append(hits, Hit{File: strings.TrimSuffix(tportDir, "/"), N: 0, Text: "compile-time host: no compile-time host constant"})
	}
	return hits, nil
}

// tportIsHeaderLit reports whether lit sets a field named Header (a request or
// response literal that carries a prebuilt header map).
func tportIsHeaderLit(lit *ast.CompositeLit) bool {
	_, ok := tportKeys(lit)["Header"]
	return ok
}

// ---------------------------------------------------------------------------
// The identity-string gate for the ChatGPT subtree.

// RunChatGPTIdentityGate is the identity gate: no non-test Go of the
// ChatGPT subtree, except the codexstore package, holds a string whose whole
// value is the originator field name (compared case-insensitively) or that
// begins with the client-identifying header prefix. Whole-value or prefix only,
// so prose that happens to contain the word is not a hit. Folded + chains are
// evaluated first.
//
// It cannot see a name built from a non-literal (a concatenation with a
// variable, a string from bytes), nor a struct tag that merely contains the name
// among other text.
func RunChatGPTIdentityGate(root string) ([]Hit, error) {
	fset, parsed, err := tportParse(root, func(rel string) bool {
		return strings.HasPrefix(rel, tportChatGPTDir) && !strings.HasPrefix(rel, tportCodexstoreDir)
	})
	if err != nil {
		return nil, err
	}
	whole, prefix := Join("origi", "nator"), Join("x-co", "dex")
	var hits []Hit
	for _, pf := range parsed {
		credStringExprs(pf.f, func(e ast.Expr, v string, _ bool) {
			low := strings.ToLower(v)
			switch {
			case low == whole:
				hits = append(hits, Hit{File: pf.rel, N: fset.Position(e.Pos()).Line, Text: "identity string: the originator field name"})
			case strings.HasPrefix(low, prefix):
				hits = append(hits, Hit{File: pf.rel, N: fset.Position(e.Pos()).Line, Text: "identity string: a client-identifying header name"})
			}
		})
	}
	return hits, nil
}
