package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/observability/obstest"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// This file covers ChatGPT startup: the store location variable, the exposure
// refusal that comes before any store access, a store that fails a check, the
// absolute-HOME requirement, the expired-login answer, and ChatGPT off (the
// store is never opened). Every store here is a synthetic file in a temporary
// directory; TestMain pins HOME and the location variable so nothing reaches a
// real login.

// writeStoreDoc writes doc as the store file (mode 0600).
func writeStoreDoc(t *testing.T, dir string, doc map[string]any) {
	t.Helper()
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	writeStoreRaw(t, dir, b, 0o600)
}

// emptyStoreDir points the location variable at an empty directory (no store).
func emptyStoreDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "empty")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(testCodexHomeVar, dir)
	return dir
}

// chatGPTPlan returns the startup plan for a table that enables ChatGPT on a
// loopback bind.
func chatGPTPlan(t *testing.T) startupPlan {
	t.Helper()
	clearStartupEnv(t)
	t.Setenv(envAliasFile, writeAlias(t, aliasJSONChatGPT))
	plan, ref := planStartup()
	if ref != nil {
		t.Fatalf("refused early: %+v", ref)
	}
	return plan
}

// TestStoreFailureIsExit2: a table that enables ChatGPT and a store
// that fails one of the store checks is exit 2, reason chatgpt_store, with a fixed
// fix text that names the remedy and never a path, a token or a store value. The
// gateway never falls back to Ollama-only.
func TestStoreFailureIsExit2(t *testing.T) {
	const sentinel = "SENTINEL-store-value-4d2f"
	tok := fixtureToken("storefail", time.Now().Add(time.Hour))
	cases := []struct {
		name    string
		setup   func(t *testing.T, dir string)
		wantFix string
	}{
		{"missing", func(*testing.T, string) {}, "no ChatGPT login file"},
		{"loose mode", func(t *testing.T, dir string) {
			writeStore(t, dir, tok, "")
			_ = os.Chmod(filepath.Join(dir, testStoreFile), 0o644)
		}, "permission mode is 644"},
		{"api-key mode", func(t *testing.T, dir string) {
			writeStoreDoc(t, dir, map[string]any{"auth_mode": "apikey", "OPENAI_API_KEY": sentinel})
		}, "API-key mode"},
		{"api key beside chatgpt mode", func(t *testing.T, dir string) {
			writeStoreDoc(t, dir, map[string]any{"auth_mode": "chatgpt", "OPENAI_API_KEY": sentinel, "tokens": map[string]any{"access_token": tok}})
		}, "holds an API key"},
		{"malformed", func(t *testing.T, dir string) { writeStoreRaw(t, dir, []byte(`{"auth_mode":`), 0o600) }, "not in the expected shape"},
		{"no token", func(t *testing.T, dir string) {
			writeStoreRaw(t, dir, []byte(`{"auth_mode":"chatgpt","tokens":{}}`), 0o600)
		}, "no access token"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := emptyStoreDir(t)
			tc.setup(t, dir)
			plan := chatGPTPlan(t)
			var buf safeBuf
			_, ref := buildServerConfig(redactingTestLogger(&buf), plan)
			if ref == nil {
				t.Fatal("a failing store did not refuse the start")
			}
			if ref.exitCode != 2 || ref.reason != "chatgpt_store" {
				t.Fatalf("refusal = %+v, want exit 2 reason chatgpt_store", ref)
			}
			if !strings.Contains(ref.fix, tc.wantFix) {
				t.Errorf("fix %q lacks %q", ref.fix, tc.wantFix)
			}
			for _, leak := range []string{sentinel, tok, dir} {
				if strings.Contains(ref.fix, leak) {
					t.Errorf("the fix text carries %q", leak)
				}
			}
			// The same refusal as the whole entrypoint writes it.
			code, logs := runCapture(t)
			if code != 2 {
				t.Fatalf("run exit = %d\n%s", code, logs)
			}
			recs := obstest.Events(logs, "startup_refused")
			if len(recs) != 1 {
				t.Fatalf("got %d startup_refused records\n%s", len(recs), logs)
			}
			obstest.AssertKeys(t, recs[0], []string{"event", "log_schema", "reason", "exit_code", "env", "fix"}, false)
			if recs[0].Val("reason") != "chatgpt_store" || recs[0].Val("exit_code") != "2" {
				t.Errorf("record: %v", recs[0].Pairs)
			}
			for _, leak := range []string{sentinel, tok, dir} {
				if strings.Contains(logs, leak) {
					t.Errorf("the log carries %q", leak)
				}
			}
		})
	}
}

