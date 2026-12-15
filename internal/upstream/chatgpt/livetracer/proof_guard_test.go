//go:build live

package livetracer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/internal/codexstore"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/tracer"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/transport"
)

// The offline proofs of the live runner's safety rules that can be tests. They
// run in every mode but the real one, send nothing and read no environment
// variable. The proofs that need a real process with a real command line (the
// opt-in unset, the run name not exact, the count) are run by hand in a sandbox.

var _ net.PacketConn = (*guardConn)(nil)

// ---- the mode switch ----

func TestProofModeSwitch(t *testing.T) {
	good := map[string]string{"test.run": liveRunPattern, "test.count": "1"}
	if !liveModeFor("1", good) {
		t.Fatal("the sanctioned invocation was not recognised")
	}
	clone := func(k, v string) map[string]string {
		m := map[string]string{}
		for a, b := range good {
			m[a] = b
		}
		if v == "\x00" {
			delete(m, k)
		} else {
			m[k] = v
		}
		return m
	}
	for _, tc := range []struct {
		name  string
		optIn string
		given map[string]string
	}{
		{"opt-in unset", "", good},
		{"opt-in true", "true", good},
		{"opt-in 2", "2", good},
		{"opt-in 1 with a space", "1 ", good},
		{"opt-in 01", "01", good},
		{"run name not given", "1", clone("test.run", "\x00")},
		{"run name unanchored", "1", clone("test.run", "TestLiveTracer")},
		{"run name with a start anchor only", "1", clone("test.run", "^TestLiveTracer")},
		{"run name a prefix pattern", "1", clone("test.run", "^TestLive")},
		{"run name matches everything", "1", clone("test.run", ".")},
		{"run name with a second test", "1", clone("test.run", "^TestLiveTracer$|^TestProofModeSwitch$")},
		{"run name with a subtest", "1", clone("test.run", "^TestLiveTracer$/x")},
		{"count not given", "1", clone("test.count", "\x00")},
		{"count 2", "1", clone("test.count", "2")},
		{"count 0", "1", clone("test.count", "0")},
		{"count 10", "1", clone("test.count", "10")},
	} {
		if liveModeFor(tc.optIn, tc.given) {
			t.Errorf("%s: real mode was entered", tc.name)
		}
	}
}

// TestProofNotRealHere states what every proof relies on: this process is not in
// real mode, the resolver refuses and counts, and the store location points at a
// path that holds no login, so the store open fails without a read of anything real.
func TestProofNotRealHere(t *testing.T) {
	if realMode {
		t.Skip("live: skipped: this proof does not run in the live invocation")
	}
	if net.DefaultResolver.Dial == nil || !net.DefaultResolver.PreferGo {
		t.Fatal("the process resolver is not the refusing resolver")
	}
	before := nameLookups.Load()
	_, err := net.DefaultResolver.LookupHost(context.Background(), pinnedHost+".")
	made := nameLookups.Load() - before
	nameLookups.Add(-made)
	if err == nil || made == 0 {
		t.Fatalf("the pinned host was not refused and counted (err=%v lookups=%d)", err != nil, made)
	}
	if _, err := tracer.OpenStore(context.Background()); err == nil {
		t.Fatal("a login store opened although the location is pinned to a path with no login")
	}
}

// ---- the DNS guard ----

// sinkConn is an in-memory net.Conn that records what is written to it.
type sinkConn struct {
	mu    sync.Mutex
	wrote [][]byte
}

func (s *sinkConn) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wrote = append(s.wrote, append([]byte(nil), b...))
	return len(b), nil
}
func (s *sinkConn) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.wrote)
}
func (*sinkConn) Read([]byte) (int, error)         { return 0, errors.New("sink: no data") }
func (*sinkConn) Close() error                     { return nil }
func (*sinkConn) LocalAddr() net.Addr              { return fakeAddr{} }
func (*sinkConn) RemoteAddr() net.Addr             { return fakeAddr{} }
func (*sinkConn) SetDeadline(time.Time) error      { return nil }
func (*sinkConn) SetReadDeadline(time.Time) error  { return nil }
func (*sinkConn) SetWriteDeadline(time.Time) error { return nil }

