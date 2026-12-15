package gates

import (
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// The no-name-resolution gate. Every test binary that can reach the ChatGPT
// transport must refuse name resolution before any test runs, so a mutation or a
// test change that makes the production transport dial cannot connect: the pinned
// host is a name, and a name that cannot resolve cannot be dialled. The refusal is
// a TestMain that replaces net.DefaultResolver with a counting resolver whose Dial
// always fails. This gate keeps that control in place: a package whose tests can
// reach the transport and lacks it is a hit.
//
// It reads import lists and Go syntax trees only. "Can reach" is the package's own
// import closure over module-local packages: the package itself, its non-test
// imports, and the imports of every one of its test files (in-package and
// external), followed through non-test imports of other module packages. Build
// tags are ignored for the derivation of the set, which only widens it. Everything
// unexported here is prefixed nonet, so it cannot collide with another gate's
// helpers.
//
// The judgement of each binary is also build-tag aware: each package is judged
// twice, once as the default configuration (files tagged "live" left out) and
// once under the tag "live". In every package of the set the resolver is assigned
// only in TestMain or in the one helper TestMain calls, the helper is called only
// from TestMain, and the call is an unconditional top-level statement of TestMain
// before m.Run. The one package that may install a permissive resolver is the
// live runner's, in one live-tagged file, behind the mode parameter of the
// helper, after the unconditional refusal.

// The transport packages a test binary must not be able to dial through without
// the refusal. Repo-relative, no trailing slash; an import path is the module
// path joined with one of them.
const (
	nonetRootPkg      = "internal/upstream/chatgpt"
	nonetTransportPkg = "internal/upstream/chatgpt/transport"
)

// nonetResolverVar and nonetResolverType name the process-wide resolver the
// control replaces.
const (
	nonetResolverVar  = "DefaultResolver"
	nonetResolverType = "Resolver"
)

// nonetLivePkg is the one package whose live-tagged TestMain may install a
// permissive resolver, and nonetPermissiveDial is the one Dial function it may name.
const (
	nonetLivePkg        = "internal/upstream/chatgpt/livetracer"
	nonetPermissiveDial = "liveResolverDial"
	nonetLiveTag        = "live"
)

// nonetPkg is one directory's import facts.
type nonetPkg struct {
	dir      string
	imports  map[string]bool // module-local dirs imported by non-test files
	testImps map[string]bool // module-local dirs imported by test files
	tests    []nonetFile     // every _test.go file of the directory
	nonTest  int             // number of non-test .go files
	fset     *token.FileSet
}

type nonetFile struct {
	rel  string
	f    *ast.File
	cons constraint.Expr // the //go:build expression, nil when the file has none
	imps []string        // module-local import dirs of the file
}

// nonetEval evaluates a build constraint with the tag "live" set or not. The "ignore"
// tag is false and every other tag is true, which can only widen the files judged.
func nonetEval(e constraint.Expr, live bool) bool {
	if e == nil {
		return true
	}
	return e.Eval(func(tag string) bool {
		switch tag {
		case nonetLiveTag:
			return live
		case "ignore":
			return false
		}
		return true
	})
}

// liveOnly reports whether the file is built under the live tag and not without it.
func (nf nonetFile) liveOnly() bool { return nonetEval(nf.cons, true) && !nonetEval(nf.cons, false) }

// nonetBuildLine returns the //go:build expression of a source file, or nil.
func nonetBuildLine(src []byte) constraint.Expr {
	for _, line := range strings.Split(string(src), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "package ") {
			return nil
		}
		if constraint.IsGoBuild(line) {
			if e, err := constraint.Parse(line); err == nil {
				return e
			}
			return nil
		}
	}
	return nil
}

// under returns the package as one build configuration sees it: only the test files
// active under it, and the module-local imports of those files.
func (p *nonetPkg) under(live bool) *nonetPkg {
	q := &nonetPkg{dir: p.dir, imports: p.imports, testImps: map[string]bool{}, nonTest: p.nonTest, fset: p.fset}
	for _, tf := range p.tests {
		if !nonetEval(tf.cons, live) {
			continue
		}
		q.tests = append(q.tests, tf)
		for _, d := range tf.imps {
			q.testImps[d] = true
		}
	}
	return q
}

