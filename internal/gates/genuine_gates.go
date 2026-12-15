package gates

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// The genuine-only gates: the structural allowlist of the reasoning wire
// spellings, the construction rule for reasoning events and material, the rule
// that the server names no adapter, and the rule that there is no third upstream
// implementation. Each is an AST or toolchain check over the non-test Go of cmd/
// and internal/; every watched token is assembled with Join (the self-match rule
// in doc.go) so this file does not match its own gates.

// parsedFile is one parsed non-test source file.
type parsedFile struct {
	Rel  string // slash-separated, repository-relative
	Dir  string // slash-separated directory of Rel
	File *ast.File
	Fset *token.FileSet
}

// parseSources parses every non-test Go file under cmd/ and internal/ of root.
// Comments are not retained, so no gate here reads comment text.
func parseSources(root string) ([]parsedFile, error) {
	files, err := goSources(root)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	out := make([]parsedFile, 0, len(files))
	for _, rel := range files {
		f, err := parser.ParseFile(fset, filepath.Join(root, filepath.FromSlash(rel)), nil, 0)
		if err != nil {
			return nil, fmt.Errorf("gates: parse %s: %w", rel, err)
		}
		out = append(out, parsedFile{Rel: rel, Dir: path.Dir(rel), File: f, Fset: fset})
	}
	return out, nil
}

// importLocalName returns the local name under which f imports the package whose
// import path is pkg or ends in "/"+pkg, or "" when f does not import it.
func importLocalName(f *ast.File, pkg string) string {
	for _, imp := range f.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil || !(p == pkg || strings.HasSuffix(p, "/"+pkg)) {
			continue
		}
		if imp.Name != nil {
			return imp.Name.Name
		}
		return path.Base(p)
	}
	return ""
}

func (p parsedFile) hit(pos token.Pos, text string) Hit {
	return Hit{File: p.Rel, N: p.Fset.Position(pos).Line, Text: text}
}

func underDir(dir, prefix string) bool {
	return dir == prefix || strings.HasPrefix(dir, prefix+"/")
}

// ---------------------------------------------------------------------------
// Structural allowlist of the reasoning wire spellings.
// ---------------------------------------------------------------------------

// genuineSpellings are the four wire spellings only the genuine paths may declare.
var genuineSpellings = []string{
	Join("signa", "ture"),
	Join("signa", "ture_delta"),
	Join("redacted_", "thinking"),
	Join("encrypted_", "content"),
}

// spellingToken matches any spelling as a whole token inside a string literal value
// (which includes a struct tag): the character on each side is not a letter,
// digit or underscore. That keeps compound words such as thinking_<spelling>
// out while still catching the spelling embedded in a JSON fragment.
var spellingToken = regexp.MustCompile(`(?:^|[^A-Za-z0-9_])(` + strings.Join(genuineSpellings, "|") + `)(?:$|[^A-Za-z0-9_])`)

// SpellingEntry is one allowlisted location with the reason it must name the
// spellings. A Path ending in "/" is a directory prefix; any other Path is one
// file.
type SpellingEntry struct {
	Path string
	Why  string
}

// SpellingPermanent is the allowlist that stays: the genuine wire and seal paths and
// the redaction and gate infrastructure that must name a key to redact or scan
// it.
func SpellingPermanent() []SpellingEntry {
	return []SpellingEntry{
		{"internal/stream/relay_wire.go", "synthesizer wire structs: the only streaming emitter of the sealed block, delta and redacted block"},
		{"internal/translate/canonical.go", "canonical request parse: reads an inbound sealed block"},
		{"internal/translate/assemble_wire.go", "non-streamed wire: assembles the same sealed block and redacted block"},
		{"internal/upstream/chatgpt/", "ChatGPT adapter and seal code"},
		{"internal/observability/redact.go", "redactor key list: must name the key to redact it"},
		{"internal/gates/coverage.go", "credential coverage matrix: names the keys it asserts are redacted and scanned"},
		{"internal/gates/scan_patterns.go", "secret-scan and redactor key fragments"},
	}
}

// SpellingInterim is the transitional set: files that still name a reasoning
// spelling until they are deleted or rewritten. It is empty; the gate fails if
// an entry here stops matching, so the set can only shrink.
func SpellingInterim() []SpellingEntry {
	return nil
}

