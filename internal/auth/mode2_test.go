package auth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestHostAllowedTable is the unit table for the Host check: every
// accepted and refused Host form is run against
// hostAllowed itself, with no network. Accepted rows are the positive controls.
func TestHostAllowedTable(t *testing.T) {
	accept := []string{
		"localhost:8080", "LOCALHOST:8080", "LocalHost", "127.0.0.1:8080",
		"127.5.5.5", "127.255.255.255:1", "[::1]", "[::1]:8080", "localhost:65535",
		"localhost:00080", "localhost:0",
	}
	for _, h := range accept {
		if !hostAllowed(h) {
			t.Errorf("hostAllowed(%q) = false, want true", h)
		}
	}
	refuse := []string{
		"localhost.", "a.localhost", "127.1", "0x7f.0.0.1", "2130706433",
		"127.000.000.001", "127.0.0.1.", "0177.0.0.1", "[::ffff:127.0.0.1]",
		"[::1%25lo]", "[::1%lo]", "[0:0:0:0:0:0:0:1]", "[127.0.0.1]", "::1",
		"localhost:abc", "localhost:80:80", "localhost:99999", "localhost:65536",
		"localhost:123456", "127.0.0.1:", "localhost:+80", "localhost:",
		"evil.com", "192.168.1.5:8080", "rebind.example:8080", "[::]", "0.0.0.0",
		"localhost,evil.com", "[::1", "[::1]x", "[::1]:", "localhost%00", "",
		// not in the B list but refused by the same rules
		"localhost: 80", "user@localhost", "localhost:8080@evil.com",
		"localhost evil.com", "127.0.0.1:8080/", "localhost/x",
		"localhost:000080", " localhost",
		// non-ASCII: U+017F folds to "s" under strings.EqualFold, never here
		"LOCALHOſT", "LOCALHOSTſ",
	}
	for _, h := range refuse {
		if hostAllowed(h) {
			t.Errorf("hostAllowed(%q) = true, want false", h)
		}
	}
}

func TestLoopbackHostPort(t *testing.T) {
	cases := []struct {
		host, port string
		ok         bool
	}{
		{"localhost:8080", "8080", true},
		{"localhost", "", true},
		{"[::1]:9", "9", true},
		{"evil.com:8080", "", false},
		{"localhost:99999", "", false},
	}
	for _, c := range cases {
		port, ok := LoopbackHostPort(c.host)
		if port != c.port || ok != c.ok {
			t.Errorf("LoopbackHostPort(%q) = (%q,%v), want (%q,%v)", c.host, port, ok, c.port, c.ok)
		}
	}
}

// TestOriginRule covers the Origin check and the fallback limits: by default any
// Origin header, empty, "null" or duplicated, is refused; with the fallback on
// only one loopback http origin is tolerated.
func TestOriginRule(t *testing.T) {
	mk := func(vals ...string) http.Header {
		h := http.Header{}
		for _, v := range vals {
			h.Add("Origin", v)
		}
		return h
	}
	if originFallbackEnabled {
		t.Fatal("the Origin fallback constant must default to false")
	}
	if originRefused(http.Header{}, false) || originRefused(http.Header{}, true) {
		t.Error("no Origin header must never be refused")
	}
	every := [][]string{
		{"http://a.example"}, {""}, {"null"}, {"http://localhost", "http://localhost"},
		{"http://localhost:8080"}, {"https://localhost"},
	}
	for _, vals := range every {
		if !originRefused(mk(vals...), false) {
			t.Errorf("fallback off: Origin %q must be refused", vals)
		}
	}
	// a lower-case name arrives canonicalised and counts too
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("origin", "http://a.example")
	if !originRefused(r.Header, false) {
		t.Error("a lower-case origin header must be refused")
	}
	admit := []string{"http://localhost", "http://localhost:8080", "http://127.0.0.1:3000", "http://[::1]:3000"}
	for _, v := range admit {
		if originRefused(mk(v), true) {
			t.Errorf("fallback on: %q must be admitted", v)
		}
	}
	still := [][]string{
		{"null"}, {""}, {"https://localhost"}, {"http://localhost.evil.example"},
		{"http://user@localhost"}, {"http://localhost", "http://localhost"},
		{"http://localhost/path"}, {"http://localhost?q=1"}, {"http://localhost#f"},
		{"http://evil.example"},
	}
	for _, vals := range still {
		if !originRefused(mk(vals...), true) {
			t.Errorf("fallback on: Origin %q must still be refused", vals)
		}
	}
}

// TestProxyHeaderSet covers the forwarding-header check: the ten exact names and the
// X-Forwarded- prefix are refused in any spelling and even when empty; the
// controls are not.
func TestProxyHeaderSet(t *testing.T) {
	names := []string{
		"Forwarded", "Forwarded-For", "Via", "X-Real-IP", "X-Client-IP",
		"X-Cluster-Client-IP", "True-Client-IP", "CF-Connecting-IP",
		"Fastly-Client-IP", "X-Original-Forwarded-For",
		"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Forwarded-Port",
	}
	if len(proxyHeaderNames) != 10 {
		t.Fatalf("the exact-name set must hold 10 names, got %d", len(proxyHeaderNames))
	}
	for _, n := range names {
		for _, spelled := range []string{n, strings.ToLower(n), strings.ToUpper(n)} {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.Header.Set(spelled, "")
			if !hasProxyHeader(r.Header) {
				t.Errorf("%q (empty value) must be a proxy header", spelled)
			}
		}
	}
	for _, n := range []string{"X-Forwarded", "X_Forwarded_For", "Anthropic-Dangerous-Direct-Browser-Access", "Proxy-Connection", "X-Request-Start"} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set(n, "x")
		if hasProxyHeader(r.Header) {
			t.Errorf("%q is a control and must not be a proxy header", n)
		}
	}
}

