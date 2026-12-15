package gates

import (
	"fmt"
	"sort"
	"strings"
)

// Two source-set gates: the shipped source set, and the login-store import
// allowlist. Both are syntactic and say what they cannot see: they read file
// sets and import lists, not types.

// ---------------------------------------------------------------------------
// The shipped source set: the credential gates read exactly the right files.

// RunShippedSourceSet checks the file set every credential gate reads. Two
// facts hold, and each is a problem when it does not:
//
//  1. every non-test Go file of the population lies under cmd/ or internal/
//     (a Go file elsewhere, such as a root file or a tools directory, would be
//     built by `go build ./...` but never read by a source gate);
//  2. the set credShippedGoSources returns is exactly the non-test Go files of
//     the population under cmd/ or internal/, minus internal/gates/:
//     derived here by a second, direct filter of the walker's population, so a
//     change to the derivation chain shows as a difference.
//
// An empty set is a problem: a gate that reads nothing has lost its subject.
func RunShippedSourceSet(root string) ([]string, error) {
	files, err := Population(root)
	if err != nil {
		return nil, err
	}
	var problems []string
	want := map[string]bool{}
	for _, rel := range files {
		if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
			continue
		}
		if !strings.HasPrefix(rel, "cmd/") && !strings.HasPrefix(rel, "internal/") {
			problems = append(problems, rel+": a non-test Go file outside cmd/ and internal/ is read by no source gate")
			continue
		}
		if !strings.HasPrefix(rel, credToolingDir) {
			want[rel] = true
		}
	}
	got, err := credShippedGoSources(root)
	if err != nil {
		return nil, err
	}
	have := map[string]bool{}
	for _, rel := range got {
		have[rel] = true
		if !want[rel] {
			problems = append(problems, rel+": read by the credential gates but not a shipped source")
		}
	}
	for rel := range want {
		if !have[rel] {
			problems = append(problems, rel+": a shipped source the credential gates do not read")
		}
	}
	if len(want) == 0 {
		problems = append(problems, "no shipped Go source was found: the gate scanned nothing")
	}
	sort.Strings(problems)
	return problems, nil
}

// ---------------------------------------------------------------------------
// The codexstore import allowlist.

// codexstoreStdImports is the closed list of standard-library imports the login
// store's non-test files may have. The one module import allowed is the
// observability package.
var codexstoreStdImports = map[string]bool{
	"context": true, "crypto/subtle": true, "encoding/base64": true, "encoding/json": true,
	"errors": true, "fmt": true, "io": true, "io/fs": true, "log/slog": true, "math": true,
	"net/http": true, "os": true, "path/filepath": true, "strings": true, "sync": true,
	"sync/atomic": true, "syscall": true, "time": true,
}

// RunCodexstoreImportAllowlist reports, in the non-test files of codexstore,
// every import outside codexstoreStdImports plus the observability package, and
// every alias or dot import of os, syscall or unix (an alias hides the package
// name from the name-based write gate). It is fail-closed: finding no
// codexstore source is a hit. The read-only gate (RunCodexstoreReadOnlyGate)
// is a separate check; this is the allowlist beside its denylist.
func RunCodexstoreImportAllowlist(root string) ([]Hit, error) {
	module, err := credModulePath(root)
	if err != nil {
		return nil, err
	}
	allowedModule := module + "/internal/observability"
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
	var hits []Hit
	for _, pf := range parsed {
		for _, imp := range pf.f.Imports {
			p, ok := stringLit(imp.Path)
			add := func(what string) {
				hits = append(hits, Hit{File: pf.rel, N: fset.Position(imp.Pos()).Line, Text: what})
			}
			switch {
			case !ok:
				add("an import path that is not a string literal")
			case !codexstoreStdImports[p] && p != allowedModule:
				add(fmt.Sprintf("imports %s, which is not in the codexstore import allowlist", p))
			case imp.Name != nil && (p == "os" || p == "syscall" || strings.HasSuffix(p, "/unix")):
				add(fmt.Sprintf("imports %s under the name %s", p, imp.Name.Name))
			}
		}
	}
	if len(parsed) == 0 {
		hits = append(hits, Hit{File: credCodexstoreDir, Text: "no non-test Go source found in codexstore: the gate scanned nothing"})
	}
	return hits, nil
}
