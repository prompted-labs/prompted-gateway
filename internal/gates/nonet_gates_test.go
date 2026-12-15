package gates

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const nonetMod = "example.test"

// nonetGoodMain is a sound TestMain file for package pkg: the refusal sits in a
// function TestMain calls, the shape the real test binaries use.
func nonetGoodMain(pkg string) string {
	return "package " + pkg + "\n\n" + `import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
)

var nameLookups atomic.Int64

func refuseNameResolution() {
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(context.Context, string, string) (net.Conn, error) {
			nameLookups.Add(1)
			return nil, errors.New("refused")
		},
	}
}

func TestMain(m *testing.M) {
	refuseNameResolution()
	m.Run()
}
`
}

// nonetTree is a planted module whose transport has three test binaries that can
// reach it: the transport itself, the root package (which imports it) and
// cmd/gateway (which imports the root). extra overrides or adds files.
func nonetTree(extra map[string]string) map[string]string {
	tree := map[string]string{
		"go.mod":                            "module " + nonetMod + "\n",
		nonetTransportPkg + "/t.go":         "package transport\n",
		nonetTransportPkg + "/main_test.go": nonetGoodMain("transport"),
		nonetRootPkg + "/a.go":              "package chatgpt\n\nimport _ \"" + nonetMod + "/" + nonetTransportPkg + "\"\n",
		nonetRootPkg + "/main_test.go":      nonetGoodMain("chatgpt_test"),
		"cmd/gateway/main.go":               "package main\n\nimport _ \"" + nonetMod + "/" + nonetRootPkg + "\"\n\nfunc main() {}\n",
		"cmd/gateway/main_test.go":          nonetGoodMain("main"),
		"internal/other/o.go":               "package other\n",
		"internal/other/o_test.go":          "package other\n",
	}
	for k, v := range extra {
		if v == "" {
			delete(tree, k)
			continue
		}
		tree[k] = v
	}
	return tree
}

func nonetRun(t *testing.T, tree map[string]string) []Hit {
	t.Helper()
	hits, err := RunTestNameResolutionGate(writeTree(t, tree))
	if err != nil {
		t.Fatal(err)
	}
	return hits
}

func nonetWant(t *testing.T, hits []Hit, wantFile, wantText string) {
	t.Helper()
	if wantText == "" {
		if len(hits) != 0 {
			t.Errorf("expected no hit, got %v", hits)
		}
		return
	}
	for _, h := range hits {
		if strings.HasPrefix(h.File, wantFile) && strings.Contains(h.Text, wantText) {
			return
		}
	}
	t.Errorf("expected a hit in %q containing %q, got %v", wantFile, wantText, hits)
}

// nonetMainWith returns a TestMain file for package pkg whose body is body, with
// the resolver helper replaced by helper.
func nonetMainWith(pkg, helper, body string) string {
	return "package " + pkg + "\n\n" + `import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
)

var nameLookups atomic.Int64
var _ = errors.New
var _ context.Context

` + helper + "\nfunc TestMain(m *testing.M) {\n" + body + "\n\tm.Run()\n}\n"
}

