package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// Synthetic, non-secret test fixtures. No real credential values appear anywhere
// in this package's tests.
const (
	synthKey       = "synthetic-operator-key-0001" // gitleaks:allow
	synthKeyAltLen = "synthetic-operator-key-9999" // same length, different value (gitleaks:allow)
	synthOAuthTok  = "sk-ant-oat01-SYNTHETIC-oauth-token-value-not-real-000000"
	synthOpaqueTok = "AbCdEf0123456789AbCdEf0123456789AbCdEf01" // 40 opaque chars, no oat prefix
)

// reqWith builds a request the way Claude Code calls a local gateway: a loopback
// Host, so a Mode 2 request passes the Host check unless a test changes it.
func reqWith(headers map[string]string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	r.Host = "localhost:8080"
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	return r
}

func TestMode1AcceptsBothHeaderForms(t *testing.T) {
	g := NewGate([]string{synthKey})

	cases := []struct {
		name    string
		headers map[string]string
	}{
		{"x-api-key", map[string]string{"x-api-key": synthKey}},
		{"authorization-bearer", map[string]string{"Authorization": "Bearer " + synthKey}},
		{"bearer-mixed-case-scheme", map[string]string{"Authorization": "bEaReR " + synthKey}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := g.Authenticate(reqWith(tc.headers))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !res.Authenticated || res.Mode != ModeAPIKey {
				t.Fatalf("got %+v, want authenticated ModeAPIKey", res)
			}
		})
	}
}

func TestMode1RejectsWrongKey(t *testing.T) {
	g := NewGate([]string{synthKey})

	// A wrong key of the SAME length as a configured key, presented via x-api-key
	// so it is not eligible for the Mode-2 Bearer shape-check: it must reject.
	res, err := g.Authenticate(reqWith(map[string]string{"x-api-key": synthKeyAltLen}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Authenticated {
		t.Fatalf("wrong key was accepted: %+v", res)
	}
	if res.Mode != ModeUnknown {
		t.Errorf("mode = %v, want ModeUnknown", res.Mode)
	}
}

// TestMode1ConstantTimeComparePath asserts the accept/reject decision matches a
// real byte comparison and that a same-length near-miss key (the constant-time
// path's worst case) rejects. subtle.ConstantTimeCompare backs matchAPIKey.
func TestMode1ConstantTimeComparePath(t *testing.T) {
	g := NewGate([]string{synthKey, synthKeyAltLen})

	if !g.matchAPIKey(synthKey, "") {
		t.Error("configured key via x-api-key should match")
	}
	if !g.matchAPIKey("", synthKeyAltLen) {
		t.Error("second configured key via bearer should match")
	}
	if g.matchAPIKey("synthetic-operator-key-000X", "") { // same length, one char off
		t.Error("same-length near-miss must not match")
	}
	if g.matchAPIKey("", "") {
		t.Error("empty presented values must not match")
	}
}

func TestMode1DisabledWhenNoKeysConfigured(t *testing.T) {
	g := NewGate(nil)
	// With no operator keys, a short non-opaque bearer cannot pass Mode 1 nor the
	// Mode-2 shape-check: it must fail.
	res, _ := g.Authenticate(reqWith(map[string]string{"x-api-key": "short"}))
	if res.Authenticated {
		t.Fatalf("no keys configured but request authenticated: %+v", res)
	}
}

func TestMode2ShapeAccept(t *testing.T) {
	g := NewGate([]string{synthKey}) // Mode 1 configured; Mode-2 token must not match it

	cases := []struct {
		name  string
		token string
	}{
		{"oat-prefixed", synthOAuthTok},
		{"opaque-plausible-length", synthOpaqueTok},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := g.Authenticate(reqWith(map[string]string{"Authorization": "Bearer " + tc.token}))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !res.Authenticated || res.Mode != ModeOAuthPassthrough {
				t.Fatalf("got %+v, want authenticated ModeOAuthPassthrough", res)
			}
		})
	}
}

func TestMode2ShapeRejectsTooShort(t *testing.T) {
	g := NewGate(nil)
	// Below minOpaqueTokenLen and without the oat prefix: not a Mode-2 candidate.
	res, _ := g.Authenticate(reqWith(map[string]string{"Authorization": "Bearer short-bearer"}))
	if res.Authenticated {
		t.Fatalf("too-short bearer accepted as Mode 2: %+v", res)
	}
}

func TestNoCredentialIsUnauthenticated(t *testing.T) {
	g := NewGate([]string{synthKey})
	res, err := g.Authenticate(reqWith(nil))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Authenticated || res.Mode != ModeUnknown {
		t.Fatalf("empty request should be unauthenticated ModeUnknown, got %+v", res)
	}
}

func TestNewGateFromEnvParsesCommaList(t *testing.T) {
	t.Setenv(EnvAPIKeys, " "+synthKey+" , "+synthKeyAltLen+" ,")
	g := NewGateFromEnv()
	if len(g.apiKeys) != 2 {
		t.Fatalf("parsed %d keys, want 2 (blank entries dropped, whitespace trimmed)", len(g.apiKeys))
	}
	res, _ := g.Authenticate(reqWith(map[string]string{"x-api-key": synthKeyAltLen}))
	if !res.Authenticated {
		t.Error("second env key should authenticate")
	}
}

func TestParseBearer(t *testing.T) {
	cases := map[string]string{
		"Bearer abc":  "abc",
		"bearer abc":  "abc",
		"BEARER  abc": "abc",
		"Basic abc":   "",
		"":            "",
		"Bearer":      "",
	}
	for in, want := range cases {
		if got := parseBearer(in); got != want {
			t.Errorf("parseBearer(%q) = %q, want %q", in, got, want)
		}
	}
}