type fakeAddr struct{}

func (fakeAddr) Network() string { return "udp" }
func (fakeAddr) String() string  { return "192.0.2.53:53" }

// dnsMsg builds a DNS message. qname is the raw question name bytes (labels and
// terminator); tail is appended after the question.
func dnsMsg(flags, qd, an, ns, ar int, qname []byte, qtype, qclass int, tail []byte) []byte {
	b := []byte{0x12, 0x34, byte(flags >> 8), byte(flags), byte(qd >> 8), byte(qd), byte(an >> 8), byte(an), byte(ns >> 8), byte(ns), byte(ar >> 8), byte(ar)}
	b = append(b, qname...)
	b = append(b, byte(qtype>>8), byte(qtype), byte(qclass>>8), byte(qclass))
	return append(b, tail...)
}

func dnsName(name string) []byte {
	var b []byte
	for _, l := range strings.Split(strings.TrimSuffix(name, "."), ".") {
		if l == "" {
			continue
		}
		b = append(b, byte(len(l)))
		b = append(b, l...)
	}
	return append(b, 0)
}

// dnsOPT is a well-formed EDNS option record with an empty option list.
var dnsOPT = []byte{0, 0, 41, 0x04, 0xd0, 0, 0, 0, 0, 0, 0}

func dnsQ(name string, qtype int) []byte {
	return dnsMsg(0x0100, 1, 0, 0, 0, dnsName(name), qtype, 1, nil)
}