// SpellingResult is the outcome of the reasoning-spelling gate.
type SpellingResult struct {
	Violations       []Hit    // a spelling outside the allowlist
	UnusedInterim    []string // interim entries with no match left: remove them
	MissingPermanent []string // exact-file permanent entries that no longer exist
}

// OK reports whether the gate passes.
func (r SpellingResult) OK() bool {
	return len(r.Violations) == 0 && len(r.UnusedInterim) == 0 && len(r.MissingPermanent) == 0
}

func spellingAllowed(rel string, set []SpellingEntry) (int, bool) {
	for i, e := range set {
		if e.Path == rel || (strings.HasSuffix(e.Path, "/") && strings.HasPrefix(rel, e.Path)) {
			return i, true
		}
	}
	return -1, false
}

// CheckReasoningSpellings runs the reasoning-spelling gate over root.
func CheckReasoningSpellings(root string) (SpellingResult, error) {
	var res SpellingResult
	srcs, err := parseSources(root)
	if err != nil {
		return res, err
	}
	perm, interim := SpellingPermanent(), SpellingInterim()
	interimUsed := make([]bool, len(interim))
	for _, src := range srcs {
		var matches []Hit
		ast.Inspect(src.File, func(n ast.Node) bool {
			bl, ok := n.(*ast.BasicLit)
			if !ok || bl.Kind != token.STRING {
				return true
			}
			val, err := strconv.Unquote(bl.Value)
			if err != nil {
				return true
			}
			if m := spellingToken.FindStringSubmatch(val); m != nil {
				matches = append(matches, src.hit(bl.Pos(), "literal names "+strconv.Quote(m[1])+": "+bl.Value))
			}
			return true
		})
		if len(matches) == 0 {
			continue
		}
		if _, ok := spellingAllowed(src.Rel, perm); ok {
			continue
		}
		if i, ok := spellingAllowed(src.Rel, interim); ok {
			interimUsed[i] = true
			continue
		}
		res.Violations = append(res.Violations, matches...)
	}
	for i, e := range interim {
		if !interimUsed[i] {
			res.UnusedInterim = append(res.UnusedInterim, e.Path)
		}
	}
	for _, e := range perm {
		if strings.HasSuffix(e.Path, "/") {
			continue
		}
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(e.Path))); err != nil {
			res.MissingPermanent = append(res.MissingPermanent, e.Path)
		}
	}
	return res, nil
}

// ---------------------------------------------------------------------------
// Construction rule for reasoning events and material.
// ---------------------------------------------------------------------------

// reasoningAllowed lists the only directories that may construct a reasoning-delta
// event, a reasoning-material value or a sealed-material call: the two decoder
// packages and the seal code. A directory matches itself and its subdirectories.
var reasoningAllowed = []string{
	"internal/upstream/ollama",
	"internal/upstream/chatgpt/decode",
	"internal/upstream/chatgpt/seal",
}

func reasoningAllowedDir(dir string) bool {
	for _, a := range reasoningAllowed {
		if underDir(dir, a) {
			return true
		}
	}
	return false
}

// CheckReasoningConstruction runs the construction rule over root. It reports:
//   - a stream.Event literal whose Type is the thinking-delta kind, an
//     assignment of that kind to a Type field, a stream.ReasoningMaterial
//     literal, or a call to stream.SealedMaterial, anywhere outside the allowed
//     directories;
//   - inside the allowed directories, any such construction whose text or
//     material is a string literal, a constant, a fmt call or a concatenation.
//
// Readers (a case clause or a comparison on the kind, a parameter of the
// material type) are not constructions and are never reported. Inside package
// stream the SealedMaterial definition itself is exempt; any other construction
// there is reported, since package stream is not an allowed directory.
func CheckReasoningConstruction(root string) ([]Hit, error) {
	srcs, err := parseSources(root)
	if err != nil {
		return nil, err
	}
	var hits []Hit
	for _, src := range srcs {
		hits = append(hits, reasoningFile(src)...)
	}
	return hits, nil
}

