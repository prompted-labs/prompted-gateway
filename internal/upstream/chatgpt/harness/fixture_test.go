package harness

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/gates"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/internal/codexstore"
)

// Every value below is synthetic and assembled at run time, so no test
// source holds a credential shape whole. No test reads or names the real Codex
// store: every test that opens a store pins HOME and CODEX_HOME to temporary
// directories first (pinStore).

// fixedNow is the clock every offline test uses: 2026-12-13 20:41:07 UTC.
var fixedNow = time.Date(2026, 12, 13, 20, 41, 7, 0, time.UTC)

// scanWithGates is the real content-scan column, injected the way a live run
// injects it.
func scanWithGates(_ string, data []byte) []string { return gates.ContentScanPatternNames(data) }

func opaqueVal(tag string, n int) string {
	const filler = "q7k2m9x4w1z8c5v3b6n0"
	s := tag
	for i := 0; len(s) < n; i++ {
		s += string(filler[i%len(filler)])
	}
	return s[:n]
}

// synthJWT returns a three-segment token whose payload carries exp.
func synthJWT(tag string, exp time.Time) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"none"}`)) + "." + enc([]byte(`{"exp":`+strconv.FormatInt(exp.Unix(), 10)+`,"t":"`+tag+`"}`)) + "." + "sig" + opaqueVal(tag, 24)
}

func synthUUID(tag string) string {
	src := opaqueVal(tag, 32)
	hex := make([]byte, len(src))
	for i := 0; i < len(src); i++ {
		hex[i] = "0123456789abcdef"[int(src[i])%16]
	}
	h := string(hex)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// storeFixture is a synthetic store in a temporary directory.
type storeFixture struct {
	dir     string
	file    string
	token   string
	account string
}

// pinStore points HOME and CODEX_HOME at temporary directories and writes a
// synthetic login store (mode 0600 in a 0700 directory) with a token that
// expires in an hour. The location variable is set to the directory, so the
// real store is never reachable from the test.
func pinStore(t *testing.T, tag string) storeFixture {
	t.Helper()
	base := t.TempDir()
	home := filepath.Join(base, "pgwh-user-"+tag)
	codex := filepath.Join(base, "pgwh-store-"+tag)
	for _, d := range []string{home, codex} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", codex)
	f := storeFixture{dir: codex, file: filepath.Join(codex, "auth."+"json"), token: synthJWT(tag, time.Now().Add(time.Hour)), account: synthUUID(tag)}
	f.write(t, f.token, f.account)
	return f
}

func (f storeFixture) write(t *testing.T, token, account string) {
	t.Helper()
	body := map[string]any{
		"auth_mode": "chatgpt",
		"tokens":    map[string]any{"access_" + "token": token, "account_" + "id": account},
	}
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.file, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f storeFixture) open(t *testing.T) *codexstore.Store {
	t.Helper()
	st, err := codexstore.Open(context.Background())
	if err != nil {
		t.Fatalf("open the synthetic store: %v", err)
	}
	return st
}

// newHarness builds a harness over a temporary root with the fixed clock and the
// real content scan.
func newHarness(t *testing.T) *Harness {
	t.Helper()
	root := t.TempDir()
	h, err := New(Config{Root: root, Clock: func() time.Time { return fixedNow }, Scan: scanWithGates})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// dirNames lists the file names in dir.
func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out
}

func archiveDir(h *Harness) string {
	return filepath.Join(h.root, "test-output", h.thing, fixedNow.Format("2006-01-02"))
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }
