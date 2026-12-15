package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// TestMain pins the process before any test runs, so no test in this package can
// reach a real login store, even by accident. Most startup tests use an alias
// table that enables the ChatGPT upstream, so building the server config opens
// the store; without this pin that read would land in the developer's home:
//
//   - HOME is a temporary directory, so a store location derived from it lands in
//     the fixture tree;
//   - the store-location variable names a directory inside the tree that holds a
//     valid synthetic store (a test needing another store points it elsewhere);
//   - TMPDIR is inside the same tree;
//   - name resolution is refused (refuseNameResolution), so a send switch forced
//     on, or any other path to the pinned ChatGPT host name, cannot connect: the
//     run fails if the code under test tried to resolve any name.
//
// Nothing here reads, stats or opens anything outside the tree.
func TestMain(m *testing.M) {
	root, err := os.MkdirTemp("", "gateway-cmd-test-")
	if err == nil {
		root, err = filepath.EvalSymlinks(root)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "cmd tests: cannot make the temporary tree")
		os.Exit(2)
	}
	for _, d := range []string{"home", "tmp", "store"} {
		if err := os.Mkdir(filepath.Join(root, d), 0o700); err != nil {
			fmt.Fprintln(os.Stderr, "cmd tests: cannot make the temporary tree")
			os.Exit(2)
		}
	}
	refuseNameResolution()
	os.Setenv("HOME", filepath.Join(root, "home"))
	os.Setenv("TMPDIR", filepath.Join(root, "tmp"))
	os.Setenv(testCodexHomeVar, filepath.Join(root, "store"))
	if err := seedStore(filepath.Join(root, "store")); err != nil {
		fmt.Fprintln(os.Stderr, "cmd tests: cannot seed the fixture store")
		os.Exit(2)
	}
	code := m.Run()
	os.RemoveAll(root)
	if code == 0 && nameLookups.Load() != 0 {
		fmt.Fprintf(os.Stderr, "%s: the code under test tried to resolve a host name %d times\n", "cmd tests", nameLookups.Load())
		code = 1
	}
	os.Exit(code)
}

// seedStore writes the baseline valid store (mode 0600, token valid for hours).
func seedStore(dir string) error {
	doc := fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"access_token":%q}}`,
		fixtureToken("baseline", time.Now().Add(2*time.Hour)))
	return os.WriteFile(filepath.Join(dir, testStoreFile), []byte(doc), 0o600)
}

// nopWriter discards log output during tests.
type nopWriter struct{}

func (nopWriter) Write(p []byte) (int, error) { return len(p), nil }

// TestBuildMetadataDefaults guards the honest local-build defaults: a plain
// `go build` (no -ldflags) must not claim a release version.
func TestBuildMetadataDefaults(t *testing.T) {
	if version != "dev" {
		t.Errorf("version default = %q, want %q", version, "dev")
	}
	if commit != "none" {
		t.Errorf("commit default = %q, want %q", commit, "none")
	}
}

// TestDefaultAddr checks the constant: the listen-address fallback used
// when GATEWAY_ADDR is unset is loopback only.
func TestDefaultAddr(t *testing.T) {
	if defaultAddr != "127.0.0.1:8080" {
		t.Errorf("defaultAddr = %q, want %q", defaultAddr, "127.0.0.1:8080")
	}
}

// testLogger returns a text logger writing to w, for tests that assert on the
// records a startup helper emits.
func testLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug, ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey {
			return slog.Attr{}
		}
		return a
	}}))
}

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

// TestNameResolutionIsRefused is the self-test of the refusing resolver: a real dialer asked for a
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
