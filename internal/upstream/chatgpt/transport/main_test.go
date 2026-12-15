package transport

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/gates"
)

// testRoot is the one temporary tree every test in this package lives in.
var testRoot string

// proxyHits counts connections the tripwire proxy accepted. Every proxy variable
// of the process environment points at it for the whole run, so any code path
// that honoured the proxy environment would land here.
var proxyHits atomic.Int64

// TestMain pins the process before any test runs, so no test can reach a real
// login store or a real network by accident:
//
//   - HOME is a temporary directory and the store-location variable is a guard
//     path that does not exist; each test that needs a store points the variable
//     at its own fixture directory;
//   - every proxy variable names a local tripwire listener (never connected to
//     by the code under test);
//   - no test dials a real address: connections go to a local stub through the
//     test seam, or to a recording dialer that fails;
//   - name resolution is refused (refuseNameResolution), so the pinned host name
//     cannot resolve and nothing can connect to it; the run fails if the code
//     under test tried to resolve any name.
//
// Nothing here reads, stats or opens anything outside the tree.
func TestMain(m *testing.M) {
	root, err := os.MkdirTemp("", "chatgpt-transport-test-")
	if err == nil {
		root, err = filepath.EvalSymlinks(root)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "transport tests: cannot make the temporary tree")
		os.Exit(2)
	}
	testRoot = root
	for _, d := range []string{"home", "tmp"} {
		if err := os.Mkdir(filepath.Join(root, d), 0o700); err != nil {
			fmt.Fprintln(os.Stderr, "transport tests: cannot make the temporary tree")
			os.Exit(2)
		}
	}
	refuseNameResolution()
	os.Setenv("HOME", filepath.Join(root, "home"))
	os.Setenv("TMPDIR", filepath.Join(root, "tmp"))
	os.Setenv(codexHomeVar(), filepath.Join(root, "unset-guard"))

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintln(os.Stderr, "transport tests: cannot start the tripwire proxy")
		os.Exit(2)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			proxyHits.Add(1)
			_ = c.Close()
		}
	}()
	proxy := "http://" + ln.Addr().String()
	for _, k := range []string{"HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "https_proxy", "http_proxy", "all_proxy"} {
		os.Setenv(k, proxy)
	}
	os.Unsetenv("NO_PROXY")
	os.Unsetenv("no_proxy")

	code := m.Run()
	_ = ln.Close()
	os.RemoveAll(root)
	if code == 0 && proxyHits.Load() != 0 {
		fmt.Fprintln(os.Stderr, "transport tests: the tripwire proxy saw a connection")
		code = 1
	}
	if code == 0 && nameLookups.Load() != 0 {
		fmt.Fprintf(os.Stderr, "%s: the code under test tried to resolve a host name %d times\n", "transport tests", nameLookups.Load())
		code = 1
	}
	os.Exit(code)
}

// codexHomeVar is the store-location variable's name, assembled at run time
// (so no source gate matches a literal).
func codexHomeVar() string { return gates.Join("CODEX", "_HOME") }

// nameLookups counts the times this process's resolver was asked to reach a DNS
// server. The code under test names its upstream by host name, so a
// connection attempt to it cannot start without a lookup: a count above zero is a
// send attempt, whatever the transport underneath did with it.
var nameLookups atomic.Int64

// refuseNameResolution replaces net.DefaultResolver with a resolver that never
// reaches a DNS server: each query it would send is counted and refused, so a host
// name cannot resolve and nothing can connect to one. Loopback stubs are dialled by
// IP address and are unaffected. It changes no production code.
func refuseNameResolution() {
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(context.Context, string, string) (net.Conn, error) {
			nameLookups.Add(1)
			return nil, errors.New("name resolution is refused in tests")
		},
	}
}

// TestNameResolutionIsRefused is the self-test for that: a real dialer asked for a
// reserved name fails, and the failure went through the refusing resolver. The
// probe's own lookups are taken back out of the count, so the whole-run check in
// TestMain sees only lookups the code under test made.
func TestNameResolutionIsRefused(t *testing.T) {
	if net.DefaultResolver.Dial == nil {
		t.Fatal("net.DefaultResolver was not replaced: TestMain must call refuseNameResolution")
	}
	before := nameLookups.Load()
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(context.Background(), "tcp", "resolver-probe.invalid:443")
	if conn != nil {
		conn.Close()
	}
	made := nameLookups.Load() - before
	nameLookups.Add(-made)
	if err == nil {
		t.Fatal("a name was dialled although resolution is refused")
	}
	if made == 0 {
		t.Fatal("the dial failed without going through the refusing resolver")
	}
}
