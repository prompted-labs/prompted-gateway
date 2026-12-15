package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/auth"
	"github.com/prompted-labs/prompted-gateway/internal/observability/obstest"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// This file covers startup: the strict env parse, the alias table checks, the
// ChatGPT exposure rule and the post-bind assertion, the order of the checks, and
// what the config builder wires per enabled kind.

// refusedWith runs the startup plan and asserts it refused with the given exit
// code and reason, naming env and never showing secretValue.
func refusedWith(t *testing.T, exit int, reason, env, secretValue string) *startupRefusal {
	t.Helper()
	_, ref := planStartup()
	if ref == nil {
		t.Fatalf("startup was not refused; want exit %d reason %s", exit, reason)
	}
	if ref.exitCode != exit || ref.reason != reason || ref.env != env {
		t.Fatalf("refusal = %+v, want exit %d reason %s env %s", ref, exit, reason, env)
	}
	if secretValue != "" && strings.Contains(ref.fix, secretValue) {
		t.Errorf("the fix text echoes the rejected value: %q", ref.fix)
	}
	return ref
}

// TestStrictEnvParse covers the variables the startup env parse checks:
// GATEWAY_LOG_LEVEL, GATEWAY_RATE_LIMIT_RPM, GATEWAY_COMMIT_DEADLINE_SECONDS and
// GATEWAY_OLLAMA_BASE_URL. Each malformed value is exit 3 with reason env_invalid,
// the variable named and the value never repeated; the boundary values start.
func TestStrictEnvParse(t *testing.T) {
	bad := []struct{ env, val string }{
		{envLogLevel, "verbose"},
		{envLogLevel, "3"},
		{envRateLimitRPM, "lots"},
		{envRateLimitRPM, "1.5"},
		{envRateLimitRPM, "10 "},
		{envCommitDeadline, "4"},
		{envCommitDeadline, "241"},
		{envCommitDeadline, "45s"},
		{envCommitDeadline, "-45"},
		{envCommitDeadline, "0"},
		{envOllamaBaseURL, "http://user:pw-secret-value@127.0.0.1:11434"},
		{envOllamaBaseURL, "http://127.0.0.1:11434/?x=pw-secret-value"},
		{envOllamaBaseURL, "http://127.0.0.1:11434/#pw-secret-value"},
		{envOllamaBaseURL, "ftp://127.0.0.1:11434"},
		{envOllamaBaseURL, "http://"},
		{envOllamaBaseURL, "http://127.0.0.1:99999"},
	}
	for _, c := range bad {
		t.Run(c.env+"="+c.val, func(t *testing.T) {
			clearStartupEnv(t)
			t.Setenv(c.env, c.val)
			refusedWith(t, exitEnvInvalid, reasonEnvInvalid, c.env, "pw-secret-value")
		})
	}
	good := []struct{ env, val string }{
		{envLogLevel, "DEBUG"}, {envLogLevel, "Warn"}, {envLogLevel, "error"}, {envLogLevel, ""},
		{envRateLimitRPM, "-1"}, {envRateLimitRPM, "0"}, {envRateLimitRPM, "250"},
		{envCommitDeadline, "5"}, {envCommitDeadline, "240"}, {envCommitDeadline, "45"},
		{envOllamaBaseURL, "http://192.0.2.7:11434"}, {envOllamaBaseURL, "https://ollama.example.test"},
	}
	for _, c := range good {
		t.Run("ok "+c.env+"="+c.val, func(t *testing.T) {
			clearStartupEnv(t)
			t.Setenv(c.env, c.val)
			if _, ref := planStartup(); ref != nil {
				t.Fatalf("refused: %+v", ref)
			}
		})
	}
}

