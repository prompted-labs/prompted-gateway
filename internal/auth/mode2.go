package auth

import (
	"net/http"
	"net/netip"
	"strings"
)

// This file holds the three request-shape checks a Mode 2 request must pass in
// addition to the Mode 2 bearer shape: the Origin check, the forwarded-header
// check and the Host check.
//
// Mode 2 is exposure reduction, not authentication: these checks close
// browser-driven DNS rebinding and cross-origin use and refuse relayed
// requests. They do not stop a non-browser client that sets Host itself.

// hostAllowed is the Host check, over r.Host unmodified (never read the Host
// header map: net/http removes it). Accepted: "localhost" (ASCII
// case-insensitive), a canonical dotted-quad in 127.0.0.0/8, or "[::1]", each
// with an optional port of 1 to 5 ASCII digits whose value is at most 65535.
// Everything else is refused: empty host, trailing dot, subdomains, short,
// octal, hex and integer IPv4 forms, IPv4-mapped and zoned IPv6, unbracketed
// IPv6, an empty port, and a second colon.
func hostAllowed(h string) bool {
	_, ok := splitLoopbackHost(h)
	return ok
}

// LoopbackHostPort applies the Host rule to a request's Host value. ok is
// false when the host is refused. When ok, port is the validated port text, or
// "" when the Host carries no port. The ChatGPT route authorization compares
// this port with the listener's own.
func LoopbackHostPort(h string) (port string, ok bool) {
	return splitLoopbackHost(h)
}

func splitLoopbackHost(h string) (port string, ok bool) {
	if h == "" {
		return "", false
	}
	var host string
	hasPort := false
	if h[0] == '[' {
		i := strings.IndexByte(h, ']')
		if i < 0 {
			return "", false
		}
		host = h[1:i]
		if rest := h[i+1:]; rest != "" {
			if rest[0] != ':' {
				return "", false
			}
			hasPort, port = true, rest[1:]
		}
		if host != "::1" {
			return "", false
		}
	} else {
		if strings.Count(h, ":") > 1 {
			return "", false
		}
		if i := strings.IndexByte(h, ':'); i >= 0 {
			host, port, hasPort = h[:i], h[i+1:], true
		} else {
			host = h
		}
		if !asciiEqualFoldLocalhost(host) {
			a, err := netip.ParseAddr(host)
			if err != nil || !a.Is4() || !a.IsLoopback() || a.String() != host {
				return "", false
			}
		}
	}
	if hasPort {
		if len(port) < 1 || len(port) > 5 {
			return "", false
		}
		n := 0
		for i := 0; i < len(port); i++ {
			c := port[i]
			if c < '0' || c > '9' {
				return "", false
			}
			n = n*10 + int(c-'0')
		}
		if n > 65535 {
			return "", false
		}
	}
	return port, true
}

// asciiEqualFoldLocalhost compares s with "localhost" one ASCII byte at a time.
// It never uses strings.EqualFold, which folds U+017F to "s" and would admit a
// non-ASCII lookalike.
func asciiEqualFoldLocalhost(s string) bool {
	const want = "localhost"
	if len(s) != len(want) {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != want[i] {
			return false
		}
	}
	return true
}

// originFallbackEnabled is the Origin fallback switch. It is a code constant,
// default false: set it to true only if a known Claude Code version is shown to
// send an Origin header on its own requests. It is deliberately not an
// environment variable or configuration, so the env surface stays closed.
const originFallbackEnabled = false

// originRefused is the Origin check. By default any Origin header, even an empty
// one, "null", or a duplicate, counts as present. With the fallback switched
// on, exactly one Origin whose value is a loopback http origin is tolerated.
func originRefused(h http.Header, fallback bool) bool {
	vals := h["Origin"]
	if len(vals) == 0 {
		return false
	}
	if fallback && len(vals) == 1 && loopbackHTTPOrigin(vals[0]) {
		return false
	}
	return true
}

// loopbackHTTPOrigin reports whether v is exactly "http://" followed by a host
// that passes hostAllowed, with no userinfo, path, query or fragment.
func loopbackHTTPOrigin(v string) bool {
	const scheme = "http://"
	if len(v) <= len(scheme) || v[:len(scheme)] != scheme {
		return false
	}
	rest := v[len(scheme):]
	if strings.ContainsAny(rest, "@/?#") {
		return false
	}
	return hostAllowed(rest)
}

// proxyHeaderNames is the closed set of forwarding headers: ten exact names,
// matched on the canonical key, plus the "X-Forwarded-" prefix. Add a name only
// as a deliberate security change.
var proxyHeaderNames = func() map[string]bool {
	m := map[string]bool{}
	for _, n := range []string{
		"Forwarded", "Forwarded-For", "Via", "X-Real-Ip", "X-Client-Ip",
		"X-Cluster-Client-Ip", "True-Client-Ip", "Cf-Connecting-Ip",
		"Fastly-Client-Ip", "X-Original-Forwarded-For",
	} {
		m[http.CanonicalHeaderKey(n)] = true
	}
	return m
}()

// proxyHeaderPrefix is the forwarding-header prefix class, in canonical form.
const proxyHeaderPrefix = "X-Forwarded-"

// hasProxyHeader reports whether any header key is in the forwarding-header
// set. Presence counts even with an empty value; the key is compared in
// canonical form, which net/http has already applied to every incoming key.
func hasProxyHeader(h http.Header) bool {
	for k := range h {
		ck := http.CanonicalHeaderKey(k)
		if proxyHeaderNames[ck] || strings.HasPrefix(ck, proxyHeaderPrefix) {
			return true
		}
	}
	return false
}
