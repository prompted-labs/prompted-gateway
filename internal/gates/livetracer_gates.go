package gates

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// The live runner gate. The live runner is the one send-capable code in the
// repository, and it is a test-only package: internal/upstream/chatgpt/
// livetracer. This gate pins the shape that keeps it harmless by default and
// bounded when it is run on purpose. It reads the Go syntax tree of every file of
// that one directory, so a comment that names something is not a hit.
//
// It is fail-closed: a missing directory, a directory with no live-tagged file, or
// a function the gate expects and cannot find is a hit, never a pass. Everything
// unexported here is prefixed live, so it cannot collide with another gate's
// helpers; the only helper of another gate it uses is the module-path reader.
//
// What it does NOT see, stated plainly: a hosts-file entry or other resolver that
// bypasses the process resolver; a value that reaches the output through a
// path the closed list does not name (the list is checked syntactically at each
// call, not by data flow); and a weakened body of a proof test. The proofs in the
// package, run in the sandbox, and review cover those.

// liveGDir is the live runner's package directory, repo-relative.
const liveGDir = "internal/upstream/chatgpt/livetracer"

// liveGModels is the ping list, in order: the only model ids the runner may name.
var liveGModels = []string{"gpt-6-luna", "gpt-6.1-terra", "gpt-6.2-sol", "gpt-6.3-astra"}

// liveGMaxCeiling is the highest request ceiling allowed (a run makes at most 18
// requests: four pings and 14 tracer requests; the cap stays 20).
const liveGMaxCeiling = 20

// Names the gate pins, assembled at run time where they are watched tokens.
var (
	liveGOptIn  = Join("GATEWAY_LIVE", "_TESTS")
	liveGFixDir = Join("GATEWAY_LIVE", "_FIXTURE_DIR")
)

// liveGLocalImports are the module-local packages the runner may import. Every
// other module-local import is a hit, and so is any import outside the standard
// library and this module.
var liveGLocalImports = []string{
	"internal/gates",
	"internal/upstream/chatgpt/extract",
	"internal/upstream/chatgpt/fp",
	"internal/upstream/chatgpt/harness",
	"internal/upstream/chatgpt/internal/codexstore",
	"internal/upstream/chatgpt/tracer",
	"internal/upstream/chatgpt/transport",
}

// liveGStdImports are the standard-library packages the runner may import. No
// HTTP client, no TLS, no process execution, no logger, no reflection.
var liveGStdImports = map[string]bool{
	"bytes": true, "context": true, "encoding/base64": true, "encoding/json": true,
	"errors": true, "flag": true, "fmt": true, "net": true, "os": true,
	"path/filepath": true, "regexp": true, "strconv": true, "strings": true,
	"sync": true, "sync/atomic": true, "testing": true, "time": true,
}

// liveGNetDenied are the names of package net that open a connection or a
// listener. net.Dialer is allowed in exactly one function (liveDialDNS in
// dns_test.go), the nameserver dial of the permissive resolver.
var liveGNetDenied = map[string]bool{
	"Dial": true, "DialTimeout": true, "DialTCP": true, "DialUDP": true, "DialIP": true, "DialUnix": true,
	"Dialer": true, "Listen": true, "ListenPacket": true, "ListenTCP": true, "ListenUDP": true,
	"ListenIP": true, "ListenUnix": true, "ListenMulticastUDP": true,
	"FileConn": true, "FileListener": true, "FilePacketConn": true,
}

// liveGSeamNames are the names of the transport's test seams and of the test
// round tripper; the runner stays on the production transport.
var liveGSeamNames = map[string]bool{
	"transportSeam": true, "SetTransportSeam": true, "TestRoundTripper": true, "RoundTripper": true,
}

// liveGLogNames are the testing methods that print.
var liveGLogNames = map[string]bool{
	"Log": true, "Logf": true, "Error": true, "Errorf": true, "Fatal": true, "Fatalf": true,
	"Skip": true, "Skipf": true,
}

// liveGBounds are the five bounding functions: every argument of a terminal line
// is a call to one of them. liveMedia is a membership test against the
// seven media words, so free text cannot pass it; liveBody is the same for
// the two ping body words.
var liveGBounds = map[string]bool{"liveWord": true, "liveInt": true, "liveBool": true, "livePath": true, "liveMedia": true, "liveBody": true}

// liveGClosedFormats is the closed list of terminal line formats, each with the
// number of arguments it takes. The "failed" lines take none and are matched by
// shape below.
var liveGClosedFormats = map[string]int{
	"live: step %s %s accepted=%t status=%d class=%s events=%d":       6,
	"live: opens=%d ceiling=%d allowed_lookups=%d refused_lookups=%d": 4,
	"live: ping %s accepted=%t status=%d class=%s events=%d body=%s":  6,
	"live: protocol ping status=%d media=%s names=%d body=%s":         4,
	"live: protocol step status=%d media=%s names=%d body=%s":         4,
	"live: failure ping code=%s type=%s body=%s":                      3,
	"live: failure step code=%s type=%s":                              2,
	"live: model %s":                                                  1,
	"live: store %s":                                                  1,
	"live: archived %s":                                               1,
	"live: stopped %s":                                                1,
}

// liveGWriteCalls are the os calls that change the filesystem.
var liveGWriteCalls = map[string]bool{
	"WriteFile": true, "Create": true, "OpenFile": true, "Rename": true, "Remove": true,
	"RemoveAll": true, "Chmod": true, "Chown": true, "Chtimes": true, "Truncate": true,
	"Symlink": true, "Link": true, "Mkdir": true, "MkdirAll": true, "MkdirTemp": true, "CreateTemp": true,
}

type liveGFile struct {
	rel   string
	base  string
	src   string
	f     *ast.File
	proof bool // an offline proof file: proof_*_test.go
}

type liveGState struct {
	fset   *token.FileSet
	files  []*liveGFile
	consts map[string]ast.Expr // package-level const values, by name
	module string
	hits   []Hit
}

func (s *liveGState) add(f *liveGFile, n ast.Node, text string) {
	line := 0
	if n != nil && n.Pos().IsValid() {
		line = s.fset.Position(n.Pos()).Line
	}
	rel := liveGDir + "/"
	if f != nil {
		rel = f.rel
	}
	s.hits = append(s.hits, Hit{File: rel, N: line, Text: text})
}

// RunLiveRunnerGate is the live runner confinement gate. See the file comment.
func RunLiveRunnerGate(root string) ([]Hit, error) {
	module, err := credModulePath(root)
	if err != nil {
		return nil, err
	}
	s := &liveGState{fset: token.NewFileSet(), consts: map[string]ast.Expr{}, module: module}
	dir := filepath.Join(root, filepath.FromSlash(liveGDir))
	ents, err := os.ReadDir(dir)
	if err != nil {
		s.add(nil, nil, "the live runner package directory is missing or unreadable: the gate scanned nothing")
		return s.hits, nil
	}
	names := make([]string, 0, len(ents))
	for _, e := range ents {
		names = append(names, e.Name())
		if e.IsDir() {
			s.add(nil, nil, "the live runner package holds a subdirectory ("+e.Name()+"): it must be one flat directory")
		}
	}
	sort.Strings(names)
	var doc *liveGFile
	for _, name := range names {
		rel := liveGDir + "/" + name
		if fi, err := os.Lstat(filepath.Join(dir, name)); err != nil || fi.IsDir() {
			continue
		}
		if !strings.HasSuffix(name, ".go") {
			s.add(&liveGFile{rel: rel}, nil, "a file that is not Go source sits in the live runner package")
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		f, perr := parser.ParseFile(s.fset, filepath.Join(dir, name), raw, parser.ParseComments)
		if perr != nil {
			s.add(&liveGFile{rel: rel}, nil, "the file does not parse: the gate cannot read it")
			continue
		}
		lf := &liveGFile{rel: rel, base: name, src: string(raw), f: f, proof: strings.HasPrefix(name, "proof_") && strings.HasSuffix(name, "_test.go")}
		if name == "doc.go" {
			doc = lf
			continue
		}
		s.files = append(s.files, lf)
	}
	if doc != nil {
		s.checkDoc(doc)
	}
	// Rule 1: every file other than doc.go is a test file.
	liveFiles := 0
	for _, f := range s.files {
		if !strings.HasSuffix(f.base, "_test.go") {
			s.add(f, f.f, "a Go file other than doc.go in the live runner package is not a _test.go file: the package must export no code")
			continue
		}
		liveFiles++
	}
	if liveFiles == 0 {
		s.add(nil, nil, "the live runner package has no live-tagged test file: the gate scanned nothing")
		return s.hits, nil
	}
	for _, f := range s.files {
		s.collectConsts(f)
	}
	for _, f := range s.files {
		s.checkTag(f)
		s.checkImports(f)
		s.checkCalls(f)
		s.checkOutput(f)
	}
	s.checkConsts()
	s.checkModels()
	s.checkProtocol()
	s.checkLite()
	s.checkAcceptedEvent()
	s.checkFailureRules()
	s.checkGuardedName()
	s.checkMode()
	s.checkRun()
	s.checkOpener()
	s.checkImporters(root)
	return s.hits, nil
}

// checkDoc: doc.go carries a package clause and comments only.
func (s *liveGState) checkDoc(f *liveGFile) {
	if len(f.f.Imports) > 0 || len(f.f.Decls) > 0 {
		s.add(f, f.f, "doc.go must hold the package clause and comments only: no import and no declaration")
	}
}

// checkTag: the first line that is not blank is the build constraint "live".
func (s *liveGState) checkTag(f *liveGFile) {
	for _, line := range strings.Split(f.src, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if line != "//go:build live" {
			s.add(f, f.f, "the first line of the file is not the build constraint //go:build live: every file of the live runner but doc.go is built only under the live tag")
		}
		return
	}
	s.add(f, f.f, "the file is empty")
}

func (s *liveGState) importPath(sp *ast.ImportSpec) string {
	p, _ := strconv.Unquote(sp.Path.Value)
	return p
}

// checkImports: the closed import list. No net/http, no TLS, no exec, no logger.
func (s *liveGState) checkImports(f *liveGFile) {
	for _, sp := range f.f.Imports {
		p := s.importPath(sp)
		if sp.Name != nil && sp.Name.Name == "." {
			s.add(f, sp, "a dot import hides which package a name comes from")
			continue
		}
		if rel, ok := strings.CutPrefix(p, s.module+"/"); ok {
			okLocal := false
			for _, l := range liveGLocalImports {
				if rel == l {
					okLocal = true
				}
			}
			if !okLocal {
				s.add(f, sp, "import of a module package outside the live runner's closed list: "+rel)
			}
			continue
		}
		if p == s.module {
			s.add(f, sp, "import of the module root package: the runner stays on the tracer's production transport")
			continue
		}
		if !liveGStdImports[p] {
			s.add(f, sp, "import outside the live runner's closed list (no HTTP client, TLS, process execution or logger): "+p)
		}
	}
}

// pkgName returns the local name under which the file imports path p, "" if not.
func liveGPkgName(f *liveGFile, p string) string {
	for _, sp := range f.f.Imports {
		q, _ := strconv.Unquote(sp.Path.Value)
		if q == p {
			if sp.Name != nil {
				return sp.Name.Name
			}
			return path.Base(p)
		}
	}
	return ""
}

func (s *liveGState) collectConsts(f *liveGFile) {
	for _, d := range f.f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, sp := range gd.Specs {
			vs := sp.(*ast.ValueSpec)
			for i, n := range vs.Names {
				if i < len(vs.Values) {
					s.consts[n.Name] = vs.Values[i]
				}
			}
		}
	}
}

