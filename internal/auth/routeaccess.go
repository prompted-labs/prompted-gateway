package auth

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"strconv"
)

// This file is the route access decision: who may use a route that spends the
// operator's own login. It is pure: it reads the request's connection facts and
// the gate's classification and returns one value that carries no credential. Which routes it guards is the
// caller's decision (the command package names them); this package knows no
// upstream.

// RouteAccess is the outcome of the route access decision: Allowed, or the one
// ForbidReason that refused it. It is the value a batch stores at creation,
// so it holds an enum and a boolean and nothing from the request.
type RouteAccess struct {
	Allowed bool
	// Reason is "" when Allowed, else the first rule that failed.
	Reason ForbidReason
}

// DecideRouteAccess applies the route access rules to r, which must be a request that
// passed the gate (the gate's Result is read from its context).
//
//   - A request a configured key matched (Mode 1) is allowed whatever its peer or
//     Host.
//   - Anything else, including a request with no gate result (fail closed), is
//     held to the peer rule, then the port rule: the TCP peer must be loopback, and the Host port
//     must equal the listener's port. A Host with no port is refused.
//
// The order is fixed: a non-loopback peer is reported as peer_not_loopback even
// when its Host port also differs.
func DecideRouteAccess(r *http.Request) RouteAccess {
	if res, ok := ResultFromContext(r.Context()); ok && res.Authenticated && res.Mode == ModeAPIKey {
		return RouteAccess{Allowed: true}
	}
	if !peerIsLoopback(r.RemoteAddr) {
		return RouteAccess{Reason: ForbidPeerNotLoopback}
	}
	if !hostPortIsListenerPort(r) {
		return RouteAccess{Reason: ForbidHostPortMismatch}
	}
	return RouteAccess{Allowed: true}
}

// peerIsLoopback reports whether the connection's peer is a loopback IP: 127.0.0.0/8,
// ::1, or an IPv4-mapped address of the first. An unparseable peer is not loopback.
func peerIsLoopback(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return false
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return ip.Unmap().IsLoopback()
}

// hostPortIsListenerPort reports whether the request's Host carries a port equal
// to the port of the listener that accepted the connection. The listener's
// address is read from the request context (the net/http server sets it for
// every connection); with none, the answer is no (fail closed). The Host is read
// from the request's own field, never from the header map.
func hostPortIsListenerPort(r *http.Request) bool {
	la, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok || la == nil {
		return false
	}
	_, lport, err := net.SplitHostPort(la.String())
	if err != nil {
		return false
	}
	// The Host rule gives the validated port text; a Host with no port, or
	// one the rule refuses, never matches.
	hport, ok := LoopbackHostPort(r.Host)
	if !ok || hport == "" {
		return false
	}
	want, err := strconv.Atoi(lport)
	if err != nil || want <= 0 {
		return false
	}
	got, err := strconv.Atoi(hport)
	return err == nil && got == want
}

type routeAccessKey struct{}

// WithRouteAccess returns a context that carries the access decision a. Only the
// server's own code calls it, so the value cannot come from a client.
func WithRouteAccess(ctx context.Context, a RouteAccess) context.Context {
	return context.WithValue(ctx, routeAccessKey{}, a)
}

// RouteAccessFromContext returns the stored decision, if the context carries one:
// a batch item's context carries the decision made for the request that created
// its batch.
func RouteAccessFromContext(ctx context.Context) (RouteAccess, bool) {
	a, ok := ctx.Value(routeAccessKey{}).(RouteAccess)
	return a, ok
}
