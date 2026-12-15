//go:build live

package livetracer

import (
	"context"
	"errors"
	"flag"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/gates"
)

// The mode switch. The live test binary is in real mode only when every one of
// these holds, and in every other case it behaves exactly like the default test
// binaries of the packages that can reach the ChatGPT transport (refuse and
// count name resolution, pin HOME and the store location away from any real
// login):
//
//  1. this file was compiled, which needs the build tag "live";
//  2. the opt-in variable is exactly 1;
//  3. the -test.run flag was given and equals the exact anchored name of the one
//     live test (compared as a string, never as a pattern);
//  4. the -test.count flag was given and is 1.
//
// This is the only place the opt-in is read.
const (
	liveOptInVar   = "GATEWAY_LIVE_TESTS"
	liveTestName   = "TestLiveTracer"
	liveRunPattern = "^" + liveTestName + "$"
)

// realMode is decided once, in TestMain, before any test runs.
var realMode bool

// nameLookups counts the times the refusing resolver was asked to reach a DNS
// server (the self-test below). It is used in every mode but the real one.
var nameLookups atomic.Int64

// TestMain decides the mode, installs the resolver and pins the process before any
// test runs. The install call is an unconditional top-level statement before
// m.Run; the mode branch lives inside the one helper.
func TestMain(m *testing.M) {
	flag.Parse()
	real := liveRealMode()
	installNameResolution(real)
	realMode = real
	root := ""
	if !real {
		root = livePinProcess()
	}
	code := m.Run()
	if root != "" {
		os.RemoveAll(root)
	}
	os.Exit(liveWholeRunCheck(code, real))
}

// liveRealMode reports whether this invocation is the one sanctioned live
// invocation. It reads the opt-in and the flags that were given on the command
// line, and nothing else.
func liveRealMode() bool {
	given := map[string]string{}
	flag.Visit(func(f *flag.Flag) { given[f.Name] = f.Value.String() })
	return liveModeFor(os.Getenv(liveOptInVar), given)
}

// liveModeFor is the decision itself, over its inputs, so the proofs can walk the
// table of near misses: the opt-in must be exactly 1, and the run name and the
// count must both have been given and be exactly the sanctioned values.
func liveModeFor(optIn string, given map[string]string) bool {
	return optIn == "1" && given["test.run"] == liveRunPattern && given["test.count"] == "1"
}

// installNameResolution is the single helper that assigns the process resolver.
// The refusing resolver is installed first, unconditionally; only in real mode is
// it replaced by the permissive one, whose Dial lets exactly the pinned host be
// asked for (dns_test.go).
func installNameResolution(real bool) {
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(context.Context, string, string) (net.Conn, error) {
			nameLookups.Add(1)
			return nil, errors.New("name resolution is refused in tests")
		},
	}
	if real {
		net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: liveResolverDial}
	}
}

// livePinProcess points HOME, TMPDIR and the store location at a temporary tree
// that holds no login, and clears the proxy variables, so no test outside real
// mode can reach a real store or a real network. It returns the tree's root.
func livePinProcess() string {
	root, err := os.MkdirTemp("", "livetracer-pin-")
	if err == nil {
		root, err = filepath.EvalSymlinks(root)
	}
	if err != nil {
		os.Exit(2)
	}
	for _, d := range []string{"home", "tmp"} {
		if err := os.Mkdir(filepath.Join(root, d), 0o700); err != nil {
			os.Exit(2)
		}
	}
	os.Setenv("HOME", filepath.Join(root, "home"))
	os.Setenv("TMPDIR", filepath.Join(root, "tmp"))
	os.Setenv(liveStoreVar(), filepath.Join(root, "unset-guard"))
	for _, k := range []string{"HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "https_proxy", "http_proxy", "all_proxy"} {
		os.Unsetenv(k)
	}
	return root
}

// liveStoreVar is the name of the variable that locates the login store, assembled
// at run time.
func liveStoreVar() string { return gates.Join("CODEX", "_HOME") }

// liveWholeRunCheck is the whole-run lookup check. Whatever the tests reported,
// a run in which any name was asked for that is not the pinned host (real mode),
// or in which any lookup happened at all (every other mode), ends non-zero. It
// prints nothing: the one summary line carries the counts.
func liveWholeRunCheck(code int, real bool) int {
	return liveWholeRunVerdict(code, real, liveDNS.refusedCount(), nameLookups.Load())
}

// liveWholeRunVerdict is the check over its inputs.
func liveWholeRunVerdict(code int, real bool, refused, lookups int64) int {
	if code != 0 {
		return code
	}
	if real && refused > 0 {
		return 1
	}
	if !real && lookups != 0 {
		return 1
	}
	return code
}

// TestNameResolutionIsRefused is the self-test for every mode but the real one:
// the process resolver was replaced, and a lookup of a reserved name fails through
// the refusing resolver. The probe's own lookups are taken back out of the count so
// the whole-run check sees only lookups the code under test made.
func TestNameResolutionIsRefused(t *testing.T) {
	if realMode {
		t.Skip("live: skipped: the refusing resolver is not installed in the live invocation")
	}
	if net.DefaultResolver.Dial == nil {
		t.Fatal("net.DefaultResolver was not replaced: TestMain must call installNameResolution")
	}
	before := nameLookups.Load()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := net.DefaultResolver.LookupHost(ctx, "resolver-probe.invalid")
	made := nameLookups.Load() - before
	nameLookups.Add(-made)
	if err == nil {
		t.Fatal("a name resolved although resolution is refused")
	}
	if made == 0 {
		t.Fatal("the lookup failed without going through the refusing resolver")
	}
}