// str resolves a string expression made of literals, constants and "+".
func (s *liveGState) str(e ast.Expr, depth int) (string, bool) {
	if depth > 8 {
		return "", false
	}
	switch x := e.(type) {
	case *ast.BasicLit:
		if x.Kind == token.STRING {
			v, err := strconv.Unquote(x.Value)
			return v, err == nil
		}
	case *ast.Ident:
		if v, ok := s.consts[x.Name]; ok {
			return s.str(v, depth+1)
		}
	case *ast.ParenExpr:
		return s.str(x.X, depth+1)
	case *ast.BinaryExpr:
		if x.Op == token.ADD {
			l, ok1 := s.str(x.X, depth+1)
			r, ok2 := s.str(x.Y, depth+1)
			return l + r, ok1 && ok2
		}
	}
	return "", false
}

// num resolves an integer constant expression.
func (s *liveGState) num(e ast.Expr, depth int) (int, bool) {
	if depth > 8 {
		return 0, false
	}
	switch x := e.(type) {
	case *ast.BasicLit:
		if x.Kind == token.INT {
			v, err := strconv.Atoi(x.Value)
			return v, err == nil
		}
	case *ast.Ident:
		if v, ok := s.consts[x.Name]; ok {
			return s.num(v, depth+1)
		}
	case *ast.ParenExpr:
		return s.num(x.X, depth+1)
	case *ast.BinaryExpr:
		l, ok1 := s.num(x.X, depth+1)
		r, ok2 := s.num(x.Y, depth+1)
		if !ok1 || !ok2 {
			return 0, false
		}
		switch x.Op {
		case token.ADD:
			return l + r, true
		case token.SUB:
			return l - r, true
		case token.MUL:
			return l * r, true
		}
	}
	return 0, false
}

// enclosing returns the name of the function declaration that holds n.
func liveGEnclosing(f *ast.File, n ast.Node) string {
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Pos() <= n.Pos() && n.End() <= fd.End() {
			return fd.Name.Name
		}
	}
	return ""
}

// checkCalls: network, environment, transport-seam, header and write rules.
func (s *liveGState) checkCalls(f *liveGFile) {
	netName := liveGPkgName(f, "net")
	osName := liveGPkgName(f, "os")
	ast.Inspect(f.f, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			if id, ok := n.(*ast.Ident); ok && liveGSeamNames[id.Name] {
				s.add(f, id, "the runner names a transport test seam or the test round tripper: it stays on the production transport")
			}
			return true
		}
		if liveGSeamNames[sel.Sel.Name] {
			s.add(f, sel, "the runner names a transport test seam or the test round tripper: it stays on the production transport")
		}
		x, isIdent := sel.X.(*ast.Ident)
		switch {
		case isIdent && netName != "" && x.Name == netName && liveGNetDenied[sel.Sel.Name]:
			if sel.Sel.Name == "Dialer" && f.base == "dns_test.go" && liveGEnclosing(f.f, sel) == "liveDialDNS" {
				break
			}
			s.add(f, sel, "net."+sel.Sel.Name+" opens a connection or a listener; the only dial is the nameserver dial in liveDialDNS (dns_test.go)")
		case isIdent && osName != "" && x.Name == osName:
			s.checkOS(f, sel)
		}
		// a header set on anything: <expr>.Header.Set / Add / Del
		if inner, ok := sel.X.(*ast.SelectorExpr); ok && (inner.Sel.Name == "Header" || inner.Sel.Name == "Headers") {
			switch sel.Sel.Name {
			case "Set", "Add", "Del":
				s.add(f, sel, "the runner sets a header: the production transport and authorizer alone stamp requests")
			}
		}
		return true
	})
	s.checkSurface(f)
	// assignments to the nameserver dial and writes to the opt-in outside the proofs
	ast.Inspect(f.f, func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if !ok {
			return true
		}
		for _, l := range as.Lhs {
			if id, ok := l.(*ast.Ident); ok && !f.proof {
				switch id.Name {
				case "liveDNSDial":
					s.add(f, as, "liveDNSDial is assigned outside an offline proof: only the proofs may replace the nameserver dial")
				case "liveSink":
					if f.base != "live_test.go" || !liveGSinkAssignOK(as) {
						s.add(f, as, "liveSink is assigned outside the one place (the live test, to its own t.Logf or nil)")
					}
				}
			}
		}
		return true
	})
}

// liveGSinkAssignOK: liveSink = t.Logf, or = nil.
func liveGSinkAssignOK(as *ast.AssignStmt) bool {
	if len(as.Rhs) != 1 {
		return false
	}
	if id, ok := as.Rhs[0].(*ast.Ident); ok && id.Name == "nil" {
		return true
	}
	if sel, ok := as.Rhs[0].(*ast.SelectorExpr); ok && sel.Sel.Name == "Logf" {
		if id, ok := sel.X.(*ast.Ident); ok && id.Name == "t" {
			return true
		}
	}
	return false
}

// checkOS: environment reads and filesystem writes through package os.
func (s *liveGState) checkOS(f *liveGFile, sel *ast.SelectorExpr) {
	switch sel.Sel.Name {
	case "Getenv":
		// the argument is judged at the call; here only the reference is noted
	case "LookupEnv", "Environ", "ExpandEnv", "Expand":
		s.add(f, sel, "os."+sel.Sel.Name+" reads the environment other than the two pinned variables")
	case "Setenv", "Unsetenv", "Clearenv":
		if f.base != "main_test.go" && !f.proof {
			s.add(f, sel, "os."+sel.Sel.Name+" changes the environment outside main_test.go")
		}
	case "Stdout", "Stderr", "Stdin":
		s.add(f, sel, "os."+sel.Sel.Name+" is named: the runner prints only through the closed list of terminal lines")
	default:
		if liveGWriteCalls[sel.Sel.Name] && !f.proof {
			switch f.base {
			case "main_test.go":
				switch sel.Sel.Name {
				case "MkdirTemp", "MkdirAll", "Mkdir", "RemoveAll":
				default:
					s.add(f, sel, "os."+sel.Sel.Name+" in main_test.go: only the temporary pin tree is created and removed there")
				}
			case "fixdir_test.go":
				switch sel.Sel.Name {
				case "Mkdir", "MkdirAll":
				default:
					s.add(f, sel, "os."+sel.Sel.Name+" in fixdir_test.go: only the fixture directory is created there")
				}
			default:
				s.add(f, sel, "os."+sel.Sel.Name+" writes to the filesystem outside the two places allowed to (main_test.go pin tree, fixdir_test.go fixture directory): archives go through the harness, fixtures through fp, and the store is never written")
			}
		}
	}
}

// checkOutput: nothing prints but the closed list, and every log-like
// call outside the proofs carries literal text only.
func (s *liveGState) checkOutput(f *liveGFile) {
	fmtName := liveGPkgName(f, "fmt")
	calls := map[*ast.SelectorExpr]bool{}
	ast.Inspect(f.f, func(n ast.Node) bool {
		c, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch fn := c.Fun.(type) {
		case *ast.Ident:
			switch fn.Name {
			case "println", "print":
				s.add(f, c, "the builtin "+fn.Name+" writes to standard error")
			case "liveEmit":
				s.checkEmit(f, c)
			case "liveSink":
				if f.base != "report_test.go" && !f.proof {
					s.add(f, c, "liveSink is called outside report_test.go: terminal lines go through liveEmit")
				}
			}
		case *ast.SelectorExpr:
			calls[fn] = true
			recv, _ := fn.X.(*ast.Ident)
			if recv != nil && fmtName != "" && recv.Name == fmtName && (strings.HasPrefix(fn.Sel.Name, "Print") || strings.HasPrefix(fn.Sel.Name, "Fprint")) {
				s.add(f, c, "fmt."+fn.Sel.Name+" prints: the runner prints only through the closed list of terminal lines")
			}
			if liveGLogNames[fn.Sel.Name] && !f.proof && !(recv != nil && (recv.Name == fmtName || recv.Name == "errors")) {
				for _, a := range c.Args {
					if lit, ok := a.(*ast.BasicLit); !ok || lit.Kind != token.STRING {
						s.add(f, c, fn.Sel.Name+" takes an argument that is not a string literal: a value could reach the terminal")
						break
					}
				}
			}
			if fn.Sel.Name == "Getenv" && recv != nil && recv.Name == liveGPkgName(f, "os") {
				s.checkGetenv(f, c)
			}
		}
		return true
	})
	// a log-like method used as a value (not called) outside the one allowed place
	ast.Inspect(f.f, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok || calls[sel] || !liveGLogNames[sel.Sel.Name] {
			return true
		}
		recv, isID := sel.X.(*ast.Ident)
		if !isID || recv.Name != "t" {
			return true // a field or method of something else that shares the name
		}
		if f.base == "live_test.go" {
			return true // liveSink = t.Logf is judged at the assignment
		}
		if !f.proof {
			s.add(f, sel, "a printing method is used as a value outside the one allowed place")
		}
		return true
	})
}

