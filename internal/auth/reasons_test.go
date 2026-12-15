package auth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// wantReject and the two maps below repeat the client-visible sentences
// verbatim. The table test fails if the code table drifts from them, so a
// wording change needs a matching change to this file.
var wantReject = map[RejectReason]string{
	ReasonMissing:          "This request carried no credential; send a configured gateway API key in the x-api-key header or as the bearer token, or call from this machine with a bearer token of 40 or more characters.",
	ReasonUnrecognized:     "The credential was not accepted; send a configured gateway API key, or from this machine a bearer token of 40 or more characters (a short placeholder token is rejected).",
	ReasonMode2Disabled:    "Bearer-token passthrough is turned off for this gateway's current network configuration; send a configured gateway API key in the x-api-key header or as the bearer token.",
	ReasonMode2Origin:      "The request carries an Origin header, which marks it as coming from a browser page, so bearer-token passthrough is refused; send a configured gateway API key or call from a non-browser client.",
	ReasonMode2ProxyHeader: "The request carries proxy forwarding headers (Forwarded, X-Forwarded-*, X-Real-IP, Via or a similar client-address header), so bearer-token passthrough is refused; exclude this gateway address from your proxy (for example NO_PROXY=localhost,127.0.0.1) or send a configured gateway API key.",
	ReasonMode2Host:        "The Host header is not a loopback name, so bearer-token passthrough is refused; call the gateway as localhost or 127.0.0.1 with its own port from this machine, or send a configured gateway API key.",
}

var wantForbid = map[ForbidReason]string{
	ForbidPeerNotLoopback:  "This model is served from a ChatGPT login that is only available to callers on this machine, and the request did not arrive from a loopback address; call from this machine or send a configured gateway API key.",
	ForbidHostPortMismatch: "This model is served from a ChatGPT login that is only available when the request's Host port is the gateway's own listening port, and a port mapping or proxy has changed it; call the gateway on its own port or send a configured gateway API key.",
}

var wantForbidItem = map[ForbidReason]string{
	ForbidPeerNotLoopback:  "This batch item uses a ChatGPT-backed model, but the batch was created by a request that did not arrive from a loopback address; create the batch from this machine or with a configured gateway API key.",
	ForbidHostPortMismatch: "This batch item uses a ChatGPT-backed model, but the batch was created by a request whose Host port was not the gateway's own listening port; create the batch on the gateway's own port or with a configured gateway API key.",
}

// checkSentence asserts the table rules: ASCII, exactly one sentence (one
// terminal period, none followed by a space inside), at most 300 bytes.
func checkSentence(t *testing.T, label, msg string) {
	t.Helper()
	if len(msg) == 0 || len(msg) > 300 {
		t.Errorf("%s: length %d outside 1..300", label, len(msg))
	}
	for i := 0; i < len(msg); i++ {
		if msg[i] > 0x7e || msg[i] < 0x20 {
			t.Errorf("%s: non-ASCII or control byte at %d", label, i)
			break
		}
	}
	if !strings.HasSuffix(msg, ".") || strings.Contains(msg, ". ") || countSentenceDots(msg) != 1 {
		t.Errorf("%s: not exactly one sentence: %q", label, msg)
	}
}

// countSentenceDots counts periods that are not part of a dotted address (the
// fixed texts hold "127.0.0.1" inside the NO_PROXY and host examples).
func countSentenceDots(msg string) int {
	n := 0
	for i := 0; i < len(msg); i++ {
		if msg[i] != '.' {
			continue
		}
		prevDigit := i > 0 && msg[i-1] >= '0' && msg[i-1] <= '9'
		nextDigit := i+1 < len(msg) && msg[i+1] >= '0' && msg[i+1] <= '9'
		if prevDigit && nextDigit {
			continue
		}
		n++
	}
	return n
}

// TestSentenceTable is the table test of the client-visible sentences: every
// auth_reject_reason and forbid_reason has exactly one row with the expected text
// and the one-sentence shape, and no row lacks an enum value.
func TestSentenceTable(t *testing.T) {
	if got, want := len(RejectReasons()), len(wantReject); got != want {
		t.Fatalf("RejectReasons() has %d values, table has %d", got, want)
	}
	for _, r := range RejectReasons() {
		want, ok := wantReject[r]
		if !ok {
			t.Errorf("reject reason %q has no expected sentence", r)
			continue
		}
		if r.Message() != want {
			t.Errorf("reject reason %q text differs from the expected text", r)
		}
		checkSentence(t, "reject "+string(r), r.Message())
	}
	if len(rejectMessages) != len(wantReject) {
		t.Errorf("code table has %d rows, expected table has %d", len(rejectMessages), len(wantReject))
	}
	if got, want := len(ForbidReasons()), len(wantForbid); got != want {
		t.Fatalf("ForbidReasons() has %d values, table has %d", got, want)
	}
	for _, f := range ForbidReasons() {
		if f.Message() != wantForbid[f] || f.BatchItemMessage() != wantForbidItem[f] {
			t.Errorf("forbid reason %q text differs from the expected text", f)
		}
		checkSentence(t, "forbid "+string(f), f.Message())
		checkSentence(t, "forbid item "+string(f), f.BatchItemMessage())
	}
	if len(forbidMessages) != len(wantForbid) || len(forbidBatchItemMessages) != len(wantForbidItem) {
		t.Error("a forbid table has a row without an enum value")
	}
	if !strings.Contains(ReasonMode2ProxyHeader.Message(), "NO_PROXY") {
		t.Error("the proxy-header sentence must name NO_PROXY")
	}
	for _, r := range RejectReasons() {
		if r != ReasonMode2ProxyHeader && strings.Contains(r.Message(), "NO_PROXY") {
			t.Errorf("NO_PROXY is named only where it applies, not in %q", r)
		}
	}
}