// nonetLoad parses every Go file of the population and groups them by directory.
// A file that does not parse is an error: a gate that cannot read a file cannot
// vouch for it.
func nonetLoad(root, module string) (*token.FileSet, map[string]*nonetPkg, error) {
	files, err := Population(root)
	if err != nil {
		return nil, nil, err
	}
	fset := token.NewFileSet()
	pkgs := map[string]*nonetPkg{}
	for _, rel := range files {
		if !strings.HasSuffix(rel, ".go") {
			continue
		}
		full := filepath.Join(root, filepath.FromSlash(rel))
		src, err := os.ReadFile(full)
		if err != nil {
			return nil, nil, err
		}
		f, err := parser.ParseFile(fset, full, src, 0)
		if err != nil {
			return nil, nil, err
		}
		dir := path.Dir(rel)
		p := pkgs[dir]
		if p == nil {
			p = &nonetPkg{dir: dir, imports: map[string]bool{}, testImps: map[string]bool{}, fset: fset}
			pkgs[dir] = p
		}
		isTest := strings.HasSuffix(rel, "_test.go")
		var nf nonetFile
		if isTest {
			nf = nonetFile{rel: rel, f: f, cons: nonetBuildLine(src)}
		} else {
			p.nonTest++
		}
		for _, imp := range f.Imports {
			ip, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				continue
			}
			local, ok := strings.CutPrefix(ip, module+"/")
			if !ok {
				continue
			}
			if isTest {
				p.testImps[local] = true
				nf.imps = append(nf.imps, local)
			} else {
				p.imports[local] = true
			}
		}
		if isTest {
			p.tests = append(p.tests, nf)
		}
	}
	return fset, pkgs, nil
}

// nonetReaches reports whether a test binary built for p can contain a transport
// package: p itself, or anything reachable from p's test imports or non-test
// imports through other packages' non-test imports.
func nonetReaches(p *nonetPkg, pkgs map[string]*nonetPkg) bool {
	seen := map[string]bool{}
	queue := []string{p.dir}
	for d := range p.imports {
		queue = append(queue, d)
	}
	for d := range p.testImps {
		queue = append(queue, d)
	}
	for len(queue) > 0 {
		d := queue[0]
		queue = queue[1:]
		if seen[d] {
			continue
		}
		seen[d] = true
		if d == nonetRootPkg || d == nonetTransportPkg {
			return true
		}
		if q := pkgs[d]; q != nil {
			for n := range q.imports {
				queue = append(queue, n)
			}
		}
	}
	return false
}

// nonetNetName returns the local name under which f imports "net", or "" when it
// does not import it (a blank or dot import counts as not importing it by name).
func nonetNetName(f *ast.File) string {
	for _, imp := range f.Imports {
		if ip, err := strconv.Unquote(imp.Path.Value); err != nil || ip != "net" {
			continue
		}
		if imp.Name == nil {
			return "net"
		}
		if imp.Name.Name == "_" || imp.Name.Name == "." {
			return ""
		}
		return imp.Name.Name
	}
	return ""
}

// nonetAssign is one write to the process resolver found in a test file.
type nonetAssign struct {
	file    *nonetFile
	fn      *ast.FuncDecl
	assign  *ast.AssignStmt
	rhs     ast.Expr // nil when the write is not a plain "net.DefaultResolver = value"
	direct  bool     // a direct child of the function body
	inIf    *ast.IfStmt
	problem string // set for a write the gate cannot read (in place, address taken, multi-value)
}

// pos is where the write is: the statement, or the function when only an address
// was taken.
func (a nonetAssign) pos() token.Pos {
	if a.assign != nil {
		return a.assign.Pos()
	}
	return a.fn.Pos()
}

// nonetIsResolverVar reports whether e is net.DefaultResolver under the file's net name.
func nonetIsResolverVar(e ast.Expr, netName string) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != nonetResolverVar {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == netName
}