// checkGetenv: os.Getenv with exactly the pinned variable, in its own file.
func (s *liveGState) checkGetenv(f *liveGFile, c *ast.CallExpr) {
	if len(c.Args) != 1 {
		s.add(f, c, "os.Getenv with a shape the gate cannot read")
		return
	}
	v, ok := s.str(c.Args[0], 0)
	switch {
	case !ok:
		s.add(f, c, "os.Getenv of a name that is not a constant: the runner reads only the two pinned variables")
	case v == liveGOptIn && f.base == "main_test.go":
	case v == liveGFixDir && f.base == "live_test.go":
	default:
		s.add(f, c, "os.Getenv of a variable other than the two pinned ones, or of a pinned one in the wrong file (the opt-in is read only in main_test.go, the fixture directory only in live_test.go)")
	}
}

// checkEmit: a terminal line is a literal format from the closed list, with only
// bounded arguments.
func (s *liveGState) checkEmit(f *liveGFile, c *ast.CallExpr) {
	if f.proof || len(c.Args) == 0 {
		if len(c.Args) == 0 {
			s.add(f, c, "liveEmit without a format")
		}
		return
	}
	lit, ok := c.Args[0].(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		s.add(f, c, "liveEmit with a format that is not a string literal")
		return
	}
	format, _ := strconv.Unquote(lit.Value)
	args := c.Args[1:]
	if want, ok := liveGClosedFormats[format]; ok {
		if len(args) != want {
			s.add(f, c, "liveEmit: the number of arguments does not match the closed-list format")
		}
	} else if strings.HasPrefix(format, "live: failed: ") && !strings.Contains(format, "%") && len(format) <= 40 && len(args) == 0 {
		// a fixed word, no argument
	} else {
		s.add(f, c, "liveEmit with a format that is not on the closed list of terminal lines")
		return
	}
	for _, a := range args {
		call, ok := a.(*ast.CallExpr)
		id, isID := ast.Expr(nil), false
		if ok {
			if i, ok := call.Fun.(*ast.Ident); ok {
				id, isID = i, true
			}
		}
		if !ok || !isID || !liveGBounds[id.(*ast.Ident).Name] {
			s.add(f, a, "liveEmit with an argument that is not a call to one of the six bounding functions (liveWord, liveInt, liveBool, livePath, liveMedia, liveBody)")
		}
	}
	// the protocol line: the status and the count of names go through liveInt,
	// the media word through liveMedia, and the count is the length of the names, never
	// a name.
	if strings.HasPrefix(format, "live: ping ") && len(args) == 6 {
		if c, ok := args[5].(*ast.CallExpr); !ok || types.ExprString(c.Fun) != "liveBody" {
			s.add(f, args[5], "the ping line's body token is not bounded by liveBody (the closed a or b membership test)")
		}
	}
	if strings.HasPrefix(format, "live: protocol ") && len(args) == 4 {
		if c, ok := args[3].(*ast.CallExpr); !ok || types.ExprString(c.Fun) != "liveBody" {
			s.add(f, args[3], "the protocol line's body token is not bounded by liveBody (the closed a or b membership test)")
		}
		bound := func(a ast.Expr) (string, ast.Expr) {
			c, ok := a.(*ast.CallExpr)
			if !ok || len(c.Args) != 1 {
				return "", nil
			}
			id, ok := c.Fun.(*ast.Ident)
			if !ok {
				return "", nil
			}
			return id.Name, c.Args[0]
		}
		if n, _ := bound(args[0]); n != "liveInt" {
			s.add(f, args[0], "the protocol line's status is not bounded by liveInt")
		}
		if n, _ := bound(args[1]); n != "liveMedia" {
			s.add(f, args[1], "the protocol line's media word is not bounded by liveMedia (the closed seven-word membership test)")
		}
		n, inner := bound(args[2])
		ic, isCall := inner.(*ast.CallExpr)
		if n != "liveInt" || !isCall || types.ExprString(ic.Fun) != "len" {
			s.add(f, args[2], "the protocol line's names argument is not liveInt(len(names)): a header name must never reach the terminal")
		}
	}
}

// constDecl finds a package-level const by name.
func (s *liveGState) constExpr(name string) (ast.Expr, *liveGFile) {
	for _, f := range s.files {
		for _, d := range f.f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, sp := range gd.Specs {
				vs := sp.(*ast.ValueSpec)
				for i, n := range vs.Names {
					if n.Name == name && i < len(vs.Values) {
						return vs.Values[i], f
					}
				}
			}
		}
	}
	return nil, nil
}

func (s *liveGState) funcDecl(name string) (*ast.FuncDecl, *liveGFile) {
	var found *ast.FuncDecl
	var in *liveGFile
	for _, f := range s.files {
		for _, d := range f.f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.Name == name {
				if found != nil {
					s.add(f, fd, "the function "+name+" is declared twice")
				}
				found, in = fd, f
			}
		}
	}
	return found, in
}

// checkConsts: the ceiling, the DNS ceiling, the deadline and the pinned names.
func (s *liveGState) checkConsts() {
	e, f := s.constExpr("liveMaxOpens")
	if e == nil {
		s.add(nil, nil, "the request ceiling constant liveMaxOpens is missing")
	} else if lit, ok := e.(*ast.BasicLit); !ok || lit.Kind != token.INT {
		s.add(f, e, "liveMaxOpens is not an integer literal")
	} else if n, _ := strconv.Atoi(lit.Value); n < 1 || n > liveGMaxCeiling {
		s.add(f, e, "liveMaxOpens is outside the allowed range 1 to "+strconv.Itoa(liveGMaxCeiling)+" (the runner is planned for 18 requests: four pings and 14 tracer requests)")
	}
	e, f = s.constExpr("liveDNSCeiling")
	if e == nil {
		s.add(nil, nil, "the DNS-layer ceiling constant liveDNSCeiling is missing")
	} else if types.ExprString(e) != "liveMaxOpens + 1" {
		s.add(f, e, "liveDNSCeiling is not liveMaxOpens + 1")
	}
	e, f = s.constExpr("liveDeadline")
	if e == nil {
		s.add(nil, nil, "the whole-run deadline constant liveDeadline is missing")
	} else if _, ok := s.num(e, 0); ok || strings.Contains(types.ExprString(e), "time.") {
		// a duration expression: it must be a literal count of minutes, 1 to 60
		bin, ok := e.(*ast.BinaryExpr)
		if !ok || bin.Op != token.MUL || types.ExprString(bin.Y) != "time.Minute" {
			s.add(f, e, "liveDeadline is not N * time.Minute")
		} else if n, ok := s.num(bin.X, 0); !ok || n < 1 || n > 60 {
			s.add(f, e, "liveDeadline is outside 1 to 60 minutes")
		}
	} else {
		s.add(f, e, "liveDeadline is not a duration constant")
	}
	for name, want := range map[string]string{"liveOptInVar": liveGOptIn, "liveTestName": "TestLiveTracer", "liveRunPattern": "^TestLiveTracer$", "liveFixDirVar": liveGFixDir} {
		e, f := s.constExpr(name)
		if e == nil {
			s.add(nil, nil, "the constant "+name+" is missing")
			continue
		}
		if v, ok := s.str(e, 0); !ok || v != want {
			s.add(f, e, "the constant "+name+" does not hold its pinned value")
		}
	}
}

// checkMode: the real-mode predicate: tag, exact opt-in, exact anchored run
// name, count one. The shape is pinned as text of the expression, so a looser
// predicate (a prefix, a pattern, an or) is a hit.
func (s *liveGState) checkMode() {
	fd, f := s.funcDecl("liveModeFor")
	if fd == nil {
		s.add(nil, nil, "the real-mode predicate liveModeFor is missing")
	} else if fd.Body == nil || len(fd.Body.List) != 1 || fd.Type.Params == nil || len(fd.Type.Params.List) != 2 || len(fd.Type.Params.List[0].Names) != 1 || len(fd.Type.Params.List[1].Names) != 1 {
		s.add(f, fd, "liveModeFor is not a single return over its two parameters")
	} else {
		opt, given := fd.Type.Params.List[0].Names[0].Name, fd.Type.Params.List[1].Names[0].Name
		ret, ok := fd.Body.List[0].(*ast.ReturnStmt)
		if !ok || len(ret.Results) != 1 {
			s.add(f, fd, "liveModeFor is not a single return")
		} else {
			want := opt + ` == "1" && ` + given + `["test.run"] == liveRunPattern && ` + given + `["test.count"] == "1"`
			if got := types.ExprString(ret.Results[0]); got != want {
				s.add(f, ret, "liveModeFor is not exactly: the opt-in equals 1 and the run name equals the anchored test name and the count equals 1")
			}
		}
	}
	fd, f = s.funcDecl("liveRealMode")
	if fd == nil {
		s.add(nil, nil, "liveRealMode is missing")
	} else {
		found := false
		ast.Inspect(fd, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok && types.ExprString(c) == "liveModeFor(os.Getenv(liveOptInVar), given)" {
				found = true
			}
			return true
		})
		if !found {
			s.add(f, fd, "liveRealMode does not decide through liveModeFor(os.Getenv(liveOptInVar), given)")
		}
	}
	// exactly one live test, named by the pinned constant, that skips unless real mode
	tests := 0
	for _, f := range s.files {
		if f.proof {
			continue
		}
		for _, d := range f.f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if ok && fd.Recv == nil && strings.HasPrefix(fd.Name.Name, "Test") && fd.Name.Name != "TestNameResolutionIsRefused" && fd.Name.Name != "TestMain" {
				tests++
				if fd.Name.Name != "TestLiveTracer" || f.base != "live_test.go" {
					s.add(f, fd, "a test other than TestLiveTracer outside the proofs, or the live test outside live_test.go")
					continue
				}
				if fd.Body == nil || len(fd.Body.List) == 0 {
					s.add(f, fd, "TestLiveTracer has no body")
					continue
				}
				ifs, ok := fd.Body.List[0].(*ast.IfStmt)
				if !ok || types.ExprString(ifs.Cond) != "!realMode" || len(ifs.Body.List) != 1 {
					s.add(f, fd, "TestLiveTracer does not begin by skipping when not in real mode")
				}
			}
		}
	}
	if tests == 0 {
		s.add(nil, nil, "TestLiveTracer, the live test, is missing")
	}
	fd, f = s.funcDecl("TestMain")
	if fd == nil {
		s.add(nil, nil, "the live runner package has no TestMain")
	} else {
		real := false
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok && types.ExprString(c) == "liveRealMode()" {
				real = true
			}
			return true
		})
		if !real {
			s.add(f, fd, "TestMain does not decide the mode through liveRealMode()")
		}
	}
}