func TestProofGuardMessages(t *testing.T) {
	allowed := map[string][]byte{
		"pinned A":                 dnsQ(pinnedHost, dnsTypeA),
		"pinned AAAA":              dnsQ(pinnedHost, dnsTypeAAAA),
		"upper case":               dnsQ(strings.ToUpper(pinnedHost), dnsTypeA),
		"mixed case":               dnsQ("ChatGPT.Com", dnsTypeAAAA),
		"with an EDNS option":      dnsMsg(0x0100, 1, 0, 0, 1, dnsName(pinnedHost), dnsTypeA, 1, dnsOPT),
		"no recursion desired bit": dnsMsg(0x0000, 1, 0, 0, 0, dnsName(pinnedHost), dnsTypeA, 1, nil),
	}
	long := strings.Repeat("a", 64)
	many := strings.Repeat("abcdefghi.", 26) + "com"
	refused := map[string][]byte{
		"a sub-domain":                    dnsQ("api."+pinnedHost, dnsTypeA),
		"a deeper sub-domain":             dnsQ("a.b."+pinnedHost, dnsTypeA),
		"the parent":                      dnsQ("com", dnsTypeA),
		"the pinned name as a prefix":     dnsQ(pinnedHost+".evil", dnsTypeA),
		"the pinned name inside":          dnsQ("x"+pinnedHost, dnsTypeA),
		"the pinned name as a suffix":     dnsQ("notchatgpt.com", dnsTypeA),
		"an attacker suffix":              dnsQ(pinnedHost+".attacker.example", dnsTypeA),
		"a different name":                dnsQ("example.org", dnsTypeA),
		"a similar name":                  dnsQ("chatgpt.co", dnsTypeA),
		"TXT":                             dnsQ(pinnedHost, 16),
		"ANY":                             dnsQ(pinnedHost, 255),
		"HTTPS":                           dnsQ(pinnedHost, 65),
		"MX":                              dnsQ(pinnedHost, 15),
		"class CH":                        dnsMsg(0x0100, 1, 0, 0, 0, dnsName(pinnedHost), dnsTypeA, 3, nil),
		"two questions":                   dnsMsg(0x0100, 2, 0, 0, 0, append(dnsName(pinnedHost), append([]byte{0, 1, 0, 1}, dnsName("example.org")...)...), dnsTypeA, 1, nil),
		"zero questions":                  dnsMsg(0x0100, 0, 0, 0, 0, dnsName(pinnedHost), dnsTypeA, 1, nil),
		"a compressed name":               dnsMsg(0x0100, 1, 0, 0, 0, []byte{0xC0, 0x0C}, dnsTypeA, 1, nil),
		"an extended label":               dnsMsg(0x0100, 1, 0, 0, 0, append([]byte{0x40}, dnsName(pinnedHost)...), dnsTypeA, 1, nil),
		"a 64 byte label":                 dnsMsg(0x0100, 1, 0, 0, 0, dnsName(long+"."+pinnedHost), dnsTypeA, 1, nil),
		"an over-long name":               dnsMsg(0x0100, 1, 0, 0, 0, dnsName(many), dnsTypeA, 1, nil),
		"a space in a label":              dnsMsg(0x0100, 1, 0, 0, 0, []byte{3, 'a', ' ', 'b', 0}, dnsTypeA, 1, nil),
		"a response":                      dnsMsg(0x8100, 1, 0, 0, 0, dnsName(pinnedHost), dnsTypeA, 1, nil),
		"opcode 1":                        dnsMsg(0x0900, 1, 0, 0, 0, dnsName(pinnedHost), dnsTypeA, 1, nil),
		"an answer record":                dnsMsg(0x0100, 1, 1, 0, 0, dnsName(pinnedHost), dnsTypeA, 1, nil),
		"an authority record":             dnsMsg(0x0100, 1, 0, 1, 0, dnsName(pinnedHost), dnsTypeA, 1, nil),
		"two additional records":          dnsMsg(0x0100, 1, 0, 0, 2, dnsName(pinnedHost), dnsTypeA, 1, append(append([]byte(nil), dnsOPT...), dnsOPT...)),
		"an additional that is not OPT":   dnsMsg(0x0100, 1, 0, 0, 1, dnsName(pinnedHost), dnsTypeA, 1, []byte{0, 0, 1, 0, 1, 0, 0, 0, 0, 0, 0}),
		"an additional with a long rdlen": dnsMsg(0x0100, 1, 0, 0, 1, dnsName(pinnedHost), dnsTypeA, 1, []byte{0, 0, 41, 0x04, 0xd0, 0, 0, 0, 0, 0, 9}),
		"a second name hidden in the option data": dnsMsg(0x0100, 1, 0, 0, 1, dnsName(pinnedHost), dnsTypeA, 1, append(append([]byte(nil), dnsOPT[:9]...), append([]byte{0, 13}, dnsName("example.org")...)...)),
		"trailing bytes":            append(dnsQ(pinnedHost, dnsTypeA), 0),
		"truncated in the question": dnsQ(pinnedHost, dnsTypeA)[:20],
		"truncated in the header":   dnsQ(pinnedHost, dnsTypeA)[:8],
		"truncated before the type": dnsQ(pinnedHost, dnsTypeA)[:len(dnsQ(pinnedHost, dnsTypeA))-3],
		"empty":                     nil,
		"over 512 bytes":            append(dnsQ(pinnedHost, dnsTypeA), make([]byte, 520)...),
	}
	for name, msg := range allowed {
		g := newDNSGuard(pinnedHost, 100)
		sink := &sinkConn{}
		c, err := g.dial(context.Background(), "udp", "192.0.2.53:53", func(context.Context, string, string) (net.Conn, error) { return sink, nil })
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Write(msg); err != nil {
			t.Errorf("allowed %q was refused", name)
		}
		if sink.count() != 1 || g.refusedCount() != 0 || g.allowedCount() != 1 {
			t.Errorf("allowed %q: sent=%d refused=%d allowed=%d", name, sink.count(), g.refusedCount(), g.allowedCount())
		}
	}
	for name, msg := range refused {
		g := newDNSGuard(pinnedHost, 100)
		sink := &sinkConn{}
		c, err := g.dial(context.Background(), "udp", "192.0.2.53:53", func(context.Context, string, string) (net.Conn, error) { return sink, nil })
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Write(msg); err == nil {
			t.Errorf("refused %q was sent", name)
		}
		if sink.count() != 0 {
			t.Errorf("refused %q reached the upstream connection", name)
		}
		if g.refusedCount() != 1 || g.allowedCount() != 0 {
			t.Errorf("refused %q: refused=%d allowed=%d, want 1 and 0", name, g.refusedCount(), g.allowedCount())
		}
	}
}