// nonetAssigns returns every write to the process resolver in one test file:
// plain assignments, assignments to a field of it, and an address taken of it.
func nonetAssigns(nf *nonetFile) []nonetAssign {
	var out []nonetAssign
	netName := nonetNetName(nf.f)
	if netName == "" {
		return nil
	}
	for _, d := range nf.f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		var stack []ast.Node
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			stack = append(stack, n)
			switch x := n.(type) {
			case *ast.UnaryExpr:
				if x.Op == token.AND && nonetIsResolverVar(x.X, netName) {
					out = append(out, nonetAssign{file: nf, fn: fd, problem: "the address of the process resolver is taken, so a write through it cannot be read"})
				}
			case *ast.AssignStmt:
				for _, l := range x.Lhs {
					if sel, ok := l.(*ast.SelectorExpr); ok && nonetIsResolverVar(sel.X, netName) {
						out = append(out, nonetAssign{file: nf, fn: fd, assign: x, problem: "a field of the process resolver is assigned in place, so the refusal can be undone"})
					}
				}
				hit := false
				for _, l := range x.Lhs {
					hit = hit || nonetIsResolverVar(l, netName)
				}
				if !hit {
					return true
				}
				a := nonetAssign{file: nf, fn: fd, assign: x}
				if x.Tok != token.ASSIGN || len(x.Lhs) != 1 || len(x.Rhs) != 1 {
					a.problem = "the resolver is not a literal of the resolver type, so its refusal cannot be read"
				} else {
					a.rhs = x.Rhs[0]
				}
				for _, st := range fd.Body.List {
					if st == ast.Stmt(x) {
						a.direct = true
					}
				}
				for i := len(stack) - 2; i >= 0; i-- {
					if is, ok := stack[i].(*ast.IfStmt); ok {
						a.inIf = is
						break
					}
				}
				out = append(out, a)
			}
			return true
		})
	}
	return out
}

// nonetJudge returns what is wrong with the value assigned to the resolver.
func nonetJudge(rhs ast.Expr, netName string) []string {
	if u, ok := rhs.(*ast.UnaryExpr); ok && u.Op == token.AND {
		rhs = u.X
	}
	lit, ok := rhs.(*ast.CompositeLit)
	if !ok {
		return []string{"the resolver is not a literal of the resolver type, so its refusal cannot be read"}
	}
	if sel, ok := lit.Type.(*ast.SelectorExpr); !ok || sel.Sel.Name != nonetResolverType {
		return []string{"the resolver is not a literal of the resolver type, so its refusal cannot be read"}
	} else if id, ok := sel.X.(*ast.Ident); !ok || id.Name != netName {
		return []string{"the resolver is not a literal of the resolver type, so its refusal cannot be read"}
	}
	var dial ast.Expr
	preferGo := false
	for _, el := range lit.Elts {
		kv, ok := el.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		switch nonetKey(kv.Key) {
		case "Dial":
			dial = kv.Value
		case "PreferGo":
			if id, ok := kv.Value.(*ast.Ident); ok && id.Name == "true" {
				preferGo = true
			}
		}
	}
	var bad []string
	if !preferGo {
		bad = append(bad, "the resolver does not set PreferGo: true, so a system resolver could bypass the refusal")
	}
	fn, ok := dial.(*ast.FuncLit)
	if !ok {
		return append(bad, "the resolver has no Dial function literal that refuses")
	}
	refuses, counts := false, false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit:
			return x == fn
		case *ast.ReturnStmt:
			if len(x.Results) == 2 && nonetIsNil(x.Results[0]) && !nonetIsNil(x.Results[1]) {
				refuses = true
			}
		case *ast.IncDecStmt:
			counts = true
		case *ast.CallExpr:
			if sel, ok := x.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "Add" || sel.Sel.Name == "Store") {
				counts = true
			}
		}
		return true
	})
	if !refuses {
		bad = append(bad, "the resolver's Dial never returns (nil, error): it does not refuse")
	}
	if !counts {
		bad = append(bad, "the resolver's Dial does not count the lookup")
	}
	return bad
}

