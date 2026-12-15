package transport

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/gates"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/internal/codexstore"
)

// ---- constants and construction ----

func TestPinnedTargetIsAConstant(t *testing.T) {
	u, err := url.Parse(responsesURL)
	if err != nil {
		t.Fatal(err)
	}
	if u.Scheme != "https" || u.Host != gates.Join("chatgpt", ".com") || u.Path != "/backend-api/codex/responses" || u.User != nil || u.RawQuery != "" {
		t.Fatalf("responsesURL is not the pinned target: scheme %q host %q path %q", u.Scheme, u.Host, u.Path)
	}
}

func TestDefaultsAreTheDocumentedValues(t *testing.T) {
	ls := newLoginStore(t)
	ls.put(liveToken("d"), "")
	cfg, err := Config{Store: ls.open()}.withDefaults()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ConnectTimeout != 10*time.Second || cfg.FirstEventTimeout != 120*time.Second ||
		cfg.IdleTimeout != 300*time.Second || cfg.TotalTimeout != 30*time.Minute {
		t.Errorf("timers: %v %v %v %v", cfg.ConnectTimeout, cfg.FirstEventTimeout, cfg.IdleTimeout, cfg.TotalTimeout)
	}
	if cfg.MaxLineBytes != 1<<20 || cfg.MaxEventBytes != 4<<20 || cfg.MaxStreamBytes != 256<<20 {
		t.Errorf("caps: %d %d %d", cfg.MaxLineBytes, cfg.MaxEventBytes, cfg.MaxStreamBytes)
	}
	if cfg.Version != "dev" || cfg.Clock == nil {
		t.Errorf("version %q clock %v", cfg.Version, cfg.Clock)
	}
}

func TestNewRefusesBadConfig(t *testing.T) {
	ls := newLoginStore(t)
	ls.put(liveToken("n"), "")
	st := ls.open()
	if _, err := New(Config{}); err == nil {
		t.Error("a nil store was accepted")
	}
	for _, v := range []string{"has space", "tab\t", "nl\n", "café", "\x7f"} {
		if _, err := New(Config{Store: st, Version: v}); err == nil {
			t.Errorf("version %q was accepted", v)
		}
	}
	tr, err := New(Config{Store: st, Version: "1.2.3"})
	if err != nil {
		t.Fatal(err)
	}
	if tr.UserAgent() != "prompted-gateway/1.2.3" {
		t.Errorf("user agent %q", tr.UserAgent())
	}
}

// With no seam the connection layer is the production http.Transport: no proxy,
// no compression, no keep-alive.
func TestProductionConnectionLayer(t *testing.T) {
	ls := newLoginStore(t)
	ls.put(liveToken("p"), "")
	tr, err := New(Config{Store: ls.open()})
	if err != nil {
		t.Fatal(err)
	}
	ht, ok := tr.client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("client transport is %T", tr.client.Transport)
	}
	if ht.Proxy != nil {
		t.Error("the connection layer has a proxy function")
	}
	if !ht.DisableCompression || !ht.DisableKeepAlives {
		t.Errorf("compression off %v, keep-alive off %v", ht.DisableCompression, ht.DisableKeepAlives)
	}
	if ht.DialContext == nil || ht.TLSHandshakeTimeout != 10*time.Second {
		t.Errorf("dial %v, TLS handshake timeout %v", ht.DialContext != nil, ht.TLSHandshakeTimeout)
	}
	if tr.client.CheckRedirect == nil {
		t.Error("redirects are not refused")
	}
}

// ---- what travels on the wire ----

var allowedWireHeaders = map[string]bool{
	"Accept": true, "Content-Type": true, "User-Agent": true,
	"Authorization": true, "Chatgpt-Account-Id": true, // the authorizer's two
	"Content-Length": true, "Connection": true, // set by net/http itself (keep-alive off)
}