func TestProofGuardCountsRefusalsPerName(t *testing.T) {
	g := newDNSGuard(pinnedHost, 100)
	sink := &sinkConn{}
	c, _ := g.dial(context.Background(), "udp", "192.0.2.53:53", func(context.Context, string, string) (net.Conn, error) { return sink, nil })
	for i := 0; i < 3; i++ {
		_, _ = c.Write(dnsQ("api."+pinnedHost, dnsTypeA))
	}
	_, _ = c.Write(dnsQ("example.org", dnsTypeA))
	if g.refusedFor("api."+pinnedHost) != 3 || g.refusedFor("example.org") != 1 || g.refusedCount() != 4 {
		t.Fatalf("per-name counts are wrong: %d %d %d", g.refusedFor("api."+pinnedHost), g.refusedFor("example.org"), g.refusedCount())
	}
}

func TestProofGuardRefusesStreamNetworks(t *testing.T) {
	for _, network := range []string{"tcp", "tcp4", "tcp6", "unix", "ip", "", "udp "} {
		g := newDNSGuard(pinnedHost, 100)
		dialled := false
		c, err := g.dial(context.Background(), network, "192.0.2.53:53", func(context.Context, string, string) (net.Conn, error) {
			dialled = true
			return &sinkConn{}, nil
		})
		if err == nil || c != nil || dialled || g.refusedCount() != 1 {
			t.Errorf("network %q: err=%v dialled=%v refused=%d", network, err != nil, dialled, g.refusedCount())
		}
	}
	for _, network := range []string{"udp", "udp4", "udp6"} {
		g := newDNSGuard(pinnedHost, 100)
		if _, err := g.dial(context.Background(), network, "192.0.2.53:53", func(context.Context, string, string) (net.Conn, error) { return &sinkConn{}, nil }); err != nil {
			t.Errorf("network %q refused", network)
		}
	}
}

func TestProofGuardWriteToIsNeverAllowed(t *testing.T) {
	g := newDNSGuard(pinnedHost, 100)
	sink := &sinkConn{}
	c, _ := g.dial(context.Background(), "udp", "192.0.2.53:53", func(context.Context, string, string) (net.Conn, error) { return sink, nil })
	pc := c.(net.PacketConn)
	if _, err := pc.WriteTo(dnsQ(pinnedHost, dnsTypeA), fakeAddr{}); err == nil || sink.count() != 0 {
		t.Fatal("WriteTo sent a message")
	}
}

// TestProofDNSCap: the (ceiling+2)th A query for the pinned host is refused,
// at the DNS layer, whatever the opener wrapper did.
func TestProofDNSCap(t *testing.T) {
	if liveDNSCeiling != liveMaxOpens+1 {
		t.Fatalf("the DNS ceiling is %d, want the request ceiling plus one", liveDNSCeiling)
	}
	g := newDNSGuard(pinnedHost, liveDNSCeiling)
	sink := &sinkConn{}
	c, _ := g.dial(context.Background(), "udp", "192.0.2.53:53", func(context.Context, string, string) (net.Conn, error) { return sink, nil })
	for i := 1; i <= liveMaxOpens+1; i++ {
		if _, err := c.Write(dnsQ(pinnedHost, dnsTypeA)); err != nil {
			t.Fatalf("A query %d was refused below the cap", i)
		}
	}
	if _, err := c.Write(dnsQ(pinnedHost, dnsTypeA)); err == nil {
		t.Fatalf("A query %d was sent above the cap", liveMaxOpens+2)
	}
	if sink.count() != liveMaxOpens+1 {
		t.Fatalf("%d queries reached the upstream, want %d", sink.count(), liveMaxOpens+1)
	}
	// AAAA has its own cap of the same size.
	for i := 1; i <= liveMaxOpens+1; i++ {
		if _, err := c.Write(dnsQ(pinnedHost, dnsTypeAAAA)); err != nil {
			t.Fatalf("AAAA query %d was refused below the cap", i)
		}
	}
	if _, err := c.Write(dnsQ(pinnedHost, dnsTypeAAAA)); err == nil {
		t.Fatal("an AAAA query was sent above the cap")
	}
}

