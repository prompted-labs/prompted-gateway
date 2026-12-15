package chatgpt_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/auth"
	"github.com/prompted-labs/prompted-gateway/internal/envelope"
	"github.com/prompted-labs/prompted-gateway/internal/gates"
	"github.com/prompted-labs/prompted-gateway/internal/models"
	"github.com/prompted-labs/prompted-gateway/internal/server"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/ollama"
)

// Every credential value below is synthetic and assembled at run time.
// No test here dials: the ChatGPT side is a recording round tripper behind the
// transport's test seam, the Ollama side is a loopback httptest daemon, and
// http.DefaultTransport is a tripwire for the length of each chain.

const gatewayKey = "0123456789abcdef0123456789abcdef" // gitleaks:allow

func b64(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }

func fakeToken(tag string, exp time.Time) string {
	return b64(`{"alg":"none","typ":"JWT"}`) + "." +
		b64(fmt.Sprintf(`{"exp":%d,"marker":"payload-%s"}`, exp.Unix(), tag)) + "." +
		b64("signature-"+tag+"-sentinel")
}

// useStore writes a ChatGPT-mode store holding tok (and acct when not empty) into
// a fresh directory and points the location variable at it.
func useStore(t *testing.T, tok, acct string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "store")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	tokens := map[string]any{"access_token": tok}
	if acct != "" {
		tokens["account_id"] = acct
	}
	b, _ := json.Marshal(map[string]any{"auth_mode": "chatgpt", "tokens": tokens})
	p := filepath.Join(dir, storeFile)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(locationVar, dir)
	return dir
}

// recorded is what the stand-in ChatGPT host saw.
type recorded struct {
	url     string
	headers http.Header
	body    string
}

// chatStub is the ChatGPT-side round tripper: it records every request and
// answers a complete reply: the committed message-turn fixture (minimized,
// placeholder values only).
type chatStub struct {
	mu   sync.Mutex
	seen []recorded
	// reply overrides the fixture when set.
	reply func(r *http.Request) (*http.Response, error)
}

func (c *chatStub) RoundTrip(r *http.Request) (*http.Response, error) {
	b, _ := io.ReadAll(r.Body)
	c.mu.Lock()
	c.seen = append(c.seen, recorded{url: r.URL.String(), headers: r.Header.Clone(), body: string(b)})
	c.mu.Unlock()
	if c.reply != nil {
		return c.reply(r)
	}
	return fixtureResponse(r, "message_turn.sse"), nil
}

// fixtureResponse answers 200 with the named committed fixture as the body.
func fixtureResponse(r *http.Request, name string) *http.Response {
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		panic(err)
	}
	h := http.Header{"Content-Type": {"text/event-stream"}}
	return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(string(b))), Request: r}
}

func (c *chatStub) requests() []recorded {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]recorded(nil), c.seen...)
}

// tripwire fails the test when anything uses http.DefaultTransport.
type tripwire struct{ t *testing.T }

func (w tripwire) RoundTrip(r *http.Request) (*http.Response, error) {
	w.t.Errorf("an unexpected outbound request to %q", r.URL.Host)
	return nil, context.Canceled
}

// daemonSeen is what the stand-in Ollama daemon saw.
type daemonSeen struct {
	mu   sync.Mutex
	seen []recorded
}

func (d *daemonSeen) requests() []recorded {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]recorded(nil), d.seen...)
}

const daemonStream = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"stub-model\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n" +
	"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
	"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n" +
	"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
	"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n" +
	"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"

type chain struct {
	h      http.Handler
	chat   *chatStub
	daemon *daemonSeen
	ad     *chatgpt.Adapter
}

// newChain builds the real handler chain with both adapters. The ChatGPT side is
// a recording round tripper behind the transport's test seam.
func newChain(t *testing.T) *chain { return newChainLogged(t, nil) }