func reasoningFile(src parsedFile) []Hit {
	streamName := importLocalName(src.File, "internal/stream")
	inStream := src.Dir == "internal/stream"
	if streamName == "" && !inStream {
		return nil
	}
	fmtName := importLocalName(src.File, "fmt")
	if fmtName == "" {
		fmtName = "fmt"
	}
	allowed := reasoningAllowedDir(src.Dir)

	isStreamRef := func(e ast.Expr, name string) bool {
		switch x := e.(type) {
		case *ast.SelectorExpr:
			id, ok := x.X.(*ast.Ident)
			return ok && streamName != "" && id.Name == streamName && x.Sel.Name == name
		case *ast.Ident:
			return inStream && x.Name == name
		}
		return false
	}
	thinkingKind := Join("EvThinking", "Delta")
	typeEvent, typeMaterial, sealCall := "Event", Join("Reasoning", "Material"), Join("Sealed", "Material")

	var badSource func(e ast.Expr) string
	badSource = func(e ast.Expr) string {
		switch x := e.(type) {
		case *ast.ParenExpr:
			return badSource(x.X)
		case *ast.BasicLit:
			if x.Kind == token.STRING {
				return "a string literal"
			}
		case *ast.BinaryExpr:
			if x.Op == token.ADD {
				return "a concatenation"
			}
		case *ast.Ident:
			if x.Obj != nil && x.Obj.Kind == ast.Con {
				return "a constant"
			}
		case *ast.CallExpr:
			if sel, ok := x.Fun.(*ast.SelectorExpr); ok {
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == fmtName {
					return "a fmt call"
				}
			}
			if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "string" && len(x.Args) == 1 {
				return badSource(x.Args[0])
			}
		}
		return ""
	}

	var hits []Hit
	flag := func(pos token.Pos, what string) {
		hits = append(hits, src.hit(pos, what))
	}
	checkSource := func(pos token.Pos, what string, e ast.Expr) {
		if why := badSource(e); why != "" {
			flag(pos, what+" built from "+why)
		}
	}

	for _, decl := range src.File.Decls {
		if fd, ok := decl.(*ast.FuncDecl); ok && inStream && fd.Recv == nil && fd.Name.Name == sealCall {
			continue // the definition of the sealing constructor
		}
		ast.Inspect(decl, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.CompositeLit:
				switch {
				case isStreamRef(x.Type, typeEvent):
					var text ast.Expr
					delta := false
					for _, el := range x.Elts {
						kv, ok := el.(*ast.KeyValueExpr)
						if !ok {
							continue
						}
						key, ok := kv.Key.(*ast.Ident)
						if !ok {
							continue
						}
						if key.Name == "Type" && isStreamRef(kv.Value, thinkingKind) {
							delta = true
						}
						if key.Name == "Text" {
							text = kv.Value
						}
					}
					if delta {
						if !allowed {
							flag(x.Pos(), "reasoning-delta event constructed outside the decoder packages")
						} else if text != nil {
							checkSource(x.Pos(), "reasoning-delta event text", text)
						}
					}
				case isStreamRef(x.Type, typeMaterial):
					if !allowed {
						flag(x.Pos(), "reasoning-material value constructed outside the decoder and seal packages")
						break
					}
					for _, el := range x.Elts {
						if kv, ok := el.(*ast.KeyValueExpr); ok {
							checkSource(x.Pos(), "reasoning-material value", kv.Value)
						} else {
							checkSource(x.Pos(), "reasoning-material value", el)
						}
					}
				}
			case *ast.CallExpr:
				if isStreamRef(x.Fun, sealCall) {
					if !allowed {
						flag(x.Pos(), "sealed-material call outside the decoder and seal packages")
					} else if len(x.Args) == 1 {
						checkSource(x.Pos(), "sealed material", x.Args[0])
					}
				}
			case *ast.AssignStmt:
				if len(x.Lhs) != len(x.Rhs) {
					break
				}
				for i, lhs := range x.Lhs {
					sel, ok := lhs.(*ast.SelectorExpr)
					if ok && sel.Sel.Name == "Type" && isStreamRef(x.Rhs[i], thinkingKind) && !allowed {
						flag(x.Pos(), "reasoning-delta kind assigned outside the decoder packages")
					}
				}
			}
			return true
		})
	}
	return hits
}