func TestTestNameResolutionGate(t *testing.T) {
	t.Run("repo tree", func(t *testing.T) {
		hits, err := RunTestNameResolutionGate(repoRoot(t))
		if err != nil {
			t.Fatal(err)
		}
		nonetWant(t, hits, "", "")
	})
	t.Run("a sound tree passes", func(t *testing.T) {
		nonetWant(t, nonetRun(t, nonetTree(nil)), "", "")
	})
	t.Run("a refusal written inline in TestMain passes", func(t *testing.T) {
		inline := nonetMainWith("main", "", `	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		nameLookups.Add(1)
		return nil, errors.New("refused")
	}}`)
		nonetWant(t, nonetRun(t, nonetTree(map[string]string{"cmd/gateway/main_test.go": inline})), "", "")
	})
	t.Run("an aliased net import passes", func(t *testing.T) {
		src := strings.ReplaceAll(nonetGoodMain("main"), "\t\"net\"\n", "\tnetpkg \"net\"\n")
		src = strings.ReplaceAll(src, "net.", "netpkg.")
		nonetWant(t, nonetRun(t, nonetTree(map[string]string{"cmd/gateway/main_test.go": src})), "", "")
	})
	t.Run("a package that cannot reach the transport needs nothing", func(t *testing.T) {
		tree := nonetTree(map[string]string{"internal/other/o_test.go": "package other\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) {}\n"})
		nonetWant(t, nonetRun(t, tree), "", "")
	})

	for _, tc := range []struct {
		pkg, file string
	}{
		{"cmd/gateway", "cmd/gateway/main_test.go"},
		{nonetRootPkg, nonetRootPkg + "/main_test.go"},
		{nonetTransportPkg, nonetTransportPkg + "/main_test.go"},
	} {
		t.Run("no TestMain in "+tc.pkg, func(t *testing.T) {
			tree := nonetTree(map[string]string{tc.file: "package " + nonetPkgName(tc.pkg) + "\n"})
			nonetWant(t, nonetRun(t, tree), tc.pkg+"/", "no TestMain")
		})
	}

	t.Run("a TestMain with no resolver assignment", func(t *testing.T) {
		src := nonetMainWith("main", "", "\tnameLookups.Add(0)")
		nonetWant(t, nonetRun(t, nonetTree(map[string]string{"cmd/gateway/main_test.go": src})), "cmd/gateway/", "does not install a refusing resolver")
	})
	t.Run("the refusal sits in a function TestMain never calls", func(t *testing.T) {
		helper := `func refuseNameResolution() {
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		nameLookups.Add(1)
		return nil, errors.New("refused")
	}}
}
`
		src := nonetMainWith("main", helper, "\tnameLookups.Add(0)")
		nonetWant(t, nonetRun(t, nonetTree(map[string]string{"cmd/gateway/main_test.go": src})), "cmd/gateway/", "does not install a refusing resolver")
	})
	t.Run("the refusal is in another test file of the package, called by TestMain", func(t *testing.T) {
		tree := nonetTree(map[string]string{
			"cmd/gateway/main_test.go":  nonetMainWith("main", "", "\trefuseNameResolution()"),
			"cmd/gateway/nonet_test.go": "package main\n\nimport (\n\t\"context\"\n\t\"errors\"\n\t\"net\"\n)\n\nfunc refuseNameResolution() {\n\tnet.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {\n\t\tnameLookups.Add(1)\n\t\treturn nil, errors.New(\"refused\")\n\t}}\n}\n",
		})
		nonetWant(t, nonetRun(t, tree), "", "")
	})

	bad := []struct {
		name, repl, want string
	}{
		{"Dial left nil", "Dial: nil,", "no Dial function literal"},
		{"Dial omitted", "", "no Dial function literal"},
		{"Dial returns a nil error", "Dial: func(context.Context, string, string) (net.Conn, error) { nameLookups.Add(1); return nil, nil },", "does not refuse"},
		{"Dial does not count", "Dial: func(context.Context, string, string) (net.Conn, error) { return nil, errors.New(\"refused\") },", "does not count"},
		{"PreferGo off", "PreferGo: false, Dial: func(context.Context, string, string) (net.Conn, error) { nameLookups.Add(1); return nil, errors.New(\"refused\") },", "PreferGo"},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			helper := "func refuseNameResolution() {\n\tnet.DefaultResolver = &net.Resolver{" + tc.repl + "}\n}\n"
			if tc.repl != "" && !strings.Contains(tc.repl, "PreferGo") {
				helper = "func refuseNameResolution() {\n\tnet.DefaultResolver = &net.Resolver{PreferGo: true, " + tc.repl + "}\n}\n"
			}
			src := nonetMainWith("main", helper, "\trefuseNameResolution()")
			nonetWant(t, nonetRun(t, nonetTree(map[string]string{"cmd/gateway/main_test.go": src})), "cmd/gateway/", tc.want)
		})
	}
	t.Run("a resolver the gate cannot read is a hit", func(t *testing.T) {
		helper := "func refuseNameResolution() { net.DefaultResolver = newResolver() }\nfunc newResolver() *net.Resolver { return nil }\n"
		src := nonetMainWith("main", helper, "\trefuseNameResolution()")
		nonetWant(t, nonetRun(t, nonetTree(map[string]string{"cmd/gateway/main_test.go": src})), "cmd/gateway/", "cannot be read")
	})

	t.Run("reaching the transport through test imports alone is caught", func(t *testing.T) {
		tree := nonetTree(map[string]string{
			"internal/server/s.go":      "package server\n",
			"internal/server/s_test.go": "package server_test\n\nimport _ \"" + nonetMod + "/" + nonetRootPkg + "\"\n",
		})
		nonetWant(t, nonetRun(t, tree), "internal/server/", "no TestMain")
	})
	t.Run("reaching the transport through a chain of non-test imports is caught", func(t *testing.T) {
		tree := nonetTree(map[string]string{
			"internal/mid/m.go":      "package mid\n\nimport _ \"" + nonetMod + "/cmd/gateway\"\n",
			"internal/mid/m_test.go": "package mid\n",
		})
		nonetWant(t, nonetRun(t, tree), "internal/mid/", "no TestMain")
	})
	t.Run("a test file of another package importing the transport does not widen a package that does not", func(t *testing.T) {
		tree := nonetTree(map[string]string{
			"internal/lone/l.go":      "package lone\n",
			"internal/lone/l_test.go": "package lone\n",
			"internal/gate/g_test.go": "package gate\n\nimport _ \"" + nonetMod + "/" + nonetRootPkg + "\"\n",
		})
		hits := nonetRun(t, tree)
		for _, h := range hits {
			if strings.HasPrefix(h.File, "internal/lone/") {
				t.Errorf("an unrelated package was flagged: %v", h)
			}
		}
		nonetWant(t, hits, "internal/gate/", "no TestMain")
	})

	t.Run("an empty tree scans nothing and fails closed", func(t *testing.T) {
		nonetWant(t, nonetRun(t, map[string]string{"go.mod": "module " + nonetMod + "\n", "x/x.go": "package x\n"}), "", "scanned nothing")
	})
	t.Run("transport present but no test binary reaches it fails closed", func(t *testing.T) {
		tree := nonetTree(nil)
		delete(tree, nonetTransportPkg+"/main_test.go")
		delete(tree, nonetRootPkg+"/main_test.go")
		delete(tree, "cmd/gateway/main_test.go")
		// Without test files nothing reaches the transport, and the gate says so
		// instead of passing.
		nonetWant(t, nonetRun(t, tree), nonetRootPkg+"/", "no test binary reaches the transport")
	})
	t.Run("an unparseable file is an error, not a pass", func(t *testing.T) {
		tree := nonetTree(map[string]string{"internal/other/o.go": "package other\n\nfunc {\n"})
		if _, err := RunTestNameResolutionGate(writeTree(t, tree)); err == nil {
			t.Fatal("expected a parse error")
		}
	})
}

