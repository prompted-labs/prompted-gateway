package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// seamOpenIn returns the parameter type lists of every exported Open method
// declared directly in dir (non-test files, no subdirectories).
func seamOpenIn(t *testing.T, dir string) [][]string {
	t.Helper()
	pkgs, err := parser.ParseDir(token.NewFileSet(), dir, func(fi fs.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out [][]string
	for _, pkg := range pkgs {
		for _, f := range pkg.Files {
			for _, d := range f.Decls {
				fn, ok := d.(*ast.FuncDecl)
				if !ok || fn.Recv == nil || fn.Name.Name != "Open" {
					continue
				}
				var types []string
				for _, field := range fn.Type.Params.List {
					n := len(field.Names)
					if n == 0 {
						n = 1
					}
					for i := 0; i < n; i++ {
						types = append(types, typeString(field.Type))
					}
				}
				out = append(out, types)
			}
		}
	}
	return out
}

// TestSeamOpenInBothAdapterRoots adds to the isolation check: the
// seam rule must find an exported Open in the Ollama adapter AND in the ChatGPT
// root adapter, each taking exactly (context.Context, *upstream.Request). The
// walking check above passes on an empty find for any one directory; this pins
// that neither adapter can drop out of it by a rename or a move.
func TestSeamOpenInBothAdapterRoots(t *testing.T) {
	for _, name := range []string{"ollama", "chatgpt"} {
		dir := filepath.Join("..", "..", "internal", "upstream", name)
		opens := seamOpenIn(t, dir)
		if len(opens) != 1 {
			t.Fatalf("internal/upstream/%s: found %d exported Open methods, want exactly 1", name, len(opens))
		}
		got := opens[0]
		if len(got) != 2 || got[0] != "context.Context" || !strings.HasSuffix(got[1], "upstream.Request") {
			t.Errorf("internal/upstream/%s: Open takes %q, want (context.Context, *upstream.Request)", name, got)
		}
	}
}