// ---------------------------------------------------------------------------
// The server isolation: internal/server names no adapter.
// ---------------------------------------------------------------------------

// ErrNoGoTool is returned by ServerAdapterDeps when the go tool is not on PATH.
var ErrNoGoTool = errors.New("gates: go tool not found on PATH")

// ServerAdapterDeps runs `go list -deps` for internal/server (non-test
// dependencies) in root and returns the adapter packages it finds there: any
// package under internal/upstream/ollama or internal/upstream/chatgpt.
func ServerAdapterDeps(root string) ([]string, error) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		return nil, ErrNoGoTool
	}
	cmd := exec.Command(goBin, "list", "-deps", "-f", "{{.ImportPath}}", "./internal/server")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GOWORK=off")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("gates: go list -deps ./internal/server: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	var adapters []string
	for _, p := range strings.Fields(string(out)) {
		for _, a := range []string{Join("/internal/upstream/olla", "ma/"), Join("/internal/upstream/chat", "gpt/")} {
			if strings.Contains(p+"/", a) {
				adapters = append(adapters, p)
			}
		}
	}
	return adapters, nil
}

// serverNames matches any identifier, import path or string literal that names
// an adapter, in any case.
var serverNames = Fold(Join("olla", "ma"), "|", Join("chat", "gpt"))

// CheckServerNames walks the non-test Go of internal/server (subdirectories
// included) and reports every identifier, import path (including an import
// alias) and string literal that names an adapter. The only names allowed are
// the two selector expressions that wire a route kind: the upstream package's
// KindOllama and KindChatGPT. Comments are not checked.
func CheckServerNames(root string) ([]Hit, error) {
	srcs, err := parseSources(root)
	if err != nil {
		return nil, err
	}
	allowedSel := map[string]bool{Join("Kind", "Olla", "ma"): true, Join("Kind", "Chat", "GPT"): true}
	var hits []Hit
	for _, src := range srcs {
		if !underDir(src.Dir, "internal/server") {
			continue
		}
		upstreamName := ""
		for _, imp := range src.File.Imports {
			if p, err := strconv.Unquote(imp.Path.Value); err == nil && (p == "internal/upstream" || strings.HasSuffix(p, "/internal/upstream")) {
				upstreamName = path.Base(p)
				if imp.Name != nil {
					upstreamName = imp.Name.Name
				}
			}
		}
		ast.Inspect(src.File, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.SelectorExpr:
				if id, ok := x.X.(*ast.Ident); ok && upstreamName != "" && id.Name == upstreamName && allowedSel[x.Sel.Name] {
					return false
				}
			case *ast.Ident:
				if serverNames.MatchString(x.Name) {
					hits = append(hits, src.hit(x.Pos(), "identifier "+x.Name))
				}
			case *ast.BasicLit:
				if x.Kind == token.STRING && serverNames.MatchString(x.Value) {
					hits = append(hits, src.hit(x.Pos(), "string or import path "+x.Value))
				}
			}
			return true
		})
	}
	return hits, nil
}

// ---------------------------------------------------------------------------
// Two implementations of the upstream seam.
// ---------------------------------------------------------------------------

// TwoImplReport is the result of the two-implementations gate.
type TwoImplReport struct {
	Implementers []string // "dir.Type" of every non-test type with Kind, Open and Capabilities
	Kinds        []string // the Kind constants other than the invalid zero value
	Violations   []string // why the gate fails; empty when it passes
}

// OK reports whether the gate passes.
func (r TwoImplReport) OK() bool { return len(r.Violations) == 0 }

// ollamaAdapterDir and ollamaAdapterType name the one implementation that must
// exist today; any type under the chatgpt directory is the other allowed one.
const (
	ollamaAdapterDir  = "internal/upstream/ollama"
	ollamaAdapterType = "Adapter"
	chatgptDir        = "internal/upstream/chatgpt"
)

func twoImplAllowed(dir, typ string) bool {
	return (dir == ollamaAdapterDir && typ == ollamaAdapterType) || underDir(dir, chatgptDir)
}

