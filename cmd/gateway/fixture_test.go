package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Everything here is synthetic. No test in this package may reach the real login
// store: TestMain (main_test.go) pins HOME, TMPDIR and the store-location
// variable to a temporary tree before any test runs, and gives that tree a valid
// fixture store, because most startup tests use an alias table that enables the
// ChatGPT upstream and so open the store.

// Names of the store-location variable and the store file, spelled only in tests.
const (
	testCodexHomeVar = "CODEX_HOME"
	testStoreFile    = "auth.json"
)

func rawB64(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }

// fixtureToken builds a three-segment, token-shaped string whose payload carries
// exp. The tag makes each token distinct and searchable; nothing in the source
// text is a credential shape until it is built here.
func fixtureToken(tag string, exp time.Time) string {
	return rawB64(`{"alg":"none","typ":"JWT"}`) + "." +
		rawB64(fmt.Sprintf(`{"exp":%d,"marker":"payload-%s"}`, exp.Unix(), tag)) + "." +
		rawB64("signature-"+tag+"-sentinel")
}

// writeStore writes a ChatGPT-mode store document into dir (mode 0600).
func writeStore(t testing.TB, dir, token, account string) {
	t.Helper()
	tokens := map[string]any{"access_token": token}
	if account != "" {
		tokens["account_id"] = account
	}
	b, err := json.Marshal(map[string]any{"auth_mode": "chatgpt", "tokens": tokens})
	if err != nil {
		t.Fatal(err)
	}
	writeStoreRaw(t, dir, b, 0o600)
}

func writeStoreRaw(t testing.TB, dir string, b []byte, mode os.FileMode) {
	t.Helper()
	p := filepath.Join(dir, testStoreFile)
	_ = os.Remove(p)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
}

// useStore points the store-location variable at a fresh directory holding a
// valid fixture store and returns the directory.
func useStore(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "store")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeStore(t, dir, fixtureToken("cmd-"+t.Name(), time.Now().Add(2*time.Hour)), "")
	t.Setenv(testCodexHomeVar, dir)
	return dir
}