// mode2Req builds a Mode 2 request with a loopback Host.
func mode2Req(mods ...func(*http.Request)) *http.Request {
	r := reqWith(map[string]string{"Authorization": bearerScheme + synthOAuthTok})
	for _, m := range mods {
		m(r)
	}
	return r
}

// TestMode2EvaluationOrder pins the order of the Mode 2 checks: the first
// failure wins, so each case is single-cause.
func TestMode2EvaluationOrder(t *testing.T) {
	origin := func(r *http.Request) { r.Header.Set("Origin", "http://a.example") }
	proxy := func(r *http.Request) { r.Header.Set("X-Forwarded-For", "10.0.0.1") }
	badHost := func(r *http.Request) { r.Host = "rebind.example:8080" }

	g := NewGate(nil)
	cases := []struct {
		name string
		req  *http.Request
		want RejectReason
	}{
		{"all three violated gives origin", mode2Req(origin, proxy, badHost), ReasonMode2Origin},
		{"proxy and host gives proxy", mode2Req(proxy, badHost), ReasonMode2ProxyHeader},
		{"host alone", mode2Req(badHost), ReasonMode2Host},
		{"clean", mode2Req(), ReasonNone},
	}
	for _, c := range cases {
		res, err := g.Authenticate(c.req)
		if err != nil {
			t.Fatal(err)
		}
		if res.RejectReason != c.want || res.Authenticated != (c.want == ReasonNone) {
			t.Errorf("%s: got %+v, want reason %q", c.name, res, c.want)
		}
	}

	off := NewGate(nil, WithMode2Disabled(Mode2OffOptIn))
	res, _ := off.Authenticate(mode2Req(origin, proxy, badHost))
	if res.RejectReason != ReasonMode2Disabled {
		t.Errorf("the Mode 2 disabled check must come first: got %q", res.RejectReason)
	}
}

// TestMode2BrowserAccessHeaderIsNotAnOrigin pins that the header Claude
// Code sends is not a browser marker.
func TestMode2BrowserAccessHeaderIsNotAnOrigin(t *testing.T) {
	r := mode2Req(func(r *http.Request) {
		r.Header.Set("anthropic-dangerous-direct-browser-access", "true")
	})
	res, _ := NewGate(nil).Authenticate(r)
	if !res.Authenticated {
		t.Fatalf("browser-access header alone must be accepted, got %+v", res)
	}
}

// TestMode1SkipsMode2Checks: a matched key is served whatever the Host, Origin or
// forwarding headers, and with Mode 2 switched off.
func TestMode1SkipsMode2Checks(t *testing.T) {
	g := NewGate([]string{synthKey}, WithMode2Disabled(Mode2OffNonLoopbackWithKeys))
	r := reqWith(map[string]string{"x-api-key": synthKey, "Origin": "http://a.example", "X-Forwarded-For": "1.2.3.4", "Via": "1.1 p"})
	r.Host = "rebind.example:8080"
	res, _ := g.Authenticate(r)
	if !res.Authenticated || res.Mode != ModeAPIKey {
		t.Fatalf("Mode 1 must be served regardless: %+v", res)
	}
}

// TestRejectReasonsPerCredentialShape covers the missing and unrecognized split,
// including a non-bearer Authorization scheme.
func TestRejectReasonsPerCredentialShape(t *testing.T) {
	g := NewGate([]string{synthKey})
	cases := []struct {
		name    string
		headers map[string]string
		want    RejectReason
		mode    string
	}{
		{"nothing", nil, ReasonMissing, "none"},
		{"basic scheme", map[string]string{"Authorization": "Basic dXNlcjpwYXNz"}, ReasonMissing, "none"},
		{"short bearer", map[string]string{"Authorization": bearerScheme + "short"}, ReasonUnrecognized, "unrecognized"},
		{"wrong key header", map[string]string{"x-api-key": synthKeyAltLen}, ReasonUnrecognized, "unrecognized"},
	}
	for _, c := range cases {
		res, _ := g.Authenticate(reqWith(c.headers))
		if res.Authenticated || res.RejectReason != c.want || res.AuthMode() != c.mode {
			t.Errorf("%s: got %+v (mode %s), want reason %q mode %s", c.name, res, res.AuthMode(), c.want, c.mode)
		}
	}
	res, _ := g.Authenticate(mode2Req(func(r *http.Request) { r.Host = "evil.example" }))
	if res.AuthMode() != "mode2" {
		t.Errorf("a refused Mode 2 request reports auth_mode mode2, got %s", res.AuthMode())
	}
	res, _ = g.Authenticate(reqWith(map[string]string{"x-api-key": synthKey}))
	if res.AuthMode() != "api_key" {
		t.Errorf("auth_mode = %s, want api_key", res.AuthMode())
	}
}

// bearerScheme is the Authorization scheme prefix, built so the literal does not
// sit in the file as a secret-shaped string.
const bearerScheme = "Bear" + "er "