// dnsFake is an in-memory DNS upstream: it records each query and answers it, so
// a real Go resolver can be driven through the guard with no socket at all.
type dnsFake struct {
	mu      sync.Mutex
	queries []string // question names that reached the upstream
	reply   []byte
}

func (f *dnsFake) Write(b []byte) (int, error) {
	name, qtype, ok := parseDNSQuery(b)
	if !ok {
		return 0, errors.New("dnsFake: not a query the guard allows")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queries = append(f.queries, name)
	qend := 12 + len(dnsName(name)) + 4
	r := append([]byte(nil), b[:2]...)
	r = append(r, 0x81, 0x80, 0, 1)
	if qtype == dnsTypeA {
		r = append(r, 0, 1)
	} else {
		r = append(r, 0, 0)
	}
	r = append(r, 0, 0, 0, 0)
	r = append(r, b[12:qend]...)
	if qtype == dnsTypeA {
		r = append(r, 0xC0, 0x0C, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 192, 0, 2, 7)
	}
	f.reply = r
	return len(b), nil
}

func (f *dnsFake) Read(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return copy(p, f.reply), nil
}
func (*dnsFake) Close() error                     { return nil }
func (*dnsFake) LocalAddr() net.Addr              { return fakeAddr{} }
func (*dnsFake) RemoteAddr() net.Addr             { return fakeAddr{} }
func (*dnsFake) SetDeadline(time.Time) error      { return nil }
func (*dnsFake) SetReadDeadline(time.Time) error  { return nil }
func (*dnsFake) SetWriteDeadline(time.Time) error { return nil }

// TestProofResolverOnlyPinnedHostResolves goes through a real Go resolver: the
// pinned name (rooted, so no search list is tried; any case; trailing dot)
// resolves, and every other name fails without any query reaching the upstream.
// Nothing here uses a socket: the upstream is an in-memory connection.
func TestProofResolverOnlyPinnedHostResolves(t *testing.T) {
	g := newDNSGuard(pinnedHost, liveDNSCeiling)
	var mu sync.Mutex
	var fakes []*dnsFake
	r := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
		return g.dial(ctx, network, address, func(context.Context, string, string) (net.Conn, error) {
			f := &dnsFake{}
			mu.Lock()
			fakes = append(fakes, f)
			mu.Unlock()
			return f, nil
		})
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, name := range []string{pinnedHost + ".", strings.ToUpper(pinnedHost) + "."} {
		addrs, err := r.LookupHost(ctx, name)
		if err != nil || len(addrs) == 0 {
			t.Fatalf("the pinned name %q did not resolve: %v", name, err != nil)
		}
	}
	allowed := g.allowedCount()
	if allowed == 0 || g.refusedCount() != 0 {
		t.Fatalf("allowed=%d refused=%d after the pinned lookups", allowed, g.refusedCount())
	}
	for _, name := range []string{"api." + pinnedHost + ".", "com.", pinnedHost + ".evil.", "example.org.", "xchatgpt.com."} {
		if _, err := r.LookupHost(ctx, name); err == nil {
			t.Fatalf("%q resolved", name)
		}
	}
	if g.refusedCount() == 0 {
		t.Fatal("the refused names were not counted")
	}
	mu.Lock()
	defer mu.Unlock()
	for _, f := range fakes {
		for _, q := range f.queries {
			if q != pinnedHost {
				t.Fatalf("a query for another name reached the upstream: %q", q)
			}
		}
	}
	if g.allowedCount() != allowed {
		t.Fatal("a refused lookup was counted as allowed")
	}
}

// TestProofWholeRunVerdict: any refused lookup fails a real run whatever the
// tests said, any lookup at all fails every other run, and a non-zero code is
// never turned into zero.
func TestProofWholeRunVerdict(t *testing.T) {
	for _, tc := range []struct {
		name            string
		code            int
		real            bool
		refused, lookup int64
		want            int
	}{
		{"clean real run", 0, true, 0, 0, 0},
		{"real run, one refused name", 0, true, 1, 0, 1},
		{"real run, tests failed", 1, true, 0, 0, 1},
		{"real run, tests failed and a refused name", 2, true, 3, 0, 2},
		{"other mode, clean", 0, false, 0, 0, 0},
		{"other mode, a lookup", 0, false, 0, 1, 1},
		{"other mode, a refused count does not matter", 0, false, 5, 0, 0},
		{"real run, lookups of the refusing counter do not matter", 0, true, 0, 9, 0},
	} {
		if got := liveWholeRunVerdict(tc.code, tc.real, tc.refused, tc.lookup); got != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, got, tc.want)
		}
	}
}