// TestExposureRefusalBeforeAnyStoreAccess is the ordering claim: a table that
// enables ChatGPT on a non-loopback bind without a key and the opt-in is refused
// with exit 4 BEFORE the store is read. The store is missing here, which alone
// would be exit 2 if the credential step ran first.
func TestExposureRefusalBeforeAnyStoreAccess(t *testing.T) {
	emptyStoreDir(t)
	clearStartupEnv(t)
	t.Setenv(envAliasFile, writeAlias(t, aliasJSONChatGPT))
	t.Setenv(envAddr, "0.0.0.0:0")
	code, logs := runCapture(t)
	if code != exitExposure {
		t.Fatalf("exit = %d, want 4 (exposure) not 2 (store)\n%s", code, logs)
	}
	if !strings.Contains(logs, "reason=exposure") || !strings.Contains(logs, "exposure_rule=chatgpt_nonloopback") {
		t.Errorf("log:\n%s", logs)
	}
}

// TestStoreCheckedBeforeBind: the store is checked before anything is bound, so a failing
// store on a good address binds nothing (exit 2, not a listen outcome).
func TestStoreCheckedBeforeBind(t *testing.T) {
	emptyStoreDir(t)
	clearStartupEnv(t)
	t.Setenv(envAliasFile, writeAlias(t, aliasJSONChatGPT))
	t.Setenv(envAddr, "127.0.0.1:0")
	code, logs := runCapture(t)
	if code != 2 || strings.Contains(logs, "startup_inventory") {
		t.Fatalf("exit = %d (want 2, no inventory)\n%s", code, logs)
	}
}

// TestChatGPTOffNeverOpensTheStore: with no ChatGPT alias in the table the
// store is not read, so a missing or broken store changes nothing and the
// inventory says "disabled".
func TestChatGPTOffNeverOpensTheStore(t *testing.T) {
	dir := emptyStoreDir(t)
	writeStoreRaw(t, dir, []byte("not json"), 0o644) // would fail every check
	clearStartupEnv(t)
	plan, ref := planStartup()
	if ref != nil {
		t.Fatalf("refused: %+v", ref)
	}
	cfg, ref := buildServerConfig(redactingTestLogger(&safeBuf{}), plan)
	if ref != nil {
		t.Fatalf("refused: %+v", ref)
	}
	if cfg.Upstreams[upstream.KindChatGPT] != nil {
		t.Error("a ChatGPT adapter was built for an Ollama-only table")
	}
	if inv := inventoryFor(plan, "127.0.0.1:8080"); inv.CodexStore != "disabled" {
		t.Errorf("codex_store = %q, want disabled", inv.CodexStore)
	}
}

// TestInventoryNamesTheStoreWhenEnabled: with ChatGPT on, codex_store is the
// store's location (a path, never a credential).
func TestInventoryNamesTheStoreWhenEnabled(t *testing.T) {
	dir := useStore(t)
	plan := chatGPTPlan(t)
	if _, ref := buildServerConfig(redactingTestLogger(&safeBuf{}), plan); ref != nil {
		t.Fatalf("refused: %+v", ref)
	}
	inv := inventoryFor(plan, "127.0.0.1:8080")
	if inv.CodexStore != filepath.Join(dir, testStoreFile) {
		t.Errorf("codex_store = %q", inv.CodexStore)
	}
}

