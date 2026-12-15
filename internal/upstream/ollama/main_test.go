package ollama

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

// TestMain refuses name resolution for the whole test binary (as the other
// transport-reaching test binaries do). The Ollama adapter dials a
// base URL the operator configures; every test here aims it at a loopback stub by IP
// address, so no host name should ever be looked up. A count above zero fails the
// run: it would mean a test, or the code under test, tried to reach a name.
func TestMain(m *testing.M) {
	refuseNameResolution()
	code := m.Run()
	if code == 0 && nameLookups.Load() != 0 {
		fmt.Fprintf(os.Stderr, "ollama tests: the code under test tried to resolve a host name %d times\n", nameLookups.Load())
		code = 1
	}
	os.Exit(code)
}

// nameLookups counts the times this process's resolver was asked to reach a DNS
// server.
var nameLookups atomic.Int64

// refuseNameResolution replaces net.DefaultResolver with one that never reaches a
// DNS server: each query it would send is counted and refused. Loopback stubs
// are dialled by IP address and are unaffected. It changes no production code.
func refuseNameResolution() {
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(context.Context, string, string) (net.Conn, error) {
			nameLookups.Add(1)
			return nil, errors.New("name resolution is refused in tests")
		},
	}
}

// TestNameResolutionIsRefused is the self-test: a real dialer asked for a reserved
// name fails, and the failure went through the refusing resolver. The probe's own
// lookups are taken back out of the count.
func TestNameResolutionIsRefused(t *testing.T) {
	if net.DefaultResolver.Dial == nil {
		t.Fatal("net.DefaultResolver was not replaced: TestMain must call refuseNameResolution")
	}
	before := nameLookups.Load()
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(context.Background(), "tcp", "resolver-probe.invalid:11434")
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
