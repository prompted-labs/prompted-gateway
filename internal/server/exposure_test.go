package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/auth"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// This file covers the Mode 2 exposure rules (Host, Origin and forwarding-header
// refusals, the opt-in switch and the non-loopback rule), the no-CORS test, the
// body caps and the read deadline. Requests go over a real loopback listener as
// raw TCP, because httptest.NewRequest bypasses the stdlib request parser that
// several of the Host cases depend on.

// synthMode2Token is a synthetic Mode 2 shaped bearer (not a credential).
const synthMode2Token = "sk-ant-" + "oat01-SYNTHETIC-mode2-token-value-not-real-000000"

// countingStub is a stub that counts Open calls (stubUpstream.Calls) and fails
// each with a typed error, so a refusal can prove zero upstream calls.
func countingStub() *stubUpstream {
	return stubOf(failOpen(upstream.MsgOllamaUnreachable, "localhost:11434"))
}

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// liveServer is a running gateway on a loopback listener.
type liveServer struct {
	addr string
	up   *stubUpstream
	logs *syncBuffer
}

// startLive serves a real handler chain on 127.0.0.1:0. The failure limiter and
// the request limiter are opened wide so a table of refusals is not answered 429.
func startLive(t *testing.T, keys []string, mode2 auth.Exposure, tweak func(*Config)) *liveServer {
	t.Helper()
	up := countingStub()
	logs := &syncBuffer{}
	opts := append(mode2.GateOptions(), auth.WithFailureLimiter(1e6, 1e6))
	cfg := baseConfig(t, up)
	cfg.Addr = "127.0.0.1:0"
	cfg.Gate = auth.NewGate(keys, opts...)
	cfg.Logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	cfg.RequestsPerMinute = -1
	if tweak != nil {
		tweak(&cfg)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hs := &http.Server{Handler: New(cfg).Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = hs.Serve(ln) }()
	t.Cleanup(func() { _ = hs.Close() })
	return &liveServer{addr: ln.Addr().String(), up: up, logs: logs}
}

// bothModes is the default exposure: loopback bind, Mode 2 on.
func bothModes() auth.Exposure {
	ex, _ := auth.EvaluateExposure(auth.ExposureInput{ListenAddr: "127.0.0.1:8080"})
	return ex
}

type rawResp struct {
	status int
	header http.Header
	body   string
}

// errMessage decodes the envelope's error.message ("" when not an envelope).
func (r rawResp) errMessage() string {
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal([]byte(r.body), &e)
	return e.Error.Message
}

// rawDo writes req verbatim and reads one response.
func rawDo(t *testing.T, addr, req string) rawResp {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(c, req); err != nil {
		t.Fatalf("write: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("read response for %q: %v", firstLine(req), err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return rawResp{status: resp.StatusCode, header: resp.Header, body: string(b)}
}

func firstLine(s string) string {
	if i := strings.Index(s, "\r\n"); i >= 0 {
		return s[:i]
	}
	return s
}

// route is one authenticated route.
type route struct{ method, path string }

func (r route) String() string { return r.method + " " + r.path }

var authRoutes = []route{
	{"POST", "/v1/messages"},
	{"POST", "/v1/messages/count_tokens"},
	{"GET", "/v1/models"},
	{"POST", "/v1/messages/batches"},
	{"GET", "/v1/messages/batches"},
	{"GET", "/v1/messages/batches/msgbatch_synthetic"},
	{"GET", "/v1/messages/batches/msgbatch_synthetic/results"},
	{"POST", "/v1/messages/batches/msgbatch_synthetic/cancel"},
}

// reqSpec describes one raw request. hostLine, when set, replaces the Host
// header line verbatim (without the CRLF); noHost omits it.
type reqSpec struct {
	rt        route
	host      string
	hostLine  string
	noHost    bool
	http10    bool
	absPrefix string   // absolute-form target prefix, for example "http://localhost"
	headers   []string // extra header lines, each "Name: value"
	auth      string   // "mode2" (default), "key", or "none"
	key       string
}

func (s reqSpec) build() string {
	target := s.rt.path
	if s.absPrefix != "" {
		target = s.absPrefix + s.rt.path
	}
	proto := "HTTP/1.1"
	if s.http10 {
		proto = "HTTP/1.0"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s %s\r\n", s.rt.method, target, proto)
	switch {
	case s.noHost:
	case s.hostLine != "":
		b.WriteString(s.hostLine + "\r\n")
	default:
		b.WriteString("Host: " + s.host + "\r\n")
	}
	switch s.auth {
	case "key":
		b.WriteString("x-api-key: " + s.key + "\r\n")
	case "none":
	default:
		b.WriteString("Authorization: " + bearerScheme + synthMode2Token + "\r\n")
	}
	for _, h := range s.headers {
		b.WriteString(h + "\r\n")
	}
	body := ""
	if s.rt.method == "POST" {
		body = "{}"
		b.WriteString("Content-Type: application/json\r\n")
		fmt.Fprintf(&b, "Content-Length: %d\r\n", len(body))
	}
	b.WriteString("Connection: close\r\n\r\n")
	b.WriteString(body)
	return b.String()
}

const (
	loopbackHost = "localhost:8080"
	testKey      = "key-for-live-exposure-tests-0123456789abcdef" // gitleaks:allow
)

// served reports whether the request reached a route handler: the gateway's own
// middleware stamped a request-id (a stdlib 400 never carries one) and the
// response is not an auth refusal or a limiter answer. A route's own validation
// error (an empty batch, say) still counts as served.
func served(r rawResp) bool {
	return r.header.Get(headerRequestID) != "" && r.status != 401 && r.status != 429
}

// wantRefused asserts a gateway 401 with the pinned sentence for reason.
func wantRefused(t *testing.T, label string, r rawResp, reason auth.RejectReason) {
	t.Helper()
	if r.status != http.StatusUnauthorized {
		t.Errorf("%s: status = %d, want 401 %s; body=%s", label, r.status, reason, r.body)
		return
	}
	if got := r.errMessage(); got != reason.Message() {
		t.Errorf("%s: message = %q, want the %s sentence", label, got, reason)
	}
	if r.header.Get("x-should-retry") != "false" {
		t.Errorf("%s: x-should-retry = %q, want false", label, r.header.Get("x-should-retry"))
	}
}

type hostCase struct {
	host      string
	hostLine  string
	noHost    bool
	http10    bool
	absPrefix string
}

// hostAccept lists the Host forms a Mode 2 request may carry and still be served.
var hostAccept = []hostCase{
	{host: "localhost:8080"},
	{host: "LOCALHOST:8080"},
	{host: "LocalHost"},
	{host: "127.0.0.1:8080"},
	{host: "127.5.5.5"},
	{host: "127.255.255.255:1"},
	{host: "[::1]"},
	{host: "[::1]:8080"},
	{host: "localhost:65535"},
	{host: "localhost:00080"},
	{host: "localhost:0"},
	{host: "localhost\t"},
	{host: "evil.example", absPrefix: "http://localhost"},
	{http10: true, noHost: true, absPrefix: "http://localhost:9"},
}

// hostRefuse lists the Host forms that reach the handler and are refused with
// mode2_host.
var hostRefuse = []hostCase{
	{host: "localhost."}, {host: "a.localhost"}, {host: "127.1"},
	{host: "0x7f.0.0.1"}, {host: "2130706433"}, {host: "127.000.000.001"},
	{host: "127.0.0.1."}, {host: "0177.0.0.1"}, {host: "[::ffff:127.0.0.1]"},
	{host: "[::1%25lo]"}, {host: "[::1%lo]"}, {host: "[0:0:0:0:0:0:0:1]"},
	{host: "[127.0.0.1]"}, {host: "::1"}, {host: "localhost:abc"},
	{host: "localhost:80:80"}, {host: "localhost:99999"}, {host: "localhost:65536"},
	{host: "localhost:123456"}, {host: "127.0.0.1:"}, {host: "localhost:+80"},
	{host: "localhost:"}, {host: "evil.com"}, {host: "192.168.1.5:8080"},
	{host: "rebind.example:8080"}, {host: "[::]"}, {host: "0.0.0.0"},
	{host: "localhost,evil.com"}, {host: "[::1"}, {host: "[::1]x"},
	{host: "[::1]:"}, {host: "localhost%00"},
	{hostLine: "Host:"},
	{http10: true, noHost: true},
	{host: "localhost", absPrefix: "http://evil.example"},
}

// hostEither lists the Host forms the stdlib refuses (400) or this gateway
// refuses (401); they are never served and never reach the upstream.
var hostEither = []hostCase{
	{host: "localhost: 80"}, {host: "user@localhost"},
	{host: "localhost:8080@evil.com"}, {host: "localhost evil.com"},
	{host: "127.0.0.1:8080/"}, {host: "localhost/x"},
	{host: "LOCALHOſT"},
	{noHost: true},
	{hostLine: "Host : localhost"},
}

// id names the case in failure messages.
func (c hostCase) id() string {
	var label string
	switch {
	case c.hostLine != "":
		label = fmt.Sprintf("host line %q", c.hostLine)
	case c.noHost && c.http10:
		label = "HTTP/1.0 without a Host header"
	case c.noHost:
		label = "no Host header"
	default:
		label = fmt.Sprintf("Host %q", c.host)
	}
	if c.absPrefix != "" {
		label += " with absolute-form target " + c.absPrefix
	}
	return label
}

func (c hostCase) spec(rt route) reqSpec {
	return reqSpec{rt: rt, host: c.host, hostLine: c.hostLine, noHost: c.noHost, http10: c.http10, absPrefix: c.absPrefix}
}

// TestForgedHostRefusedOnEveryRoute: a made-up Mode 2 bearer
// with a non-loopback Host is refused with mode2_host and zero upstream calls on
// every authenticated route, each beside its positive control.
func TestForgedHostRefusedOnEveryRoute(t *testing.T) {
	live := startLive(t, nil, bothModes(), nil)
	for _, rt := range authRoutes {
		t.Run(rt.String(), func(t *testing.T) {
			ctl := rawDo(t, live.addr, reqSpec{rt: rt, host: loopbackHost}.build())
			if !served(ctl) {
				t.Fatalf("positive control not served: status %d body=%s", ctl.status, ctl.body)
			}
			for _, h := range []string{"rebind.example:8080", "192.168.1.5:8080"} {
				r := rawDo(t, live.addr, reqSpec{rt: rt, host: h}.build())
				wantRefused(t, h, r, auth.ReasonMode2Host)
			}
		})
	}
	if n := live.up.Calls(); n != 0 {
		t.Errorf("upstream was called %d times; refusals and bare routes must make none", n)
	}
}

// TestModeTwoRequestShape: the Host, Origin and forwarding-header tables over every authenticated
// route, each refusal beside its positive control, and Mode 1 served throughout.
func TestModeTwoRequestShape(t *testing.T) {
	live := startLive(t, []string{testKey}, bothModes(), nil)

	for _, rt := range authRoutes {
		t.Run(rt.String(), func(t *testing.T) {
			// Accepted Host forms: positive controls.
			for _, c := range hostAccept {
				if r := rawDo(t, live.addr, c.spec(rt).build()); !served(r) {
					t.Errorf("%s: want served, got %d %s", c.id(), r.status, r.body)
				}
			}
			// Host forms refused by this gateway, each beside a control.
			for _, c := range hostRefuse {
				ctl := rawDo(t, live.addr, reqSpec{rt: rt, host: loopbackHost}.build())
				if !served(ctl) {
					t.Fatalf("%s: control not served: %d", c.id(), ctl.status)
				}
				wantRefused(t, c.id(), rawDo(t, live.addr, c.spec(rt).build()), auth.ReasonMode2Host)
				// a key holder is served with the same hostile Host
				k := c.spec(rt)
				k.auth, k.key = "key", testKey
				if r := rawDo(t, live.addr, k.build()); !served(r) {
					t.Errorf("%s: a key-holding request must be served, got %d", c.id(), r.status)
				}
			}
			// Host forms refused by the stdlib or by this gateway.
			for _, c := range hostEither {
				r := rawDo(t, live.addr, c.spec(rt).build())
				switch r.status {
				case http.StatusBadRequest: // stdlib
				case http.StatusUnauthorized:
					wantRefused(t, c.id(), r, auth.ReasonMode2Host)
				default:
					t.Errorf("%s: status %d, want 400 or 401 mode2_host", c.id(), r.status)
				}
			}
			// Two Host headers are a stdlib 400.
			r := rawDo(t, live.addr, reqSpec{rt: rt, hostLine: "Host: localhost\r\nHost: localhost"}.build())
			if r.status != http.StatusBadRequest {
				t.Errorf("two Host headers: status %d, want 400", r.status)
			}
			// Origin cases.
			originRows := []struct{ name, line string }{
				{"foreign", "Origin: http://a.example"}, {"empty", "Origin:"}, {"null", "Origin: null"},
				{"lowercase", "origin: http://a.example"}, {"duplicate", "Origin: http://a.example\r\nOrigin: http://b.example"},
			}
			for _, o := range originRows {
				wantRefused(t, "Origin "+o.name, rawDo(t, live.addr, reqSpec{rt: rt, host: loopbackHost, headers: []string{o.line}}.build()), auth.ReasonMode2Origin)
				k := reqSpec{rt: rt, host: loopbackHost, headers: []string{o.line}, auth: "key", key: testKey}
				if r := rawDo(t, live.addr, k.build()); !served(r) {
					t.Errorf("Origin %s: a key holder must be served, got %d", o.name, r.status)
				}
			}
			if r := rawDo(t, live.addr, reqSpec{rt: rt, host: loopbackHost, headers: []string{"Origin : http://a.example"}}.build()); r.status != http.StatusBadRequest {
				t.Errorf("Origin: a space before the colon is a stdlib 400, got %d", r.status)
			}
			// Proxy-header cases.
			names := []string{"Forwarded", "Forwarded-For", "Via", "X-Real-IP", "X-Client-IP",
				"X-Cluster-Client-IP", "True-Client-IP", "CF-Connecting-IP", "Fastly-Client-IP",
				"X-Original-Forwarded-For", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Forwarded-Port"}
			for _, n := range names {
				wantRefused(t, "proxy header "+n, rawDo(t, live.addr, reqSpec{rt: rt, host: loopbackHost, headers: []string{n + ": 203.0.113.9"}}.build()), auth.ReasonMode2ProxyHeader)
			}
			wantRefused(t, "proxy header lowercase", rawDo(t, live.addr, reqSpec{rt: rt, host: loopbackHost, headers: []string{"x-forwarded-for: 203.0.113.9"}}.build()), auth.ReasonMode2ProxyHeader)
			wantRefused(t, "proxy header empty", rawDo(t, live.addr, reqSpec{rt: rt, host: loopbackHost, headers: []string{"X-Forwarded-For:"}}.build()), auth.ReasonMode2ProxyHeader)
			for _, ctl := range []string{"X-Forwarded: x", "X_Forwarded_For: x", "anthropic-dangerous-direct-browser-access: true"} {
				if r := rawDo(t, live.addr, reqSpec{rt: rt, host: loopbackHost, headers: []string{ctl}}.build()); !served(r) {
					t.Errorf("proxy-header control %q must be served, got %d", ctl, r.status)
				}
			}
			all := reqSpec{rt: rt, host: loopbackHost, auth: "key", key: testKey, headers: []string{
				"Forwarded: for=1.2.3.4", "Forwarded-For: 1.2.3.4", "Via: 1.1 p", "X-Real-IP: 1.2.3.4",
				"X-Client-IP: 1.2.3.4", "X-Cluster-Client-IP: 1.2.3.4", "True-Client-IP: 1.2.3.4",
				"CF-Connecting-IP: 1.2.3.4", "Fastly-Client-IP: 1.2.3.4", "X-Original-Forwarded-For: 1.2.3.4"}}
			if r := rawDo(t, live.addr, all.build()); !served(r) {
				t.Errorf("proxy headers: a Mode 1 request carrying all ten must be served, got %d", r.status)
			}
			// Order: origin, then proxy header, then host.
			wantRefused(t, "order: origin first", rawDo(t, live.addr, reqSpec{rt: rt, host: "rebind.example", headers: []string{"Origin: http://a.example", "X-Forwarded-For: 1.2.3.4"}}.build()), auth.ReasonMode2Origin)
			wantRefused(t, "order: proxy header before host", rawDo(t, live.addr, reqSpec{rt: rt, host: "rebind.example", headers: []string{"X-Forwarded-For: 1.2.3.4"}}.build()), auth.ReasonMode2ProxyHeader)
		})
	}
	if n := live.up.Calls(); n != 0 {
		t.Errorf("upstream was called %d times during the exposure tables", n)
	}
}

// TestNoEchoOfHostOriginOrForwardedValue: a refused
// request's Host, Origin and forwarded values reach neither the body nor the log.
func TestNoEchoOfHostOriginOrForwardedValue(t *testing.T) {
	live := startLive(t, nil, bothModes(), nil)
	sent := []string{"sentinel-host.example", "https://sentinel-origin.example", "sentinel-fwd"}
	spec := reqSpec{rt: authRoutes[0], host: sent[0], headers: []string{"Origin: " + sent[1], "X-Forwarded-For: " + sent[2]}}
	r := rawDo(t, live.addr, spec.build())
	if r.status != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", r.status)
	}
	// also a host-only refusal, whose body must still not name the host
	r2 := rawDo(t, live.addr, reqSpec{rt: authRoutes[0], host: sent[0]}.build())
	for _, s := range sent {
		for label, hay := range map[string]string{"body": r.body, "body2": r2.body, "log": live.logs.String()} {
			if strings.Contains(hay, s) {
				t.Errorf("%s contains the request value %q", label, s)
			}
		}
	}
	if strings.Contains(live.logs.String(), synthMode2Token) {
		t.Error("the log contains the bearer")
	}
}

// TestOptInRefusesModeTwoEverywhere: under the opt-in Mode 2 is
// refused on every authenticated route, batch reads and /v1/models included,
// while a key holder is served.
func TestOptInRefusesModeTwoEverywhere(t *testing.T) {
	ex, ref := auth.EvaluateExposure(auth.ExposureInput{ListenAddr: "127.0.0.1:8080", Keys: []string{testKey}, OptIn: true})
	if ref != nil || ex.Mode2OffReason != auth.Mode2OffOptIn {
		t.Fatalf("setup: %+v %+v", ex, ref)
	}
	live := startLive(t, []string{testKey}, ex, nil)
	for _, rt := range authRoutes {
		wantRefused(t, rt.String(), rawDo(t, live.addr, reqSpec{rt: rt, host: loopbackHost}.build()), auth.ReasonMode2Disabled)
		if r := rawDo(t, live.addr, reqSpec{rt: rt, host: loopbackHost, auth: "key", key: testKey}.build()); !served(r) {
			t.Errorf("%s: a key holder must be served, got %d", rt, r.status)
		}
	}
	if n := live.up.Calls(); n != 0 {
		t.Errorf("upstream called %d times", n)
	}
}

// TestNonLoopbackWithKeysTurnsModeTwoOff: on a non-loopback
// bind with a key and no opt-in Mode 2 is refused on every route and the
// inventory values read api_key and nonloopback_with_keys; a keyless
// non-loopback start leaves Mode 2 on; a loopback bind with keys shows both.
func TestNonLoopbackWithKeysTurnsModeTwoOff(t *testing.T) {
	good := strings.Repeat("k", 32)

	ex, ref := auth.EvaluateExposure(auth.ExposureInput{ListenAddr: ":8080", Keys: []string{good}})
	if ref != nil {
		t.Fatalf("unexpected refusal %+v", ref)
	}
	if got := ex.AuthModesAccepted(); len(got) != 1 || got[0] != "api_key" || ex.Mode2OffReason != auth.Mode2OffNonLoopbackWithKeys {
		t.Fatalf("inventory values = %v / %s", got, ex.Mode2OffReason)
	}
	live := startLive(t, []string{good}, ex, nil)
	for _, rt := range authRoutes {
		wantRefused(t, rt.String(), rawDo(t, live.addr, reqSpec{rt: rt, host: loopbackHost}.build()), auth.ReasonMode2Disabled)
		if r := rawDo(t, live.addr, reqSpec{rt: rt, host: "any.example", auth: "key", key: good}.build()); !served(r) {
			t.Errorf("%s: a key holder must be served on any Host, got %d", rt, r.status)
		}
	}

	keyless, _ := auth.EvaluateExposure(auth.ExposureInput{ListenAddr: "0.0.0.0:8080"})
	if got := keyless.AuthModesAccepted(); len(got) != 1 || got[0] != "mode2" || keyless.Mode2OffReason != auth.Mode2OffNone || !keyless.Warn {
		t.Errorf("keyless non-loopback inventory = %v / %s / warn=%v", got, keyless.Mode2OffReason, keyless.Warn)
	}
	liveKeyless := startLive(t, nil, keyless, nil)
	if r := rawDo(t, liveKeyless.addr, reqSpec{rt: authRoutes[2], host: loopbackHost}.build()); !served(r) {
		t.Errorf("keyless non-loopback leaves Mode 2 on, got %d", r.status)
	}

	both, _ := auth.EvaluateExposure(auth.ExposureInput{ListenAddr: "127.0.0.1:8080", Keys: []string{good}})
	if got := both.AuthModesAccepted(); len(got) != 2 || got[0] != "api_key" || got[1] != "mode2" || both.Mode2OffReason != auth.Mode2OffNone {
		t.Errorf("loopback with keys inventory = %v / %s", got, both.Mode2OffReason)
	}
}

// TestNoCORS_OptionsOnEveryRoute: for every route, the
// health route, an unknown path and the asterisk target, a preflight-shaped
// OPTIONS request, with and without an Authorization header, gets no CORS
// response header, and no routed path answers 2xx.
func TestNoCORS_OptionsOnEveryRoute(t *testing.T) {
	live := startLive(t, nil, bothModes(), nil)
	paths := []string{"/healthz", "/v1/nothing"}
	for _, rt := range authRoutes {
		paths = append(paths, rt.path)
	}
	for _, withAuth := range []bool{false, true} {
		for _, p := range append(paths, "*") {
			var b strings.Builder
			fmt.Fprintf(&b, "OPTIONS %s HTTP/1.1\r\nHost: %s\r\nOrigin: http://a.example\r\n", p, loopbackHost)
			b.WriteString("Access-Control-Request-Method: POST\r\nAccess-Control-Request-Headers: authorization,content-type\r\n")
			if withAuth {
				b.WriteString("Authorization: " + bearerScheme + synthMode2Token + "\r\n")
			}
			b.WriteString("Connection: close\r\n\r\n")
			r := rawDo(t, live.addr, b.String())
			for k := range r.header {
				if strings.HasPrefix(strings.ToLower(k), "access-control-") {
					t.Errorf("OPTIONS %s (auth=%v): response carries %s", p, withAuth, k)
				}
			}
			if p != "*" && p != "/healthz" && r.status/100 == 2 {
				t.Errorf("OPTIONS %s (auth=%v): status %d is 2xx", p, withAuth, r.status)
			}
		}
	}
}

// TestBodyReadDeadlineAndCaps covers the body-read deadline and the body
// caps through a real listener: a slow body, an oversized body and a client that
// stalls each get a fixed-text envelope error, never the read error text, and
// never an upstream call.
func TestBodyReadDeadlineAndCaps(t *testing.T) {
	short := func(c *Config) {
		c.messagesReadDeadline = 200 * time.Millisecond
		c.batchReadDeadline = 200 * time.Millisecond
	}
	live := startLive(t, []string{testKey}, bothModes(), short)

	slow := func(rt route) rawResp {
		c, err := net.Dial("tcp", live.addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		fmt.Fprintf(c, "%s %s HTTP/1.1\r\nHost: %s\r\nx-api-key: %s\r\nContent-Type: application/json\r\nContent-Length: 100\r\nConnection: close\r\n\r\n{\"a\"", rt.method, rt.path, loopbackHost, testKey)
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatalf("slow body, %s: %v", rt, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return rawResp{status: resp.StatusCode, header: resp.Header, body: string(b)}
	}
	for _, rt := range []route{authRoutes[0], authRoutes[1], authRoutes[3]} {
		r := slow(rt)
		if r.status != http.StatusBadRequest || r.errMessage() != msgBodyTimeout {
			t.Errorf("%s: slow body gave %d %q, want 400 %q", rt, r.status, r.errMessage(), msgBodyTimeout)
		}
		if strings.Contains(r.body, "127.0.0.1") || strings.Contains(r.body, "i/o timeout") {
			t.Errorf("%s: the read error text leaked: %s", rt, r.body)
		}
	}

	// Pushing a full-size body needs the real deadlines, so use a second server.
	big := startLive(t, []string{testKey}, bothModes(), nil)
	oversize := func(rt route, n int64) rawResp {
		c, err := net.Dial("tcp", big.addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(30 * time.Second))
		fmt.Fprintf(c, "%s %s HTTP/1.1\r\nHost: %s\r\nx-api-key: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", rt.method, rt.path, loopbackHost, testKey, n)
		go func() {
			chunk := bytes.Repeat([]byte{' '}, 1<<20)
			for sent := int64(0); sent < n; sent += int64(len(chunk)) {
				if _, err := c.Write(chunk); err != nil {
					return
				}
			}
		}()
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatalf("oversize body, %s: %v", rt, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return rawResp{status: resp.StatusCode, header: resp.Header, body: string(b)}
	}
	for _, c := range []struct {
		rt    route
		limit int64
	}{{authRoutes[0], maxMessagesBodyBytes}, {authRoutes[1], maxMessagesBodyBytes}, {authRoutes[3], maxBatchBodyBytes}} {
		r := oversize(c.rt, c.limit+1)
		if r.status != http.StatusRequestEntityTooLarge || r.errMessage() != msgBodyTooLarge {
			t.Errorf("%s: oversize gave %d %q, want 413 %q", c.rt, r.status, r.errMessage(), msgBodyTooLarge)
		}
		if n := big.up.Calls(); n != 0 {
			t.Errorf("%s: upstream called %d times for an oversized body", c.rt, n)
		}
	}
}

// TestBodyCapConstants pins the body-size caps and the read deadlines.
func TestBodyCapConstants(t *testing.T) {
	if maxMessagesBodyBytes != 32<<20 || maxBatchBodyBytes != 64<<20 {
		t.Errorf("caps = %d / %d, want 32 MiB / 64 MiB", maxMessagesBodyBytes, maxBatchBodyBytes)
	}
	if messagesReadDeadline != 60*time.Second || batchReadDeadline != 120*time.Second {
		t.Errorf("deadlines = %s / %s, want 60s / 120s", messagesReadDeadline, batchReadDeadline)
	}
}

// bearerScheme is the Authorization scheme prefix, built so the literal does not
// sit in the file as a secret-shaped string.
const bearerScheme = "Bear" + "er "
