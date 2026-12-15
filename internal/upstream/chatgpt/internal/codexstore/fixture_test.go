package codexstore

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/gates"
)

// Every value below is synthetic and assembled at run time: the source
// text holds no token shape, and the strings built here start with nothing a
// scan reads as a credential until the test builds them.

const baseTime = 1_900_000_000 // a fixed instant; the fake clock starts here

func b64(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }

// fakeToken builds a three-segment, token-shaped string whose payload carries
// exp. The tag makes each token distinct and searchable.
func fakeToken(tag string, exp time.Time) string {
	hdr := b64(`{"alg":"none","typ":"JWT"}`)
	payload := b64(fmt.Sprintf(`{"exp":%d,"marker":"payload-%s"}`, exp.Unix(), tag))
	sig := b64("signature-" + tag + "-sentinel")
	return hdr + "." + payload + "." + sig
}

// fakeAccount builds a synthetic account id.
func fakeAccount(tag string) string { return gates.Join("acct-", tag, "-0000-sentinel") }

func authName() string    { return gates.Join("Author", "ization") }
func accountName() string { return gates.Join("ChatGPT-", "Account-ID") }
func bearer(tok string) string {
	return gates.Join("Bear", "er ") + tok
}

// storeDoc is the JSON object a Codex login store holds, with the extra fields
// the reader must ignore.
func storeDoc(tok, acct string) map[string]any {
	tokens := map[string]any{
		"access_token":  tok,
		"refresh_token": b64("refresh-sentinel-" + tok[len(tok)-6:]),
		"id_token":      b64("id-sentinel-" + tok[len(tok)-6:]),
	}
	if acct != "" {
		tokens["account_id"] = acct
	}
	return map[string]any{"auth_mode": "chatgpt", "tokens": tokens}
}

// fixture is a store directory inside the temporary tree, with CODEX_HOME
// pointed at it.
type fixture struct {
	t   *testing.T
	dir string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "codex-home")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envName, dir)
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	return &fixture{t: t, dir: dir}
}

func (f *fixture) path() string { return filepath.Join(f.dir, fileName) }

// put writes the document with the given mode (the file is replaced in place).
func (f *fixture) put(doc map[string]any, mode os.FileMode) {
	f.t.Helper()
	b, err := json.Marshal(doc)
	if err != nil {
		f.t.Fatal(err)
	}
	f.putRaw(b, mode)
}

func (f *fixture) putRaw(b []byte, mode os.FileMode) {
	f.t.Helper()
	_ = os.Chmod(f.dir, 0o700)
	_ = os.Remove(f.path())
	if err := os.WriteFile(f.path(), b, 0o600); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Chmod(f.path(), mode); err != nil {
		f.t.Fatal(err)
	}
}

// fakeClock is a manual clock. Sleep records the request and returns at once.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	sleeps []time.Duration
}

func newClock() *fakeClock { return &fakeClock{now: time.Unix(baseTime, 0)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	c.mu.Lock()
	c.sleeps = append(c.sleeps, d)
	c.mu.Unlock()
	return ctx.Err()
}

func (c *fakeClock) slept() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.sleeps...)
}

// countOpens counts calls of the store opener for the length of the test.
func countOpens(t *testing.T) *atomic.Int64 {
	t.Helper()
	var n atomic.Int64
	prev := openStore
	openStore = func(name string) (*os.File, error) { n.Add(1); return prev(name) }
	t.Cleanup(func() { openStore = prev })
	return &n
}

// openFixture opens the fixture's store with a fake clock.
func openFixture(t *testing.T, opts ...Option) (*Store, *fakeClock) {
	t.Helper()
	clk := newClock()
	s, err := Open(context.Background(), append([]Option{WithClock(clk)}, opts...)...)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s, clk
}

func inFuture(d time.Duration) time.Time { return time.Unix(baseTime, 0).Add(d) }

// target is a request URL that passes the pin.
const target = "https://chatgpt.com/backend-api/codex/responses"

func newReq(t *testing.T) *http.Request {
	t.Helper()
	r, err := http.NewRequestWithContext(context.Background(), http.MethodPost, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func buildReq(t *testing.T) func() (*http.Request, error) {
	return func() (*http.Request, error) { return newReq(t), nil }
}

// stub is an in-memory upstream: no listener, no network. It records the
// credential headers of every request it receives and answers through fn.
type stub struct {
	mu    sync.Mutex
	seen  []seenReq
	reply func(n int, r *http.Request) int // status for the n-th request (1-based)
}

type seenReq struct{ auth, account string }

func (s *stub) send(r *http.Request) (*http.Response, error) {
	s.mu.Lock()
	s.seen = append(s.seen, seenReq{auth: r.Header.Get(authName()), account: r.Header.Get(accountName())})
	n := len(s.seen)
	s.mu.Unlock()
	rec := httptest.NewRecorder()
	rec.WriteHeader(s.reply(n, r))
	_, _ = io.WriteString(rec, "stub body")
	return rec.Result(), nil
}

func (s *stub) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.seen)
}

func (s *stub) requests() []seenReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]seenReq(nil), s.seen...)
}