// TestStoreLocationVariable: a malformed location variable is exit 3,
// env_invalid, naming the variable and never its value; the check is part of the
// env parse, so it runs even when the table does not enable ChatGPT.
func TestStoreLocationVariable(t *testing.T) {
	for _, tc := range []struct{ name, val string }{
		{"relative", "relative/dir"},
		{"dot dot", "/tmp/../escape"},
		{"control character", "/tmp/x\x01y"},
		{"whitespace", "/tmp/x y\t"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearStartupEnv(t)
			t.Setenv(testCodexHomeVar, tc.val)
			ref := refusedWith(t, exitEnvInvalid, reasonEnvInvalid, testCodexHomeVar, tc.val)
			if strings.Contains(ref.fix, tc.val) {
				t.Errorf("the fix echoes the value: %q", ref.fix)
			}
		})
	}
	t.Run("absolute passes", func(t *testing.T) {
		clearStartupEnv(t)
		t.Setenv(testCodexHomeVar, filepath.Join(t.TempDir(), "x"))
		if _, ref := planStartup(); ref != nil {
			t.Fatalf("refused: %+v", ref)
		}
	})
}

// TestRelativeHomeIsRefused: with no location variable,
// the store lives under HOME, and a relative HOME would make the store depend on
// the working directory. A relative HOME is refused as a store failure (exit 2),
// and the working directory is never searched. An absolute HOME resolves the
// default location normally.
func TestRelativeHomeIsRefused(t *testing.T) {
	t.Run("relative HOME", func(t *testing.T) {
		cwd := t.TempDir()
		// A planted store where a relative HOME would lead from the working directory.
		if err := os.MkdirAll(filepath.Join(cwd, "rel", ".codex"), 0o700); err != nil {
			t.Fatal(err)
		}
		writeStore(t, filepath.Join(cwd, "rel", ".codex"), fixtureToken("relhome", time.Now().Add(time.Hour)), "")
		t.Chdir(cwd)
		t.Setenv("HOME", "rel")
		t.Setenv(testCodexHomeVar, "")
		plan := chatGPTPlan(t)
		_, ref := buildServerConfig(redactingTestLogger(&safeBuf{}), plan)
		if ref == nil || ref.exitCode != 2 || ref.reason != "chatgpt_store" {
			t.Fatalf("refusal = %+v, want exit 2 chatgpt_store", ref)
		}
		if !strings.Contains(ref.fix, "absolute") {
			t.Errorf("fix %q does not say the home directory must be absolute", ref.fix)
		}
	})
	t.Run("absolute HOME resolves the default location", func(t *testing.T) {
		home := t.TempDir()
		codex := filepath.Join(home, ".codex")
		if err := os.Mkdir(codex, 0o700); err != nil {
			t.Fatal(err)
		}
		writeStore(t, codex, fixtureToken("abshome", time.Now().Add(time.Hour)), "")
		t.Setenv("HOME", home)
		t.Setenv(testCodexHomeVar, "")
		plan := chatGPTPlan(t)
		if _, ref := buildServerConfig(redactingTestLogger(&safeBuf{}), plan); ref != nil {
			t.Fatalf("refused: %+v", ref)
		}
		if got := inventoryFor(plan, "127.0.0.1:8080").CodexStore; got != filepath.Join(codex, testStoreFile) {
			t.Errorf("codex_store = %q", got)
		}
	})
}

// TestExpiredLoginIsTheFixedRemedy: an expired store at request time gives
// authentication_error, 401, x-should-retry false, the fixed remedy
// message, and no request leaves the process.
func TestExpiredLoginIsTheFixedRemedy(t *testing.T) {
	dir := emptyStoreDir(t)
	writeStore(t, dir, fixtureToken("expired", time.Now().Add(-time.Hour)), "")
	ch := newChatChain(t, key32)
	rec := ch.do(localConn.request(http.MethodPost, "/v1/messages", gptBody, asKey))
	body := rec.Body.String()
	if rec.Code != http.StatusUnauthorized || !strings.Contains(body, `"type":"authentication_error"`) ||
		!strings.Contains(body, "ChatGPT login expired; run the Codex CLI to refresh it, then retry") {
		t.Fatalf("status %d: %s", rec.Code, body)
	}
	if got := rec.Header().Get("x-should-retry"); got != "false" {
		t.Errorf("x-should-retry = %q, want false", got)
	}
	reqs := obstest.Events(ch.logs.String(), "request")
	if len(reqs) != 1 || reqs[0].Val("error_class") != "store_expired" {
		t.Errorf("request records: %v", reqs)
	}
	if strings.Contains(ch.logs.String(), key32) || strings.Contains(body, dir) {
		t.Error("a secret or a path reached the log or the body")
	}
}
