package gates

import (
	"go/ast"
	"go/token"
	"strconv"
	"strings"
)

// The ChatGPT wiring source gates. Both read the Go syntax tree of non-test
// sources, so a comment that names an identifier is not a hit. Both are
// fail-closed: a scan that finds nothing to scan is a violation, not a pass.
// Everything unexported here is prefixed cwire.

// cwireChatGPTDir is the ChatGPT route's subtree; cwireRootDir is its root
// package alone. Repo-relative, ending in "/" and compared by HasPrefix.
const (
	cwireChatGPTDir = "internal/upstream/chatgpt/"
	cwireRootDir    = "internal/upstream/chatgpt/"
	cwireStoreImp   = "internal/upstream/chatgpt/internal/"
)

// cwireReplayField is the ChatGPT adapter's reasoning-replay switch: off in every
// production adapter until the live service is observed accepting a replayed
// reasoning item. Only a test file may turn it on.
const cwireReplayField = "replay"

// cwireInRoot reports whether rel is a file of the ChatGPT root package itself
// (the directory, not a subdirectory).
func cwireInRoot(rel string) bool {
	rest, ok := strings.CutPrefix(rel, cwireRootDir)
	return ok && !strings.Contains(rest, "/")
}

// RunChatGPTReplayOffGate is the "replay stays off in production" gate. In the
// ChatGPT root package's non-test files the replay field must be declared
// exactly once, as a struct field, and must never be written: no assignment,
// op-assignment, increment, range target, address-of, and no composite-literal
// key of that name. Reads are fine. Tests turn it on through export_test.go,
// which is not scanned.
//
// It is fail-closed: a package that declares no such field is a hit, so a rename
// cannot switch the gate off. It cannot see a write through reflect or unsafe, or
// through a pointer to the whole struct that another package holds (the struct is
// unexported and built only by New).
func RunChatGPTReplayOffGate(root string) ([]Hit, error) {
	files, err := credShippedGoSources(root)
	if err != nil {
		return nil, err
	}
	var own []string
	for _, rel := range files {
		if cwireInRoot(rel) {
			own = append(own, rel)
		}
	}
	fset, parsed, err := credParseFiles(root, own)
	if err != nil {
		return nil, err
	}
	var hits []Hit
	declared := 0
	for _, pf := range parsed {
		add := func(pos token.Pos, what string) {
			hits = append(hits, Hit{File: pf.rel, N: fset.Position(pos).Line, Text: what})
		}
		isField := func(e ast.Expr) bool {
			sel, ok := e.(*ast.SelectorExpr)
			return ok && sel.Sel.Name == cwireReplayField
		}
		ast.Inspect(pf.f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.StructType:
				for _, fl := range x.Fields.List {
					for _, nm := range fl.Names {
						if nm.Name == cwireReplayField {
							declared++
						}
					}
				}
			case *ast.AssignStmt:
				for _, l := range x.Lhs {
					if isField(l) {
						add(x.Pos(), "replay switch is assigned in non-test code")
					}
				}
			case *ast.IncDecStmt:
				if isField(x.X) {
					add(x.Pos(), "replay switch is incremented in non-test code")
				}
			case *ast.RangeStmt:
				if (x.Tok == token.ASSIGN || x.Tok == token.DEFINE) && ((x.Key != nil && isField(x.Key)) || (x.Value != nil && isField(x.Value))) {
					add(x.Pos(), "replay switch is a range target in non-test code")
				}
			case *ast.UnaryExpr:
				if x.Op == token.AND && isField(x.X) {
					add(x.Pos(), "address of the replay switch is taken in non-test code")
				}
			case *ast.KeyValueExpr:
				if id, ok := x.Key.(*ast.Ident); ok && id.Name == cwireReplayField {
					add(x.Pos(), "replay switch is set in a composite literal in non-test code")
				}
			}
			return true
		})
	}
	switch {
	case len(parsed) == 0:
		hits = append(hits, Hit{File: cwireRootDir, Text: "no non-test Go source found in the ChatGPT root package: the gate scanned nothing"})
	case declared != 1:
		hits = append(hits, Hit{File: cwireRootDir, Text: "replay switch declared " + strconv.Itoa(declared) + " times, want exactly 1"})
	}
	return hits, nil
}

// RunCodexstoreImporterGate checks, at source level, that the login store package is
// imported only from inside the ChatGPT subtree. The compiler enforces the same
// rule through the internal directory; this gate states it in the closure
// checks, so a later move of the package cannot quietly widen it. A hit is any
// non-test file outside the subtree that imports the package.
//
// It is fail-closed: finding no importer at all is a hit, because the ChatGPT
// root package must import it, and a scan that sees nothing has lost its subject.
func RunCodexstoreImporterGate(root string) ([]Hit, error) {
	module, err := credModulePath(root)
	if err != nil {
		return nil, err
	}
	store := module + "/" + cwireChatGPTDir + "internal/" + Join("co", "dex") + "store"
	files, err := credShippedGoSources(root)
	if err != nil {
		return nil, err
	}
	fset, parsed, err := credParseFiles(root, files)
	if err != nil {
		return nil, err
	}
	var hits []Hit
	importers := 0
	for _, pf := range parsed {
		for _, imp := range pf.f.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil || path != store {
				continue
			}
			importers++
			if !strings.HasPrefix(pf.rel, cwireChatGPTDir) {
				hits = append(hits, Hit{File: pf.rel, N: fset.Position(imp.Pos()).Line,
					Text: "imports the ChatGPT login store package from outside the ChatGPT subtree"})
			}
		}
	}
	if importers == 0 {
		hits = append(hits, Hit{File: cwireChatGPTDir, Text: "no importer of the login store package found: the gate scanned nothing"})
	}
	return hits, nil
}