// liveGCalls returns every call whose function is the named identifier or
// selector, with the node path used to detect loops.
type liveGCallSite struct {
	call *ast.CallExpr
	loop bool
	lit  bool // inside a function literal
}

func liveGFind(f *liveGFile, match func(*ast.CallExpr) bool) []liveGCallSite {
	var out []liveGCallSite
	var stack []ast.Node
	ast.Inspect(f.f, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		stack = append(stack, n)
		if c, ok := n.(*ast.CallExpr); ok && match(c) {
			site := liveGCallSite{call: c}
			for _, a := range stack[:len(stack)-1] {
				switch a.(type) {
				case *ast.ForStmt, *ast.RangeStmt:
					site.loop = true
				case *ast.FuncLit:
					site.lit = true
				}
			}
			out = append(out, site)
		}
		return true
	})
	return out
}

func liveGSelName(c *ast.CallExpr) string {
	switch fn := c.Fun.(type) {
	case *ast.SelectorExpr:
		return fn.Sel.Name
	case *ast.Ident:
		return fn.Name
	}
	return ""
}

// checkRun: the composition in live_test.go: credentials loaded, the store
// attested before and after, the fixture directory checked before the store is
// opened, the one run call, the deadline.
func (s *liveGState) checkRun() {
	var live *liveGFile
	for _, f := range s.files {
		if f.base == "live_test.go" {
			live = f
		}
	}
	if live == nil {
		s.add(nil, nil, "live_test.go is missing")
		return
	}
	count := func(name string) []liveGCallSite {
		return liveGFind(live, func(c *ast.CallExpr) bool { return liveGSelName(c) == name })
	}
	if len(count("LoadCredentials")) < 1 {
		s.add(live, live.f, "the run does not call LoadCredentials: the leak scan would hold no credential")
	}
	att := count("AttestStore")
	if len(att) != 2 {
		s.add(live, live.f, "the run must call AttestStore exactly twice, before and after the run")
	}
	for _, a := range att {
		if a.loop {
			s.add(live, a.call, "AttestStore inside a loop")
		}
	}
	runs := 0
	for _, f := range s.files {
		if f.proof {
			continue // the offline proofs drive a runner over stub openers, never the wrapper's transport
		}
		for _, r := range liveGFind(f, func(c *ast.CallExpr) bool { return liveGSelName(c) == "RunAll" }) {
			runs++
			if r.loop || r.lit || f != live {
				s.add(f, r.call, "RunAll is called in a loop, in a function literal or outside live_test.go: the run is one call")
			}
		}
	}
	if runs != 1 {
		s.add(live, live.f, "RunAll must be called exactly once in the package")
	}
	if len(count("WithTimeout")) != 1 {
		s.add(live, live.f, "the run must set the whole-run deadline with exactly one context.WithTimeout")
	}
	// order inside runLive: fixture directory check, then the store, then the run
	fd, f := s.funcDecl("runLive")
	if fd == nil {
		s.add(live, live.f, "runLive, the one composition, is missing")
		return
	}
	pos := map[string]token.Pos{}
	ast.Inspect(fd, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			name := liveGSelName(c)
			if _, seen := pos[name]; !seen {
				pos[name] = c.Pos()
			}
		}
		return true
	})
	order := []string{"checkLiveFixDir", "OpenStore", "LoadCredentials", "AttestStore", "NewTransport", "newCountingOpener", "RunAll"}
	for i := 0; i+1 < len(order); i++ {
		a, ok1 := pos[order[i]]
		b, ok2 := pos[order[i+1]]
		if !ok1 || !ok2 {
			s.add(f, fd, "runLive does not call "+order[i]+" and "+order[i+1]+": the composition is incomplete")
			continue
		}
		if a > b {
			s.add(f, fd, "runLive calls "+order[i+1]+" before "+order[i]+": the order of the composition is pinned")
		}
	}
	// the opener wrapper is built with the ceiling constant and nothing else
	for _, c := range liveGFind(live, func(c *ast.CallExpr) bool { return liveGSelName(c) == "newCountingOpener" }) {
		if len(c.call.Args) < 2 || types.ExprString(c.call.Args[1]) != "liveMaxOpens" {
			s.add(live, c.call, "the counting opener is not built with the ceiling constant liveMaxOpens")
		}
	}
	// the transport the runner uses is the tracer's, with the one version constant
	for _, c := range liveGFind(live, func(c *ast.CallExpr) bool { return liveGSelName(c) == "NewTransport" }) {
		if len(c.call.Args) != 2 || types.ExprString(c.call.Args[1]) != "liveVersion" {
			s.add(live, c.call, "NewTransport is not called with the store and the one version constant liveVersion")
		}
	}
	if e, _ := s.constExpr("liveVersion"); e == nil {
		s.add(live, live.f, "the version constant liveVersion is missing")
	} else if v, ok := s.str(e, 0); !ok || v == "" || strings.Contains(strings.ToLower(v), "codex") {
		s.add(live, e, "liveVersion is not a plain gateway version string")
	}
	// the store: no Store method that writes, and the store path is never an argument of an os call
	for _, f := range s.files {
		if f.proof {
			continue
		}
		for _, c := range liveGFind(f, func(c *ast.CallExpr) bool {
			fn, ok := c.Fun.(*ast.SelectorExpr)
			if !ok {
				return false
			}
			id, ok := fn.X.(*ast.Ident)
			return ok && id.Name == "os"
		}) {
			if strings.Contains(types.ExprString(c.call), "store") || strings.Contains(types.ExprString(c.call), "Path()") {
				s.add(f, c.call, "an os call takes the store or its path: the runner never writes the store")
			}
		}
	}
	// the codexstore package is named only for its error values
	for _, f := range s.files {
		name := liveGPkgName(f, s.module+"/internal/upstream/chatgpt/internal/codexstore")
		if name == "" {
			continue
		}
		ast.Inspect(f.f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == name && !strings.HasPrefix(sel.Sel.Name, "Err") {
					s.add(f, sel, "codexstore."+sel.Sel.Name+": the runner names the store package only for its error values")
				}
			}
			return true
		})
	}
}

// checkOpener: the counting wrapper checks the ceiling before the transport sees
// the request, with a compare-and-swap, so concurrent callers cannot overshoot.
func (s *liveGState) checkOpener() {
	var fd *ast.FuncDecl
	var in *liveGFile
	for _, f := range s.files {
		if f.proof {
			continue
		}
		for _, d := range f.f.Decls {
			if m, ok := d.(*ast.FuncDecl); ok && m.Recv != nil && m.Name.Name == "Open" {
				if fd != nil {
					s.add(f, m, "a second Open method in the live runner package")
				}
				fd, in = m, f
			}
		}
	}
	if fd == nil {
		s.add(nil, nil, "the counting opener's Open method is missing")
		return
	}
	cas, next := token.NoPos, token.NoPos
	ast.Inspect(fd, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			switch types.ExprString(c.Fun) {
			case "o.opens.CompareAndSwap":
				if cas == token.NoPos {
					cas = c.Pos()
				}
			case "o.next.Open":
				if next == token.NoPos {
					next = c.Pos()
				}
			}
		}
		return true
	})
	if cas == token.NoPos || next == token.NoPos || cas > next {
		s.add(in, fd, "Open does not take a slot by compare-and-swap before it passes the request to the transport")
	}
}

// checkImporters: no other package imports the live runner. Every Go
// file of the module is read for its imports only.
func (s *liveGState) checkImporters(root string) {
	files, err := Population(root)
	if err != nil {
		s.add(nil, nil, "the file population could not be listed: the gate cannot check who imports the live runner")
		return
	}
	target := s.module + "/" + liveGDir
	fset := token.NewFileSet()
	for _, rel := range files {
		if !strings.HasSuffix(rel, ".go") || strings.HasPrefix(rel, liveGDir+"/") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(root, filepath.FromSlash(rel)), nil, parser.ImportsOnly)
		if err != nil {
			continue
		}
		for _, sp := range f.Imports {
			if p, _ := strconv.Unquote(sp.Path.Value); p == target || strings.HasPrefix(p, target+"/") {
				s.hits = append(s.hits, Hit{File: rel, N: fset.Position(sp.Pos()).Line, Text: "imports the live runner package: nothing may import it"})
			}
		}
	}
}