func TestRequestShape(t *testing.T) {
	tr, u, _ := simple(t, nil, nil)
	s, err := tr.Open(context.Background(), requestBody)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readAll(t, s); err != errEOF() {
		t.Fatalf("stream ended with %v", err)
	}
	reqs := u.requests()
	if len(reqs) != 1 {
		t.Fatalf("%d requests, want 1", len(reqs))
	}
	r := reqs[0]
	host := gates.Join("chatgpt", ".com")
	if r.method != http.MethodPost || r.host != host || r.path != "/backend-api/codex/responses" {
		t.Errorf("method %q host %q path %q", r.method, r.host, r.path)
	}
	if string(r.body) != string(requestBody) {
		t.Errorf("body was not sent byte for byte: %q", r.body)
	}
	if sn := u.serverNames(); len(sn) != 1 || sn[0] != host {
		t.Errorf("TLS server names %v, want [%s]", sn, host)
	}
	if d := u.dials(); len(d) != 1 || d[0] != host+":443" {
		t.Errorf("dialed targets %v, want [%s:443]", d, host)
	}
	for name := range r.header {
		if !allowedWireHeaders[name] {
			t.Errorf("header %q is outside the allowlist", name)
		}
	}
	want := map[string]string{
		"Content-Type": "application/json",
		"Accept":       "text/event-stream",
		"User-Agent":   "prompted-gateway/9.9.9-test",
		"Connection":   "close",
	}
	for k, v := range want {
		if got := r.header.Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	if len(r.header.Values("Accept-Encoding")) != 0 {
		t.Error("the client asked for a content encoding")
	}
}

func TestIdentityHeaders(t *testing.T) {
	t.Run("account header present when the store has one", func(t *testing.T) {
		tr, u, _ := simple(t, nil, nil)
		s, err := tr.Open(context.Background(), requestBody)
		if err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
		h := u.requests()[0].header
		if got := h.Get(authName()); !strings.HasPrefix(got, gates.Join("Bear", "er ")) || strings.Contains(got, " ") && strings.Count(got, " ") != 1 {
			t.Errorf("credential header shape: %d bytes", len(got))
		}
		if h.Get(accountName()) == "" {
			t.Error("the account header is missing although the store has an account id")
		}
		for name, vals := range h {
			for _, v := range vals {
				if strings.Contains(strings.ToLower(v), "codex") {
					t.Errorf("header %s carries a value naming another product", name)
				}
			}
		}
		if !strings.HasPrefix(h.Get("User-Agent"), "prompted-gateway/") {
			t.Errorf("user agent %q", h.Get("User-Agent"))
		}
	})
	t.Run("account header absent when the store has none", func(t *testing.T) {
		ls := newLoginStore(t)
		ls.put(liveToken("b"), "")
		u := newUpstreamStub(t, func(_ int, w http.ResponseWriter, _ *http.Request) { sse(w, okStream()) })
		tr := newTransportFor(t, ls, u, nil)
		s, err := tr.Open(context.Background(), requestBody)
		if err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
		h := u.requests()[0].header
		if _, ok := h[accountName()]; ok {
			t.Error("an account header was sent")
		}
		if h.Get(authName()) == "" {
			t.Error("the credential header is missing")
		}
	})
	t.Run("nothing the client could have sent is forwarded", func(t *testing.T) {
		// Open takes the body only: there is no header parameter to copy from.
		tr, u, _ := simple(t, nil, nil)
		s, err := tr.Open(context.Background(), requestBody)
		if err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
		for name := range u.requests()[0].header {
			low := strings.ToLower(name)
			if strings.HasPrefix(low, "x-") || low == "originator" || low == "version" || low == "cookie" || low == "session_id" {
				t.Errorf("unexpected header %q", name)
			}
		}
	})
}

// ---- no redirect is followed ----

func TestRedirectsAreNotFollowed(t *testing.T) {
	for _, code := range []int{301, 302, 303, 307, 308} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			var targetHits atomic.Int64
			target := newUpstreamStub(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
				targetHits.Add(1)
				sse(w, okStream())
			})
			ls := newLoginStore(t)
			ls.put(liveToken("r"), fakeAccount("r"))
			first := newUpstreamStub(t, func(_ int, w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", target.srv.URL+"/elsewhere")
				w.WriteHeader(code)
			})
			tr := newTransportFor(t, ls, first, nil)
			// A bounded context: a client that followed the redirect must fail this
			// test, not hang it.
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, err := tr.Open(ctx, requestBody)
			var te *Error
			if !errors.As(err, &te) || te.Kind() != KindProtocol || te.ErrorClass() != "upstream_protocol" {
				t.Fatalf("error %v, want a protocol error", err)
			}
			if first.count() != 1 || targetHits.Load() != 0 || target.count() != 0 {
				t.Errorf("first saw %d requests, target %d", first.count(), target.count())
			}
		})
	}
}