// ---- the opener wrapper ----

// stubOpener stands in for the transport. It counts the calls that reach it and
// answers from a script; a nil error is an accepted request with no stream (the
// wrapper never reads one).
type stubOpener struct {
	calls atomic.Int64
	err   func(n int64) error
}

func (s *stubOpener) Open(context.Context, []byte) (*transport.Stream, error) {
	n := s.calls.Add(1)
	if s.err == nil {
		return nil, nil
	}
	return nil, s.err(n)
}

func status(n int) error { return &transport.StatusError{Status: n} }

// proofRunCases runs the cases in order over a stub-backed runner and returns at
// the first error, as RunAll does. The proofs use it so that RunAll appears
// nowhere but in the live composition (RunLiveRunnerGate pins that).
func proofRunCases(ctx context.Context, r *tracer.Runner) ([]*tracer.Result, error) {
	var out []*tracer.Result
	for _, id := range tracer.IDs() {
		res, err := r.Run(ctx, id)
		if res != nil {
			out = append(out, res)
		}
		if err != nil {
			return out, err
		}
	}
	return out, nil
}

func TestProofCeiling(t *testing.T) {
	if liveMaxOpens < 1 || liveMaxOpens > 20 {
		t.Fatalf("the request ceiling is %d, outside 1 to 20", liveMaxOpens)
	}
	var ctr atomic.Int64
	stub := &stubOpener{}
	o := newCountingOpener(stub, 3, &ctr, nil)
	for i := 1; i <= 3; i++ {
		if _, err := o.Open(context.Background(), nil); err != nil {
			t.Fatalf("Open %d was refused below the ceiling", i)
		}
	}
	if _, err := o.Open(context.Background(), nil); !errors.Is(err, errRunStopped) {
		t.Fatal("the (ceiling+1)th Open was not refused")
	}
	if stub.calls.Load() != 3 || ctr.Load() != 3 {
		t.Fatalf("the transport saw %d calls and the counter %d, want 3 and 3: the refusal must come before the transport", stub.calls.Load(), ctr.Load())
	}
	if o.stopped() != stopCeiling {
		t.Fatal("the stop word is not ceiling")
	}
	for i := 0; i < 5; i++ {
		if _, err := o.Open(context.Background(), nil); err == nil {
			t.Fatal("an Open went through after a stop")
		}
	}
	if stub.calls.Load() != 3 {
		t.Fatal("the transport was reached after the ceiling stop")
	}
}

func TestProofCeilingHoldsUnderConcurrency(t *testing.T) {
	var ctr atomic.Int64
	stub := &stubOpener{}
	o := newCountingOpener(stub, liveMaxOpens, &ctr, nil)
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = o.Open(context.Background(), nil)
		}()
	}
	wg.Wait()
	if stub.calls.Load() != liveMaxOpens || ctr.Load() != liveMaxOpens {
		t.Fatalf("%d calls reached the transport, want exactly %d", stub.calls.Load(), liveMaxOpens)
	}
}

// TestProofProcessWideCounter: the live counter is one package-level atomic, so a
// second run in the same process starts where the first stopped.
func TestProofProcessWideCounter(t *testing.T) {
	var _ *atomic.Int64 = &liveOpens
	start := liveOpens.Load()
	stub := &stubOpener{}
	o1 := newCountingOpener(stub, start+2, &liveOpens, nil)
	o2 := newCountingOpener(stub, start+2, &liveOpens, nil)
	defer liveOpens.Store(start)
	_, _ = o1.Open(context.Background(), nil)
	_, _ = o2.Open(context.Background(), nil)
	if _, err := o1.Open(context.Background(), nil); err == nil {
		t.Fatal("a new wrapper over the same counter started from zero")
	}
}