// checkSurface pins the runner's surface: nothing runs before TestMain (no init), no test runs in parallel, a
// request can be opened only from the counting opener and the live composition, a
// transport is built only by the live composition, a proof never runs the full
// tracer, and the two stand-in hooks of the live dependencies are set only by the
// proofs.
func (s *liveGState) checkSurface(f *liveGFile) {
	for _, d := range f.f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.Name == "init" {
			s.add(f, fd, "func init: nothing may run before TestMain decides the mode")
		}
	}
	ast.Inspect(f.f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			name := liveGSelName(x)
			_, isSel := x.Fun.(*ast.SelectorExpr)
			switch {
			case name == "Parallel" && isSel:
				s.add(f, x, "t.Parallel: a parallel test could run ahead of the mode decision")
			case name == "Open" && isSel && !f.proof && f.base != "opener_test.go" && f.base != "live_test.go":
				s.add(f, x, "a request is opened outside the counting opener and the live composition")
			case name == "NewTransport" && f.base != "live_test.go":
				s.add(f, x, "a transport is built outside the live composition")
			case name == "RunAll" && f.proof:
				s.add(f, x, "RunAll in a proof file: the full tracer runs only in the live composition")
			}
		case *ast.KeyValueExpr:
			if id, ok := x.Key.(*ast.Ident); ok && !f.proof && (id.Name == "opener" || id.Name == "ping") {
				s.add(f, x, "a stand-in hook of the live dependencies is set outside an offline proof")
			}
		case *ast.AssignStmt:
			for _, l := range x.Lhs {
				if sel, ok := l.(*ast.SelectorExpr); ok && !f.proof && (sel.Sel.Name == "opener" || sel.Sel.Name == "ping") {
					s.add(f, x, "a stand-in hook of the live dependencies is assigned outside an offline proof")
				}
			}
		}
		return true
	})
}

// checkModels pins the ping phase: the model list is one literal of exactly
// the four pinned ids and the only place an id appears; nothing assigns, slices or
// takes the address of it; the ping loop ranges over it and sends once per id; every
// runner is built over the loop's id or the chosen one; the tracer's cases run
// through the one RunAll and the pings through the one Run of case T1.
func (s *liveGState) checkModels() {
	var decl *ast.ValueSpec
	var declFile *liveGFile
	for _, f := range s.files {
		for _, d := range f.f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				continue
			}
			for _, sp := range gd.Specs {
				vs := sp.(*ast.ValueSpec)
				for _, n := range vs.Names {
					if n.Name == "liveModels" {
						if decl != nil {
							s.add(f, vs, "liveModels is declared twice")
						}
						decl, declFile = vs, f
					}
				}
			}
		}
	}
	if decl == nil {
		s.add(nil, nil, "the model list liveModels is missing")
		return
	}
	if declFile.base != "live_test.go" {
		s.add(declFile, decl, "liveModels is declared outside live_test.go")
	}
	lit, ok := (ast.Expr)(nil), false
	if len(decl.Values) == 1 {
		lit, ok = decl.Values[0], true
	}
	cl, isLit := lit.(*ast.CompositeLit)
	at, isArr := ast.Expr(nil), false
	if isLit {
		at, isArr = cl.Type, true
	}
	arr, _ := at.(*ast.ArrayType)
	if !ok || !isLit || !isArr || arr == nil || arr.Len == nil || types.ExprString(arr.Elt) != "string" {
		s.add(declFile, decl, "liveModels is not an array literal of strings: it must be a fixed-size array so nothing can append to it")
	} else {
		var got []string
		for _, e := range cl.Elts {
			b, ok := e.(*ast.BasicLit)
			if !ok || b.Kind != token.STRING {
				s.add(declFile, e, "liveModels holds an element that is not a string literal")
				continue
			}
			v, _ := strconv.Unquote(b.Value)
			got = append(got, v)
		}
		if strings.Join(got, "\x00") != strings.Join(liveGModels, "\x00") {
			s.add(declFile, decl, "liveModels is not exactly the four pinned ids in the pinned order")
		}
	}
	// the list is read only: never assigned, sliced, appended to or addressed; an id
	// appears as a literal nowhere else outside the proofs
	for _, f := range s.files {
		ast.Inspect(f.f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.AssignStmt:
				for _, l := range x.Lhs {
					if liveGRefersTo(l, "liveModels") {
						s.add(f, x, "liveModels is assigned or an element of it is: the list is fixed")
					}
				}
			case *ast.IncDecStmt:
				if liveGRefersTo(x.X, "liveModels") {
					s.add(f, x, "liveModels is changed")
				}
			case *ast.UnaryExpr:
				if x.Op == token.AND && liveGRefersTo(x.X, "liveModels") {
					s.add(f, x, "the address of liveModels is taken")
				}
			case *ast.SliceExpr:
				if liveGRefersTo(x.X, "liveModels") {
					s.add(f, x, "liveModels is sliced: a slice of it could be written through")
				}
			case *ast.BasicLit:
				if x.Kind == token.STRING && !f.proof && f == declFile && !(x.Pos() >= decl.Pos() && x.End() <= decl.End()) && strings.Contains(strings.ToLower(x.Value), "gpt-") {
					s.add(f, x, "a model id outside liveModels")
				} else if x.Kind == token.STRING && !f.proof && f != declFile && strings.Contains(strings.ToLower(x.Value), "gpt-") {
					s.add(f, x, "a model id outside liveModels")
				}
			}
			return true
		})
	}
	// the ping loop
	var live *liveGFile
	for _, f := range s.files {
		if f.base == "live_test.go" {
			live = f
		}
	}
	if live == nil {
		return
	}
	ranges, sends, liteSends := 0, 0, 0
	for _, f := range s.files {
		if f.proof {
			continue
		}
		ast.Inspect(f.f, func(n ast.Node) bool {
			if r, ok := n.(*ast.RangeStmt); ok {
				if id, ok := r.X.(*ast.Ident); ok && id.Name == "liveModels" {
					ranges++
					if f != live || liveGEnclosing(f.f, r) != "runLive" {
						s.add(f, r, "a loop over liveModels outside runLive")
					}
					inside, insideLite := 0, 0
					ast.Inspect(r.Body, func(m ast.Node) bool {
						if c, ok := m.(*ast.CallExpr); ok {
							if id, ok := c.Fun.(*ast.Ident); ok {
								switch id.Name {
								case "send":
									inside++
								case "sendLite":
									insideLite++
								}
							}
						}
						return true
					})
					if !(inside == 1 && insideLite == 0) && !(inside == 0 && insideLite == 1) {
						s.add(f, r, "a ping loop must call exactly one sender, once per id: send in the plain loop, sendLite in the second-arrangement loop")
					}
				}
			}
			if c, ok := n.(*ast.CallExpr); ok {
				if id, ok := c.Fun.(*ast.Ident); ok {
					switch id.Name {
					case "send":
						sends++
					case "sendLite":
						liteSends++
					}
				}
			}
			return true
		})
	}
	if ranges != 2 || sends != 1 || liteSends != 1 {
		s.add(live, live.f, "the ping phase must be exactly two ranges over liveModels, the plain loop holding the only call to send and the second-arrangement loop the only call to sendLite")
	}
	// the chosen model is assigned in one place only: from the loop's id, inside the
	// ping loop, when the ping was accepted; and the environment reaches the
	// composition only as the value of the fixDir field
	chosen := 0
	for _, f := range s.files {
		if f.proof {
			continue
		}
		var stack []ast.Node
		ast.Inspect(f.f, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			stack = append(stack, n)
			switch x := n.(type) {
			case *ast.AssignStmt:
				for _, l := range x.Lhs {
					if sel, ok := l.(*ast.SelectorExpr); ok && sel.Sel.Name == "Chosen" {
						chosen++
						inRange := false
						for _, a := range stack {
							if r, ok := a.(*ast.RangeStmt); ok {
								if id, ok := r.X.(*ast.Ident); ok && id.Name == "liveModels" {
									inRange = true
								}
							}
						}
						if len(x.Rhs) != 1 || types.ExprString(x.Rhs[0]) != "id" || !inRange {
							s.add(f, x, "the chosen model is assigned from something other than the loop's id, or outside the ping loop")
						}
					}
				}
			case *ast.CallExpr:
				if types.ExprString(x.Fun) == "os.Getenv" && f.base == "live_test.go" {
					kv, ok := ast.Node(nil), false
					if len(stack) >= 2 {
						kv, ok = stack[len(stack)-2], true
					}
					if p, isKV := kv.(*ast.KeyValueExpr); !ok || !isKV || types.ExprString(p.Key) != "fixDir" {
						s.add(f, x, "the environment is read other than as the fixture directory of the live dependencies")
					}
				}
			}
			return true
		})
	}
	if chosen != 1 {
		s.add(live, live.f, "the chosen model must be assigned exactly once, in the ping loop")
	}
	// every runner is built over the loop's id (livePing's model) or the chosen model
	runners := 0
	for _, f := range s.files {
		if f.proof {
			continue
		}
		ast.Inspect(f.f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.CallExpr:
				if liveGSelName(x) == "NewRunner" {
					runners++
					if len(x.Args) != 2 {
						s.add(f, x, "NewRunner with a shape the gate cannot read")
					}
				}
				if sel, ok := x.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Run" {
					recv, _ := sel.X.(*ast.Ident)
					okMain := f.base == "main_test.go" && recv != nil && recv.Name == "m" && liveGEnclosing(f.f, x) == "TestMain"
					okPing := f.base == "live_test.go" && liveGEnclosing(f.f, x) == "livePingCase" && types.ExprString(x) == "r.Run(ctx, id)"
					if !okMain && !okPing {
						s.add(f, x, "a Run call other than TestMain's m.Run and the one ping run in livePingCase (case T1 or T1B, named by its two callers)")
					}
				}
			case *ast.CompositeLit:
				if types.ExprString(x.Type) == "tracer.Config" {
					for _, e := range x.Elts {
						kv, ok := e.(*ast.KeyValueExpr)
						if !ok {
							s.add(f, e, "a tracer.Config with a positional field")
							continue
						}
						if types.ExprString(kv.Key) == "Model" {
							if v := types.ExprString(kv.Value); v != "model" && v != "out.Chosen" {
								s.add(f, kv, "a runner is built over a model other than the loop's id or the chosen one")
							}
						} else {
							s.add(f, kv, "a tracer.Config field other than Model: the runner's body settings stay the tracer's defaults")
						}
					}
				}
			}
			return true
		})
	}
	if runners != 2 {
		s.add(live, live.f, "the runner must be built exactly twice: once for the ping, once for the chosen model")
	}
}

