package codexstore

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/gates"
)

func TestHarnessIsolation(t *testing.T) {
	for _, k := range []string{"HOME", "TMPDIR", envName} {
		if v := os.Getenv(k); !withinRoot(v) {
			t.Errorf("%s is outside the temporary tree", k)
		}
	}
	if !withinRoot(t.TempDir()) {
		t.Error("t.TempDir is outside the temporary tree")
	}
	// An unset CODEX_HOME resolves under the temporary HOME, never a real home.
	t.Setenv(envName, "")
	if err := os.Unsetenv(envName); err != nil {
		t.Fatal(err)
	}
	dir, err := storeDir()
	if err != nil {
		t.Fatal(err)
	}
	if !withinRoot(dir) {
		t.Errorf("fallback directory %q is outside the temporary tree", dir)
	}
	if _, err := Open(context.Background()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("an unset location with no store must be a missing-store refusal, got %v", err)
	}
}

func TestLoadDecodesThreeFieldsAndIgnoresTheRest(t *testing.T) {
	f := newFixture(t)
	tok, acct := fakeToken("one", inFuture(time.Hour)), fakeAccount("one")
	f.put(storeDoc(tok, acct), 0o600)
	s, _ := openFixture(t)
	p := s.cur.Load()
	if p.token.value() != tok || p.account.value() != acct || !p.hasAccount {
		t.Fatal("the pair was not decoded as written")
	}
	if !p.exp.Equal(inFuture(time.Hour)) {
		t.Errorf("exp = %v", p.exp)
	}
	if s.Path() != f.path() {
		t.Error("Path is not the fixture location")
	}
}

func TestLoadAccountIDAbsentIsNotARefusal(t *testing.T) {
	f := newFixture(t)
	f.put(storeDoc(fakeToken("na", inFuture(time.Hour)), ""), 0o600)
	s, _ := openFixture(t)
	if s.cur.Load().hasAccount {
		t.Fatal("no account id in the store, yet one is held")
	}
	st := &stub{reply: func(int, *http.Request) int { return 200 }}
	if _, err := s.Do(context.Background(), buildReq(t), st.send); err != nil {
		t.Fatal(err)
	}
	if got := st.requests()[0]; got.account != "" {
		t.Error("an account header was sent although the store has no account id")
	}
}