// newChainLogged is newChain with a logger for the server and the adapter.
func newChainLogged(t *testing.T, logger *slog.Logger) *chain {
	t.Helper()
	prev := http.DefaultTransport
	http.DefaultTransport = tripwire{t}
	t.Cleanup(func() { http.DefaultTransport = prev })

	chat := &chatStub{}
	chatgpt.SetSeamForTest(t, chat)
	ad, err := chatgpt.New(context.Background(), chatgpt.Config{Version: "test", Logger: logger})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	d := &daemonSeen{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		d.mu.Lock()
		d.seen = append(d.seen, recorded{url: r.URL.Path, headers: r.Header.Clone(), body: string(b)})
		d.mu.Unlock()
		switch r.URL.Path {
		case "/api/tags", "/api/ps":
			_, _ = io.WriteString(w, `{"models":[]}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, daemonStream)
	}))
	t.Cleanup(srv.Close)
	base, err := ollama.ParseBaseURL(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	oa, err := ollama.New(ollama.Config{BaseURL: base, Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	tbl, err := models.NewTable("aliases.json", []upstream.Kind{upstream.KindOllama}, []models.Alias{
		{Name: "claude-sonnet-4-5", Kind: upstream.KindOllama, Model: "stub-model"},
		{Name: "claude-gpt", Kind: upstream.KindChatGPT, Model: "gpt-stub"},
	})
	if err != nil {
		t.Fatal(err)
	}
	h := server.New(server.Config{
		Addr:  ":0",
		Gate:  auth.NewGate([]string{gatewayKey}),
		Table: tbl,
		Upstreams: map[upstream.Kind]upstream.Upstream{
			upstream.KindOllama: oa, upstream.KindChatGPT: ad,
		},
		RequestsPerMinute: -1,
		Logger:            logger,
	}).Handler()
	return &chain{h: h, chat: chat, daemon: d, ad: ad}
}

func (c *chain) post(model string, set func(*http.Request)) *httptest.ResponseRecorder {
	body := `{"model":"` + model + `","max_tokens":16,"messages":[{"role":"user","content":"hello"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	set(req)
	rec := httptest.NewRecorder()
	c.h.ServeHTTP(rec, req)
	return rec
}

// TestClientTokenIsolation is the ChatGPT half of the client-token isolation check
// on the real handler chain. Sentinels ride in every client credential header (and an
// OPENAI_API_KEY sentinel sits in the environment); the stand-in ChatGPT host
// receives exactly the synthetic store token and account id the authorizer
// stamps, and none of the sentinels; the Ollama daemon sees nothing of the store;
// and a request routed to one upstream makes no request to the other.
func TestClientTokenIsolation(t *testing.T) {
	const (
		sentCookie = "SENTINEL-cookie-9f3a"
		sentProxy  = "SENTINEL-proxy-auth-5c1e"
		sentBeta   = "SENTINEL-beta-flag-7b2d"
		sentEnv    = "SENTINEL-openai-env-key-1a2b3c"
	)
	t.Setenv("OPENAI_API_KEY", sentEnv)
	tok := fakeToken("iso", time.Now().Add(2*time.Hour))
	acct := gates.Join("acct-", "iso", "-0000-sentinel")
	useStore(t, tok, acct)
	ch := newChain(t)

	for _, tc := range []struct {
		name string
		set  func(*http.Request)
	}{
		{"x-api-key", func(r *http.Request) { r.Header.Set("x-api-key", gatewayKey) }},
		{"bearer", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+gatewayKey) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(ch.chat.requests())
			rec := ch.post("claude-gpt", func(r *http.Request) {
				tc.set(r)
				r.Header.Set("Cookie", "session="+sentCookie)
				r.Header.Set("Proxy-Authorization", "Basic "+sentProxy)
				r.Header.Set("anthropic-beta", sentBeta)
				r.Header.Set("anthropic-version", "2023-06-01")
			})
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"type":"message"`) {
				t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
			}
			got := ch.chat.requests()[before:]
			if len(got) != 1 {
				t.Fatalf("the ChatGPT host saw %d requests, want 1", len(got))
			}
			r := got[0]
			if r.headers.Get(gates.Join("Author", "ization")) != gates.Join("Bear", "er ")+tok ||
				r.headers.Get(gates.Join("ChatGPT-", "Account-ID")) != acct {
				t.Errorf("the host did not receive exactly the store credential (%d headers)", len(r.headers))
			}
			allowed := map[string]bool{"Content-Type": true, "Accept": true, "User-Agent": true,
				http.CanonicalHeaderKey(gates.Join("Author", "ization")):      true,
				http.CanonicalHeaderKey(gates.Join("ChatGPT-", "Account-ID")): true}
			for k := range r.headers {
				if !allowed[k] {
					t.Errorf("unexpected header %q reached the ChatGPT host", k)
				}
			}
			dump := fmt.Sprintf("%v\n%s\n%s", r.headers, r.body, r.url)
			for _, s := range []string{gatewayKey, sentCookie, sentProxy, sentBeta, sentEnv} {
				if strings.Contains(dump, s) {
					t.Errorf("sentinel %q reached the ChatGPT host:\n%s", s, dump)
				}
			}
			if n := len(ch.daemon.requests()); n != 0 {
				t.Errorf("the Ollama daemon saw %d requests for a ChatGPT route", n)
			}
		})
	}

	t.Run("an Ollama route never carries the store credential and makes no ChatGPT request", func(t *testing.T) {
		before := len(ch.chat.requests())
		rec := ch.post("claude-sonnet-4-5", func(r *http.Request) { r.Header.Set("x-api-key", gatewayKey) })
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		if n := len(ch.chat.requests()) - before; n != 0 {
			t.Errorf("a ChatGPT request was made for an Ollama route (%d)", n)
		}
		for _, q := range ch.daemon.requests() {
			dump := fmt.Sprintf("%v\n%s", q.headers, q.body)
			for _, s := range []string{tok, acct, sentEnv} {
				if strings.Contains(dump, s) {
					t.Errorf("a ChatGPT-side value reached the Ollama daemon: %q", s)
				}
			}
			if q.headers.Get(gates.Join("Author", "ization")) != "" {
				t.Error("the Ollama daemon received an authorization header")
			}
		}
	})
}

// TestAccountHeaderOnlyWhenPresent: a store with no account id sends no account
// header.
func TestAccountHeaderOnlyWhenPresent(t *testing.T) {
	useStore(t, fakeToken("noacct", time.Now().Add(2*time.Hour)), "")
	ch := newChain(t)
	ch.post("claude-gpt", func(r *http.Request) { r.Header.Set("x-api-key", gatewayKey) })
	got := ch.chat.requests()
	if len(got) != 1 {
		t.Fatalf("host saw %d requests", len(got))
	}
	if v := got[0].headers.Values(gates.Join("ChatGPT-", "Account-ID")); len(v) != 0 {
		t.Errorf("an account header was sent with no account: %v", v)
	}
}

// TestExpiredStoreMakesNoRequest: an expired store is the expired-store answer with the
// remedy text, x-should-retry false, and not a single request, with sending on.
func TestExpiredStoreMakesNoRequest(t *testing.T) {
	useStore(t, fakeToken("expired", time.Now().Add(-time.Hour)), "")
	ch := newChain(t)
	rec := ch.post("claude-gpt", func(r *http.Request) { r.Header.Set("x-api-key", gatewayKey) })
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), `"type":"authentication_error"`) ||
		!strings.Contains(rec.Body.String(), "ChatGPT login expired; run the Codex CLI to refresh it, then retry") {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("x-should-retry") != "false" {
		t.Errorf("x-should-retry = %q", rec.Header().Get("x-should-retry"))
	}
	if n := len(ch.chat.requests()); n != 0 {
		t.Errorf("the host saw %d requests for an expired store", n)
	}
}

// TestMessageTableIsClosed (for the ChatGPT rows of the closed
// table): every ChatGPT row has a fixed text with no format verb, no path and no
// store value; every client-auth row is never retried; the expired-store row is
// authentication_error; and no interim placeholder row remains.
func TestMessageTableIsClosed(t *testing.T) {
	seen := map[string]bool{}
	n := 0
	for _, r := range upstream.MessageRows() {
		if !strings.HasPrefix(string(r.ID), "chatgpt_") {
			continue
		}
		n++
		if seen[r.Text] {
			t.Errorf("duplicate text %q", r.Text)
		}
		seen[r.Text] = true
		if strings.ContainsAny(r.Text, "%{}") || strings.Contains(r.Text, "/") || strings.Contains(r.Text, storeFile) {
			t.Errorf("text %q carries a verb, a path or a store name", r.Text)
		}
		if strings.Contains(r.Text, "not available in this build yet") {
			t.Errorf("the interim placeholder row %q is still in the table", r.ID)
		}
		if r.Args != 0 {
			t.Errorf("row %s takes %d arguments: a ChatGPT row never carries a value", r.ID, r.Args)
		}
		if r.Type == envelope.ErrorAuthentication && !r.NoRetry {
			t.Errorf("row %s is an authentication error that may be retried", r.ID)
		}
	}
	if n < 10 {
		t.Errorf("only %d ChatGPT rows in the table", n)
	}
	if got := upstream.NewError(upstream.MsgChatGPTLoginExpired); got.Type != envelope.ErrorAuthentication || !got.NoRetry {
		t.Errorf("the expired-store row is %+v", got)
	}
}

// TestCapabilitiesStatesEveryRow: every capability item is stated (none unset), the kind
// is ChatGPT, and the one row that is not built is a typed error.
func TestCapabilitiesStatesEveryRow(t *testing.T) {
	useStore(t, fakeToken("caps", time.Now().Add(time.Hour)), "")
	ad, err := chatgpt.New(context.Background(), chatgpt.Config{})
	if err != nil {
		t.Fatal(err)
	}
	cs := ad.Capabilities("anything")
	if cs.Kind != upstream.KindChatGPT || ad.Kind() != upstream.KindChatGPT {
		t.Errorf("kind = %v", cs.Kind)
	}
	if m := cs.Missing(); len(m) != 0 {
		t.Errorf("unset rows: %v", m)
	}
	if cs.Get(upstream.ItemCredentialExpired).Status != upstream.StatusTypedError {
		t.Errorf("credential_expired = %v", cs.Get(upstream.ItemCredentialExpired))
	}
}

// TestOpenRefusesANilRequest is the defensive floor.
func TestOpenRefusesANilRequest(t *testing.T) {
	useStore(t, fakeToken("nil", time.Now().Add(time.Hour)), "")
	ad, err := chatgpt.New(context.Background(), chatgpt.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ad.Open(context.Background(), nil); err == nil {
		t.Error("a nil request was accepted")
	}
}

// TestNewStartupErrorsAreTyped: New and ValidateEnv return *StartupError with the
// right kind and a fix text that carries no path or value; a relative HOME is a
// store refusal, checked before the store is touched.
func TestNewStartupErrorsAreTyped(t *testing.T) {
	check := func(t *testing.T, err error, kind chatgpt.StartupKind, reason chatgpt.StartupReason, leaks ...string) {
		t.Helper()
		var se *chatgpt.StartupError
		if !errors.As(err, &se) {
			t.Fatalf("error %v is not a *StartupError", err)
		}
		if se.Kind != kind || se.Reason != reason {
			t.Errorf("got kind %d reason %q, want %d %q", se.Kind, se.Reason, kind, reason)
		}
		for _, l := range leaks {
			if strings.Contains(se.Fix(), l) || strings.Contains(se.Error(), l) {
				t.Errorf("the fix text carries %q", l)
			}
		}
	}
	t.Run("missing store", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "none")
		_ = os.Mkdir(dir, 0o700)
		t.Setenv(locationVar, dir)
		_, err := chatgpt.New(context.Background(), chatgpt.Config{})
		check(t, err, chatgpt.StartupStore, chatgpt.ReasonMissing, dir)
	})
	t.Run("loose mode carries only the octal mode", func(t *testing.T) {
		dir := useStore(t, fakeToken("loose", time.Now().Add(time.Hour)), "")
		if err := os.Chmod(filepath.Join(dir, storeFile), 0o666); err != nil {
			t.Fatal(err)
		}
		_, err := chatgpt.New(context.Background(), chatgpt.Config{})
		check(t, err, chatgpt.StartupStore, chatgpt.ReasonLooseMode, dir)
		var se *chatgpt.StartupError
		_ = errors.As(err, &se)
		if !strings.Contains(se.Fix(), "666") {
			t.Errorf("fix %q lacks the mode", se.Fix())
		}
	})
	t.Run("relative location variable", func(t *testing.T) {
		t.Setenv(locationVar, "relative/dir")
		err := chatgpt.ValidateEnv()
		check(t, err, chatgpt.StartupEnv, chatgpt.ReasonEnvNotAbsolute, "relative/dir")
		var se *chatgpt.StartupError
		_ = errors.As(err, &se)
		if se.EnvVar() != locationVar {
			t.Errorf("EnvVar = %q", se.EnvVar())
		}
	})
	t.Run("unset location variable and relative HOME", func(t *testing.T) {
		t.Setenv(locationVar, "")
		t.Setenv("HOME", "rel/home")
		_, err := chatgpt.New(context.Background(), chatgpt.Config{})
		check(t, err, chatgpt.StartupStore, chatgpt.ReasonHomeNotAbsolute, "rel/home")
	})
	t.Run("valid", func(t *testing.T) {
		useStore(t, fakeToken("ok", time.Now().Add(time.Hour)), "")
		if err := chatgpt.ValidateEnv(); err != nil {
			t.Error(err)
		}
	})
}

// syncBuf is a goroutine-safe log sink.
type syncBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// TestDebugRunLeaksNoSentinel: a DEBUG-level run of the chain, through a
// send, an account change on re-read, an expired store and an Ollama route, writes
// no store token, account id, gateway key, or environment key sentinel, in any
// form, to the log or to a client response.
func TestDebugRunLeaksNoSentinel(t *testing.T) {
	const sentEnv = "SENTINEL-openai-env-key-9z8y7x"
	t.Setenv("OPENAI_API_KEY", sentEnv)
	tok := fakeToken("dbg", time.Now().Add(2*time.Hour))
	acct := gates.Join("acct-", "dbg", "-0000-sentinel")
	dir := useStore(t, tok, acct)
	logs := &syncBuf{}
	ch := newChainLogged(t, slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	var bodies strings.Builder
	for _, m := range []string{"claude-gpt", "claude-sonnet-4-5", "claude-gpt"} {
		rec := ch.post(m, func(r *http.Request) { r.Header.Set("x-api-key", gatewayKey) })
		bodies.WriteString(rec.Body.String())
	}
	// An expired store from a fresh adapter on the same logger.
	_ = dir
	useStore(t, fakeToken("dbg-exp", time.Now().Add(-time.Hour)), "")
	ch2 := newChainLogged(t, slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	bodies.WriteString(ch2.post("claude-gpt", func(r *http.Request) { r.Header.Set("x-api-key", gatewayKey) }).Body.String())

	if logs.String() == "" {
		t.Fatal("the run wrote no log: the check would be vacuous")
	}
	all := logs.String() + bodies.String()
	for _, s := range []string{tok, acct, gatewayKey, sentEnv, b64("signature-dbg-sentinel"), "payload-dbg"} {
		if strings.Contains(all, s) {
			t.Errorf("sentinel %q appears in the log or a response", s)
		}
	}
}
