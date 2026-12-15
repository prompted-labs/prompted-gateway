//go:build live

package livetracer

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// The permissive resolver of the live invocation. It wraps the real DNS
// connection of the process and inspects every message before it is sent:
//
//   - UDP only: a request for any other network is refused and counted;
//   - exactly one question per message, in plain (uncompressed) labels, with no
//     answer or authority records, and at most one additional record that is an
//     EDNS option record with an empty option list, the whole message consumed
//     exactly;
//   - the question name, lowercased, equals the pinned host exactly (never by
//     suffix, prefix or substring), the class is IN, the type is A or AAAA;
//   - the allowed queries for the pinned host are capped (the DNS-layer ceiling).
//
// Anything else is not sent, is counted (per name where the name could be read) and
// returns an error. The resolver is not the destination control by itself: the URL
// constant and the authorizer pin the destination, and the connection completes
// only after the TLS handshake verifies a certificate for the pinned name.

// pinnedHost is the one name the live run may ask for, assembled at run time.
var pinnedHost = strings.Join([]string{"chatgpt", "com"}, ".")

// liveDNSCeiling is the DNS-layer ceiling, a second limit behind the opener
// wrapper: at most this many A queries and this many AAAA queries for the pinned
// host are ever sent, so the connection number liveMaxOpens+2 cannot form even
// if the opener wrapper were bypassed. Wire requests are then bounded at
// liveMaxOpens+1.
const liveDNSCeiling = liveMaxOpens + 1

// DNS wire constants.
const (
	dnsTypeA    = 1
	dnsTypeAAAA = 28
	dnsTypeOPT  = 41
	dnsClassIN  = 1
	dnsMaxQuery = 512
	dnsMaxName  = 253
)

// liveDNSDial is the real DNS dialer the permissive resolver wraps. It is a package
// variable only so the offline proofs can replace it with an in-memory or loopback
// upstream; nothing in the live invocation assigns it.
var liveDNSDial = liveDialDNS

// liveDialDNS opens the connection to the nameserver the process resolver chose.
// It is the one place in the package that dials, and it dials the nameserver the
// resolver names, never a host of the run.
func liveDialDNS(ctx context.Context, network, address string) (net.Conn, error) {
	return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, address)
}

// dnsGuard counts and limits the lookups of one process.
type dnsGuard struct {
	pinned  string
	ceiling int64

	allowedA, allowedAAAA, refused atomic.Int64

	mu    sync.Mutex
	names map[string]int // refused lookups by name (lower case); never printed
}

func newDNSGuard(pinned string, ceiling int64) *dnsGuard {
	return &dnsGuard{pinned: pinned, ceiling: ceiling, names: map[string]int{}}
}

// liveDNS is the process-wide guard of the live invocation.
var liveDNS = newDNSGuard(pinnedHost, liveDNSCeiling)

// allowedCount is the number of lookups sent for the pinned host.
func (g *dnsGuard) allowedCount() int64 { return g.allowedA.Load() + g.allowedAAAA.Load() }

// refusedCount is the number of lookups and connections refused.
func (g *dnsGuard) refusedCount() int64 { return g.refused.Load() }

// refuse counts one refusal, per name when the name is known.
func (g *dnsGuard) refuse(name string) {
	g.refused.Add(1)
	g.mu.Lock()
	g.names[name]++
	g.mu.Unlock()
}

// refusedFor returns the refusals counted for one name.
func (g *dnsGuard) refusedFor(name string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.names[name]
}

// liveResolverDial is the Dial function of the permissive resolver.
func liveResolverDial(ctx context.Context, network, address string) (net.Conn, error) {
	return liveDNS.dial(ctx, network, address, liveDNSDial)
}

// errDNSRefused is the fixed error of every refusal.
var errDNSRefused = errors.New("dns: the lookup is not allowed")

// dial opens the upstream connection through up and wraps it. Only UDP networks
// are accepted: a stream connection could carry several pipelined questions.
func (g *dnsGuard) dial(ctx context.Context, network, address string, up func(context.Context, string, string) (net.Conn, error)) (net.Conn, error) {
	switch network {
	case "udp", "udp4", "udp6":
	default:
		g.refuse("")
		return nil, errDNSRefused
	}
	c, err := up(ctx, network, address)
	if err != nil {
		return nil, err
	}
	return &guardConn{Conn: c, g: g}, nil
}

