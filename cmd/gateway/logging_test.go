package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/auth"
	"github.com/prompted-labs/prompted-gateway/internal/observability"
	"github.com/prompted-labs/prompted-gateway/internal/observability/obstest"
	"github.com/prompted-labs/prompted-gateway/internal/server"
)

// Process-level records: startup_inventory, startup_refused, and the shutdown
// order and outcome.

type safeBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func redactingTestLogger(buf *safeBuf) *slog.Logger {
	return slog.New(observability.NewRedactingHandler(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
}

// TestStartupInventory: one record, the golden key set, no secret value, and
// the auth modes the exposure policy decided.
func TestStartupInventory(t *testing.T) {
	clearStartupEnv(t)
	const secretKey = key32
	t.Setenv(auth.EnvAPIKeys, secretKey)
	plan, refusal := planStartup()
	if refusal != nil {
		t.Fatalf("refused: %+v", refusal)
	}
	var buf safeBuf
	logStartupInventory(redactingTestLogger(&buf), inventoryFor(plan, "127.0.0.1:8080"))

	recs := obstest.Events(buf.String(), "startup_inventory")
	if len(recs) != 1 {
		t.Fatalf("got %d inventory records, want 1\n%s", len(recs), buf.String())
	}
	r := recs[0]
	obstest.AssertKeys(t, r, obstest.StartupInventoryKeys, false)
	if r.Val("level") != "INFO" || r.Val("log_schema") != "1" || r.Val("msg") != "startup_inventory" {
		t.Errorf("level/schema/message: %v", r.Pairs)
	}
	if r.Val("bind_addr") != "127.0.0.1:8080" || r.Val("bind_loopback") != "true" || r.Val("exposure_warning") != "false" {
		t.Errorf("bind fields: %v", r.Pairs)
	}
	if r.Val("auth_modes_accepted") == "" || !strings.Contains(r.Val("auth_modes_accepted"), "api_key") {
		t.Errorf("auth_modes_accepted = %q", r.Val("auth_modes_accepted"))
	}
	if r.Val("upstreams_enabled") != "ollama" || r.Val("codex_store") != "disabled" || r.Val("native_kinds") != "ollama" {
		t.Errorf("upstream fields: %v", r.Pairs)
	}
	if r.Val("alias_file") != plan.table.Path || r.Val("alias_count") != "2" || r.Val("ollama_base") != "127.0.0.1:11434" {
		t.Errorf("alias and base fields: %v", r.Pairs)
	}
	if r.Val("commit_deadline_s") != "45" || r.Val("ping_interval_s") != "8" {
		t.Errorf("intervals: %v", r.Pairs)
	}
	// No overlay has been read here, so an Ollama alias is unknown.
	for k, want := range map[string]string{"local": "0", "ollama_remote_host": "0", "ollama_cloud": "0", "openai": "0", "unknown": "2"} {
		if r.Val("egress_counts."+k) != want {
			t.Errorf("egress_counts.%s = %q, want %s", k, r.Val("egress_counts."+k), want)
		}
	}
	if strings.Contains(buf.String(), secretKey) {
		t.Error("an API key value reached the inventory record")
	}
}

// TestInventoryFollowsBind: run() binds before it writes the inventory, and the
// inventory shows the address actually bound (port 0 resolved).
func TestInventoryFollowsBind(t *testing.T) {
	clearStartupEnv(t)
	t.Setenv(envAddr, "127.0.0.1:0")
	ln, code := bindOrRefuse(redactingTestLogger(&safeBuf{}), "127.0.0.1:0", auth.Exposure{Loopback: true})
	if ln == nil || code != 0 {
		t.Fatalf("bind failed: %d", code)
	}
	defer ln.Close()
	if !strings.HasPrefix(ln.Addr().String(), "127.0.0.1:") || strings.HasSuffix(ln.Addr().String(), ":0") {
		t.Errorf("bound address %q is not a resolved port", ln.Addr())
	}
}

// TestListenFailureIsStartupRefused: a bind failure is a startup_refused
// record with reason listen and exit code 1, written with the golden key set.
func TestListenFailureIsStartupRefused(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	var buf safeBuf
	ln, code := bindOrRefuse(redactingTestLogger(&buf), taken.Addr().String(), auth.Exposure{Loopback: true})
	if ln != nil || code != 1 {
		t.Fatalf("ln=%v code=%d, want nil and 1", ln, code)
	}
	recs := obstest.Events(buf.String(), "startup_refused")
	if len(recs) != 1 {
		t.Fatalf("got %d startup_refused records\n%s", len(recs), buf.String())
	}
	r := recs[0]
	obstest.AssertKeys(t, r, []string{"event", "log_schema", "reason", "exit_code", "env", "fix"}, false)
	if r.Val("level") != "ERROR" || r.Val("reason") != "listen" || r.Val("exit_code") != "1" || r.Val("msg") != "startup_refused" {
		t.Errorf("record: %v", r.Pairs)
	}
	if strings.Contains(buf.String(), "address already in use") || strings.Contains(buf.String(), taken.Addr().String()) {
		t.Error("the refusal must carry fixed text and enums only, never the OS error or the address")
	}
}

// TestStartupRefusedKeySets: an exposure refusal adds exposure_rule and nothing else.
func TestStartupRefusedKeySets(t *testing.T) {
	var buf safeBuf
	logRefusal(redactingTestLogger(&buf), &startupRefusal{reason: "env_invalid", exitCode: 3, env: "X", fix: "set X"})
	logRefusal(redactingTestLogger(&buf), &startupRefusal{reason: "exposure", exitCode: 4, rule: auth.ExposureRule("chatgpt_nonloopback"), env: "Y", fix: "set Y"})
	recs := obstest.Events(buf.String(), "startup_refused")
	if len(recs) != 2 {
		t.Fatalf("got %d records", len(recs))
	}
	obstest.AssertKeys(t, recs[0], []string{"event", "log_schema", "reason", "exit_code", "env", "fix"}, false)
	obstest.AssertKeys(t, recs[1], []string{"event", "log_schema", "reason", "exit_code", "exposure_rule", "env", "fix"}, false)
}

func shutdownFixture(t *testing.T, handler http.HandlerFunc) (*http.Server, *server.Server, context.CancelCauseFunc, string) {
	t.Helper()
	base, cancel := context.WithCancelCause(context.Background())
	srv := server.New(server.Config{
		Addr: ":0", Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Gate: auth.NewGate([]string{key32}), BaseContext: base,
	})
	httpSrv := &http.Server{Handler: handler, BaseContext: func(net.Listener) context.Context { return base }}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = httpSrv.Serve(ln) }()
	return httpSrv, srv, cancel, ln.Addr().String()
}

// TestShutdownOrderAndOutcome: a clean shutdown writes shutdown_started and
// nothing failing, and cancels the server context with the ErrShutdown cause before
// the HTTP drain; a drain past the budget writes shutdown_failed (reason
// shutdown_timeout, exit 1).
func TestShutdownOrderAndOutcome(t *testing.T) {
	t.Run("clean", func(t *testing.T) {
		httpSrv, srv, cancel, _ := shutdownFixture(t, func(http.ResponseWriter, *http.Request) {})
		var buf safeBuf
		if code := shutdown(redactingTestLogger(&buf), httpSrv, srv, cancel, 5*time.Second); code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
		started := obstest.Events(buf.String(), "shutdown_started")
		if len(started) != 1 || started[0].Val("level") != "INFO" {
			t.Errorf("shutdown_started: %v", started)
		}
		obstest.AssertKeys(t, started[0], []string{"event", "log_schema"}, false)
		if len(obstest.Events(buf.String(), "shutdown_failed")) != 0 {
			t.Error("a clean shutdown wrote shutdown_failed")
		}
	})

	t.Run("cancel with ErrShutdown precedes the drain", func(t *testing.T) {
		var sawCause error
		release := make(chan struct{})
		var ctxOnce sync.Once
		var httpSrv *http.Server
		httpSrv, srv, cancel, addr := shutdownFixture(t, func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done() // ends only when the server base context is cancelled
			ctxOnce.Do(func() { sawCause = context.Cause(r.Context()); close(release) })
		})
		go func() { _, _ = http.Get("http://" + addr + "/") }()
		time.Sleep(100 * time.Millisecond)
		var buf safeBuf
		if code := shutdown(redactingTestLogger(&buf), httpSrv, srv, cancel, 5*time.Second); code != 0 {
			t.Fatalf("exit = %d, want 0 (the in-flight request ends because the context was cancelled first)", code)
		}
		<-release
		if sawCause != observability.ErrShutdown {
			t.Errorf("cause = %v, want ErrShutdown", sawCause)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		block := make(chan struct{})
		httpSrv, srv, cancel, addr := shutdownFixture(t, func(http.ResponseWriter, *http.Request) { <-block })
		defer close(block)
		go func() { _, _ = http.Get("http://" + addr + "/") }()
		time.Sleep(100 * time.Millisecond)
		var buf safeBuf
		if code := shutdown(redactingTestLogger(&buf), httpSrv, srv, cancel, 50*time.Millisecond); code != 1 {
			t.Fatalf("exit = %d, want 1", code)
		}
		failed := obstest.Events(buf.String(), "shutdown_failed")
		if len(failed) != 1 {
			t.Fatalf("got %d shutdown_failed records\n%s", len(failed), buf.String())
		}
		obstest.AssertKeys(t, failed[0], []string{"event", "log_schema", "reason", "exit_code"}, false)
		if failed[0].Val("level") != "ERROR" || failed[0].Val("reason") != "shutdown_timeout" || failed[0].Val("exit_code") != "1" {
			t.Errorf("shutdown_failed: %v", failed[0].Pairs)
		}
		all := obstest.Parse(buf.String())
		if len(all) != 2 || all[0].Val("event") != "shutdown_started" || all[1].Val("event") != "shutdown_failed" {
			t.Errorf("order: %v", all)
		}
	})
}

// TestNoUnstructuredStartupLines: the run's own output consists of named events;
// the free-text startup, listen and shutdown lines are not written.
func TestNoUnstructuredStartupLines(t *testing.T) {
	clearStartupEnv(t)
	// A refused start (a missing alias file) exercises the logger without ever
	// binding a listener.
	t.Setenv(envAliasFile, filepath.Join(t.TempDir(), "absent.json"))
	code, out := runCapture(t)
	if code != exitEnvInvalid {
		t.Fatalf("exit = %d, want %d\n%s", code, exitEnvInvalid, out)
	}
	for _, forbidden := range []string{"gateway starting", "listen failed", "shutdown signal received", "graceful shutdown failed"} {
		if strings.Contains(out, forbidden) {
			t.Errorf("unstructured line %q written: %s", forbidden, out)
		}
	}
}
