package auth

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

const raPort = 9321

// raRequest builds a request with the connection facts the net/http server sets:
// the peer, the Host and the listener's local address.
func raRequest(peer, host string, res *Result) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	r.RemoteAddr, r.Host = peer, host
	ctx := context.WithValue(r.Context(), http.LocalAddrContextKey, net.Addr(&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: raPort}))
	if res != nil {
		ctx = context.WithValue(ctx, resultKey{}, *res)
	}
	return r.WithContext(ctx)
}

var (
	raMode1 = &Result{Mode: ModeAPIKey, Authenticated: true}
	raMode2 = &Result{Mode: ModeOAuthPassthrough, Authenticated: true}
)

// TestDecideRouteAccess covers the route access decision as a table: Mode 1 is
// never held to either; Mode 2 needs a loopback TCP peer (IPv4-mapped included)
// and a Host port equal to the listener's; the peer rule is reported first; anything the
// rules cannot parse is a refusal.
func TestDecideRouteAccess(t *testing.T) {
	own := "127.0.0.1:" + strconv.Itoa(raPort)
	cases := []struct {
		name string
		r    *http.Request
		want RouteAccess
	}{
		{"mode 1 remote peer", raRequest("203.0.113.9:1", "example.test", raMode1), RouteAccess{Allowed: true}},
		{"mode 2 loopback v4", raRequest("127.0.0.1:1", own, raMode2), RouteAccess{Allowed: true}},
		{"mode 2 loopback v4 other 127 address", raRequest("127.9.9.9:1", own, raMode2), RouteAccess{Allowed: true}},
		{"mode 2 loopback v6", raRequest("[::1]:1", "[::1]:"+strconv.Itoa(raPort), raMode2), RouteAccess{Allowed: true}},
		{"mode 2 mapped loopback", raRequest("[::ffff:127.0.0.1]:1", own, raMode2), RouteAccess{Allowed: true}},
		{"mode 2 localhost name", raRequest("127.0.0.1:1", "localhost:"+strconv.Itoa(raPort), raMode2), RouteAccess{Allowed: true}},
		{"mode 2 remote peer", raRequest("203.0.113.9:1", own, raMode2), RouteAccess{Reason: ForbidPeerNotLoopback}},
		{"mode 2 mapped non-loopback", raRequest("[::ffff:203.0.113.9]:1", own, raMode2), RouteAccess{Reason: ForbidPeerNotLoopback}},
		{"mode 2 unparseable peer", raRequest("not-an-address", own, raMode2), RouteAccess{Reason: ForbidPeerNotLoopback}},
		{"mode 2 empty peer", raRequest("", own, raMode2), RouteAccess{Reason: ForbidPeerNotLoopback}},
		{"mode 2 another port", raRequest("127.0.0.1:1", "127.0.0.1:"+strconv.Itoa(raPort+1), raMode2), RouteAccess{Reason: ForbidHostPortMismatch}},
		{"mode 2 portless host", raRequest("127.0.0.1:1", "127.0.0.1", raMode2), RouteAccess{Reason: ForbidHostPortMismatch}},
		{"mode 2 non-numeric port", raRequest("127.0.0.1:1", "127.0.0.1:http", raMode2), RouteAccess{Reason: ForbidHostPortMismatch}},
		{"mode 2 empty host", raRequest("127.0.0.1:1", "", raMode2), RouteAccess{Reason: ForbidHostPortMismatch}},
		{"mode 2 peer first when both fail", raRequest("203.0.113.9:1", "127.0.0.1:1", raMode2), RouteAccess{Reason: ForbidPeerNotLoopback}},
		{"no gate result fails closed (remote)", raRequest("203.0.113.9:1", own, nil), RouteAccess{Reason: ForbidPeerNotLoopback}},
		{"unauthenticated result is not mode 1", raRequest("203.0.113.9:1", own, &Result{Mode: ModeAPIKey}), RouteAccess{Reason: ForbidPeerNotLoopback}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DecideRouteAccess(tc.r); got != tc.want {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
	t.Run("no listener address fails closed", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		r.RemoteAddr, r.Host = "127.0.0.1:1", own
		r = r.WithContext(context.WithValue(r.Context(), resultKey{}, *raMode2))
		if got := DecideRouteAccess(r); got.Allowed || got.Reason != ForbidHostPortMismatch {
			t.Errorf("got %+v", got)
		}
	})
	t.Run("the Host field is read, not the header map", func(t *testing.T) {
		r := raRequest("127.0.0.1:1", "127.0.0.1:"+strconv.Itoa(raPort+1), raMode2)
		r.Header.Set("Host", own)
		if got := DecideRouteAccess(r); got.Allowed {
			t.Errorf("a Host header in the map overrode the Host field: %+v", got)
		}
	})
}

// TestRouteAccessContextRoundTrip: the stored decision is an enum and a boolean
// and survives the context unchanged; an empty context has none.
func TestRouteAccessContextRoundTrip(t *testing.T) {
	if _, ok := RouteAccessFromContext(context.Background()); ok {
		t.Fatal("an empty context carries a decision")
	}
	for _, a := range []RouteAccess{{Allowed: true}, {Reason: ForbidPeerNotLoopback}, {Reason: ForbidHostPortMismatch}} {
		got, ok := RouteAccessFromContext(WithRouteAccess(context.Background(), a))
		if !ok || got != a {
			t.Errorf("round trip of %+v gave %+v, %v", a, got, ok)
		}
	}
}
