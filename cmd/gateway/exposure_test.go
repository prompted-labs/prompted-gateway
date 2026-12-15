package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/auth"
)

// aliasJSON is a valid alias table: two Ollama aliases, native Ollama names on.
const aliasJSON = `{"version":1,"native":["ollama"],"aliases":[
 {"name":"claude-sonnet-4-5","upstream":"ollama","model":"stub-model"},
 {"name":"claude-haiku-4-5","upstream":"ollama","model":"stub-small"}]}`

// aliasJSONChatGPT adds a ChatGPT alias, which makes the exposure policy require loopback, or a key and the opt-in.
const aliasJSONChatGPT = `{"version":1,"native":["ollama"],"aliases":[
 {"name":"claude-sonnet-4-5","upstream":"ollama","model":"stub-model"},
 {"name":"claude-gpt","upstream":"chatgpt","model":"gpt-stub"}]}`

// writeAlias writes an alias file readable only by its owner and returns its path.
func writeAlias(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "aliases.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// clearStartupEnv removes every variable the startup plan reads, so a test sets
// only what it means to, and points GATEWAY_ALIAS_FILE at a valid table so the
// alias step passes. A test that wants another table sets the variable after.
func clearStartupEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{envAddr, auth.EnvAPIKeys, envAllowNonLoopback, envLogLevel, envRateLimitRPM,
		envOllamaBaseURL, envCommitDeadline} {
		t.Setenv(k, "")
	}
	t.Setenv(envAliasFile, writeAlias(t, aliasJSON))
}

// runCapture runs the gateway entrypoint with stderr redirected to a file and
// returns the exit code and what was logged.
func runCapture(t *testing.T) (int, string) {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "stderr.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	code := run(nil, f, f)
	b, _ := os.ReadFile(f.Name())
	return code, string(b)
}

const key32 = "0123456789abcdef0123456789abcdef" // gitleaks:allow

// TestDefaultListenIsLoopback checks the default listen address as far as a unit
// test reaches: with
// no environment the plan listens on 127.0.0.1:8080, and that address is loopback
// by the same classifier the exposure policy uses.
func TestDefaultListenIsLoopback(t *testing.T) {
	clearStartupEnv(t)
	plan, ref := planStartup()
	if ref != nil {
		t.Fatalf("an empty environment must start, got %+v", ref)
	}
	if plan.addr != "127.0.0.1:8080" || !plan.exposure.Loopback {
		t.Errorf("plan = %+v, want 127.0.0.1:8080 and loopback", plan)
	}
	if !plan.exposure.Mode2Enabled || plan.exposure.Warn {
		t.Errorf("a default loopback start keeps Mode 2 and logs no exposure warning: %+v", plan.exposure)
	}
}

// TestAllowNonLoopbackParsing: the
// opt-in is empty or exactly 1; every other value exits 3 with reason env_invalid,
// naming the variable and never the value.
func TestAllowNonLoopbackParsing(t *testing.T) {
	for _, v := range []string{"0", "true", "TRUE", "yes", " 1", "1 ", "11", "on", "-1", "one", "1\n"} {
		t.Run("invalid "+strings.TrimSpace(v), func(t *testing.T) {
			clearStartupEnv(t)
			t.Setenv(envAllowNonLoopback, v)
			t.Setenv("GATEWAY_ADDR", "127.0.0.1:0")
			code, logs := runCapture(t)
			if code != exitEnvInvalid {
				t.Fatalf("exit = %d, want %d", code, exitEnvInvalid)
			}
			for _, want := range []string{"event=startup_refused", "reason=env_invalid", "exit_code=3", "log_schema=1", "env=" + envAllowNonLoopback} {
				if !strings.Contains(logs, want) {
					t.Errorf("log lacks %q:\n%s", want, logs)
				}
			}
			if strings.TrimSpace(v) != "" && strings.Contains(logs, "="+v+" ") {
				t.Errorf("the value must not be logged:\n%s", logs)
			}
		})
	}
	for _, v := range []string{"", "1"} {
		clearStartupEnv(t)
		t.Setenv(envAllowNonLoopback, v)
		t.Setenv(auth.EnvAPIKeys, key32)
		if _, ref := planStartup(); ref != nil {
			t.Errorf("value %q must parse, got %+v", v, ref)
		}
	}
}