// ---- the proxy environment is ignored ----

// recordingDial notes the address it is asked for and never connects.
type recordingDial struct{ addrs []string }

func (d *recordingDial) dial(_ context.Context, _, addr string) (net.Conn, error) {
	d.addrs = append(d.addrs, addr)
	return nil, errors.New("no network in tests")
}

func TestProxyEnvironmentIsIgnored(t *testing.T) {
	proxy := strings.TrimPrefix(testProxyAddr(t), "http://")
	req := func() *http.Request {
		r, err := http.NewRequestWithContext(context.Background(), http.MethodPost, responsesURL, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	t.Run("control: the standard proxy function would route to the tripwire", func(t *testing.T) {
		d := &recordingDial{}
		ctl := &http.Transport{Proxy: http.ProxyFromEnvironment, DialContext: d.dial}
		_, _ = (&http.Client{Transport: ctl}).Do(req())
		if len(d.addrs) != 1 || d.addrs[0] != proxy {
			t.Fatalf("the control dialed %v, want the proxy %s: the detector does not detect", d.addrs, proxy)
		}
	})
	t.Run("the production connection layer dials the pinned host directly", func(t *testing.T) {
		d := &recordingDial{}
		prod := newBaseTransport(time.Second)
		prod.DialContext = d.dial
		_, _ = (&http.Client{Transport: prod}).Do(req())
		want := gates.Join("chatgpt", ".com") + ":443"
		if len(d.addrs) != 1 || d.addrs[0] != want {
			t.Fatalf("dialed %v, want [%s]", d.addrs, want)
		}
	})
	t.Run("through Open with the production layer: nothing reaches the proxy", func(t *testing.T) {
		ls := newLoginStore(t)
		ls.put(liveToken("x"), fakeAccount("x"))
		tr, err := New(Config{Store: ls.open()})
		if err != nil {
			t.Fatal(err)
		}
		d := &recordingDial{}
		tr.client.Transport.(*http.Transport).DialContext = d.dial
		_, err = tr.Open(context.Background(), requestBody)
		var te *Error
		if !errors.As(err, &te) || te.Kind() != KindUnreachable {
			t.Fatalf("error %v, want unreachable", err)
		}
		want := gates.Join("chatgpt", ".com") + ":443"
		if len(d.addrs) != 1 || d.addrs[0] != want {
			t.Fatalf("dialed %v, want [%s]", d.addrs, want)
		}
	})
	// The tripwire's own count is asserted for the whole run in TestMain; here, at
	// this point, it must still be zero.
	if n := proxyHits.Load(); n != 0 {
		t.Errorf("the tripwire proxy accepted %d connections", n)
	}
}

// ---- the credential order and the pin ----

func TestExpiredStoreSendsNothing(t *testing.T) {
	ls := newLoginStore(t)
	ls.put(fakeToken("old", time.Now().Add(-time.Hour)), fakeAccount("old"))
	u := newUpstreamStub(t, func(_ int, w http.ResponseWriter, _ *http.Request) { sse(w, okStream()) })
	tr := newTransportFor(t, ls, u, nil)
	_, err := tr.Open(context.Background(), requestBody)
	if !errors.Is(err, codexstore.ErrStoreExpired) {
		t.Fatalf("error %v, want the expired-store error", err)
	}
	if u.count() != 0 || len(u.dials()) != 0 {
		t.Errorf("an expired store still produced %d requests and %d dials", u.count(), len(u.dials()))
	}
	assertNoSecrets(t, "error", fmt.Sprintf("%v|%+v|%#v", err, err, err))
}

// The transport cannot be steered to another host: its URL is a constant, and
// any request that is not for the pinned target is refused by the authorizer
// before a byte is sent. This drives the same store.Do path Open uses with a
// builder that tries to go elsewhere.
func TestNonPinnedTargetsAreRefusedBeforeAnySend(t *testing.T) {
	host := gates.Join("chatgpt", ".com")
	cases := map[string]string{
		"other host":       "https://other.example/backend-api/codex/responses",
		"subdomain":        "https://www." + host + "/backend-api/codex/responses",
		"explicit port":    "https://" + host + ":443/backend-api/codex/responses",
		"plain http":       "http://" + host + "/backend-api/codex/responses",
		"userinfo":         "https://user@" + host + "/backend-api/codex/responses",
		"path outside":     "https://" + host + "/v1/responses",
		"dot-dot":          "https://" + host + "/backend-api/codex/../responses",
		"prefix lookalike": "https://" + host + "/backend-api/codexx/responses",
	}
	for name, target := range cases {
		t.Run(name, func(t *testing.T) {
			tr, u, _ := simple(t, nil, nil)
			var sent atomic.Int64
			_, err := tr.store.Do(context.Background(),
				func() (*http.Request, error) {
					return http.NewRequestWithContext(context.Background(), http.MethodPost, target, strings.NewReader("{}"))
				},
				func(r *http.Request) (*http.Response, error) {
					sent.Add(1)
					return tr.client.Do(r)
				})
			if !errors.Is(err, codexstore.ErrHostNotPinned) {
				t.Fatalf("error %v, want ErrHostNotPinned", err)
			}
			if sent.Load() != 0 || u.count() != 0 || len(u.dials()) != 0 {
				t.Errorf("sent %d, stub saw %d requests and %d dials", sent.Load(), u.count(), len(u.dials()))
			}
		})
	}
	t.Run("a credential header set by the builder is a defect, not input", func(t *testing.T) {
		tr, u, _ := simple(t, nil, nil)
		_, err := tr.store.Do(context.Background(),
			func() (*http.Request, error) {
				r, err := tr.newRequest(context.Background(), requestBody)
				if err == nil {
					r.Header.Set(authName(), "x")
				}
				return r, err
			},
			func(r *http.Request) (*http.Response, error) { return tr.client.Do(r) })
		if !errors.Is(err, codexstore.ErrHostNotPinned) || u.count() != 0 {
			t.Fatalf("error %v, %d requests", err, u.count())
		}
	})
}

func TestEveryAttemptIsBuiltFromScratchAndAuthorized(t *testing.T) {
	ls := newLoginStore(t)
	ls.put(liveToken("one"), fakeAccount("one"))
	second := liveToken("two") // built up front: the handler runs on another goroutine
	u := newUpstreamStub(t, func(n int, w http.ResponseWriter, _ *http.Request) {
		if n == 1 {
			ls.put(second, fakeAccount("two"))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		sse(w, okStream())
	})
	tr := newTransportFor(t, ls, u, nil)
	s, err := tr.Open(context.Background(), requestBody)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	reqs := u.requests()
	if len(reqs) != 2 {
		t.Fatalf("%d requests, want 2", len(reqs))
	}
	if reqs[0].header.Get(authName()) == reqs[1].header.Get(authName()) {
		t.Error("the retry carried the rejected token")
	}
	if got := reqs[1].header.Get(authName()); got != bearer(second) {
		t.Error("the retry did not carry the re-read token")
	}
	if got := reqs[1].header.Get(accountName()); got != fakeAccount("two") {
		t.Error("the retry did not carry the re-read account id (pair swap)")
	}
	for i, r := range reqs {
		if string(r.body) != string(requestBody) {
			t.Errorf("attempt %d body differs", i+1)
		}
		if got := len(r.header.Values(authName())); got != 1 {
			t.Errorf("attempt %d has %d credential headers", i+1, got)
		}
	}
}

func TestUnauthorizedNeverEscapes(t *testing.T) {
	always401 := func(_ int, w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }
	t.Run("same token after the re-read: one request, then the expired-store error", func(t *testing.T) {
		tr, u, _ := simple(t, always401, nil)
		_, err := tr.Open(context.Background(), requestBody)
		if !errors.Is(err, codexstore.ErrStoreExpired) {
			t.Fatalf("error %v", err)
		}
		if u.count() != 1 {
			t.Errorf("%d requests, want 1", u.count())
		}
		var se *StatusError
		if errors.As(err, &se) {
			t.Error("a 401 reached the caller as a status error")
		}
	})
	t.Run("a new token that is also rejected: two requests, never three", func(t *testing.T) {
		ls := newLoginStore(t)
		ls.put(liveToken("k0"), "")
		var n atomic.Int64
		u := newUpstreamStub(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
			ls.put(liveToken(fmt.Sprintf("k%d", n.Add(1))), "")
			w.WriteHeader(http.StatusUnauthorized)
		})
		tr := newTransportFor(t, ls, u, nil)
		_, err := tr.Open(context.Background(), requestBody)
		if !errors.Is(err, codexstore.ErrStoreExpired) || u.count() != 2 {
			t.Fatalf("error %v after %d requests", err, u.count())
		}
	})
}

// ---- status errors carry only bounded structured fields ----

func TestStatusErrors(t *testing.T) {
	const sentinel = "SENTINEL-UPSTREAM-MESSAGE-TEXT"
	body := func(code, typ, param string) string {
		return fmt.Sprintf(`{"error":{"message":%q,"type":%s,"code":%s,"param":%s}}`, sentinel, typ, code, param)
	}
	str := func(s string) string { return fmt.Sprintf("%q", s) }
	cases := []struct {
		name       string
		status     int
		body       string
		retryAfter string
		code, typ  string
		param      string
		retry      int
	}{
		{"structured 400", 400, body(str("context_length_exceeded"), str("invalid_request_error"), str("input[3]")), "", "context_length_exceeded", "invalid_request_error", "input[3]", 0},
		{"403", 403, body(str("forbidden"), str("permission_error"), "null"), "", "forbidden", "permission_error", "", 0},
		{"429 with retry-after", 429, body(str("rate_limit_exceeded"), str("rate_limit_error"), "null"), "30", "rate_limit_exceeded", "rate_limit_error", "", 30},
		{"500 non-JSON body", 500, "<html>" + sentinel + "</html>", "", "", "", "", 0},
		{"503 empty body", 503, "", "", "", "", "", 0},
		{"code not a string", 400, body("17", "{}", "[1]"), "", "", "", "", 0},
		{"code with upper case", 400, body(str("Bad_Code"), str("t"), "null"), "", "", "t", "", 0},
		{"code with a space", 400, body(str("bad code"), str("t"), "null"), "", "", "t", "", 0},
		{"code with a newline", 400, body(str("bad\ncode"), str("t"), "null"), "", "", "t", "", 0},
		{"code over 64 bytes", 400, body(str(strings.Repeat("a", 65)), str("t"), "null"), "", "", "t", "", 0},
		{"code of exactly 64 bytes", 400, body(str(strings.Repeat("a", 64)), str("t"), "null"), "", strings.Repeat("a", 64), "t", "", 0},
		{"param with a quote", 400, body(str("c"), str("t"), str(`in"put`)), "", "c", "t", "", 0},
		{"param over 128 bytes", 400, body(str("c"), str("t"), str(strings.Repeat("p", 129))), "", "c", "t", "", 0},
		{"retry-after zero", 429, "{}", "0", "", "", "", 0},
		{"retry-after negative", 429, "{}", "-5", "", "", "", 0},
		{"retry-after fractional", 429, "{}", "1.5", "", "", "", 0},
		{"retry-after http date", 429, "{}", "Wed, 21 Oct 2026 07:28:00 GMT", "", "", "", 0},
		{"retry-after huge", 429, "{}", "99999999999", "", "", "", 0},
		{"retry-after large but sane", 429, "{}", "7200", "", "", "", 7200},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tr, _, _ := simple(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
				if c.retryAfter != "" {
					w.Header().Set("Retry-After", c.retryAfter)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.body))
			}, nil)
			_, err := tr.Open(context.Background(), requestBody)
			var se *StatusError
			if !errors.As(err, &se) {
				t.Fatalf("error %T %v, want a status error", err, err)
			}
			if se.Status != c.status || se.Code != c.code || se.Type != c.typ || se.Param != c.param || se.RetryAfterSeconds != c.retry {
				t.Errorf("got %+v", *se)
			}
			if se.UpstreamErrorCode() != c.code {
				t.Errorf("UpstreamErrorCode %q", se.UpstreamErrorCode())
			}
			text := fmt.Sprintf("%v|%+v|%#v|%s", se, se, se, se.Error())
			if strings.Contains(text, sentinel) {
				t.Error("upstream message text reached the error")
			}
			if se.Error() != "chatgpt transport: upstream returned an error status" {
				t.Errorf("error text %q", se.Error())
			}
		})
	}
}