// liveGIsHostJoin reports whether e is strings.Join([]string{"chatgpt", "com"}, ".").
func liveGIsHostJoin(e ast.Expr) bool {
	c, ok := e.(*ast.CallExpr)
	if !ok || types.ExprString(c.Fun) != "strings.Join" || len(c.Args) != 2 {
		return false
	}
	cl, ok := c.Args[0].(*ast.CompositeLit)
	if !ok || len(cl.Elts) != 2 || types.ExprString(c.Args[1]) != `"."` {
		return false
	}
	want := []string{"chatgpt", "com"}
	for i, el := range cl.Elts {
		b, ok := el.(*ast.BasicLit)
		if !ok || b.Kind != token.STRING {
			return false
		}
		if v, _ := strconv.Unquote(b.Value); v != want[i] {
			return false
		}
	}
	return true
}

// liveGIsImportPath reports whether the literal is the path of an import.
func liveGIsImportPath(f *liveGFile, lit *ast.BasicLit) bool {
	for _, sp := range f.f.Imports {
		if sp.Path == lit {
			return true
		}
	}
	return false
}

// liveGRefersTo reports whether e is the identifier name or an index of it.
func liveGRefersTo(e ast.Expr, name string) bool {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name == name
	case *ast.IndexExpr:
		return liveGRefersTo(x.X, name)
	case *ast.ParenExpr:
		return liveGRefersTo(x.X, name)
	}
	return false
}

// checkGuardedName pins the one name the DNS guard may let through: the
// name is assembled in one place from its two halves, the process-wide guard is
// built from exactly that name and the DNS ceiling, nothing assigns the name, and
// no other non-proof literal names the host. It pins what the guard is built with;
// it does not prove the guard's matching code, which the proofs in the package do.
func (s *liveGState) checkGuardedName() {
	var dns *liveGFile
	for _, f := range s.files {
		if f.base == "dns_test.go" {
			dns = f
		}
	}
	if dns == nil {
		s.add(nil, nil, "dns_test.go is missing")
		return
	}
	host, guard := false, false
	for _, d := range dns.f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.VAR {
			continue
		}
		for _, sp := range gd.Specs {
			vs := sp.(*ast.ValueSpec)
			for i, n := range vs.Names {
				if i >= len(vs.Values) {
					continue
				}
				switch n.Name {
				case "pinnedHost":
					host = liveGIsHostJoin(vs.Values[i])
				case "liveDNS":
					guard = types.ExprString(vs.Values[i]) == "newDNSGuard(pinnedHost, liveDNSCeiling)"
				}
			}
		}
	}
	if !host {
		s.add(dns, dns.f, "pinnedHost is not the one name assembled from its two halves in dns_test.go")
	}
	if !guard {
		s.add(dns, dns.f, "liveDNS is not built from pinnedHost and liveDNSCeiling")
	}
	for _, f := range s.files {
		ast.Inspect(f.f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.AssignStmt:
				for _, l := range x.Lhs {
					if id, ok := l.(*ast.Ident); ok && (id.Name == "pinnedHost" || id.Name == "liveDNS") && !f.proof {
						s.add(f, x, id.Name+" is assigned: the allowed name is fixed")
					}
				}
			case *ast.CallExpr:
				if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "newDNSGuard" && !f.proof && !(f == dns && liveGEnclosing(f.f, x) == "") {
					s.add(f, x, "a DNS guard is built outside the one process-wide declaration")
				}
			case *ast.BasicLit:
				if x.Kind == token.STRING && !f.proof && !liveGIsImportPath(f, x) && strings.Contains(strings.ToLower(x.Value), "chatgpt.com") && f.base != "dns_test.go" {
					s.add(f, x, "a literal names the pinned host outside dns_test.go")
				}
			}
			return true
		})
	}
}

// checkProtocol pins the protocol-refusal diagnostics of the live runner:
//
//   - the ping rule is the one case clause `pinging && liveIsProtocolRefusal(err)` of
//     the opener's observe, whose body is a bare return; the protocol kind is named
//     once, as transport.KindProtocol in liveProtocolOf, and the class string
//     "upstream_protocol" is never named in the runner (the kind is tested, never
//     the class);
//   - the three protocol facts are stored only through their bounding functions
//     (liveMedia, liveNames, liveStatus), or copied from the opener's own observation
//     (o), which went through them, and a Status() call is only ever the argument of liveStatus;
//   - no condition of a stop-bearing function, and nothing in the ping loop, reads a
//     media word, header names or a status accessor: the facts feed no decision.
func (s *liveGState) checkProtocol() {
	class := Join("upstream", "_protocol")
	cases, kinds := 0, 0
	for _, f := range s.files {
		if f.proof {
			continue
		}
		ast.Inspect(f.f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.CaseClause:
				for _, e := range x.List {
					if strings.Contains(types.ExprString(e), "liveIsProtocolRefusal") {
						cases++
						body := x.Body
						bare := len(body) == 1
						if bare {
							r, ok := body[0].(*ast.ReturnStmt)
							bare = ok && len(r.Results) == 0
						}
						if f.base != "opener_test.go" || liveGEnclosing(f.f, x) != "observe" || types.ExprString(e) != "pinging && liveIsProtocolRefusal(err)" || !bare {
							s.add(f, x, "the protocol-refusal ping clause is not exactly `case pinging && liveIsProtocolRefusal(err): return` in observe")
						}
					}
				}
			case *ast.SelectorExpr:
				if types.ExprString(x) == "transport.KindProtocol" {
					kinds++
					if liveGEnclosing(f.f, x) != "liveProtocolOf" {
						s.add(f, x, "transport.KindProtocol is named outside liveProtocolOf: the protocol kind is tested in one place")
					}
				}
			case *ast.BasicLit:
				if v, ok := stringLit(x); ok && v == class {
					s.add(f, x, "the protocol class string is named: the ping rule tests the typed kind, never the class string")
				}
			case *ast.CallExpr:
				if sel, ok := x.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Status" && len(x.Args) == 0 {
					if !liveGIsSoleArgOf(f.f, x, "liveStatus") {
						s.add(f, x, "a Status() call that is not the argument of liveStatus: a status is recorded only through its bound")
					}
				}
			case *ast.AssignStmt:
				for i, l := range x.Lhs {
					sel, ok := l.(*ast.SelectorExpr)
					if !ok || (sel.Sel.Name != "Media" && sel.Sel.Name != "HeaderNames") {
						continue
					}
					if len(x.Lhs) != len(x.Rhs) {
						s.add(f, x, "a protocol fact is assigned from a multi-value expression the gate cannot read")
						continue
					}
					want := "liveMedia"
					if sel.Sel.Name == "HeaderNames" {
						want = "liveNames"
					}
					r := x.Rhs[i]
					if c, ok := r.(*ast.CallExpr); ok {
						if id, ok := c.Fun.(*ast.Ident); ok && id.Name == want {
							continue
						}
					}
					if rs, ok := r.(*ast.SelectorExpr); ok && rs.Sel.Name == sel.Sel.Name && types.ExprString(rs.X) == "o" {
						continue // copied from the opener's observation, which went through the bound
					}
					s.add(f, x, "the "+sel.Sel.Name+" field is assigned other than through "+want+" or from the opener's observation")
				}
			}
			return true
		})
	}
	if cases != 1 {
		s.add(nil, nil, "the opener must hold exactly one protocol-refusal ping clause")
	}
	if kinds != 1 {
		s.add(nil, nil, "transport.KindProtocol must be named exactly once, in liveProtocolOf")
	}
	// no decision on the facts
	decisive := map[string]bool{"observe": true, "Open": true, "finalStop": true, "liveModelRefused": true, "liveIdentityPoint": true, "liveIsProtocolRefusal": true, "liveProtocolOf": true,
		"livePingAccepted": true, "livePingClass": true, "livePingNote": true, "noteModelRefused": true, "noteCounted": true}
	for _, f := range s.files {
		if f.proof {
			continue
		}
		var check func(fn string, root ast.Node)
		check = func(fn string, root ast.Node) {
			ast.Inspect(root, func(n ast.Node) bool {
				var conds []ast.Expr
				switch x := n.(type) {
				case *ast.IfStmt:
					conds = []ast.Expr{x.Cond}
				case *ast.ForStmt:
					conds = []ast.Expr{x.Cond}
				case *ast.SwitchStmt:
					conds = []ast.Expr{x.Tag}
				case *ast.CaseClause:
					conds = x.List
				}
				for _, c := range conds {
					if c == nil {
						continue
					}
					ast.Inspect(c, func(m ast.Node) bool {
						if sel, ok := m.(*ast.SelectorExpr); ok && (sel.Sel.Name == "Media" || sel.Sel.Name == "HeaderNames") {
							s.add(f, sel, "a condition in "+fn+" reads a protocol fact ("+sel.Sel.Name+"): the facts feed no decision")
						}
						// A recorded status feeds no decision either.
						// The one exemption is the transport's own status error, named se, whose status
						// the HTTP rules (429, 403, 400 or 404) read; a record's status
						// (rec, p, o, sr, an observation) is red.
						if sel, ok := m.(*ast.SelectorExpr); ok && sel.Sel.Name == "Status" && types.ExprString(sel.X) != "se" {
							s.add(f, sel, "a condition in "+fn+" reads a recorded status ("+types.ExprString(sel)+"): the facts feed no decision")
						}
						if call, ok := m.(*ast.CallExpr); ok {
							if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Status" && len(call.Args) == 0 {
								s.add(f, call, "a condition in "+fn+" calls a Status accessor: the facts feed no decision")
							}
						}
						return true
					})
				}
				return true
			})
		}
		for _, d := range f.f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			if decisive[fd.Name.Name] {
				check(fd.Name.Name, fd)
			}
			if fd.Name.Name == "runLive" {
				ast.Inspect(fd, func(n ast.Node) bool {
					if r, ok := n.(*ast.RangeStmt); ok {
						if id, ok := r.X.(*ast.Ident); ok && id.Name == "liveModels" {
							check("the ping loop", r.Body)
							ast.Inspect(r.Body, func(m ast.Node) bool {
								if sel, ok := m.(*ast.SelectorExpr); ok && (sel.Sel.Name == "Media" || sel.Sel.Name == "HeaderNames" || sel.Sel.Name == "Status") {
									s.add(f, sel, "the ping loop reads a protocol fact ("+sel.Sel.Name+"): the facts feed no decision")
								}
								return true
							})
						}
					}
					return true
				})
			}
		}
	}
}

