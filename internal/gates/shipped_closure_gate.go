package gates

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
)

// Shipped-binary import boundary. The credential door of the ChatGPT adapter
// (tracer.OpenStore returns the store, Store.Do hands the caller's send function
// the stamped request) is reachable from any package that can import the tracer,
// and the compiler's internal-package rule does not stop a value of the type
// from crossing it. No other gate restricts who may import the tooling
// packages, so a blank or aliased import from cmd/gateway, or from any package
// it links, would pass every other gate.
//
// This gate reads the non-test import closure of cmd/gateway, which is exactly
// the set of packages linked into the shipped binary, and fails when any
// package in it is one of the tooling packages below. It does not look at test
// imports: a _test.go file is never linked into the binary. It asks the go tool
// for the closure (go list -deps), so build constraints, blank, aliased and dot
// imports and transitive imports are all resolved the way the build resolves
// them; it needs no network (the module has no third-party dependency). The
// closure is read once per target build, 12 of them: every GOOS, every GOARCH
// and both cgo settings, all three set explicitly in the go list environment. A
// file can be selected by its operating system, its architecture or the cgo
// setting, and the release image is a linux build with cgo off; reading one
// host-dependent build would let the gate's answer depend on where it runs and
// miss a file the shipped image links.

// shippedBlocked lists the module-relative package paths that must never be
// linked into the shipped binary; a package below one of them is blocked too.
// The list is local to this gate. These are the six tooling packages that must
// stay out of the shipped binary.
var shippedBlocked = []string{
	"internal/upstream/chatgpt/tracer",
	"internal/upstream/chatgpt/harness",
	"internal/upstream/chatgpt/livetracer",
	"internal/upstream/chatgpt/fp",
	"internal/upstream/chatgpt/fixmin",
	"internal/upstream/chatgpt/extract",
}

// ShippedTarget is one build the closure is read for. All three fields are set
// in the go list environment, so the answer never depends on the host.
type ShippedTarget struct {
	GOOS, GOARCH, CGO string
}

func (t ShippedTarget) String() string {
	return fmt.Sprintf("GOOS=%s GOARCH=%s CGO_ENABLED=%s", t.GOOS, t.GOARCH, t.CGO)
}

// shippedTargets is the build matrix: linux, darwin and windows, amd64 and
// arm64, cgo off and on (12 builds). The Dockerfile builds linux with cgo off;
// CI runs on linux amd64 where cgo is on by default.
var shippedTargets = func() []ShippedTarget {
	var out []ShippedTarget
	for _, goos := range []string{"linux", "darwin", "windows"} {
		for _, arch := range []string{"amd64", "arm64"} {
			for _, cgo := range []string{"0", "1"} {
				out = append(out, ShippedTarget{GOOS: goos, GOARCH: arch, CGO: cgo})
			}
		}
	}
	return out
}()

// ShippedHit is one blocked package found in the shipped closure.
type ShippedHit struct {
	Pkg    string // module-relative path
	Target ShippedTarget
}

func (h ShippedHit) String() string {
	return fmt.Sprintf("%s is linked into the shipped binary (%s)", h.Pkg, h.Target)
}

// goListOut runs the go tool in root with the given environment additions.
func goListOut(root string, env []string, args ...string) (string, error) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		return "", ErrNoGoTool
	}
	cmd := exec.Command(goBin, args...)
	cmd.Dir = root
	cmd.Env = append(append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=readonly"), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("gates: go %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

// shippedModule returns the module path of root.
func shippedModule(root string) (string, error) {
	mod, err := goListOut(root, nil, "list", "-m")
	if err != nil {
		return "", err
	}
	module := strings.TrimSpace(mod)
	if module == "" || strings.ContainsAny(module, " \n") {
		return "", fmt.Errorf("gates: go list -m returned %q", module)
	}
	return module, nil
}

// ShippedClosure returns the module-relative paths of every module-local package
// in the non-test import closure of ./cmd/gateway for target t, sorted. It fails
// closed: an unloadable package, or a closure that does not contain cmd/gateway
// itself, is an error rather than an empty pass.
func ShippedClosure(root string, t ShippedTarget) ([]string, error) {
	module, err := shippedModule(root)
	if err != nil {
		return nil, err
	}
	return shippedClosure(root, module, t)
}

func shippedClosure(root, module string, t ShippedTarget) ([]string, error) {
	env := []string{"GOOS=" + t.GOOS, "GOARCH=" + t.GOARCH, "CGO_ENABLED=" + t.CGO}
	out, err := goListOut(root, env, "list", "-deps", "-f", "{{.ImportPath}}", "./cmd/gateway")
	if err != nil {
		return nil, err
	}
	var local []string
	for _, p := range strings.Fields(out) {
		if p == module {
			local = append(local, ".")
		} else if strings.HasPrefix(p, module+"/") {
			local = append(local, strings.TrimPrefix(p, module+"/"))
		}
	}
	sort.Strings(local)
	found := false
	for _, p := range local {
		if p == "cmd/gateway" {
			found = true
		}
	}
	if !found {
		return nil, errors.New("gates: the closure of ./cmd/gateway does not contain cmd/gateway; the gate read nothing")
	}
	return local, nil
}

// CheckShippedImportBoundary returns one hit per blocked package linked into the
// shipped binary in any of the builds of shippedTargets. The builds are read
// concurrently; the result order is the build order.
func CheckShippedImportBoundary(root string) ([]ShippedHit, error) {
	module, err := shippedModule(root)
	if err != nil {
		return nil, err
	}
	type result struct {
		pkgs []string
		err  error
	}
	results := make([]result, len(shippedTargets))
	var wg sync.WaitGroup
	for i, t := range shippedTargets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pkgs, err := shippedClosure(root, module, t)
			results[i] = result{pkgs, err}
		}()
	}
	wg.Wait()
	var hits []ShippedHit
	for i, r := range results {
		if r.err != nil {
			return nil, r.err
		}
		for _, p := range r.pkgs {
			for _, b := range shippedBlocked {
				if p == b || strings.HasPrefix(p, b+"/") {
					hits = append(hits, ShippedHit{Pkg: p, Target: shippedTargets[i]})
				}
			}
		}
	}
	return hits, nil
}