func TestStatusErrorBodyReadIsBounded(t *testing.T) {
	var written atomic.Int64
	tr, _, _ := simple(t, func(_ int, w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		chunk := []byte(strings.Repeat("x", 32<<10))
		for i := 0; i < 1024; i++ { // up to 32 MiB; the client stops reading after its bound
			n, err := w.Write(chunk)
			written.Add(int64(n))
			if err != nil || r.Context().Err() != nil {
				return
			}
		}
	}, nil)
	_, err := tr.Open(context.Background(), requestBody)
	var se *StatusError
	if !errors.As(err, &se) || se.Status != 500 {
		t.Fatalf("error %v", err)
	}
	if written.Load() >= 32<<20 {
		t.Errorf("the server wrote the whole body (%d bytes): the read was not bounded", written.Load())
	}
}

func TestNonStreamSuccessIsAProtocolError(t *testing.T) {
	for name, set := range map[string]func(w http.ResponseWriter){
		"json 200":          func(w http.ResponseWriter) { w.Header().Set("Content-Type", "application/json"); w.WriteHeader(200) },
		"no content type":   func(w http.ResponseWriter) { w.Header()["Content-Type"] = nil; w.WriteHeader(200) },
		"201 event stream":  func(w http.ResponseWriter) { w.Header().Set("Content-Type", "text/event-stream"); w.WriteHeader(201) },
		"204":               func(w http.ResponseWriter) { w.WriteHeader(204) },
		"event stream+utf8": nil,
	} {
		t.Run(name, func(t *testing.T) {
			tr, _, _ := simple(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
				if set == nil {
					w.Header().Set("Content-Type", "Text/Event-Stream; charset=utf-8")
					w.WriteHeader(200)
					return
				}
				set(w)
			}, nil)
			s, err := tr.Open(context.Background(), requestBody)
			if set == nil { // the control: a media-type parameter and different case are fine
				if err != nil {
					t.Fatalf("a valid event stream was refused: %v", err)
				}
				_ = s.Close()
				return
			}
			var te *Error
			if !errors.As(err, &te) || te.Kind() != KindProtocol {
				t.Fatalf("error %v, want a protocol error", err)
			}
		})
	}
}