// liveGIsSoleArgOf reports whether call is the only argument of a call of the plain
// function name somewhere in f.
func liveGIsSoleArgOf(f *ast.File, call *ast.CallExpr, name string) bool {
	found := false
	ast.Inspect(f, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			if id, ok := c.Fun.(*ast.Ident); ok && id.Name == name && len(c.Args) == 1 && c.Args[0] == ast.Expr(call) {
				found = true
			}
		}
		return true
	})
	return found
}

// liteGBodyWords are the string literals the live runner may never hold outside the
// offline proofs: the keys and role words of a request body.
// The runner builds no request body and names no body key; the one alternative body is
// built in the tracer and selected there by case name.
var liveGBodyWords = map[string]bool{
	"input": true, "instructions": true, "developer": true, "reasoning": true, "include": true,
	"tool_choice": true, "parallel_tool_calls": true, "tools": true, "input_text": true,
	"additional_tools": true, "message": true,
}

// checkLite is the rule set for the second-arrangement ping (ping body B):
//
//  1. livePing and livePingLite are the only callers of livePingCase, with the
//     pinned case and body word (tracer.T1 with liveBodyA; tracer.T1B with liveBodyB);
//     the constants liveBodyA, liveBodyB and stopLiteBody hold a, b and lite_body;
//  2. the second-arrangement loop is one range over liveModels (key i, value id)
//     inside the one if whose condition is exactly the trigger (no error, no
//     cancellation, no stop set, no model chosen), after the plain loop and before the
//     ping phase is switched off; it starts with the guard that skips every id whose
//     plain ping was not a protocol refusal, calls sendLite(ctx, op, id) once, holds
//     no inner loop, no goto and no assignment of the chosen model;
//  3. the protocol flag is read only in that guard, written only in observe (from
//     the typed kind) and copied only in livePingCase;
//  4. stop lite_body is assigned once, in runLive, under the LiteBody condition, and
//     LiteBody is set only by the second-arrangement loop;
//  5. no string literal in the runner equals a body key or role word, nothing names
//     the tracer's body function, and json.Marshal is never given a composite literal.
func (s *liveGState) checkLite() {
	var live *liveGFile
	for _, f := range s.files {
		if f.base == "live_test.go" {
			live = f
		}
	}
	if live == nil {
		return
	}
	// constants
	for name, want := range map[string]string{"liveBodyA": "a", "liveBodyB": "b", "stopLiteBody": "lite_body"} {
		e, f := s.constExpr(name)
		if e == nil {
			s.add(nil, nil, "ping case callers: the constant "+name+" is missing")
			continue
		}
		if v, ok := s.str(e, 0); !ok || v != want {
			s.add(f, e, "ping case callers: the constant "+name+" does not hold its pinned value")
		}
	}
	// callers of livePingCase
	callers := 0
	for _, f := range s.files {
		if f.proof {
			continue
		}
		for _, c := range liveGFind(f, func(c *ast.CallExpr) bool { return liveGSelName(c) == "livePingCase" }) {
			callers++
			enc := liveGEnclosing(f.f, c.call)
			args := ""
			for i, a := range c.call.Args {
				if i > 0 {
					args += ", "
				}
				args += types.ExprString(a)
			}
			ok := (enc == "livePing" && args == "ctx, op, model, tracer.T1, liveBodyA") ||
				(enc == "livePingLite" && args == "ctx, op, model, tracer.T1B, liveBodyB")
			if f != live || !ok {
				s.add(f, c.call, "ping case callers: livePingCase is called other than by livePing (tracer.T1, liveBodyA) and livePingLite (tracer.T1B, liveBodyB)")
			}
		}
	}
	if callers != 2 {
		s.add(live, live.f, "ping case callers: livePingCase must have exactly two callers, livePing and livePingLite")
	}
	// the second-arrangement loop
	fd, _ := s.funcDecl("runLive")
	if fd == nil {
		return
	}
	const trigger = `runErr == nil && ctx.Err() == nil && op.stopped() == "" && out.Chosen == ""`
	var plainRange, liteRange *ast.RangeStmt
	var liteIf *ast.IfStmt
	var offPos token.Pos
	sendsIn := func(body ast.Node, name string) int {
		k := 0
		ast.Inspect(body, func(q ast.Node) bool {
			if c, ok := q.(*ast.CallExpr); ok {
				if i, ok := c.Fun.(*ast.Ident); ok && i.Name == name {
					k++
				}
			}
			return true
		})
		return k
	}
	ast.Inspect(fd.Body, func(m ast.Node) bool {
		switch x := m.(type) {
		case *ast.RangeStmt:
			if id, ok := x.X.(*ast.Ident); ok && id.Name == "liveModels" {
				switch {
				case sendsIn(x.Body, "sendLite") == 1 && liteRange == nil:
					liteRange = x
				case sendsIn(x.Body, "send") == 1 && plainRange == nil:
					plainRange = x
				}
			}
		case *ast.CallExpr:
			if types.ExprString(x) == "op.setPinging(false)" && offPos == token.NoPos {
				offPos = x.Pos()
			}
		}
		return true
	})
	if liteRange != nil {
		ast.Inspect(fd.Body, func(m ast.Node) bool {
			if x, ok := m.(*ast.IfStmt); ok && x.Pos() <= liteRange.Pos() && liteRange.End() <= x.End() {
				// the innermost enclosing if that holds the loop directly in its body
				for _, st := range x.Body.List {
					if st == ast.Stmt(liteRange) {
						liteIf = x
					}
				}
			}
			return true
		})
	}
	if liteRange == nil || plainRange == nil {
		s.add(live, fd, "second-arrangement loop: runLive does not hold the plain loop and the second-arrangement loop")
		return
	}
	if liteIf == nil || types.ExprString(liteIf.Cond) != trigger || liteIf.Else != nil {
		s.add(live, liteRange, "second-arrangement loop: the second-arrangement loop is not inside the one if whose condition is exactly `"+trigger+"` (no else)")
	}
	if !(plainRange.End() <= liteRange.Pos()) || offPos == token.NoPos || !(liteRange.End() <= offPos) {
		s.add(live, liteRange, "second-arrangement loop: the second-arrangement loop is not after the plain loop and before the ping phase is switched off")
	}
	if types.ExprString(liteRange.Key) != "i" || types.ExprString(liteRange.Value) != "id" {
		s.add(live, liteRange, "second-arrangement loop: the second-arrangement loop is not `for i, id := range liveModels`")
	}
	if len(liteRange.Body.List) == 0 {
		s.add(live, liteRange, "second-arrangement loop: the second-arrangement loop is empty")
	} else if g, ok := liteRange.Body.List[0].(*ast.IfStmt); !ok || g.Init != nil || g.Else != nil || types.ExprString(g.Cond) != "i >= len(aPings) || !aPings[i].protocol" ||
		len(g.Body.List) != 1 || !liveGIsContinue(g.Body.List[0]) {
		s.add(live, liteRange, "second-arrangement loop: the second-arrangement loop does not start with the guard `if i >= len(aPings) || !aPings[i].protocol { continue }`")
	}
	sendLites := 0
	ast.Inspect(liteRange.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.ForStmt, *ast.RangeStmt:
			if x != ast.Node(liteRange) {
				s.add(live, n, "second-arrangement loop: a loop inside the second-arrangement loop: an id is sent at most once")
			}
		case *ast.BranchStmt:
			if x.Tok == token.GOTO {
				s.add(live, n, "second-arrangement loop: a goto inside the second-arrangement loop")
			}
		case *ast.FuncLit:
			s.add(live, n, "second-arrangement loop: a function literal inside the second-arrangement loop")
		case *ast.AssignStmt:
			for _, l := range x.Lhs {
				if sel, ok := l.(*ast.SelectorExpr); ok && sel.Sel.Name == "Chosen" {
					s.add(live, n, "second-arrangement loop: the second-arrangement loop assigns the chosen model: a body B acceptance never chooses a model")
				}
			}
		case *ast.CallExpr:
			if types.ExprString(x) == "sendLite(ctx, op, id)" {
				sendLites++
			} else if i, ok := x.Fun.(*ast.Ident); ok && i.Name == "sendLite" {
				s.add(live, n, "second-arrangement loop: sendLite is not called as sendLite(ctx, op, id)")
			}
		}
		return true
	})
	if sendLites != 1 {
		s.add(live, liteRange, "second-arrangement loop: the second-arrangement loop must call sendLite(ctx, op, id) exactly once")
	}
	// the body label is switched to b before the loop and back to a after it, once
	setB, setA := 0, 0
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			switch types.ExprString(c) {
			case "op.setBody(liveBodyB)":
				setB++
				if !(c.Pos() < liteRange.Pos()) {
					s.add(live, c, "second-arrangement loop: op.setBody(liveBodyB) is not before the second-arrangement loop")
				}
			case "op.setBody(liveBodyA)":
				setA++
				if !(c.Pos() > liteRange.End()) {
					s.add(live, c, "second-arrangement loop: op.setBody(liveBodyA) is not after the second-arrangement loop")
				}
			default:
				if liveGSelName(c) == "setBody" {
					s.add(live, c, "second-arrangement loop: setBody with an argument other than liveBodyA or liveBodyB")
				}
			}
		}
		return true
	})
	if setB != 1 || setA != 1 {
		s.add(live, fd, "second-arrangement loop: runLive must switch the body label to liveBodyB once and back to liveBodyA once")
	}
	// the protocol flag
	for _, f := range s.files {
		if f.proof {
			continue
		}
		var stack []ast.Node
		ast.Inspect(f.f, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			stack = append(stack, n)
			sel, ok := n.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "protocol" {
				return true
			}
			enc := liveGEnclosing(f.f, sel)
			text := types.ExprString(sel)
			okUse := false
			switch enc {
			case "observe":
				okUse = text == "rec.protocol" && f.base == "opener_test.go"
			case "livePingCase":
				okUse = (text == "rec.protocol" || text == "o.protocol") && f.base == "live_test.go"
			case "runLive":
				okUse = text == "aPings[i].protocol" && f == live
			}
			if !okUse {
				s.add(f, sel, "protocol flag use: the protocol flag is used outside its three places (observe sets it, livePingCase copies it, the second-arrangement guard reads it)")
			}
			return true
		})
	}
	// the lite_body stop
	stops, lites := 0, 0
	var inspectIf func(n ast.Node, cond string)
	inspectIf = func(n ast.Node, cond string) {
		ast.Inspect(n, func(m ast.Node) bool {
			switch x := m.(type) {
			case *ast.IfStmt:
				if x != n {
					inspectIf(x.Body, types.ExprString(x.Cond))
					return false
				}
			case *ast.AssignStmt:
				for i, l := range x.Lhs {
					if types.ExprString(l) == "out.Stop" && i < len(x.Rhs) && types.ExprString(x.Rhs[i]) == "stopLiteBody" {
						stops++
						if cond != "out.LiteBody" {
							s.add(live, x, "lite-body stop: stopLiteBody is assigned outside the `if out.LiteBody` condition")
						}
					}
					if types.ExprString(l) == "out.LiteBody" {
						lites++
						if cond != "p.Accepted" || !(x.Pos() >= liteRange.Pos() && x.End() <= liteRange.End()) {
							s.add(live, x, "lite-body stop: out.LiteBody is set outside `if p.Accepted` in the second-arrangement loop")
						}
					}
				}
			}
			return true
		})
	}
	inspectIf(fd.Body, "")
	for _, f := range s.files {
		if f.proof {
			continue
		}
		ast.Inspect(f.f, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && id.Name == "stopLiteBody" && liveGEnclosing(f.f, id) != "runLive" && f.base != "opener_test.go" {
				s.add(f, id, "lite-body stop: stopLiteBody is used outside runLive")
			}
			return true
		})
	}
	if stops != 1 {
		s.add(live, fd, "lite-body stop: stopLiteBody must be assigned exactly once in runLive")
	}
	if lites != 1 {
		s.add(live, fd, "lite-body stop: out.LiteBody must be set exactly once, in the second-arrangement loop")
	}
	// no body key, no body function, no marshalled composite
	for _, f := range s.files {
		if f.proof {
			continue
		}
		ast.Inspect(f.f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.BasicLit:
				if v, ok := stringLit(x); ok && liveGBodyWords[v] {
					s.add(f, x, "no request body: a string literal equal to a request body key or role word: the runner builds no request body")
				}
			case *ast.Ident:
				if x.Name == "PingBodyLite" {
					s.add(f, x, "no request body: the runner names the tracer's body function: it selects the body by case name only")
				}
			case *ast.SelectorExpr:
				if x.Sel.Name == "PingBodyLite" {
					s.add(f, x, "no request body: the runner names the tracer's body function: it selects the body by case name only")
				}
			case *ast.CallExpr:
				name := types.ExprString(x.Fun)
				if name == "json.Marshal" || name == "json.MarshalIndent" {
					for _, a := range x.Args {
						cl, ok := a.(*ast.CompositeLit)
						if !ok {
							continue
						}
						_, isMap := cl.Type.(*ast.MapType)
						if name == "json.Marshal" || isMap {
							s.add(f, x, "no request body: json.Marshal over a composite literal, or an indented marshal of a map literal: the runner builds no request body")
						}
					}
				}
			}
			return true
		})
	}
}