// TestEnvPlanValues: the parsed values reach the plan, and the defaults are the
// pinned ones (commit deadline 45 s, ping 8 s, Ollama on loopback 11434).
func TestEnvPlanValues(t *testing.T) {
	clearStartupEnv(t)
	plan, ref := planStartup()
	if ref != nil {
		t.Fatalf("refused: %+v", ref)
	}
	if plan.commitDeadline.Seconds() != 45 || plan.pingInterval.Seconds() != 8 || plan.rpm != 0 {
		t.Errorf("defaults: deadline %v ping %v rpm %d", plan.commitDeadline, plan.pingInterval, plan.rpm)
	}
	if plan.ollamaBase.HostPort() != "127.0.0.1:11434" {
		t.Errorf("default Ollama base = %q", plan.ollamaBase.HostPort())
	}
	t.Setenv(envCommitDeadline, "5")
	t.Setenv(envRateLimitRPM, "-1")
	t.Setenv(envOllamaBaseURL, "http://192.0.2.7:9999")
	plan, ref = planStartup()
	if ref != nil {
		t.Fatalf("refused: %+v", ref)
	}
	if plan.commitDeadline.Seconds() != 5 || plan.rpm != -1 || plan.ollamaBase.HostPort() != "192.0.2.7:9999" {
		t.Errorf("parsed values: deadline %v rpm %d base %q", plan.commitDeadline, plan.rpm, plan.ollamaBase.HostPort())
	}
}

// TestAliasTable: the alias step. A missing file, a file writable by
// group or others and an invalid table are exit 3 reason alias_table; an
// undeterminable default location is reason alias_path_unresolvable; the shipped
// example (placeholders) does not start.
func TestAliasTable(t *testing.T) {
	t.Run("missing file", func(t *testing.T) {
		clearStartupEnv(t)
		t.Setenv(envAliasFile, filepath.Join(t.TempDir(), "absent.json"))
		ref := refusedWith(t, exitEnvInvalid, reasonAliasTable, envAliasFile, "")
		if !strings.Contains(ref.fix, "absent.json") {
			t.Errorf("the refusal must name the file: %q", ref.fix)
		}
	})
	t.Run("group writable", func(t *testing.T) {
		clearStartupEnv(t)
		p := writeAlias(t, aliasJSON)
		if err := os.Chmod(p, 0o660); err != nil {
			t.Fatal(err)
		}
		t.Setenv(envAliasFile, p)
		refusedWith(t, exitEnvInvalid, reasonAliasTable, envAliasFile, "")
	})
	t.Run("invalid table", func(t *testing.T) {
		clearStartupEnv(t)
		t.Setenv(envAliasFile, writeAlias(t, `{"version":1,"aliases":[{"name":"a","upstream":"ollama"}]}`))
		refusedWith(t, exitEnvInvalid, reasonAliasTable, envAliasFile, "")
	})
	t.Run("shipped example does not start", func(t *testing.T) {
		clearStartupEnv(t)
		b, err := os.ReadFile(filepath.Join("..", "..", "aliases.example.json"))
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv(envAliasFile, writeAlias(t, string(b)))
		refusedWith(t, exitEnvInvalid, reasonAliasTable, envAliasFile, "")
	})
	t.Run("default path unresolvable", func(t *testing.T) {
		clearStartupEnv(t)
		t.Setenv(envAliasFile, "")
		t.Setenv("HOME", "")
		t.Setenv("XDG_CONFIG_HOME", "")
		refusedWith(t, exitEnvInvalid, reasonAliasPath, envAliasFile, "")
	})
	t.Run("default path is used when the variable is unset", func(t *testing.T) {
		clearStartupEnv(t)
		t.Setenv(envAliasFile, "")
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", home)
		// UserConfigDir differs by platform; whichever it is, the file is not there.
		ref := refusedWith(t, exitEnvInvalid, reasonAliasTable, envAliasFile, "")
		if !strings.Contains(ref.fix, filepath.Join("prompted-gateway", "aliases.json")) {
			t.Errorf("the default location is not named: %q", ref.fix)
		}
	})
}

// TestStartupOrder pins the startup order: env parse, then alias table, then exposure.
// Each refusal is the first failing step, so a later step's failure is never
// reported (and never reached) while an earlier one fails.
func TestStartupOrder(t *testing.T) {
	t.Run("env before alias table", func(t *testing.T) {
		clearStartupEnv(t)
		t.Setenv(envCommitDeadline, "4")
		t.Setenv(envAliasFile, filepath.Join(t.TempDir(), "absent.json"))
		refusedWith(t, exitEnvInvalid, reasonEnvInvalid, envCommitDeadline, "")
	})
	t.Run("alias table before exposure", func(t *testing.T) {
		clearStartupEnv(t)
		t.Setenv(envAliasFile, filepath.Join(t.TempDir(), "absent.json"))
		t.Setenv(envAllowNonLoopback, "")
		t.Setenv(envAddr, ":0")
		t.Setenv(auth.EnvAPIKeys, "short")
		refusedWith(t, exitEnvInvalid, reasonAliasTable, envAliasFile, "")
	})
	t.Run("exposure after alias table", func(t *testing.T) {
		clearStartupEnv(t)
		t.Setenv(envAddr, ":0")
		t.Setenv(auth.EnvAPIKeys, "short")
		ref := refusedWith(t, exitExposure, reasonExposure, auth.EnvAPIKeys, "")
		if ref.rule != auth.RuleShortKey {
			t.Errorf("rule = %q", ref.rule)
		}
	})
}

