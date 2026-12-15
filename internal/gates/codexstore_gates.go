package gates

import (
	"go/ast"
	"go/token"
	"regexp"
	"strings"
)

// The codexstore and ChatGPT-subtree source gates. Syntactic by design: they read
// the syntax tree, not types, so each states exactly what it can and cannot see.
// Every watched token is assembled at run time (the self-match rule in doc.go).

// ---------------------------------------------------------------------------
// Read-only evidence: nothing in codexstore can write, rename, chmod, lock or
// run a subprocess.

// credWriteFuncs are package-level functions of os, syscall and ioutil that change
// the file system or take a lock.
func credWriteFuncs() map[string]bool {
	m := map[string]bool{}
	for _, n := range []string{
		"Create", "CreateTemp", "Rename", "WriteFile", "Chmod", "Chown", "Lchown", "Chtimes",
		"Truncate", "Remove", "RemoveAll", "Mkdir", "MkdirAll", "MkdirTemp", "Symlink", "Link",
		"Flock", "FcntlFlock", "Unlink", "Fchmod", "Fchown", "Ftruncate", "Setenv", "Unsetenv", "Clearenv",
	} {
		m[n] = true
	}
	return m
}

// credWriteMethods are method names that mutate a file or its mode, whatever the
// receiver (the package has no legitimate use of any of them).
func credWriteMethods() map[string]bool {
	return map[string]bool{"Chmod": true, "Chown": true, "Truncate": true, "WriteAt": true, "Sync": true}
}

// credWriteFlags are open flags that make a descriptor writable or create files.
func credWriteFlags() map[string]bool {
	m := map[string]bool{}
	for _, n := range []string{"O_WRONLY", "O_RDWR", "O_CREATE", "O_CREAT", "O_APPEND", "O_TRUNC", "O_EXCL", "O_SYNC", "O_DSYNC"} {
		m[n] = true
	}
	return m
}

// credReadFlags are the only flags OpenFile may be given.
var credReadFlags = map[string]bool{"O_RDONLY": true, "O_NONBLOCK": true, "O_CLOEXEC": true, "O_NOFOLLOW": true}

var credFSPackages = map[string]bool{"os": true, "syscall": true, "ioutil": true, "unix": true}

// RunCodexstoreReadOnlyGate returns every construct in the non-test sources of
// codexstore that could write: a write flag, a file-system-changing function of
// os, syscall or ioutil, a mutating method, an OpenFile whose flags are not
// provably read-only (a plain identifier is resolved through the package's
// constants), and an import of os/exec. A test of the same package proves the
// behaviour; this gate keeps the source honest.
func RunCodexstoreReadOnlyGate(root string) ([]Hit, error) {
	files, err := goSources(root)
	if err != nil {
		return nil, err
	}
	var own []string
	for _, rel := range files {
		if strings.HasPrefix(rel, credCodexstoreDir) {
			own = append(own, rel)
		}
	}
	fset, parsed, err := credParseFiles(root, own)
	if err != nil {
		return nil, err
	}
	consts := map[string]ast.Expr{}
	for _, pf := range parsed {
		for _, d := range pf.f.Decls {
			if gd, ok := d.(*ast.GenDecl); ok && gd.Tok == token.CONST {
				for _, sp := range gd.Specs {
					vs := sp.(*ast.ValueSpec)
					for i, n := range vs.Names {
						if i < len(vs.Values) {
							consts[n.Name] = vs.Values[i]
						}
					}
				}
			}
		}
	}
	funcs, methods, flags := credWriteFuncs(), credWriteMethods(), credWriteFlags()
	var hits []Hit
	for _, pf := range parsed {
		add := func(pos token.Pos, what string) {
			hits = append(hits, Hit{File: pf.rel, N: fset.Position(pos).Line, Text: what})
		}
		for _, imp := range pf.f.Imports {
			if p, _ := stringLit(imp.Path); p == Join("os/", "exec") {
				add(imp.Pos(), "imports os/exec")
			}
		}
		ast.Inspect(pf.f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.Ident: // also visits the selected name of a selector
				if flags[x.Name] {
					add(x.Pos(), "write flag "+x.Name)
				}
			case *ast.SelectorExpr:
				if id, ok := x.X.(*ast.Ident); ok && credFSPackages[id.Name] && funcs[x.Sel.Name] {
					add(x.Sel.Pos(), "mutating call "+id.Name+"."+x.Sel.Name)
				} else if methods[x.Sel.Name] {
					add(x.Sel.Pos(), "mutating method "+x.Sel.Name)
				}
			case *ast.CallExpr:
				if sel, ok := x.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "OpenFile" {
					if len(x.Args) < 2 || !credReadOnlyFlags(x.Args[1], consts, 0) {
						add(x.Pos(), "OpenFile with flags that are not provably read-only")
					}
				}
			}
			return true
		})
	}
	return hits, nil
}