func nonetKey(e ast.Expr) string {
	if id, ok := e.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

func nonetIsNil(e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == "nil"
}

// nonetCalled returns the names of the bare-identifier calls in the body of the
// top-level function named name, across the given files.
func nonetCalled(files []nonetFile, name string) map[string]bool {
	out := map[string]bool{}
	for _, tf := range files {
		for _, d := range tf.f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Recv != nil || fd.Name.Name != name || fd.Body == nil {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if c, ok := n.(*ast.CallExpr); ok {
					if id, ok := c.Fun.(*ast.Ident); ok {
						out[id.Name] = true
					}
				}
				return true
			})
		}
	}
	return out
}

// RunTestNameResolutionGate is the no-name-resolution gate: every package whose
// test binary can contain the ChatGPT root package or its transport has a TestMain
// that installs the refusing, counting resolver, and the resolver is a sound
// refusal.
// Each package is judged in both build configurations (without and with the tag
// "live"); see the file comment for the rules on where the resolver is written, the
// install order and the live package.
//
// It is fail-closed: a population with no non-test Go source, a tree where the
// transport packages are missing, or one where no test binary reaches them, is a
// hit, so a rename or a moved import cannot switch the gate off. It cannot see a
// resolver replaced by a means other than the literal assignment, or a TestMain
// that is later undone by an init in another file (an init runs before TestMain, so
// TestMain wins); those need review.
func RunTestNameResolutionGate(root string) ([]Hit, error) {
	module, err := credModulePath(root)
	if err != nil {
		return nil, err
	}
	_, pkgs, err := nonetLoad(root, module)
	if err != nil {
		return nil, err
	}
	var hits []Hit
	for _, target := range []string{nonetRootPkg, nonetTransportPkg} {
		if p := pkgs[target]; p == nil || p.nonTest == 0 {
			hits = append(hits, Hit{File: target + "/", Text: "no non-test Go source found for a transport package: the gate scanned nothing"})
		}
	}
	reaching := nonetReaching(pkgs)
	seen := map[string]bool{}
	for _, live := range []bool{false, true} {
		for _, d := range reaching {
			v := pkgs[d].under(live)
			if len(v.tests) == 0 {
				continue
			}
			for _, h := range nonetCheck(v, live) {
				key := h.File + "\x00" + strconv.Itoa(h.N) + "\x00" + h.Text
				if !seen[key] {
					seen[key] = true
					hits = append(hits, h)
				}
			}
		}
	}
	if len(reaching) == 0 {
		hits = append(hits, Hit{File: nonetRootPkg + "/", Text: "no test binary reaches the transport: the gate scanned nothing"})
	}
	// A live package, when the tree has one, must be judged under the tag: a
	// directory of live files that the gate could not see would be an unguarded
	// send path.
	if p := pkgs[nonetLivePkg]; p != nil && p.nonTest+len(p.tests) > 0 && len(p.under(true).tests) == 0 {
		hits = append(hits, Hit{File: nonetLivePkg + "/", Text: "the live package has no test file under the live tag: the gate scanned nothing there"})
	}
	return hits, nil
}

// nonetReaching returns, sorted, the directories that have test files and whose
// test binary can reach the transport.
func nonetReaching(pkgs map[string]*nonetPkg) []string {
	var out []string
	for d, p := range pkgs {
		if len(p.tests) > 0 && nonetReaches(p, pkgs) {
			out = append(out, d)
		}
	}
	sort.Strings(out)
	return out
}

// nonetStmtRuns reports whether the statement contains a call to <recv>.Run.
func nonetStmtRuns(st ast.Stmt, recv string) bool {
	found := false
	ast.Inspect(st, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			if sel, ok := c.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Run" {
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == recv {
					found = true
				}
			}
		}
		return !found
	})
	return found
}

// nonetBoolParam reports whether e is an identifier naming a bool parameter of fn.
func nonetBoolParam(e ast.Expr, fn *ast.FuncDecl) bool {
	id, ok := e.(*ast.Ident)
	if !ok || fn.Type.Params == nil {
		return false
	}
	for _, f := range fn.Type.Params.List {
		if t, ok := f.Type.(*ast.Ident); ok && t.Name == "bool" {
			for _, n := range f.Names {
				if n.Name == id.Name {
					return true
				}
			}
		}
	}
	return false
}