// TestChatGPTNeedsLoopbackOrKeyAndOptIn: a table that enables
// ChatGPT is refused (exit 4, chatgpt_nonloopback) on a non-loopback bind unless
// there is at least one key and the opt-in. The decision is made in the plan, so
// no store is touched and nothing is bound.
func TestChatGPTNeedsLoopbackOrKeyAndOptIn(t *testing.T) {
	type c struct {
		name, addr, keys, optIn string
		refused                 bool
	}
	cases := []c{
		{"loopback needs nothing", "127.0.0.1:0", "", "", false},
		{"all interfaces, no key", "0.0.0.0:0", "", "", true},
		{"empty host, no key", ":0", "", "", true},
		{"localhost name is not loopback", "localhost:0", "", "", true},
		{"non-loopback, key without opt-in", ":0", key32, "", true},
		{"non-loopback, opt-in needs a key first", ":0", "", "1", true},
		{"non-loopback, key and opt-in", ":0", key32, "1", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearStartupEnv(t)
			t.Setenv(envAliasFile, writeAlias(t, aliasJSONChatGPT))
			t.Setenv(envAddr, tc.addr)
			t.Setenv(auth.EnvAPIKeys, tc.keys)
			t.Setenv(envAllowNonLoopback, tc.optIn)
			plan, ref := planStartup()
			if !tc.refused {
				if ref != nil {
					t.Fatalf("refused: %+v", ref)
				}
				if !kindEnabled(plan.table, upstream.KindChatGPT) {
					t.Error("the table must enable ChatGPT in this case")
				}
				return
			}
			if ref == nil || ref.exitCode != exitExposure || ref.reason != reasonExposure {
				t.Fatalf("refusal = %+v, want exit 4 reason exposure", ref)
			}
		})
	}
	t.Run("rule name and record", func(t *testing.T) {
		clearStartupEnv(t)
		t.Setenv(envAliasFile, writeAlias(t, aliasJSONChatGPT))
		t.Setenv(envAddr, ":0")
		code, logs := runCapture(t)
		if code != exitExposure {
			t.Fatalf("exit = %d\n%s", code, logs)
		}
		for _, want := range []string{"event=startup_refused", "reason=exposure", "exposure_rule=chatgpt_nonloopback", "exit_code=4"} {
			if !strings.Contains(logs, want) {
				t.Errorf("log lacks %q:\n%s", want, logs)
			}
		}
	})
	t.Run("an Ollama-only table is not affected", func(t *testing.T) {
		clearStartupEnv(t)
		t.Setenv(envAddr, ":0")
		if _, ref := planStartup(); ref != nil {
			t.Fatalf("refused: %+v", ref)
		}
	})
}

// TestBindMismatch: an address classified loopback whose listener reports
// otherwise is closed and refused with exit 4 and rule bind_mismatch.
func TestBindMismatch(t *testing.T) {
	var buf safeBuf
	// The exposure says loopback while the address binds every interface.
	ln, code := bindOrRefuse(redactingTestLogger(&buf), "0.0.0.0:0", auth.Exposure{Loopback: true})
	if ln != nil || code != exitExposure {
		if ln != nil {
			_ = ln.Close()
		}
		t.Fatalf("ln=%v code=%d, want nil and %d", ln, code, exitExposure)
	}
	recs := obstest.Events(buf.String(), "startup_refused")
	if len(recs) != 1 {
		t.Fatalf("got %d records\n%s", len(recs), buf.String())
	}
	r := recs[0]
	obstest.AssertKeys(t, r, []string{"event", "log_schema", "reason", "exit_code", "exposure_rule", "env", "fix"}, false)
	if r.Val("reason") != "exposure" || r.Val("exposure_rule") != "bind_mismatch" || r.Val("exit_code") != "4" {
		t.Errorf("record: %v", r.Pairs)
	}
	// A matching classification binds.
	ln, code = bindOrRefuse(redactingTestLogger(&buf), "127.0.0.1:0", auth.Exposure{Loopback: true})
	if ln == nil || code != 0 {
		t.Fatalf("a loopback bind refused: %d", code)
	}
	_ = ln.Close()
}