func TestRefusals(t *testing.T) {
	good := func() map[string]any { return storeDoc(fakeToken("r", inFuture(time.Hour)), fakeAccount("r")) }
	with := func(mut func(m map[string]any)) map[string]any { m := good(); mut(m); return m }
	setTok := func(m map[string]any, k string, v any) { m["tokens"].(map[string]any)[k] = v }
	keyName := gates.Join("OPENAI_", "API_KEY")
	sentinel := "api-key-sentinel-value"

	cases := []struct {
		name   string
		doc    map[string]any
		mode   os.FileMode
		reason Reason
	}{
		{"auth_mode absent", with(func(m map[string]any) { delete(m, "auth_mode") }), 0o600, ReasonNotChatGPTMode},
		{"auth_mode apikey", with(func(m map[string]any) { m["auth_mode"] = "apikey" }), 0o600, ReasonNotChatGPTMode},
		{"api key present", with(func(m map[string]any) { m[keyName] = sentinel }), 0o600, ReasonAPIKeyPresent},
		{"api key an object", with(func(m map[string]any) { m[keyName] = map[string]any{"a": 1} }), 0o600, ReasonAPIKeyPresent},
		{"token empty", with(func(m map[string]any) { setTok(m, "access_token", "") }), 0o600, ReasonNoToken},
		{"token absent", with(func(m map[string]any) { delete(m["tokens"].(map[string]any), "access_token") }), 0o600, ReasonNoToken},
		{"token not three segments", with(func(m map[string]any) { setTok(m, "access_token", "opaque-token-value") }), 0o600, ReasonBadExpiry},
		{"token payload not base64", with(func(m map[string]any) { setTok(m, "access_token", "aaa.!!!.ccc") }), 0o600, ReasonBadExpiry},
		{"token no exp", with(func(m map[string]any) { setTok(m, "access_token", b64("{}")+"."+b64(`{"sub":"x"}`)+".c") }), 0o600, ReasonBadExpiry},
		{"token exp negative", with(func(m map[string]any) { setTok(m, "access_token", b64("{}")+"."+b64(`{"exp":-5}`)+".c") }), 0o600, ReasonBadExpiry},
		{"token has a space", with(func(m map[string]any) { setTok(m, "access_token", "a b") }), 0o600, ReasonMalformed},
		{"token has a newline", with(func(m map[string]any) { setTok(m, "access_token", "a\nb") }), 0o600, ReasonMalformed},
		{"account id has a newline", with(func(m map[string]any) { setTok(m, "account_id", "x\r\ny") }), 0o600, ReasonMalformed},
		{"account id too long", with(func(m map[string]any) { setTok(m, "account_id", strings.Repeat("a", maxAccountBytes+1)) }), 0o600, ReasonMalformed},
		{"token of the wrong JSON type", with(func(m map[string]any) { setTok(m, "access_token", 42) }), 0o600, ReasonMalformed},
		{"mode 0640", good(), 0o640, ReasonLooseMode},
		{"mode 0604", good(), 0o604, ReasonLooseMode},
		{"mode 0644", good(), 0o644, ReasonLooseMode},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.put(c.doc, c.mode)
			clk := newClock()
			_, err := Open(context.Background(), WithClock(clk))
			var se *StoreError
			if !errors.As(err, &se) {
				t.Fatalf("want a StoreError, got %v", err)
			}
			if se.Reason() != c.reason || !errors.Is(err, ErrStoreInvalid) || errors.Is(err, ErrStoreExpired) {
				t.Errorf("reason = %q (%v), want %q in class store_invalid", se.Reason(), err, c.reason)
			}
			if se.ErrorClass() != "store_invalid" {
				t.Errorf("class = %q", se.ErrorClass())
			}
			if c.reason == ReasonLooseMode && se.Mode() != c.mode {
				t.Errorf("mode = %o, want %o", se.Mode(), c.mode)
			}
			for _, leak := range []string{f.dir, sentinel, "sentinel"} {
				if strings.Contains(err.Error(), leak) {
					t.Errorf("error text %q carries %q", err.Error(), leak)
				}
			}
			if len(clk.slept()) != 0 {
				t.Errorf("a non-transient refusal slept %v", clk.slept())
			}
		})
	}

	t.Run("api key empty forms are accepted", func(t *testing.T) {
		for _, v := range []any{"", nil} {
			f := newFixture(t)
			f.put(with(func(m map[string]any) { m[keyName] = v }), 0o600)
			openFixture(t)
		}
	})

	t.Run("missing store", func(t *testing.T) {
		f := newFixture(t)
		_, err := Open(context.Background(), WithClock(newClock()))
		var se *StoreError
		if !errors.As(err, &se) || se.Reason() != ReasonMissing || !errors.Is(err, fs.ErrNotExist) || !errors.Is(err, ErrStoreInvalid) {
			t.Fatalf("got %v", err)
		}
		if strings.Contains(err.Error(), f.dir) {
			t.Error("the error names the directory")
		}
	})

	t.Run("a directory at the path", func(t *testing.T) {
		f := newFixture(t)
		if err := os.Mkdir(f.path(), 0o700); err != nil {
			t.Fatal(err)
		}
		_, err := Open(context.Background(), WithClock(newClock()))
		var se *StoreError
		if !errors.As(err, &se) || se.Reason() != ReasonNotRegular {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("owner check", func(t *testing.T) {
		f := newFixture(t)
		f.put(good(), 0o600)
		prev := currentUID
		currentUID = func() int { return prev() + 1 }
		t.Cleanup(func() { currentUID = prev })
		_, err := Open(context.Background(), WithClock(newClock()))
		var se *StoreError
		if !errors.As(err, &se) || se.Reason() != ReasonWrongOwner {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("size ceiling", func(t *testing.T) {
		f := newFixture(t)
		pad := bytes.Repeat([]byte(" "), maxStoreBytes) // valid JSON whitespace, one byte over with the object
		f.putRaw(append([]byte("{}"), pad...), 0o600)
		_, err := Open(context.Background(), WithClock(newClock()))
		var se *StoreError
		if !errors.As(err, &se) || se.Reason() != ReasonTooLarge {
			t.Fatalf("got %v", err)
		}
		// exactly the ceiling is not refused for size (it is refused for shape)
		f.putRaw(append([]byte("{}"), bytes.Repeat([]byte(" "), maxStoreBytes-2)...), 0o600)
		_, err = Open(context.Background(), WithClock(newClock()))
		if !errors.As(err, &se) || se.Reason() != ReasonNotChatGPTMode {
			t.Fatalf("at the ceiling: got %v", err)
		}
	})
}

// scriptedReads makes the opener rewrite the store before each open from a
// script, so a "short read" is real bytes on disk.
func scriptedReads(t *testing.T, f *fixture, script ...[]byte) *int {
	t.Helper()
	n := 0
	prev := openStore
	openStore = func(name string) (*os.File, error) {
		i := n
		if i >= len(script) {
			i = len(script) - 1
		}
		n++
		if err := os.WriteFile(f.path(), script[i], 0o600); err != nil {
			t.Fatal(err)
		}
		return prev(name)
	}
	t.Cleanup(func() { openStore = prev })
	return &n
}

func TestTransientReadsRecover(t *testing.T) {
	f := newFixture(t)
	f.put(storeDoc(fakeToken("t", inFuture(time.Hour)), fakeAccount("t")), 0o600)
	full, err := os.ReadFile(f.path())
	if err != nil {
		t.Fatal(err)
	}
	for name, short := range map[string][]byte{
		"empty file":        {},
		"half an object":    full[:len(full)/2],
		"unterminated text": []byte(`{"auth_mode":"chat`),
	} {
		t.Run(name, func(t *testing.T) {
			reads := scriptedReads(t, f, short, short, full)
			clk := newClock()
			s, err := Open(context.Background(), WithClock(clk))
			if err != nil {
				t.Fatalf("a short read followed by a good one must recover: %v", err)
			}
			if *reads != 3 || len(clk.slept()) != 2 || clk.slept()[0] != transientGap {
				t.Errorf("reads=%d sleeps=%v", *reads, clk.slept())
			}
			if !s.cur.Load().token.IsSet() {
				t.Error("no token after recovery")
			}
		})
	}
}

func TestPersistentShortReadFails(t *testing.T) {
	f := newFixture(t)
	short := []byte(`{"auth_mode":`)
	reads := scriptedReads(t, f, short)
	clk := newClock()
	_, err := Open(context.Background(), WithClock(clk))
	var se *StoreError
	if !errors.As(err, &se) || se.Reason() != ReasonMalformed || !errors.Is(err, ErrStoreInvalid) {
		t.Fatalf("got %v", err)
	}
	// the first read plus three retries, 100 ms apart: about 300 ms in all
	if *reads != 1+transientRetries || len(clk.slept()) != transientRetries {
		t.Errorf("reads=%d sleeps=%v", *reads, clk.slept())
	}
	var total time.Duration
	for _, d := range clk.slept() {
		total += d
	}
	if total != 300*time.Millisecond {
		t.Errorf("total pause = %v", total)
	}
}

func TestWrongTypeIsNotRetried(t *testing.T) {
	f := newFixture(t)
	reads := scriptedReads(t, f, []byte(`{"auth_mode":"chatgpt","tokens":{"access_token":5}}`))
	clk := newClock()
	if _, err := Open(context.Background(), WithClock(clk)); err == nil {
		t.Fatal("want a refusal")
	}
	if *reads != 1 || len(clk.slept()) != 0 {
		t.Errorf("a type error is not a short read: reads=%d sleeps=%v", *reads, clk.slept())
	}
}

func TestTransientRetryHonoursContext(t *testing.T) {
	f := newFixture(t)
	scriptedReads(t, f, []byte(`{`))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Open(ctx, WithClock(newClock())); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}
