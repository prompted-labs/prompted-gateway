package tracer_test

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

	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/tracer"
)

// seamNilAtStart is the transport seam's state as the package left it, read
// before any test (and so before any SetTransportSeam call or Cleanup) runs. It is
// what TestSeamIsNilByDefault asserts: a test that sets the seam first proves
// nothing about the default.
var seamNilAtStart bool

// TestMain pins the process before any test runs, so no test can reach a real
// login store or a real network by accident: HOME is a temporary directory, the
// store-location variable names a guard path that does not exist, and every proxy
// variable is cleared (the transport ignores them anyway). Name resolution is
// refused too (refuseNameResolution), so the pinned host name cannot resolve; the
// run fails if the code under test tried to resolve any name.
func TestMain(m *testing.M) {
	root, err := os.MkdirTemp("", "chatgpt-tracer-test-")
	if err == nil {
		root, err = filepath.EvalSymlinks(root)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "tracer tests: cannot make the temporary tree")
		os.Exit(2)
	}
	for _, d := range []string{"home", "tmp"} {
		if err := os.Mkdir(filepath.Join(root, d), 0o700); err != nil {
			fmt.Fprintln(os.Stderr, "tracer tests: cannot make the temporary tree")
			os.Exit(2)
		}
	}
	refuseNameResolution()
	os.Setenv("HOME", filepath.Join(root, "home"))
	os.Setenv("TMPDIR", filepath.Join(root, "tmp"))
	os.Setenv(codexHomeVar(), filepath.Join(root, "unset-guard"))
	for _, k := range []string{"HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "https_proxy", "http_proxy", "all_proxy"} {
		os.Unsetenv(k)
	}
	seamNilAtStart = tracer.TransportSeamIsNil()
	code := m.Run()
	os.RemoveAll(root)
	if code == 0 && nameLookups.Load() != 0 {
		fmt.Fprintf(os.Stderr, "%s: the code under test tried to resolve a host name %d times\n", "tracer tests", nameLookups.Load())
		code = 1
	}
	os.Exit(code)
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

// TestNameResolutionIsRefused is the self-test of that refusal: a real dialer asked for a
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