// TestBuildServerConfig: one upstream is built per kind the table enables, the
// ChatGPT kind has its adapter only when the table enables it, and the plan's values reach the server config.
func TestBuildServerConfig(t *testing.T) {
	clearStartupEnv(t)
	t.Setenv(envCommitDeadline, "30")
	t.Setenv(envRateLimitRPM, "7")
	plan, ref := planStartup()
	if ref != nil {
		t.Fatalf("refused: %+v", ref)
	}
	cfg, ref := buildServerConfig(redactingTestLogger(&safeBuf{}), plan)
	if ref != nil {
		t.Fatalf("refused: %+v", ref)
	}
	if len(cfg.Upstreams) != 1 || cfg.Upstreams[upstream.KindOllama] == nil || cfg.Upstreams[upstream.KindOllama].Kind() != upstream.KindOllama {
		t.Errorf("upstreams = %v, want exactly the Ollama adapter", cfg.Upstreams)
	}
	if cfg.Table != plan.table || cfg.CommitDeadline.Seconds() != 30 || cfg.PingInterval.Seconds() != 8 || cfg.RequestsPerMinute != 7 {
		t.Errorf("config = %+v", cfg)
	}

	// A table with no Ollama row and Ollama native off builds no Ollama adapter.
	t.Setenv(envAliasFile, writeAlias(t, `{"version":1,"native":[],"aliases":[{"name":"claude-gpt","upstream":"chatgpt","model":"gpt-stub"}]}`))
	t.Setenv(envAddr, "127.0.0.1:0")
	plan, ref = planStartup()
	if ref != nil {
		t.Fatalf("refused: %+v", ref)
	}
	cfg, ref = buildServerConfig(redactingTestLogger(&safeBuf{}), plan)
	if ref != nil || len(cfg.Upstreams) != 1 || cfg.Upstreams[upstream.KindChatGPT] == nil || cfg.Upstreams[upstream.KindChatGPT].Kind() != upstream.KindChatGPT {
		t.Errorf("ref=%v upstreams=%v, want exactly the ChatGPT adapter", ref, cfg.Upstreams)
	}
	if cfg.AuthorizeRoute == nil {
		t.Error("the route authorization hook is not set")
	}
}

// TestEgressClassificationBeforeOverlay: with no overlay read yet, a ChatGPT route
// leaves for OpenAI and an Ollama route is unknown (an unlisted or
// unread model "may leave this machine"), even on a loopback base. warn_egress is
// written once per non-local alias, and the counts say the same.
func TestEgressClassificationBeforeOverlay(t *testing.T) {
	clearStartupEnv(t)
	t.Setenv(envAliasFile, writeAlias(t, aliasJSONChatGPT))
	t.Setenv(envAddr, "127.0.0.1:0")
	plan, ref := planStartup()
	if ref != nil {
		t.Fatalf("refused: %+v", ref)
	}
	if plan.egressFor(upstream.KindOllama, "m") != upstream.EgressUnknown || plan.egressFor(upstream.KindChatGPT, "m") != upstream.EgressOpenAI {
		t.Error("an unread Ollama overlay is unknown and ChatGPT is openai")
	}
	var buf safeBuf
	logEgressWarnings(redactingTestLogger(&buf), plan)
	recs := obstest.Events(buf.String(), "warn_egress")
	if len(recs) != 2 || recs[0].Val("alias") != "claude-sonnet-4-5" || recs[0].Val("egress") != "unknown" ||
		recs[1].Val("alias") != "claude-gpt" || recs[1].Val("egress") != "openai" || recs[1].Val("level") != "WARN" {
		t.Errorf("warn_egress records: %v", recs)
	}
	inv := inventoryFor(plan, "127.0.0.1:8080")
	if inv.Egress.Local != 0 || inv.Egress.OpenAI != 1 || inv.Egress.Unknown != 1 {
		t.Errorf("egress counts = %+v", inv.Egress)
	}

	t.Setenv(envOllamaBaseURL, "http://192.0.2.7:11434")
	plan, _ = planStartup()
	if plan.egressFor(upstream.KindOllama, "m") != upstream.EgressOllamaRemoteHost {
		t.Error("an Ollama route on another host is at least ollama_remote_host")
	}
}
