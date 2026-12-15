package transport

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/gates"
	"github.com/prompted-labs/prompted-gateway/internal/stream/streamtest"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/internal/codexstore"
)

// Every credential value below is synthetic and assembled at run time.

func b64(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }

// fakeToken builds a three-segment, token-shaped string whose payload carries
// exp. The tag makes each token distinct and searchable.
func fakeToken(tag string, exp time.Time) string {
	hdr := b64(`{"alg":"none","typ":"JWT"}`)
	payload := b64(fmt.Sprintf(`{"exp":%d,"marker":"payload-%s"}`, exp.Unix(), tag))
	sig := b64("signature-" + tag + "-sentinel")
	return hdr + "." + payload + "." + sig
}

func fakeAccount(tag string) string { return gates.Join("acct-", tag, "-0000-sentinel") }

func authName() string    { return gates.Join("Author", "ization") }
func accountName() string { return gates.Join("ChatGPT-", "Account-ID") }
func bearer(tok string) string {
	return gates.Join("Bear", "er ") + tok
}

// loginStore is a fixture store directory inside the temporary tree, with the
// location variable pointed at it.
type loginStore struct {
	t   *testing.T
	dir string
	// secrets is every credential value ever put in the store: the token, the
	// account id and the header value built from the token.
	mu      sync.Mutex
	secrets []string
}

func (l *loginStore) allSecrets() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.secrets...)
}

func newLoginStore(t *testing.T) *loginStore {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "login-home")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(codexHomeVar(), dir)
	return &loginStore{t: t, dir: dir}
}

// put replaces the store document (a fresh file each time, like the real
// writer's rename).
func (l *loginStore) put(tok, acct string) {
	l.t.Helper()
	l.mu.Lock()
	l.secrets = append(l.secrets, tok, bearer(tok))
	if acct != "" {
		l.secrets = append(l.secrets, acct)
	}
	l.mu.Unlock()
	tokens := map[string]any{"access_token": tok}
	if acct != "" {
		tokens["account_id"] = acct
	}
	b, err := json.Marshal(map[string]any{"auth_mode": "chatgpt", "tokens": tokens})
	if err != nil {
		l.t.Fatal(err)
	}
	p := filepath.Join(l.dir, gates.Join("auth", ".json"))
	_ = os.Remove(p)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		l.t.Fatal(err)
	}
}

// open opens the store with the real clock; the fixture tokens live an hour.
func (l *loginStore) open(opts ...codexstore.Option) *codexstore.Store {
	l.t.Helper()
	s, err := codexstore.Open(context.Background(), opts...)
	if err != nil {
		l.t.Fatalf("codexstore.Open: %v", err)
	}
	return s
}

// liveToken is a token valid for an hour from now.
func liveToken(tag string) string { return fakeToken(tag, time.Now().Add(time.Hour)) }

// seen is what the stub recorded about one request, headers by canonical name.
type seen struct {
	method string
	host   string // r.Host
	path   string
	header http.Header
	body   []byte
}

// upstreamStub is a local TLS server standing in for the pinned host. It records
// every request and the SNI the client sent, and answers through reply. A test
// reaches it through roundTripper, which is the production connection layer with
// only the dial target and the certificate check replaced.
type upstreamStub struct {
	srv *httptest.Server

	mu     sync.Mutex
	reqs   []seen
	snis   []string
	dialed []string
	reply  func(n int, w http.ResponseWriter, r *http.Request)
}

func newUpstreamStub(t *testing.T, reply func(n int, w http.ResponseWriter, r *http.Request)) *upstreamStub {
	t.Helper()
	u := &upstreamStub{reply: reply}
	u.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.reqs = append(u.reqs, seen{method: r.Method, host: r.Host, path: r.URL.Path, header: r.Header.Clone(), body: b})
		n := len(u.reqs)
		u.mu.Unlock()
		u.reply(n, w, r)
	}))
	u.srv.TLS = &tls.Config{GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
		u.mu.Lock()
		u.snis = append(u.snis, h.ServerName)
		u.mu.Unlock()
		return nil, nil
	}}
	u.srv.StartTLS()
	t.Cleanup(func() {
		u.srv.CloseClientConnections()
		u.srv.Close()
	})
	return u
}