func TestProofConsecutiveFailuresNeedTwoInARow(t *testing.T) {
	var ctr atomic.Int64
	script := []error{status(400), nil, status(400), nil, status(500)}
	stub := &stubOpener{err: func(n int64) error { return script[n-1] }}
	o := newCountingOpener(stub, 20, &ctr, nil)
	for range script {
		_, _ = o.Open(context.Background(), nil)
	}
	if o.stopped() != "" {
		t.Fatalf("stopped on %q although no two failures were consecutive", o.stopped())
	}
	stub2 := &stubOpener{err: func(int64) error { return status(500) }}
	o2 := newCountingOpener(stub2, 20, &ctr, nil)
	_, _ = o2.Open(context.Background(), nil)
	_, _ = o2.Open(context.Background(), nil)
	if o2.stopped() != stopConsecutive {
		t.Fatal("two consecutive failures did not stop the run")
	}
}

// TestProofStopRules: each rule ends the run, through the real Runner, and no
// further request reaches the transport.
func TestProofStopRules(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   func(n int64) error
		want  string
		calls int64
	}{
		{"a 403", func(int64) error { return status(403) }, stopIdentity, 1},
		{"a field naming the client", func(int64) error { return &transport.StatusError{Status: 400, Param: "client_id"} }, stopIdentity, 1},
		{"a 429", func(int64) error { return status(429) }, stopRateLimited, 1},
		{"two non-accepted in a row", func(int64) error { return status(400) }, stopConsecutive, 2},
		{"a store error (expired)", func(int64) error { return fmt.Errorf("x: %w", codexstore.ErrStoreExpired) }, stopStore, 1},
		{"a store error (invalid)", func(int64) error { return fmt.Errorf("x: %w", codexstore.ErrStoreInvalid) }, stopStore, 1},
		{"a store error (host not pinned)", func(int64) error { return codexstore.ErrHostNotPinned }, stopStore, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ctr atomic.Int64
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stub := &stubOpener{err: tc.err}
			o := newCountingOpener(stub, liveMaxOpens, &ctr, cancel)
			r, err := tracer.NewRunner(tracer.Config{Model: "synthetic-model-x1"}, o)
			if err != nil {
				t.Fatal(err)
			}
			_, runErr := proofRunCases(ctx, r)
			if runErr == nil {
				t.Fatal("the run did not end with an error")
			}
			if got := finalStop(o, runErr, ctx); got != tc.want {
				t.Fatalf("stop word %q, want %q", got, tc.want)
			}
			if stub.calls.Load() != tc.calls {
				t.Fatalf("%d requests reached the transport, want %d", stub.calls.Load(), tc.calls)
			}
			if _, err := o.Open(context.Background(), nil); err == nil || stub.calls.Load() != tc.calls {
				t.Fatal("an Open went through after the stop")
			}
		})
	}
	t.Run("a cancelled context", func(t *testing.T) {
		var ctr atomic.Int64
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		stub := &stubOpener{}
		o := newCountingOpener(stub, liveMaxOpens, &ctr, nil)
		r, _ := tracer.NewRunner(tracer.Config{Model: "synthetic-model-x1"}, o)
		_, runErr := proofRunCases(ctx, r)
		if got := finalStop(o, runErr, ctx); got != stopCancelled || stub.calls.Load() != 0 {
			t.Fatalf("stop %q after %d requests", got, stub.calls.Load())
		}
	})
	t.Run("an expired deadline", func(t *testing.T) {
		var ctr atomic.Int64
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		stub := &stubOpener{}
		o := newCountingOpener(stub, liveMaxOpens, &ctr, nil)
		r, _ := tracer.NewRunner(tracer.Config{Model: "synthetic-model-x1"}, o)
		_, runErr := proofRunCases(ctx, r)
		if got := finalStop(o, runErr, ctx); got != stopDeadline || stub.calls.Load() != 0 {
			t.Fatalf("stop %q after %d requests", got, stub.calls.Load())
		}
	})
	t.Run("a completed run is not a stop", func(t *testing.T) {
		var ctr atomic.Int64
		o := newCountingOpener(&stubOpener{}, 1, &ctr, nil)
		if got := finalStop(o, nil, context.Background()); got != "" {
			t.Fatalf("stop %q on a completed run", got)
		}
	})
}