// nonetPermissiveShape judges a write that is not a refusal. It is allowed only in
// the live package, in a file built only under the tag "live", as
//
//	if <bool parameter of the helper> { net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: liveResolverDial} }
//
// after a sound refusal that is a direct statement of the same helper, with
// liveResolverDial declared in the package. It returns what is wrong, if anything.
func nonetPermissiveShape(a nonetAssign, p *nonetPkg, netName string) string {
	const bad = "a permissive resolver is allowed only in the live package, in a file built only under the live tag, installed from an if on a bool parameter of the helper after the unconditional refusal, with Dial set to the one permissive function"
	if p.dir != nonetLivePkg || !a.file.liveOnly() || a.rhs == nil || a.inIf == nil || !nonetBoolParam(a.inIf.Cond, a.fn) {
		return bad
	}
	rhs := a.rhs
	if u, ok := rhs.(*ast.UnaryExpr); ok && u.Op == token.AND {
		rhs = u.X
	}
	lit, ok := rhs.(*ast.CompositeLit)
	if !ok {
		return bad
	}
	if sel, ok := lit.Type.(*ast.SelectorExpr); !ok || sel.Sel.Name != nonetResolverType {
		return bad
	}
	preferGo, dialOK := false, false
	for _, el := range lit.Elts {
		kv, ok := el.(*ast.KeyValueExpr)
		if !ok {
			return bad
		}
		switch nonetKey(kv.Key) {
		case "PreferGo":
			if id, ok := kv.Value.(*ast.Ident); ok && id.Name == "true" {
				preferGo = true
			}
		case "Dial":
			if id, ok := kv.Value.(*ast.Ident); ok && id.Name == nonetPermissiveDial {
				dialOK = true
			}
		default:
			return bad
		}
	}
	if !preferGo || !dialOK || len(lit.Elts) != 2 {
		return bad
	}
	// a sound refusal as a direct statement of the helper, before the if
	refusedFirst := false
	for _, st := range a.fn.Body.List {
		if st == ast.Stmt(a.inIf) {
			break
		}
		as, ok := st.(*ast.AssignStmt)
		if ok && len(as.Lhs) == 1 && len(as.Rhs) == 1 && nonetIsResolverVar(as.Lhs[0], netName) && len(nonetJudge(as.Rhs[0], netName)) == 0 {
			refusedFirst = true
		}
	}
	if !refusedFirst {
		return bad
	}
	// the permissive Dial function is declared in a live-only file of the package
	for _, tf := range p.tests {
		for _, d := range tf.f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.Name == nonetPermissiveDial && tf.liveOnly() {
				return ""
			}
		}
	}
	return bad
}