// ---- unreachable ----

func TestUnreachableKinds(t *testing.T) {
	ls := newLoginStore(t)
	ls.put(liveToken("u"), "")
	st := ls.open()
	dials := map[string]func(context.Context, string, string) (net.Conn, error){
		"refused": func(context.Context, string, string) (net.Conn, error) {
			return nil, &net.OpError{Op: "dial", Err: errors.New("connection refused")}
		},
		"dns": func(context.Context, string, string) (net.Conn, error) {
			return nil, &net.DNSError{Err: "no such host", Name: "x", IsNotFound: true}
		},
		"connect timeout": func(context.Context, string, string) (net.Conn, error) {
			return nil, &net.OpError{Op: "dial", Err: timeoutErr{}}
		},
	}
	for name, d := range dials {
		t.Run(name, func(t *testing.T) {
			rt := newBaseTransport(time.Second)
			rt.DialContext = d
			tr, err := New(Config{Store: st, TestRoundTripper: rt})
			if err != nil {
				t.Fatal(err)
			}
			_, err = tr.Open(context.Background(), requestBody)
			var te *Error
			if !errors.As(err, &te) || te.Kind() != KindUnreachable || te.ErrorClass() != "upstream_unreachable" {
				t.Fatalf("error %v", err)
			}
			if strings.Contains(err.Error(), "chatgpt.com") || strings.Contains(err.Error(), "refused") {
				t.Errorf("error text leaks transport detail: %q", err.Error())
			}
		})
	}
	t.Run("a TLS failure", func(t *testing.T) {
		plain := newUpstreamStub(t, func(_ int, w http.ResponseWriter, _ *http.Request) {})
		rt := newBaseTransport(time.Second)
		addr := plain.srv.Listener.Addr().String()
		rt.DialContext = func(ctx context.Context, n, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, n, addr)
		}
		// The real certificate check is on: the stub's certificate is not for the pinned host.
		tr, err := New(Config{Store: st, TestRoundTripper: rt})
		if err != nil {
			t.Fatal(err)
		}
		_, err = tr.Open(context.Background(), requestBody)
		var te *Error
		if !errors.As(err, &te) || te.Kind() != KindUnreachable {
			t.Fatalf("error %v", err)
		}
		if plain.count() != 0 {
			t.Error("a request reached a server whose certificate was not trusted")
		}
	})
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