// ---- the fixture directory ----

func TestProofFixDirRules(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(repo, "evidence"), 0o755))
	must(os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.test\n"), 0o644))
	gitTree := filepath.Join(base, "othertree")
	must(os.MkdirAll(filepath.Join(gitTree, ".git"), 0o755))
	good := filepath.Join(base, "fixtures")

	refuse := func(name, dir string) {
		t.Helper()
		if got, err := checkLiveFixDir(dir, repo); err == nil {
			t.Errorf("%s: accepted (%s)", name, filepath.Base(got))
		}
	}
	refuse("empty path", "")
	refuse("relative path", "fixtures")
	refuse("a parent element", base+"/x/../fixtures")
	refuse("a trailing separator", good+string(filepath.Separator))
	refuse("inside the repository", filepath.Join(repo, "fixtures"))
	refuse("inside a subdirectory of the repository", filepath.Join(repo, "evidence", "fixtures"))
	refuse("the repository itself", repo)
	refuse("a directory that contains the repository", base)
	refuse("inside a git working tree", filepath.Join(gitTree, "fixtures"))
	refuse("a missing parent", filepath.Join(base, "no-such", "fixtures"))
	if _, err := os.Lstat(filepath.Join(gitTree, "fixtures")); err == nil {
		t.Error("a refused directory was created")
	}

	wide := filepath.Join(base, "wide")
	must(os.Mkdir(wide, 0o755))
	must(os.Chmod(wide, 0o755))
	refuse("mode 0755", wide)
	group := filepath.Join(base, "group")
	must(os.Mkdir(group, 0o750))
	must(os.Chmod(group, 0o750))
	refuse("mode 0750", group)

	full := filepath.Join(base, "full")
	must(os.Mkdir(full, 0o700))
	must(os.WriteFile(filepath.Join(full, "left-over"), []byte("x"), 0o600))
	refuse("not empty", full)

	file := filepath.Join(base, "afile")
	must(os.WriteFile(file, []byte("x"), 0o600))
	refuse("a file", file)

	real := filepath.Join(base, "real-dir")
	must(os.Mkdir(real, 0o700))
	link := filepath.Join(base, "link")
	must(os.Symlink(real, link))
	refuse("a symbolic link", link)

	linkIn := filepath.Join(base, "link-into-repo")
	must(os.Symlink(repo, linkIn))
	refuse("a link into the repository", filepath.Join(linkIn, "fixtures"))

	got, err := checkLiveFixDir(good, repo)
	if err != nil {
		t.Fatalf("a good new directory was refused")
	}
	fi, err := os.Stat(got)
	if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		t.Fatal("the new directory is not a directory with mode 0700")
	}
	if _, err := checkLiveFixDir(good, repo); err != nil {
		t.Fatal("an existing empty 0700 directory was refused")
	}
	must(os.WriteFile(filepath.Join(good, "x"), []byte("x"), 0o600))
	refuse("the same directory once it holds a file", good)
}

func TestProofClosedList(t *testing.T) {
	for in, want := range map[string]string{"T-1": "T-1", "with reasoning item": "with reasoning item", "a/b": "other", "": "other", "x\ny": "other", strings.Repeat("a", 60): "other"} {
		if got := liveWord(in); got != want {
			t.Errorf("liveWord(%q) = %q, want %q", in, got, want)
		}
	}
	if livePath("test-output/live/2026-12-13/002111Z_tracer_record.json") == "invalid" {
		t.Error("a good archive path was rejected")
	}
	for _, bad := range []string{"/abs/test-output/live/2026-12-13/x.json", "test-output/live/2026-12-13/../x", "x/y", "test-output/live/2026-12-13/a b.json", ""} {
		if livePath(bad) != "invalid" {
			t.Errorf("livePath(%q) was accepted", bad)
		}
	}
	if liveInt(-5) != -1 || liveInt(7) != 7 || liveInt(1<<30) != 1<<20 {
		t.Error("liveInt does not clamp")
	}
	if bytes.Contains([]byte(liveRunPattern), []byte(" ")) {
		t.Error("the run pattern holds a space")
	}
}