// guardConn inspects each message written to the DNS upstream. It also satisfies
// net.PacketConn, because the Go resolver frames a UDP exchange as a datagram only
// when the connection it is handed is one.
type guardConn struct {
	net.Conn
	g *dnsGuard
}

// Write sends one DNS message if, and only if, it is a plain question for the
// pinned host of type A or AAAA within the cap.
func (c *guardConn) Write(b []byte) (int, error) {
	name, qtype, ok := parseDNSQuery(b)
	if !ok {
		c.g.refuse(name)
		return 0, errDNSRefused
	}
	if name != c.g.pinned {
		c.g.refuse(name)
		return 0, errDNSRefused
	}
	var ctr *atomic.Int64
	switch qtype {
	case dnsTypeA:
		ctr = &c.g.allowedA
	case dnsTypeAAAA:
		ctr = &c.g.allowedAAAA
	default:
		c.g.refuse(name)
		return 0, errDNSRefused
	}
	for {
		cur := ctr.Load()
		if cur >= c.g.ceiling {
			c.g.refuse(name)
			return 0, errDNSRefused
		}
		if ctr.CompareAndSwap(cur, cur+1) {
			break
		}
	}
	return c.Conn.Write(b)
}

// ReadFrom and WriteTo make guardConn a net.PacketConn. The resolver uses Read and
// Write on the connection it dialled; WriteTo is never allowed.
func (c *guardConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n, err := c.Conn.Read(p)
	return n, c.Conn.RemoteAddr(), err
}

func (c *guardConn) WriteTo([]byte, net.Addr) (int, error) {
	c.g.refuse("")
	return 0, errDNSRefused
}

func be16(b []byte) int { return int(b[0])<<8 | int(b[1]) }

// parseDNSQuery reads one outgoing DNS message. ok is true only for a message the
// guard understands completely: a query (not a response), opcode 0, one question
// in uncompressed labels, class IN, no answer or authority records, and either no
// additional record or exactly one well-formed EDNS option record with an empty
// option list, with every byte of the message accounted for. name is the
// lower-cased question name when it could be read (also on a refusal, for the
// per-name count).
func parseDNSQuery(b []byte) (name string, qtype int, ok bool) {
	if len(b) < 12 || len(b) > dnsMaxQuery {
		return "", 0, false
	}
	flags := be16(b[2:4])
	if flags&0x8000 != 0 || flags&0x7800 != 0 {
		return "", 0, false
	}
	qd, an, ns, ar := be16(b[4:6]), be16(b[6:8]), be16(b[8:10]), be16(b[10:12])
	i := 12
	var labels []string
	total := 0
	for {
		if i >= len(b) {
			return "", 0, false
		}
		l := int(b[i])
		i++
		if l == 0 {
			break
		}
		if l&0xC0 != 0 || l > 63 || i+l > len(b) {
			return "", 0, false
		}
		for _, ch := range b[i : i+l] {
			if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '-' || ch == '_') {
				return "", 0, false
			}
		}
		total += l + 1
		if total > dnsMaxName {
			return "", 0, false
		}
		labels = append(labels, string(b[i:i+l]))
		i += l
	}
	name = strings.ToLower(strings.Join(labels, "."))
	if i+4 > len(b) {
		return name, 0, false
	}
	qtype, qclass := be16(b[i:i+2]), be16(b[i+2:i+4])
	i += 4
	if qd != 1 || an != 0 || ns != 0 || ar > 1 || qclass != dnsClassIN {
		return name, qtype, false
	}
	if ar == 1 {
		// root name, type OPT, udp size, ext rcode and flags, rdlength, rdata.
		if i+11 > len(b) || b[i] != 0 || be16(b[i+1:i+3]) != dnsTypeOPT {
			return name, qtype, false
		}
		rdlen := be16(b[i+9 : i+11])
		i += 11
		// The option list must be empty: nothing rides in the record data.
		if rdlen != 0 || i != len(b) {
			return name, qtype, false
		}
		return name, qtype, true
	}
	if i != len(b) {
		return name, qtype, false
	}
	return name, qtype, true
}