// nonetCheck judges one package, as it is built in one configuration, whose test
// binary can reach the transport.
func nonetCheck(p *nonetPkg, live bool) []Hit {
	at := p.dir + "/"
	var mainFile *nonetFile
	var mainDecl *ast.FuncDecl
	for i, tf := range p.tests {
		for _, d := range tf.f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.Name == "TestMain" {
				mainFile, mainDecl = &p.tests[i], fd
			}
		}
	}
	if mainFile == nil {
		return []Hit{{File: at, Text: "its test binary can reach the ChatGPT transport but it has no TestMain that refuses name resolution"}}
	}
	mainLine := p.fset.Position(mainDecl.Pos()).Line
	called := nonetCalled(p.tests, "TestMain")
	var hits []Hit
	add := func(file string, n int, text string) { hits = append(hits, Hit{File: file, N: n, Text: text}) }

	var assigns []nonetAssign
	for i := range p.tests {
		assigns = append(assigns, nonetAssigns(&p.tests[i])...)
	}

	// Which functions write the resolver, and is any of them TestMain or a function
	// it calls? (a write anywhere else is rejected below, as the writer rule.)
	found := false
	assignFns := map[string]bool{}
	for _, a := range assigns {
		assignFns[a.fn.Name.Name] = true
		if a.fn.Recv == nil && (a.fn.Name.Name == "TestMain" || called[a.fn.Name.Name]) {
			found = true
		}
	}
	if !found {
		add(mainFile.rel, mainLine, "its TestMain does not install a refusing resolver: no assignment to the process resolver in TestMain or in a function it calls")
	}

	// Writer rule: the resolver is written only in TestMain or in the one helper it
	// calls, and the helper is called only from TestMain.
	var writers []string
	for name := range assignFns {
		writers = append(writers, name)
	}
	sort.Strings(writers)
	for _, a := range assigns {
		n := a.fn.Name.Name
		if a.fn.Recv != nil || (n != "TestMain" && !called[n]) {
			add(a.file.rel, p.fset.Position(a.fn.Pos()).Line, "the process resolver is written in "+n+", outside TestMain and the single helper it calls: a test body can undo the refusal")
		}
	}
	if len(writers) > 1 {
		add(mainFile.rel, mainLine, "the process resolver is written in more than one function ("+strings.Join(writers, ", ")+"): it must be TestMain itself or one helper")
	}
	for _, w := range writers {
		if w == "TestMain" {
			continue
		}
		for _, tf := range p.tests {
			for _, d := range tf.f.Decls {
				fd, ok := d.(*ast.FuncDecl)
				if !ok || fd.Body == nil || fd.Name.Name == "TestMain" || fd.Name.Name == w {
					continue
				}
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					if c, ok := n.(*ast.CallExpr); ok {
						if id, ok := c.Fun.(*ast.Ident); ok && id.Name == w {
							add(tf.rel, p.fset.Position(c.Pos()).Line, "the resolver helper "+w+" is called from "+fd.Name.Name+": only TestMain may call it")
						}
					}
					return true
				})
			}
		}
	}

	// Install-order rule: the install is an unconditional top-level statement of
	// TestMain before the call to m.Run.
	recv := "m"
	if ps := mainDecl.Type.Params; ps != nil && len(ps.List) > 0 && len(ps.List[0].Names) > 0 {
		recv = ps.List[0].Names[0].Name
	}
	runIdx := -1
	for i, st := range mainDecl.Body.List {
		if nonetStmtRuns(st, recv) {
			runIdx = i
			break
		}
	}
	if runIdx < 0 {
		add(mainFile.rel, mainLine, "its TestMain never calls m.Run, so the install cannot be checked to come before the tests")
	} else if found {
		installed := false
		for _, st := range mainDecl.Body.List[:runIdx] {
			switch x := st.(type) {
			case *ast.ExprStmt:
				if c, ok := x.X.(*ast.CallExpr); ok {
					if id, ok := c.Fun.(*ast.Ident); ok && assignFns[id.Name] && id.Name != "TestMain" {
						installed = true
					}
				}
			case *ast.AssignStmt:
				for _, a := range assigns {
					if a.assign == x && a.fn == mainDecl {
						installed = true
					}
				}
			}
		}
		if !installed {
			add(mainFile.rel, mainLine, "its TestMain does not install a refusing resolver unconditionally before m.Run (the call is conditional, deferred, in a goroutine, after m.Run, or not a top-level statement)")
		}
	}

	// The refusal itself is sound; the live package alone may also install the
	// permissive resolver, exactly once.
	permissive := 0
	for _, a := range assigns {
		if a.problem != "" {
			add(a.file.rel, p.fset.Position(a.pos()).Line, a.problem)
			continue
		}
		netName := nonetNetName(a.file.f)
		probs := nonetJudge(a.rhs, netName)
		if len(probs) == 0 {
			continue
		}
		if live && p.dir == nonetLivePkg {
			if why := nonetPermissiveShape(a, p, netName); why == "" {
				permissive++
				continue
			}
		}
		for _, msg := range probs {
			add(a.file.rel, p.fset.Position(a.pos()).Line, msg)
		}
		if p.dir != nonetLivePkg || !live {
			continue
		}
		add(a.file.rel, p.fset.Position(a.pos()).Line, nonetPermissiveShape(a, p, netName))
	}
	if live && p.dir == nonetLivePkg && permissive != 1 {
		add(mainFile.rel, mainLine, "the live package must install exactly one permissive resolver, in its live-tagged helper")
	}
	return hits
}