// ---- the error type ----

func TestErrorsAreClosedAndFixed(t *testing.T) {
	classes := map[Kind]string{
		KindInternal: "internal", KindUnreachable: "upstream_unreachable", KindTimeout: "upstream_timeout",
		KindTruncated: "upstream_truncated", KindCap: "cap_exceeded", KindProtocol: "upstream_protocol",
	}
	for k, class := range classes {
		e := newError(k)
		if e.ErrorClass() != class || e.UpstreamErrorCode() != "" || e.Error() == "" || e.Kind() != k {
			t.Errorf("kind %d: class %q code %q text %q", k, e.ErrorClass(), e.UpstreamErrorCode(), e.Error())
		}
		for _, bad := range []string{"http", "chatgpt.com", "/", ":"} {
			if strings.Contains(strings.TrimPrefix(e.Error(), "chatgpt transport: "), bad) {
				t.Errorf("kind %d text %q holds %q", k, e.Error(), bad)
			}
		}
	}
}

// A caller that leaves is reported as itself, not as a transport failure.
func TestCallerCancellationIsReportedAsItself(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	tr, _, _ := simple(t, func(_ int, w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}, nil)
	defer close(release)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := tr.Open(ctx, requestBody)
		done <- err
	}()
	<-started
	cancel()
	if err := within(t, done, "Open to return"); !errors.Is(err, context.Canceled) {
		t.Fatalf("error %v, want context.Canceled", err)
	}
}