func liveGIsContinue(st ast.Stmt) bool {
	b, ok := st.(*ast.BranchStmt)
	return ok && b.Tok == token.CONTINUE && b.Label == nil
}

// checkAcceptedEvent is the rule for the ping phase: a ping is
// accepted only if its stream opened AND at least one complete event was read.
//
//  1. livePingAccepted is declared once and is exactly
//     `return sr.Accepted && len(sr.Events) > 0`;
//  2. a ping record's Accepted field is assigned exactly once in the runner, in
//     livePingCase, from `livePingAccepted(sr)`; no other assignment to an Accepted
//     field and no pingRec literal that sets Accepted exists outside the offline
//     proofs;
//  3. livePingClass turns an opened step with no event into the truncation word
//     under exactly the condition `sr.Accepted && len(sr.Events) == 0 && (class == ""
//     || class == liveClassMalformed)`, and the two class words hold their pinned
//     values.
func (s *liveGState) checkAcceptedEvent() {
	var live *liveGFile
	for _, f := range s.files {
		if f.base == "live_test.go" {
			live = f
		}
	}
	if live == nil {
		return
	}
	// accepted rule
	if fd, f := s.funcDecl("livePingAccepted"); fd == nil {
		s.add(nil, nil, "ping accepted rule: livePingAccepted is missing")
	} else {
		ok := f == live && fd.Body != nil && len(fd.Body.List) == 1
		if ok {
			rs, isRet := fd.Body.List[0].(*ast.ReturnStmt)
			ok = isRet && len(rs.Results) == 1 && types.ExprString(rs.Results[0]) == "sr.Accepted && len(sr.Events) > 0 && sr.ObjectEvents > 0 && !sr.FailureEvent"
		}
		if !ok {
			s.add(f, fd, "ping accepted rule: livePingAccepted is not exactly `return sr.Accepted && len(sr.Events) > 0 && sr.ObjectEvents > 0 && !sr.FailureEvent` (an opened stream, a complete event, an object event, no failure event)")
		}
	}
	// accepted assignment
	assigns := 0
	for _, f := range s.files {
		if f.proof {
			continue
		}
		ast.Inspect(f.f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.AssignStmt:
				for i, l := range x.Lhs {
					sel, ok := l.(*ast.SelectorExpr)
					if !ok || sel.Sel.Name != "Accepted" {
						continue
					}
					assigns++
					okUse := f == live && liveGEnclosing(f.f, x) == "livePingCase" && types.ExprString(sel) == "rec.Accepted" &&
						len(x.Lhs) == 1 && len(x.Rhs) == 1 && i == 0 && types.ExprString(x.Rhs[0]) == "livePingAccepted(sr)"
					if !okUse {
						s.add(f, x, "ping accepted assignment: an Accepted field is assigned other than as `rec.Accepted = livePingAccepted(sr)` in livePingCase")
					}
				}
			case *ast.CompositeLit:
				if id, ok := x.Type.(*ast.Ident); ok && id.Name == "pingRec" {
					for _, el := range x.Elts {
						if kv, isKV := el.(*ast.KeyValueExpr); isKV {
							if k, isID := kv.Key.(*ast.Ident); isID && k.Name == "Accepted" {
								s.add(f, x, "ping accepted assignment: a ping record literal sets Accepted: only livePingCase's one assignment may")
							}
						}
					}
				}
			}
			return true
		})
	}
	if assigns != 1 {
		s.add(live, live.f, "ping accepted assignment: the runner must assign a ping record's Accepted exactly once, in livePingCase")
	}
	// ping class
	for name, want := range map[string]string{"liveClassTruncated": "upstream_truncated", "liveClassMalformed": "capture_malformed"} {
		e, f := s.constExpr(name)
		if e == nil {
			s.add(nil, nil, "ping class rule: the constant "+name+" is missing")
			continue
		}
		if v, ok := s.str(e, 0); !ok || v != want {
			s.add(f, e, "ping class rule: the constant "+name+" does not hold its pinned value")
		}
	}
	if fd, f := s.funcDecl("livePingClass"); fd == nil {
		s.add(nil, nil, "ping class rule: livePingClass is missing")
	} else {
		// two pinned rules and the pass-through: truncation and the object-less
		// stream (the protocol class word as text, never the typed refusal).
		type step struct{ cond, ret string }
		rules := []step{
			{`sr.Accepted && len(sr.Events) == 0 && (class == "" || class == liveClassMalformed)`, "liveClassTruncated"},
			{`sr.Accepted && len(sr.Events) > 0 && sr.ObjectEvents == 0 && !sr.FailureEvent && (class == "" || class == liveClassMalformed)`, "tracer.ClassNoObject"},
		}
		ok := fd.Body != nil && len(fd.Body.List) == len(rules)+1
		if ok {
			for i, w := range rules {
				is, isIf := fd.Body.List[i].(*ast.IfStmt)
				if !isIf || is.Init != nil || is.Else != nil || len(is.Body.List) != 1 || types.ExprString(is.Cond) != w.cond {
					ok = false
					break
				}
				r1, ok1 := is.Body.List[0].(*ast.ReturnStmt)
				if !ok1 || len(r1.Results) != 1 || types.ExprString(r1.Results[0]) != w.ret {
					ok = false
					break
				}
			}
			if r2, ok2 := fd.Body.List[len(rules)].(*ast.ReturnStmt); !ok2 || len(r2.Results) != 1 || types.ExprString(r2.Results[0]) != "class" {
				ok = false
			}
		}
		if !ok {
			s.add(f, fd, "ping class rule: livePingClass is not the pinned truncation rule and object-less-stream rule")
		}
	}
}