// nonetPkgName is the package clause the planted test files of dir use.
func nonetPkgName(dir string) string {
	switch dir {
	case "cmd/gateway":
		return "main"
	case nonetRootPkg:
		return "chatgpt_test"
	}
	return "transport"
}

// nonetRealTree reads every Go file (tests included) of the named repo
// directories, recursively, as a planted tree keyed by repo-relative path, with
// the repo's own go.mod.
func nonetRealTree(t *testing.T, dirs ...string) map[string]string {
	t.Helper()
	root := repoRoot(t)
	out := map[string]string{}
	gomod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	out["go.mod"] = string(gomod)
	for _, d := range dirs {
		err := filepath.WalkDir(filepath.Join(root, filepath.FromSlash(d)), func(p string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if e.IsDir() || !strings.HasSuffix(p, ".go") {
				return nil
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			out[filepath.ToSlash(rel)] = string(b)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(out) < 5 {
		t.Fatalf("read %d files under %v: the real tree is not where the test expects", len(out)-1, dirs)
	}
	return out
}

// TestTestNameResolutionGateDerivesTheRealSet pins the derivation on the real
// tree: the four test binaries that can reach the transport are in the set the
// gate derives from the import graph (it may grow, never lose one of them).
func TestTestNameResolutionGateDerivesTheRealSet(t *testing.T) {
	root := repoRoot(t)
	module, err := credModulePath(root)
	if err != nil {
		t.Fatal(err)
	}
	_, pkgs, err := nonetLoad(root, module)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, d := range nonetReaching(pkgs) {
		got[d] = true
	}
	for _, want := range []string{"cmd/gateway", nonetRootPkg, nonetRootPkg + "/tracer", nonetTransportPkg} {
		if !got[want] {
			t.Errorf("%s is not in the derived set %v", want, got)
		}
	}
	for _, not := range []string{"internal/gates", "internal/upstream/ollama", nonetRootPkg + "/fp"} {
		if got[not] {
			t.Errorf("%s should not reach the transport, derived set %v", not, got)
		}
	}
}

// TestTestNameResolutionGateOnRealSource mutates the real test binaries' TestMain
// files: the unmutated copy passes, and each removal trips the gate in its own
// package.
func TestTestNameResolutionGateOnRealSource(t *testing.T) {
	files := nonetRealTree(t, "cmd/gateway", nonetRootPkg)
	nonetWant(t, nonetRun(t, credCopyOf(files)), "", "")
	for _, rel := range []string{
		"cmd/gateway/main_test.go",
		nonetRootPkg + "/main_test.go",
		nonetRootPkg + "/tracer/main_test.go",
		nonetRootPkg + "/transport/main_test.go",
	} {
		t.Run("call removed from "+rel, func(t *testing.T) {
			src, ok := files[rel]
			if !ok {
				t.Fatalf("%s is not in the real tree", rel)
			}
			const call = "\trefuseNameResolution()\n"
			if strings.Count(src, call) != 1 {
				t.Fatalf("%s: the refusal call is not present exactly once", rel)
			}
			mut := credCopyOf(files)
			mut[rel] = strings.Replace(src, call, "", 1)
			nonetWant(t, nonetRun(t, mut), filepath.ToSlash(filepath.Dir(rel))+"/", "does not install a refusing resolver")
		})
	}
	t.Run("TestMain deleted from cmd/gateway", func(t *testing.T) {
		mut := credCopyOf(files)
		src := mut["cmd/gateway/main_test.go"]
		mut["cmd/gateway/main_test.go"] = strings.Replace(src, "func TestMain(", "func notTestMain(", 1)
		nonetWant(t, nonetRun(t, mut), "cmd/gateway/", "no TestMain")
	})
	t.Run("resolver left able to dial", func(t *testing.T) {
		mut := credCopyOf(files)
		src := mut[nonetRootPkg+"/main_test.go"]
		if !strings.Contains(src, "return nil, errors.New(\"name resolution is refused in tests\")") {
			t.Fatal("the refusing Dial is not where the test expects")
		}
		mut[nonetRootPkg+"/main_test.go"] = strings.Replace(src, "return nil, errors.New(\"name resolution is refused in tests\")", "return nil, nil", 1)
		nonetWant(t, nonetRun(t, mut), nonetRootPkg+"/", "does not refuse")
	})
}

// ---- the writer rule, the install-order rule, build-tag awareness and the live package ----

// nonetFullMain returns a test file for package pkg with the shared imports, the
// given helper and a TestMain whose whole body is body (no m.Run is added).
func nonetFullMain(pkg, extra, body string) string {
	return "package " + pkg + "\n\n" + `import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
)

var nameLookups atomic.Int64
var _ = errors.New
var _ context.Context

func refuseNameResolution() {
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		nameLookups.Add(1)
		return nil, errors.New("refused")
	}}
}

` + extra + "\nfunc TestMain(m *testing.M) {\n" + body + "\n}\n"
}

func TestTestNameResolutionGateTightening(t *testing.T) {
	const gw = "cmd/gateway/main_test.go"
	run := func(src string) []Hit { return nonetRun(t, nonetTree(map[string]string{gw: src})) }
	want := func(src, text string) {
		t.Helper()
		nonetWant(t, run(src), "cmd/gateway/", text)
	}
	t.Run("the unmutated shape passes", func(t *testing.T) {
		nonetWant(t, run(nonetFullMain("main", "", "\trefuseNameResolution()\n\tm.Run()")), "", "")
	})
	t.Run("the call is the first statement and m.Run is wrapped in os.Exit", func(t *testing.T) {
		nonetWant(t, run(nonetFullMain("main", "", "\trefuseNameResolution()\n\tcode := m.Run()\n\t_ = code")), "", "")
	})

	// Writer rule: a test body can undo the refusal.
	t.Run("writer rule: a test body reassigns the resolver", func(t *testing.T) {
		body := "func TestX(t *testing.T) {\n\tnet.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {\n\t\tnameLookups.Add(1)\n\t\treturn nil, errors.New(\"x\")\n\t}}\n}\n"
		want(nonetFullMain("main", body, "\trefuseNameResolution()\n\tm.Run()"), "outside TestMain and the single helper")
	})
	t.Run("writer rule: a test body restores the resolver through the helper", func(t *testing.T) {
		want(nonetFullMain("main", "func TestX(t *testing.T) { refuseNameResolution() }\n", "\trefuseNameResolution()\n\tm.Run()"), "only TestMain may call it")
	})
	t.Run("writer rule: a test body assigns a field of the resolver", func(t *testing.T) {
		want(nonetFullMain("main", "func TestX(t *testing.T) { net.DefaultResolver.Dial = nil }\n", "\trefuseNameResolution()\n\tm.Run()"), "assigned in place")
	})
	t.Run("writer rule: a test body takes the address of the resolver", func(t *testing.T) {
		want(nonetFullMain("main", "func TestX(t *testing.T) { p := &net.DefaultResolver; _ = p }\n", "\trefuseNameResolution()\n\tm.Run()"), "address of the process resolver")
	})
	t.Run("writer rule: a second helper also writes the resolver", func(t *testing.T) {
		extra := "func again() { net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {\n\t\tnameLookups.Add(1)\n\t\treturn nil, errors.New(\"x\")\n\t}} }\n"
		want(nonetFullMain("main", extra, "\trefuseNameResolution()\n\tagain()\n\tm.Run()"), "more than one function")
	})
	t.Run("writer rule: a multi-value assignment cannot be read", func(t *testing.T) {
		extra := "func TestX(t *testing.T) { var x int; net.DefaultResolver, x = nil, 1; _ = x }\n"
		want(nonetFullMain("main", extra, "\trefuseNameResolution()\n\tm.Run()"), "cannot be read")
	})

	// Install-order rule: the call is an unconditional top-level statement before m.Run.
	for _, tc := range []struct{ name, body string }{
		{"after m.Run", "\tm.Run()\n\trefuseNameResolution()"},
		{"wrapped in if false", "\tif false {\n\t\trefuseNameResolution()\n\t}\n\tm.Run()"},
		{"wrapped in a for loop that never runs", "\tfor i := 0; i < 0; i++ {\n\t\trefuseNameResolution()\n\t}\n\tm.Run()"},
		{"inside a switch", "\tswitch {\n\tcase false:\n\t\trefuseNameResolution()\n\t}\n\tm.Run()"},
		{"deferred", "\tdefer refuseNameResolution()\n\tm.Run()"},
		{"in a goroutine", "\tgo refuseNameResolution()\n\tm.Run()"},
		{"in a closure that is never called", "\tf := func() { refuseNameResolution() }\n\t_ = f\n\tm.Run()"},
		{"in a closure called at once", "\tfunc() { refuseNameResolution() }()\n\tm.Run()"},
	} {
		t.Run("install order: the call is "+tc.name, func(t *testing.T) {
			want(nonetFullMain("main", "", tc.body), "does not install a refusing resolver")
		})
	}
	t.Run("install order: TestMain never calls m.Run", func(t *testing.T) {
		want(nonetFullMain("main", "", "\trefuseNameResolution()"), "never calls m.Run")
	})
	t.Run("install order: an inline refusal written after m.Run", func(t *testing.T) {
		inline := "\tm.Run()\n\tnet.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {\n\t\tnameLookups.Add(1)\n\t\treturn nil, errors.New(\"x\")\n\t}}"
		want(nonetFullMain("main", "", inline), "does not install a refusing resolver")
	})
	t.Run("install order: an inline refusal inside an if", func(t *testing.T) {
		inline := "\tif len(nonetNeverTrue) > 0 {\n\t\tnet.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {\n\t\t\tnameLookups.Add(1)\n\t\t\treturn nil, errors.New(\"x\")\n\t\t}}\n\t}\n\tm.Run()"
		want(nonetFullMain("main", "var nonetNeverTrue []int\n", inline), "does not install a refusing resolver")
	})
}

// nonetLiveMain is a sound live-package test file: a refusal first, the permissive
// resolver behind the mode parameter, the one permissive Dial function.
func nonetLiveMain(tag string) string {
	head := ""
	if tag != "" {
		head = "//go:build " + tag + "\n\n"
	}
	return head + "package livetracer\n\n" + `import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"

	_ "` + nonetMod + "/" + nonetRootPkg + `"
)

var nameLookups atomic.Int64

func liveResolverDial(context.Context, string, string) (net.Conn, error) { return nil, errors.New("x") }

func installNameResolution(real bool) {
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(context.Context, string, string) (net.Conn, error) {
			nameLookups.Add(1)
			return nil, errors.New("refused")
		},
	}
	if real {
		net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: liveResolverDial}
	}
}

func TestMain(m *testing.M) {
	installNameResolution(false)
	m.Run()
}
`
}

func nonetLiveTree(extra map[string]string) map[string]string {
	tree := nonetTree(nil)
	tree[nonetLivePkg+"/doc.go"] = "package livetracer\n"
	tree[nonetLivePkg+"/main_test.go"] = nonetLiveMain("live")
	for k, v := range extra {
		if v == "" {
			delete(tree, k)
			continue
		}
		tree[k] = v
	}
	return tree
}

func TestTestNameResolutionGateLivePackage(t *testing.T) {
	file := nonetLivePkg + "/main_test.go"
	live := func(extra map[string]string) []Hit { return nonetRun(t, nonetLiveTree(extra)) }
	t.Run("a sound live package passes", func(t *testing.T) {
		nonetWant(t, live(nil), "", "")
	})
	t.Run("a live package with no permissive resolver is a hit", func(t *testing.T) {
		nonetWant(t, live(map[string]string{file: strings.Replace(nonetLiveMain("live"), "\tif real {\n\t\tnet.DefaultResolver = &net.Resolver{PreferGo: true, Dial: liveResolverDial}\n\t}\n", "", 1)}), nonetLivePkg+"/", "exactly one permissive resolver")
	})
	for _, tc := range []struct {
		name, repl, old, want string
	}{
		{"the permissive resolver is unconditional", "\tnet.DefaultResolver = &net.Resolver{PreferGo: true, Dial: liveResolverDial}\n", "\tif real {\n\t\tnet.DefaultResolver = &net.Resolver{PreferGo: true, Dial: liveResolverDial}\n\t}\n", "allowed only in the live package"},
		{"the condition is not the mode parameter", "\tif nameLookups.Load() == 0 {\n\t\tnet.DefaultResolver = &net.Resolver{PreferGo: true, Dial: liveResolverDial}\n\t}\n", "\tif real {\n\t\tnet.DefaultResolver = &net.Resolver{PreferGo: true, Dial: liveResolverDial}\n\t}\n", "allowed only in the live package"},
		{"the condition is a constant", "\tif true {\n\t\tnet.DefaultResolver = &net.Resolver{PreferGo: true, Dial: liveResolverDial}\n\t}\n", "\tif real {\n\t\tnet.DefaultResolver = &net.Resolver{PreferGo: true, Dial: liveResolverDial}\n\t}\n", "allowed only in the live package"},
		{"a second permissive site", "\tif real {\n\t\tnet.DefaultResolver = &net.Resolver{PreferGo: true, Dial: liveResolverDial}\n\t}\n\tif real {\n\t\tnet.DefaultResolver = &net.Resolver{PreferGo: true, Dial: liveResolverDial}\n\t}\n", "\tif real {\n\t\tnet.DefaultResolver = &net.Resolver{PreferGo: true, Dial: liveResolverDial}\n\t}\n", "exactly one permissive resolver"},
		{"the permissive resolver is built from a literal Dial", "\tif real {\n\t\tnet.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) { return nil, nil }}\n\t}\n", "\tif real {\n\t\tnet.DefaultResolver = &net.Resolver{PreferGo: true, Dial: liveResolverDial}\n\t}\n", "allowed only in the live package"},
		{"the permissive resolver leaves PreferGo off", "\tif real {\n\t\tnet.DefaultResolver = &net.Resolver{Dial: liveResolverDial}\n\t}\n", "\tif real {\n\t\tnet.DefaultResolver = &net.Resolver{PreferGo: true, Dial: liveResolverDial}\n\t}\n", "allowed only in the live package"},
		{"the permissive resolver carries another field", "\tif real {\n\t\tnet.DefaultResolver = &net.Resolver{PreferGo: true, StrictErrors: true, Dial: liveResolverDial}\n\t}\n", "\tif real {\n\t\tnet.DefaultResolver = &net.Resolver{PreferGo: true, Dial: liveResolverDial}\n\t}\n", "allowed only in the live package"},
		{"the refusal comes after the permissive resolver", "\tif real {\n\t\tnet.DefaultResolver = &net.Resolver{PreferGo: true, Dial: liveResolverDial}\n\t}\n\tnet.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {\n\t\tnameLookups.Add(1)\n\t\treturn nil, errors.New(\"refused\")\n\t}}\n", "\tif real {\n\t\tnet.DefaultResolver = &net.Resolver{PreferGo: true, Dial: liveResolverDial}\n\t}\n", "allowed only in the live package"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := nonetLiveMain("live")
			if !strings.Contains(src, tc.old) {
				t.Fatal("the planted source does not hold the text to replace")
			}
			if tc.name == "the refusal comes after the permissive resolver" {
				// drop the leading refusal as well
				src = strings.Replace(src, "\tnet.DefaultResolver = &net.Resolver{\n\t\tPreferGo: true,\n\t\tDial: func(context.Context, string, string) (net.Conn, error) {\n\t\t\tnameLookups.Add(1)\n\t\t\treturn nil, errors.New(\"refused\")\n\t\t},\n\t}\n", "", 1)
			}
			nonetWant(t, live(map[string]string{file: strings.Replace(src, tc.old, tc.repl, 1)}), nonetLivePkg+"/", tc.want)
		})
	}
	t.Run("the permissive Dial function is missing", func(t *testing.T) {
		src := strings.Replace(nonetLiveMain("live"), "func liveResolverDial(context.Context, string, string) (net.Conn, error) { return nil, errors.New(\"x\") }\n", "var liveResolverDial func(context.Context, string, string) (net.Conn, error)\n", 1)
		nonetWant(t, live(map[string]string{file: src}), nonetLivePkg+"/", "allowed only in the live package")
	})
	t.Run("the permissive resolver sits in an untagged file", func(t *testing.T) {
		nonetWant(t, live(map[string]string{file: nonetLiveMain("")}), nonetLivePkg+"/", "allowed only in the live package")
	})
	t.Run("the permissive resolver sits in a file tagged for something else", func(t *testing.T) {
		nonetWant(t, live(map[string]string{file: nonetLiveMain("integration")}), nonetLivePkg+"/", "allowed only in the live package")
	})
	t.Run("the permissive resolver sits in a file built when the tag is absent", func(t *testing.T) {
		nonetWant(t, live(map[string]string{file: nonetLiveMain("!live")}), nonetLivePkg+"/", "no Dial function literal that refuses")
	})
	t.Run("a permissive resolver in another package, even tagged live, is a hit", func(t *testing.T) {
		src := strings.Replace(nonetLiveMain("live"), "package livetracer", "package main", 1)
		nonetWant(t, live(map[string]string{"cmd/gateway/main_test.go": src}), "cmd/gateway/", "no Dial function literal that refuses")
	})
	t.Run("a second permissive site in another file of the live package", func(t *testing.T) {
		extra := "//go:build live\n\npackage livetracer\n\nimport \"net\"\n\nfunc other() { net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: liveResolverDial} }\n"
		hits := live(map[string]string{nonetLivePkg + "/other_test.go": extra})
		nonetWant(t, hits, nonetLivePkg+"/", "outside TestMain")
	})
	t.Run("the live package has only a doc file", func(t *testing.T) {
		tree := nonetLiveTree(nil)
		delete(tree, file)
		nonetWant(t, nonetRun(t, tree), nonetLivePkg+"/", "no test file under the live tag")
	})
	t.Run("the live package has no TestMain", func(t *testing.T) {
		src := strings.Replace(nonetLiveMain("live"), "func TestMain(", "func notTestMain(", 1)
		nonetWant(t, live(map[string]string{file: src}), nonetLivePkg+"/", "no TestMain")
	})
	t.Run("the install call in the live TestMain is moved after m.Run", func(t *testing.T) {
		src := strings.Replace(nonetLiveMain("live"), "\tinstallNameResolution(false)\n\tm.Run()\n", "\tm.Run()\n\tinstallNameResolution(false)\n", 1)
		nonetWant(t, live(map[string]string{file: src}), nonetLivePkg+"/", "does not install a refusing resolver unconditionally")
	})
	t.Run("the install call in the live TestMain is conditional", func(t *testing.T) {
		src := strings.Replace(nonetLiveMain("live"), "\tinstallNameResolution(false)\n", "\tif len(\"x\") > 5 {\n\t\tinstallNameResolution(false)\n\t}\n", 1)
		nonetWant(t, live(map[string]string{file: src}), nonetLivePkg+"/", "does not install a refusing resolver unconditionally")
	})
}

// TestTestNameResolutionGateIsBuildTagAware covers the dual-file arrangement: two
// TestMain files in one package, one for each configuration, are each judged in the
// configuration that builds them.
func TestTestNameResolutionGateIsBuildTagAware(t *testing.T) {
	good := func(tag string) string {
		return "//go:build " + tag + "\n\n" + nonetGoodMain("main")
	}
	t.Run("a good file for each configuration passes", func(t *testing.T) {
		tree := nonetTree(map[string]string{"cmd/gateway/main_test.go": "", "cmd/gateway/main_off_test.go": good("!live"), "cmd/gateway/main_live_test.go": good("live")})
		nonetWant(t, nonetRun(t, tree), "", "")
	})
	t.Run("the file for the live configuration has no refusal", func(t *testing.T) {
		bare := "//go:build live\n\npackage main\n\nimport \"testing\"\n\nfunc TestMain(m *testing.M) { m.Run() }\n"
		tree := nonetTree(map[string]string{"cmd/gateway/main_test.go": "", "cmd/gateway/main_off_test.go": good("!live"), "cmd/gateway/main_live_test.go": bare})
		nonetWant(t, nonetRun(t, tree), "cmd/gateway/", "does not install a refusing resolver")
	})
	t.Run("the file for the default configuration has no refusal", func(t *testing.T) {
		bare := "//go:build !live\n\npackage main\n\nimport \"testing\"\n\nfunc TestMain(m *testing.M) { m.Run() }\n"
		tree := nonetTree(map[string]string{"cmd/gateway/main_test.go": "", "cmd/gateway/main_off_test.go": bare, "cmd/gateway/main_live_test.go": good("live")})
		nonetWant(t, nonetRun(t, tree), "cmd/gateway/", "does not install a refusing resolver")
	})
	t.Run("a test file with a constraint that is not the live tag is judged in both", func(t *testing.T) {
		bare := "//go:build linux || darwin\n\npackage main\n\nimport \"testing\"\n\nfunc TestMain(m *testing.M) { m.Run() }\n"
		tree := nonetTree(map[string]string{"cmd/gateway/main_test.go": bare})
		nonetWant(t, nonetRun(t, tree), "cmd/gateway/", "does not install a refusing resolver")
	})
}

// nonetLiveRealTree is the real ChatGPT tree (the live package included) as a
// planted module.
func nonetLiveRealTree(t *testing.T) map[string]string {
	t.Helper()
	files := nonetRealTree(t, "cmd/gateway", nonetRootPkg)
	if files[nonetLivePkg+"/main_test.go"] == "" {
		t.Fatal("the live package's main_test.go is not in the real tree")
	}
	return files
}

// TestTestNameResolutionGateOnRealLiveSource mutates the real live package's own
// files: the unmutated copy passes and each mutation turns the gate red.
func TestTestNameResolutionGateOnRealLiveSource(t *testing.T) {
	files := nonetLiveRealTree(t)
	nonetWant(t, nonetRun(t, credCopyOf(files)), "", "")
	rel := nonetLivePkg + "/main_test.go"
	mutate := func(name, old, repl, wantFile, want string) {
		t.Run(name, func(t *testing.T) {
			src := files[rel]
			if strings.Count(src, old) != 1 {
				t.Fatalf("the text to replace is present %d times in %s", strings.Count(src, old), rel)
			}
			mut := credCopyOf(files)
			mut[rel] = strings.Replace(src, old, repl, 1)
			nonetWant(t, nonetRun(t, mut), wantFile, want)
		})
	}
	const call = "\tinstallNameResolution(real)\n"
	mutate("the install call is removed", call, "", nonetLivePkg+"/", "does not install a refusing resolver")
	mutate("the install call is conditional", call, "\tif !real {\n\t\tinstallNameResolution(real)\n\t}\n", nonetLivePkg+"/", "does not install a refusing resolver unconditionally")
	t.Run("the install call moves after m.Run", func(t *testing.T) {
		mut := credCopyOf(files)
		src := strings.Replace(files[rel], call, "", 1)
		src = strings.Replace(src, "\tcode := m.Run()\n", "\tcode := m.Run()\n\tinstallNameResolution(real)\n", 1)
		mut[rel] = src
		nonetWant(t, nonetRun(t, mut), nonetLivePkg+"/", "does not install a refusing resolver unconditionally")
	})
	mutate("the install call is deferred", call, "\tdefer installNameResolution(real)\n", nonetLivePkg+"/", "does not install a refusing resolver unconditionally")
	mutate("the permissive resolver is unconditional", "\tif real {\n\t\tnet.DefaultResolver", "\tif true {\n\t\tnet.DefaultResolver", nonetLivePkg+"/", "allowed only in the live package")
	mutate("the permissive Dial is another function", "Dial: liveResolverDial}", "Dial: liveDialDNS}", nonetLivePkg+"/", "allowed only in the live package")
	mutate("the refusing Dial returns a nil error", "return nil, errors.New(\"name resolution is refused in tests\")", "return nil, nil", nonetLivePkg+"/", "no Dial function literal that refuses")
	mutate("the build tag is removed", "//go:build live\n\n", "", nonetLivePkg+"/", "allowed only in the live package")
	t.Run("a test body in the live package reassigns the resolver", func(t *testing.T) {
		mut := credCopyOf(files)
		other := nonetLivePkg + "/proof_guard_test.go"
		mut[other] += "\nfunc TestPlantedReassign(t *testing.T) {\n\tnet.DefaultResolver = &net.Resolver{PreferGo: true}\n}\n"
		nonetWant(t, nonetRun(t, mut), nonetLivePkg+"/", "outside TestMain")
	})
	t.Run("a test body in the live package calls the helper", func(t *testing.T) {
		mut := credCopyOf(files)
		other := nonetLivePkg + "/proof_guard_test.go"
		mut[other] += "\nfunc TestPlantedRestore(t *testing.T) {\n\tinstallNameResolution(true)\n}\n"
		nonetWant(t, nonetRun(t, mut), nonetLivePkg+"/", "only TestMain may call it")
	})
	t.Run("the live package's files are untagged", func(t *testing.T) {
		mut := credCopyOf(files)
		for k, v := range mut {
			if strings.HasPrefix(k, nonetLivePkg+"/") && strings.HasSuffix(k, "_test.go") {
				mut[k] = strings.Replace(v, "//go:build live\n\n", "", 1)
			}
		}
		nonetWant(t, nonetRun(t, mut), nonetLivePkg+"/", "allowed only in the live package")
	})
}