// credReadOnlyFlags reports whether e is built only from the allowed read flags (or
// the literal 0), through | and parentheses, resolving identifiers through consts.
func credReadOnlyFlags(e ast.Expr, consts map[string]ast.Expr, depth int) bool {
	if depth > 8 {
		return false
	}
	switch x := e.(type) {
	case *ast.ParenExpr:
		return credReadOnlyFlags(x.X, consts, depth+1)
	case *ast.BinaryExpr:
		return x.Op == token.OR && credReadOnlyFlags(x.X, consts, depth+1) && credReadOnlyFlags(x.Y, consts, depth+1)
	case *ast.SelectorExpr:
		return credReadFlags[x.Sel.Name]
	case *ast.BasicLit:
		return x.Kind == token.INT && x.Value == "0"
	case *ast.Ident:
		if credReadFlags[x.Name] {
			return true
		}
		if v, ok := consts[x.Name]; ok {
			return credReadOnlyFlags(v, consts, depth+1)
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// No credential accessor: codexstore exports no function, method or field that
// returns the token or the account id as a string or a byte slice.

// credAccessorAllowed are the exported names whose string or byte result is fixed
// text by construction: error texts, the redacted renderings, the class and
// reason tokens, and the store's file location.
func credAccessorAllowed() map[string]bool {
	m := map[string]bool{}
	for _, n := range []string{"Error", "String", "GoString", "MarshalJSON", "MarshalText", "ErrorClass", "Path", "Reason"} {
		m[n] = true
	}
	return m
}

// RunHolderAccessorGate returns every exported declaration of the codexstore
// package that could hand a credential out as text: an exported function or
// method with a string, byte-slice, empty-interface or any result (named types
// whose underlying type is one of those count), other than the allowlist above;
// an exported struct field of such a type; an exported package variable of such
// a type. Syntactic: it cannot see a credential laundered through a type from
// another package, and the result allowlist is by name.
func RunHolderAccessorGate(root string) ([]Hit, error) {
	files, err := goSources(root)
	if err != nil {
		return nil, err
	}
	var own []string
	for _, rel := range files {
		if strings.HasPrefix(rel, credCodexstoreDir) {
			own = append(own, rel)
		}
	}
	fset, parsed, err := credParseFiles(root, own)
	if err != nil {
		return nil, err
	}
	// named types of this package whose underlying type is textual
	textual := map[string]bool{}
	for _, pf := range parsed {
		for _, d := range pf.f.Decls {
			if gd, ok := d.(*ast.GenDecl); ok && gd.Tok == token.TYPE {
				for _, sp := range gd.Specs {
					ts := sp.(*ast.TypeSpec)
					if credIsTextual(ts.Type, nil) {
						textual[ts.Name.Name] = true
					}
				}
			}
		}
	}
	// A type the package itself declares as textual only for fixed tokens.
	allowedTextualTypes := map[string]bool{"Reason": true}
	bad := func(e ast.Expr) bool {
		if id, ok := e.(*ast.Ident); ok && allowedTextualTypes[id.Name] {
			return false
		}
		return credIsTextual(e, textual)
	}
	allowed := credAccessorAllowed()
	var hits []Hit
	for _, pf := range parsed {
		add := func(pos token.Pos, what string) {
			hits = append(hits, Hit{File: pf.rel, N: fset.Position(pos).Line, Text: what})
		}
		for _, d := range pf.f.Decls {
			switch x := d.(type) {
			case *ast.FuncDecl:
				if !x.Name.IsExported() || allowed[x.Name.Name] || x.Type.Results == nil {
					continue
				}
				for _, r := range x.Type.Results.List {
					if bad(r.Type) {
						add(x.Pos(), "exported "+x.Name.Name+" returns text or bytes")
					}
				}
			case *ast.GenDecl:
				for _, sp := range x.Specs {
					switch s := sp.(type) {
					case *ast.TypeSpec:
						st, ok := s.Type.(*ast.StructType)
						if !ok || !s.Name.IsExported() {
							continue
						}
						for _, fld := range st.Fields.List {
							for _, n := range fld.Names {
								if n.IsExported() && bad(fld.Type) {
									add(n.Pos(), "exported field "+s.Name.Name+"."+n.Name+" is text or bytes")
								}
							}
						}
					case *ast.ValueSpec:
						if x.Tok != token.VAR {
							continue
						}
						for _, n := range s.Names {
							if n.IsExported() && s.Type != nil && bad(s.Type) {
								add(n.Pos(), "exported variable "+n.Name+" is text or bytes")
							}
						}
					}
				}
			}
		}
	}
	return hits, nil
}

// credIsTextual reports whether a type expression is string, a byte slice or array,
// the empty interface or any, or a named type in textual.
func credIsTextual(e ast.Expr, textual map[string]bool) bool {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name == "string" || x.Name == "any" || textual[x.Name]
	case *ast.ArrayType:
		if id, ok := x.Elt.(*ast.Ident); ok {
			return id.Name == "byte" || id.Name == "uint8"
		}
	case *ast.InterfaceType:
		return x.Methods == nil || len(x.Methods.List) == 0
	case *ast.SelectorExpr:
		if id, ok := x.X.(*ast.Ident); ok && id.Name == "json" && x.Sel.Name == "RawMessage" {
			return true
		}
	case *ast.StarExpr:
		return credIsTextual(x.X, textual)
	}
	return false
}

// ---------------------------------------------------------------------------
// No dump and no %v formatting in the ChatGPT subtree; the API-key variable
// cannot be reached by enumerating the environment.

// credFormatVerbV matches a v verb of any flags, after literal percent signs are
// removed: %v, %+v, %#v, %-10v, %5.2v.
var credFormatVerbV = regexp.MustCompile(`%[-+# 0]*[0-9]*(\.[0-9]+)?v`)

// RunChatGPTFormatGate is the literal-forms gate over the non-test
// sources of the ChatGPT subtree: no httputil import or Dump call, no string
// literal that holds a %v, %+v or %#v verb (a request, a response or a holder can
// sit behind any argument and the syntax tree cannot tell which, so the verb
// itself is the thing forbidden), and no environment enumeration (Environ,
// ExpandEnv), which is how a name-based read gate would be walked around.
func RunChatGPTFormatGate(root string) ([]Hit, error) {
	files, err := goSources(root)
	if err != nil {
		return nil, err
	}
	var own []string
	for _, rel := range files {
		if strings.HasPrefix(rel, credChatGPTDir) {
			own = append(own, rel)
		}
	}
	fset, parsed, err := credParseFiles(root, own)
	if err != nil {
		return nil, err
	}
	var hits []Hit
	for _, pf := range parsed {
		add := func(pos token.Pos, what string) {
			hits = append(hits, Hit{File: pf.rel, N: fset.Position(pos).Line, Text: what})
		}
		for _, imp := range pf.f.Imports {
			if p, _ := stringLit(imp.Path); strings.HasSuffix(p, "/"+Join("http", "util")) {
				add(imp.Pos(), "imports "+p)
			}
		}
		ast.Inspect(pf.f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == Join("http", "util") && strings.HasPrefix(sel.Sel.Name, "Dump") {
					add(sel.Pos(), "dump call "+sel.Sel.Name)
				}
				if sel.Sel.Name == "Environ" || sel.Sel.Name == "ExpandEnv" {
					add(sel.Sel.Pos(), "environment enumeration "+sel.Sel.Name)
				}
			}
			return true
		})
		credStringExprs(pf.f, func(e ast.Expr, v string, _ bool) {
			if credFormatVerbV.MatchString(strings.ReplaceAll(v, "%%", "")) {
				add(e.Pos(), "a %v-family verb in a string literal")
			}
		})
	}
	return hits, nil
}