// TestExposureCases: each exposure case (opt-in without a key, a short key, a
// keyless all-interfaces start, keys with no opt-in, opt-in with keys) yields its
// exit code, reason and exposure rule, or its start state,
// and a refusal binds nothing (the plan is decided before any listener exists).
func TestExposureCases(t *testing.T) {
	type row struct {
		name     string
		addr     string
		keys     string
		optIn    string
		exit     int
		rule     string
		env      string
		mode2    bool
		offWhy   auth.Mode2OffReason
		warn     bool
		wantMode []string
	}
	rows := []row{
		{name: "opt-in with no key", addr: "127.0.0.1:0", optIn: "1", exit: exitExposure, rule: "optin_without_key", env: envAllowNonLoopback},
		{name: "opt-in with only blank keys", addr: ":0", keys: " , ,", optIn: "1", exit: exitExposure, rule: "optin_without_key", env: envAllowNonLoopback},
		{name: "one short key among good ones, non-loopback", addr: "0.0.0.0:0", keys: key32 + ",short," + key32, exit: exitExposure, rule: "short_key", env: auth.EnvAPIKeys},
		{name: "a 31 character key", addr: ":0", keys: key32[:31], exit: exitExposure, rule: "short_key", env: auth.EnvAPIKeys},
		{name: "a short key is accepted on loopback", addr: "127.0.0.1:0", keys: "short", mode2: true, wantMode: []string{"api_key", "mode2"}},
		{name: "keyless all-interfaces start", addr: ":0", mode2: true, warn: true, wantMode: []string{"mode2"}},
		{name: "keys, non-loopback, no opt-in", addr: ":0", keys: key32, offWhy: auth.Mode2OffNonLoopbackWithKeys, wantMode: []string{"api_key"}},
		{name: "opt-in with keys", addr: ":0", keys: key32, optIn: "1", offWhy: auth.Mode2OffOptIn, wantMode: []string{"api_key"}},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			clearStartupEnv(t)
			t.Setenv("GATEWAY_ADDR", r.addr)
			t.Setenv(auth.EnvAPIKeys, r.keys)
			t.Setenv(envAllowNonLoopback, r.optIn)
			if r.exit != 0 {
				code, logs := runCapture(t)
				if code != r.exit {
					t.Fatalf("exit = %d, want %d\n%s", code, r.exit, logs)
				}
				for _, want := range []string{"event=startup_refused", "reason=exposure", "exposure_rule=" + r.rule, "exit_code=4", "env=" + r.env} {
					if !strings.Contains(logs, want) {
						t.Errorf("log lacks %q:\n%s", want, logs)
					}
				}
				if strings.Contains(logs, key32) {
					t.Errorf("a key value reached the log:\n%s", logs)
				}
				return
			}
			plan, ref := planStartup()
			if ref != nil {
				t.Fatalf("unexpected refusal %+v", ref)
			}
			ex := plan.exposure
			if ex.Mode2Enabled != r.mode2 || ex.Warn != r.warn || (!ex.Mode2Enabled && ex.Mode2OffReason != r.offWhy) {
				t.Errorf("exposure = %+v", ex)
			}
			if got := strings.Join(ex.AuthModesAccepted(), ","); got != strings.Join(r.wantMode, ",") {
				t.Errorf("auth_modes_accepted = %s, want %v", got, r.wantMode)
			}
		})
	}
}

// TestExposureWarnText: the keyless all-interfaces WARN carries a -p 127.0.0.1:
// publish form and names GATEWAY_API_KEYS; the keyed non-loopback starts log the
// Mode 2 off INFO with their reason; a loopback start logs neither.
func TestExposureWarnText(t *testing.T) {
	if !strings.Contains(exposureWarnText, "-p 127.0.0.1:") || !strings.Contains(exposureWarnText, auth.EnvAPIKeys) {
		t.Errorf("warn text %q must carry the safe publish form and name %s", exposureWarnText, auth.EnvAPIKeys)
	}
	logOf := func(addr, keys, optIn string) string {
		clearStartupEnv(t)
		t.Setenv("GATEWAY_ADDR", addr)
		t.Setenv(auth.EnvAPIKeys, keys)
		t.Setenv(envAllowNonLoopback, optIn)
		plan, ref := planStartup()
		if ref != nil {
			t.Fatalf("unexpected refusal %+v", ref)
		}
		var b strings.Builder
		logExposureStart(testLogger(&b), plan.exposure)
		return b.String()
	}
	warn := logOf(":8080", "", "")
	for _, want := range []string{"level=WARN", "event=warn_exposure", "exposure_warning=true", "-p 127.0.0.1:", auth.EnvAPIKeys, "log_schema=1"} {
		if !strings.Contains(warn, want) {
			t.Errorf("warn record lacks %q: %s", want, warn)
		}
	}
	for _, c := range []struct{ addr, optIn, why string }{
		{":8080", "", "nonloopback_with_keys"},
		{":8080", "1", "opt_in"},
	} {
		got := logOf(c.addr, key32, c.optIn)
		for _, want := range []string{"level=INFO", "event=info_mode2_off", "mode2_off_reason=" + c.why, "mode2_disabled"} {
			if !strings.Contains(got, want) {
				t.Errorf("mode 2 off record (%s) lacks %q: %s", c.why, want, got)
			}
		}
		if strings.Contains(got, key32) {
			t.Error("the record carries a key")
		}
	}
	if got := logOf("127.0.0.1:8080", key32, ""); got != "" {
		t.Errorf("a loopback start with keys logs no exposure record, got %s", got)
	}
}