// CheckTwoImplementations is the two-implementations gate. A type implements the upstream shape when
// it declares all three methods Kind, Open and Capabilities. Every such type
// under cmd/ and internal/ must be the Ollama Adapter or live under
// internal/upstream/chatgpt/, the Ollama Adapter must exist, and the upstream
// package must declare exactly two route kinds (internal/upstream/seam.go is
// parsed, not imported).
//
// The allowed set is closed at two: the Ollama adapter and the ChatGPT adapter.
// A third implementation, or a third Kind value, fails here.
func CheckTwoImplementations(root string) (TwoImplReport, error) {
	var rep TwoImplReport
	srcs, err := parseSources(root)
	if err != nil {
		return rep, err
	}
	type key struct{ dir, typ string }
	methods := map[key]map[string]bool{}
	for _, src := range srcs {
		for _, decl := range src.File.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Recv == nil || len(fd.Recv.List) != 1 {
				continue
			}
			typ := recvTypeName(fd.Recv.List[0].Type)
			if typ == "" {
				continue
			}
			k := key{src.Dir, typ}
			if methods[k] == nil {
				methods[k] = map[string]bool{}
			}
			methods[k][fd.Name.Name] = true
		}
	}
	haveOllama := false
	for k, ms := range methods {
		if ms["Kind"] && ms["Open"] && ms["Capabilities"] {
			rep.Implementers = append(rep.Implementers, k.dir+"."+k.typ)
			if k.dir == ollamaAdapterDir && k.typ == ollamaAdapterType {
				haveOllama = true
			}
			if !twoImplAllowed(k.dir, k.typ) {
				rep.Violations = append(rep.Violations, "unexpected implementation of the upstream shape: "+k.dir+"."+k.typ)
			}
		}
	}
	sort.Strings(rep.Implementers)
	sort.Strings(rep.Violations)
	if !haveOllama {
		rep.Violations = append(rep.Violations, "the Ollama adapter ("+ollamaAdapterDir+"."+ollamaAdapterType+") is not present")
	}

	kinds, listed, err := parseKinds(filepath.Join(root, "internal", "upstream", "seam.go"))
	if err != nil {
		return rep, err
	}
	rep.Kinds = kinds
	if len(kinds) != 2 {
		rep.Violations = append(rep.Violations, fmt.Sprintf("upstream declares %d route kinds %v; want exactly two", len(kinds), kinds))
	}
	if listed != len(kinds) {
		rep.Violations = append(rep.Violations, fmt.Sprintf("Kinds() lists %d values but %d route kinds are declared", listed, len(kinds)))
	}
	return rep, nil
}

func recvTypeName(e ast.Expr) string {
	for {
		switch x := e.(type) {
		case *ast.StarExpr:
			e = x.X
		case *ast.ParenExpr:
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.IndexListExpr:
			e = x.X
		case *ast.Ident:
			return x.Name
		default:
			return ""
		}
	}
}

// parseKinds reads the Kind constants (every constant of type Kind except
// KindInvalid) and the length of the composite literal Kinds() returns.
func parseKinds(seam string) (kinds []string, listed int, err error) {
	f, err := parser.ParseFile(token.NewFileSet(), seam, nil, 0)
	if err != nil {
		return nil, 0, fmt.Errorf("gates: parse %s: %w", seam, err)
	}
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.GenDecl:
			if d.Tok != token.CONST {
				continue
			}
			cur := ""
			for _, spec := range d.Specs {
				vs := spec.(*ast.ValueSpec)
				switch {
				case vs.Type != nil:
					cur = ""
					if id, ok := vs.Type.(*ast.Ident); ok {
						cur = id.Name
					}
				case len(vs.Values) > 0:
					cur = ""
				}
				if cur != "Kind" {
					continue
				}
				for _, name := range vs.Names {
					if name.Name != "KindInvalid" && name.Name != "_" {
						kinds = append(kinds, name.Name)
					}
				}
			}
		case *ast.FuncDecl:
			if d.Recv != nil || d.Name.Name != "Kinds" || d.Body == nil {
				continue
			}
			ast.Inspect(d.Body, func(n ast.Node) bool {
				if cl, ok := n.(*ast.CompositeLit); ok {
					listed = len(cl.Elts)
					return false
				}
				return true
			})
		}
	}
	return kinds, listed, nil
}