// refusalReq builds, for each reason, a request that yields exactly that reason
// from a gate with keys configured and Mode 2 on (off for mode2_disabled).
func refusalCases() []struct {
	reason RejectReason
	gate   *Gate
	req    *http.Request
} {
	type c = struct {
		reason RejectReason
		gate   *Gate
		req    *http.Request
	}
	on := NewGate([]string{synthKey}, WithFailureLimiter(1000, 1000))
	off := NewGate([]string{synthKey}, WithMode2Disabled(Mode2OffNonLoopbackWithKeys), WithFailureLimiter(1000, 1000))
	return []c{
		{ReasonMissing, on, reqWith(nil)},
		{ReasonUnrecognized, on, reqWith(map[string]string{"Authorization": bearerScheme + "short"})},
		{ReasonMode2Disabled, off, mode2Req()},
		{ReasonMode2Origin, on, mode2Req(func(r *http.Request) { r.Header.Set("Origin", "http://a.example") })},
		{ReasonMode2ProxyHeader, on, mode2Req(func(r *http.Request) { r.Header.Set("Via", "1.1 p") })},
		{ReasonMode2Host, on, mode2Req(func(r *http.Request) { r.Host = "rebind.example:8080" })},
	}
}

// TestMiddlewareRefusalShape asserts, for every reason, the 401 status, error
// type, error_class, the exact text, the retry header, and that nothing reaches
// the next handler or echoes a request value.
func TestMiddlewareRefusalShape(t *testing.T) {
	for _, c := range refusalCases() {
		t.Run(string(c.reason), func(t *testing.T) {
			next := &okNext{}
			var got Rejection
			calls := 0
			h := c.gate.Middleware(next, MiddlewareOptions{OnReject: func(_ *http.Request, rej Rejection) {
				got = rej
				calls++
			}})
			c.req.Header.Set("X-Sentinel", "sentinel-header-value")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, c.req)

			if rec.Code != http.StatusUnauthorized || next.reached {
				t.Fatalf("status = %d reached=%v, want 401 and not reached", rec.Code, next.reached)
			}
			if rec.Header().Get("x-should-retry") != "false" {
				t.Errorf("x-should-retry = %q, want false", rec.Header().Get("x-should-retry"))
			}
			var body struct {
				Error struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if body.Error.Type != "authentication_error" || body.Error.Message != wantReject[c.reason] {
				t.Errorf("body = %+v, want authentication_error with the expected text", body)
			}
			if calls != 1 || got.Reason != c.reason || got.ErrorClass != "client_auth" || got.Status != 401 || got.Message != wantReject[c.reason] {
				t.Errorf("OnReject = %d calls, %+v", calls, got)
			}
			for _, leak := range []string{"sentinel-header-value", "rebind.example", synthOAuthTok} {
				if strings.Contains(rec.Body.String(), leak) {
					t.Errorf("response echoes a request value %q", leak)
				}
			}
		})
	}
}

// TestRejectionWhenLimited: the 429 from the failure limiter is not part of the
// sentence table and carries its own class; the underlying reason is still
// reported.
func TestRejectionWhenLimited(t *testing.T) {
	g := NewGate([]string{synthKey}, WithFailureLimiter(1, 0))
	var last Rejection
	h := g.Middleware(&okNext{}, MiddlewareOptions{OnReject: func(_ *http.Request, rej Rejection) { last = rej }})
	serve(h, nil)
	rec := serve(h, nil)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	if last.ErrorClass != "gateway_rate_limited" || last.Reason != ReasonMissing || last.Status != 429 {
		t.Errorf("limited rejection = %+v", last)
	}
}

// TestMiddlewareStripsInboundCredentials is the post-classification strip: the downstream request has no Authorization and no x-api-key, the
// original request is untouched, and the Result still carries no credential.
func TestMiddlewareStripsInboundCredentials(t *testing.T) {
	for name, headers := range map[string]map[string]string{
		"mode1 x-api-key": {"x-api-key": synthKey},
		"mode1 bearer":    {"Authorization": bearerScheme + synthKey},
		"mode2":           {"Authorization": bearerScheme + synthOAuthTok},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGate([]string{synthKey})
			var down http.Header
			h := g.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				down = r.Header.Clone()
				w.WriteHeader(http.StatusNoContent)
			}), MiddlewareOptions{})
			req := reqWith(headers)
			req.Header.Set("Cookie", "keep=me")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusNoContent {
				t.Fatalf("status = %d", rec.Code)
			}
			if down.Get("Authorization") != "" || down.Get("x-api-key") != "" {
				t.Errorf("downstream still carries a credential header: %v", down)
			}
			if down.Get("Cookie") != "keep=me" {
				t.Error("the strip must remove only the two credential headers")
			}
			if req.Header.Get("Authorization") == "" && req.Header.Get("x-api-key") == "" {
				t.Error("the caller's request header map must not be mutated")
			}
		})
	}
}

// TestNoRetryHelper keeps the 403 side of x-should-retry in one place.
func TestNoRetryHelper(t *testing.T) {
	h := http.Header{}
	SetNoRetry(h)
	if h.Get(HeaderShouldRetry) != NoRetryValue || NoRetryValue != "false" {
		t.Errorf("SetNoRetry produced %v", h)
	}
}