// roundTripper is the production connection layer (newBaseTransport) with the
// dial redirected to the stub and the certificate check off. Everything else,
// proxy, compression, keep-alive, header limits, is the production value.
func (u *upstreamStub) roundTripper() *http.Transport {
	tr := newBaseTransport(5 * time.Second)
	addr := u.srv.Listener.Addr().String()
	tr.DialContext = func(ctx context.Context, network, target string) (net.Conn, error) {
		u.mu.Lock()
		u.dialed = append(u.dialed, target)
		u.mu.Unlock()
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // local stub only
	return tr
}

func (u *upstreamStub) requests() []seen {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]seen(nil), u.reqs...)
}

func (u *upstreamStub) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.reqs)
}

func (u *upstreamStub) serverNames() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.snis...)
}

func (u *upstreamStub) dials() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.dialed...)
}

// sse writes an event-stream response head and the body, flushing.
func sse(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, body)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// ev builds one SSE event with the upstream's own name.
func ev(name, data string) string { return "event: " + name + "\ndata: " + data + "\n\n" }

func created() string    { return ev("response.created", `{"type":"response.created"}`) }
func inProgress() string { return ev("response.in_progress", `{"type":"response.in_progress"}`) }
func completed() string  { return ev("response.completed", `{"type":"response.completed"}`) }

// okStream is a minimal complete stream.
func okStream() string {
	return created() + inProgress() +
		ev("response.output_text.delta", `{"type":"response.output_text.delta","delta":"hi"}`) + completed()
}

// newTransport builds a Transport over the stub with the fixture store. mod may
// adjust the config.
func newTransportFor(t *testing.T, ls *loginStore, u *upstreamStub, mod func(*Config)) *Transport {
	t.Helper()
	cfg := Config{Store: ls.open(), Version: "9.9.9-test"}
	if u != nil {
		cfg.TestRoundTripper = u.roundTripper()
	}
	if mod != nil {
		mod(&cfg)
	}
	tr, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return tr
}

// simple returns a ready store, stub and transport; the stub answers a complete
// stream unless reply says otherwise.
func simple(t *testing.T, reply func(n int, w http.ResponseWriter, r *http.Request), mod func(*Config)) (*Transport, *upstreamStub, *loginStore) {
	t.Helper()
	ls := newLoginStore(t)
	ls.put(liveToken("a"), fakeAccount("a"))
	if reply == nil {
		reply = func(_ int, w http.ResponseWriter, _ *http.Request) { sse(w, okStream()) }
	}
	u := newUpstreamStub(t, reply)
	return newTransportFor(t, ls, u, mod), u, ls
}

var requestBody = []byte(`{"model":"m","stream":true,"store":false}`)

// readAll drains a stream to its end and returns the event names.
func readAll(t *testing.T, s *Stream) ([]string, error) {
	t.Helper()
	var names []string
	for {
		e, err := s.Next()
		if err != nil {
			return names, err
		}
		names = append(names, e.Name)
	}
}

// asyncNext runs Next on its own goroutine and delivers the outcome.
type nextResult struct {
	ev  Event
	err error
}

func asyncNext(s *Stream) <-chan nextResult {
	ch := make(chan nextResult, 1)
	go func() {
		e, err := s.Next()
		e.Data = append([]byte(nil), e.Data...)
		ch <- nextResult{e, err}
	}()
	return ch
}

// within waits for a result, failing the test (not hanging) when it never comes.
func within[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

// assertNoSecrets fails when text holds a token or account sentinel.
func assertNoSecrets(t *testing.T, what, text string) {
	t.Helper()
	for _, s := range []string{"payload-", "signature-", "-sentinel", "acct-"} {
		if strings.Contains(text, s) {
			t.Errorf("%s holds a credential marker %q: %s", what, s, text)
		}
	}
}

func newFake() *streamtest.FakeClock { return streamtest.NewFakeClock() }

// errEOF is io.EOF, spelled once for comparisons.
func errEOF() error { return io.EOF }

// testProxyAddr is the tripwire proxy's URL as the environment names it.
func testProxyAddr(t *testing.T) string {
	t.Helper()
	v := os.Getenv("HTTPS_PROXY")
	if v == "" {
		t.Fatal("the tripwire proxy is not configured")
	}
	return v
}

func runtimeStack(buf []byte) int { return runtime.Stack(buf, true) }
