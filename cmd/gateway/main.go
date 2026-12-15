// Command gateway is the PromptEd Gateway HTTP server entrypoint: an Anthropic
// Messages API gateway that serves each request on the one upstream its model
// name resolves to (a local Ollama daemon, or a ChatGPT login), so a real Claude
// Code session pointed at it via ANTHROPIC_BASE_URL works end to end.
//
// Startup is a fixed order: env parse, alias table, exposure,
// credential, listen, post-bind assertion. A refusal at any step binds nothing and
// writes one startup_refused record with exit 3 (env or alias table), exit 4
// (exposure) or exit 2 (the ChatGPT login store, only when the table enables
// ChatGPT); a listen failure is exit 1.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/auth"
	"github.com/prompted-labs/prompted-gateway/internal/models"
	"github.com/prompted-labs/prompted-gateway/internal/observability"
	"github.com/prompted-labs/prompted-gateway/internal/server"
	"github.com/prompted-labs/prompted-gateway/internal/stream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/ollama"
)

// Build metadata, overridable at link time via
//
//	-ldflags "-X main.version=v1.0.0 -X main.commit=abc1234"
//
// which the Makefile `build`/`install` targets use to stamp release builds.
var (
	version = "dev"
	commit  = "none"
)

// defaultAddr is the listen address used when GATEWAY_ADDR is unset: loopback
// only. The container image sets GATEWAY_ADDR itself to bind all
// interfaces inside the container; see the Dockerfile.
const defaultAddr = "127.0.0.1:8080"

// The environment names this command reads. Each has a .env.example row.
const (
	// envAllowNonLoopback is the opt-in that serves a non-loopback bind to key
	// holders only and turns Mode 2 off. Only the exact value 1 enables it.
	envAllowNonLoopback = "GATEWAY_ALLOW_NONLOOPBACK"
	envAddr             = "GATEWAY_ADDR"
	envLogLevel         = "GATEWAY_LOG_LEVEL"
	envRateLimitRPM     = "GATEWAY_RATE_LIMIT_RPM"
	envAliasFile        = "GATEWAY_ALIAS_FILE"
	envOllamaBaseURL    = "GATEWAY_OLLAMA_BASE_URL"
	envCommitDeadline   = "GATEWAY_COMMIT_DEADLINE_SECONDS"
)

// Process exit codes. A listen failure, a credential or store refusal, an
// env/alias-table refusal and an exposure refusal each have their own code, so an
// operator can tell them apart. Exit 2 (credential or store) is produced only
// when the alias table enables the ChatGPT upstream.
const (
	exitListenFailure     = 1
	exitCredentialFailure = 2
	exitEnvInvalid        = 3
	exitExposure          = 4
)

// Startup refusal reasons: the `reason` of a startup_refused record.
const (
	reasonEnvInvalid = "env_invalid"
	reasonAliasPath  = "alias_path_unresolvable"
	reasonAliasTable = "alias_table"
	reasonExposure   = "exposure"
	reasonListen     = "listen"
	// reasonChatGPTStore is the refusal when the table enables ChatGPT and the
	// login store fails one of its checks.
	reasonChatGPTStore = "chatgpt_store"
)

// envCodexStore is the `env` field of a login-store refusal. A store failure has no
// variable of its own to name (the location rule lives in the store package), so
// the field names the inventory key that reports the same thing.
const envCodexStore = "codex_store"

// logSchema is the `log_schema` value carried by every gateway record.
const logSchema = observability.LogSchema

// Fixed texts of the two exposure start records.
const (
	exposureWarnText = "listening on all interfaces without keys; publish with -p 127.0.0.1:<port>:<port> or set GATEWAY_API_KEYS"
	mode2OffText     = "Mode 2 is off: a token sent instead of a key gets 401 mode2_disabled. Send a configured key."
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run wires and serves the gateway, returning a process exit code. It is split
// from main so the wiring is testable without owning os.Exit.
//
// Startup order: env parse, alias table, exposure, listen,
// post-bind assertion. A refusal at any step binds nothing and writes one
// startup_refused record.
func run(_ []string, _, stderr *os.File) int {
	logger := newRootLogger(stderr)
	ctx := context.Background()

	plan, refusal := planStartup()
	if refusal != nil {
		logRefusal(logger, refusal)
		return refusal.exitCode
	}

	cfg, refusal := buildServerConfig(logger, plan)
	if refusal != nil {
		logRefusal(logger, refusal)
		return refusal.exitCode
	}
	logExposureStart(logger, plan.exposure)

	// The server base context: cancelled, with observability.ErrShutdown as its
	// cause, when shutdown begins. Every request context and every batch context
	// derives from it, so in-flight work observes the shutdown.
	serverCtx, serverCancel := context.WithCancelCause(context.Background())
	defer serverCancel(nil)
	cfg.BaseContext = serverCtx

	srv := server.New(cfg)
	httpSrv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return serverCtx },
	}

	// Bind first, so a listen failure is a startup refusal and the inventory is
	// written after the bind and before the first request is served.
	ln, code := bindOrRefuse(logger, cfg.Addr, plan.exposure)
	if ln == nil {
		return code
	}
	// The overlay read comes after the bind and before the inventory, so the
	// egress counts and the per-alias warnings describe what the daemon said. A
	// daemon that is down leaves every Ollama alias unknown, never refuses the start.
	plan.egress.refresh(ctx)
	inv := inventoryFor(plan, ln.Addr().String())
	logStartupInventory(logger, inv)
	logEgressWarnings(logger, plan)

	// Serve until a shutdown signal arrives, then drain gracefully.
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() { errCh <- httpSrv.Serve(ln) }()

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logRefusal(logger, &startupRefusal{
				reason: reasonListen, exitCode: exitListenFailure, env: envAddr,
				fix: "the listener failed after the bind; check the host's network state",
			})
			return exitListenFailure
		}
		return 0
	case <-ctx.Done():
		return shutdown(logger, httpSrv, srv, serverCancel, shutdownBudget)
	}
}

// shutdownBudget bounds the graceful drain: the HTTP server's Shutdown and the
// batch item drain share it.
const shutdownBudget = 10 * time.Second

// shutdown runs a fixed order: `shutdown_started`, then the server base
// context is cancelled (in-flight streams end with outcome `shutdown`, batch items
// end canceled with `error_class=shutdown`), then the HTTP server drains and the
// batch items finish, all within one budget. A drain that exceeds the budget is
// a `shutdown_failed` record with reason shutdown_timeout and exit 1.
func shutdown(logger *slog.Logger, httpSrv *http.Server, srv *server.Server, cancel context.CancelCauseFunc, budget time.Duration) int {
	logEvent(logger, slog.LevelInfo, observability.EventShutdownStarted)
	cancel(observability.ErrShutdown)
	ctx, done := context.WithTimeout(context.Background(), budget)
	defer done()
	err := httpSrv.Shutdown(ctx)
	if err == nil {
		err = srv.DrainBatches(ctx)
	}
	if err != nil {
		logEvent(logger, slog.LevelError, observability.EventShutdownFailed,
			slog.String("reason", "shutdown_timeout"), slog.Int("exit_code", exitListenFailure))
		return exitListenFailure
	}
	return 0
}

// bindOrRefuse binds addr, then runs the post-bind assertion. A listen
// failure writes the `startup_refused` record (reason listen, exit 1); a
// bound address that contradicts the loopback classification the exposure policy
// used closes the listener and refuses with exposure rule bind_mismatch. Either
// way it returns the exit code with a nil listener.
func bindOrRefuse(logger *slog.Logger, addr string, ex auth.Exposure) (net.Listener, int) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		logRefusal(logger, &startupRefusal{
			reason: reasonListen, exitCode: exitListenFailure, env: envAddr,
			fix: "check that GATEWAY_ADDR is a free address this process may bind",
		})
		return nil, exitListenFailure
	}
	if ex.Loopback && !boundIsLoopback(ln.Addr()) {
		_ = ln.Close()
		logRefusal(logger, &startupRefusal{
			reason: reasonExposure, exitCode: exitExposure, rule: auth.RuleBindMismatch, env: envAddr,
			fix: "the listener is bound to an address that is not loopback although GATEWAY_ADDR names one; use an IP literal such as 127.0.0.1:8080",
		})
		return nil, exitExposure
	}
	return ln, 0
}

// boundIsLoopback reports whether the listener's actual address is loopback.
func boundIsLoopback(a net.Addr) bool {
	tcp, ok := a.(*net.TCPAddr)
	if !ok {
		return false
	}
	return tcp.IP.IsLoopback() // net.IP.IsLoopback covers 127.0.0.0/8, ::1 and ::ffff:127.x
}

// logEvent writes one gateway record: the slog message is the event name, and the
// record carries `event` and `log_schema`. The request_id stamp comes from
// the redacting handler; startup records have no request in context.
func logEvent(logger *slog.Logger, level slog.Level, event string, attrs ...slog.Attr) {
	all := append([]slog.Attr{
		slog.String("event", event),
		slog.Int("log_schema", logSchema),
	}, attrs...)
	logger.LogAttrs(context.Background(), level, event, all...)
}

// newRootLogger builds the process's top-level logger. It wraps the base text
// handler in observability.RedactingHandler so that EVERY startup log, including
// the refusals that fire BEFORE the server (and its own redacting logger) is ever
// constructed, is scrubbed of credential-shaped material. The level here is the
// lenient bootstrap reading of GATEWAY_LOG_LEVEL (an invalid value yields info so
// the refusal for it can still be written); planStartup refuses an invalid value
// strictly.
func newRootLogger(stderr *os.File) *slog.Logger {
	level, ok := parseLogLevel(os.Getenv(envLogLevel))
	if !ok {
		level = slog.LevelInfo
	}
	base := slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level})
	return slog.New(observability.NewRedactingHandler(base))
}

// parseLogLevel parses GATEWAY_LOG_LEVEL: debug, info, warn (or warning) and
// error, case-insensitive; empty is info. ok is false for anything else.
func parseLogLevel(v string) (slog.Level, bool) {
	switch strings.ToLower(v) {
	case "", "info":
		return slog.LevelInfo, true
	case "debug":
		return slog.LevelDebug, true
	case "warn", "warning":
		return slog.LevelWarn, true
	case "error":
		return slog.LevelError, true
	}
	return slog.LevelInfo, false
}

// startupPlan is what env parsing, the alias table and the exposure policy decide
// before any bind.
type startupPlan struct {
	addr     string
	keys     []string
	exposure auth.Exposure

	table          *models.Table
	ollamaBase     ollama.BaseURL
	egress         *egressSource
	codex          *codexInfo
	commitDeadline time.Duration
	pingInterval   time.Duration
	rpm            int
}

// codexInfo is what the credential step learns, for the startup inventory
// (`codex_store`). path is "" until the ChatGPT adapter has been built.
type codexInfo struct{ path string }

// startupRefusal is one refused start. It carries enums and fixed text only,
// never an env value.
type startupRefusal struct {
	reason   string // startup_refused reason
	exitCode int
	rule     auth.ExposureRule // set when reason is exposure
	env      string            // the variable concerned
	fix      string
}

// envRefusal is an env-parse refusal: the variable is named, its value never is.
func envRefusal(name, fix string) *startupRefusal {
	return &startupRefusal{reason: reasonEnvInvalid, exitCode: exitEnvInvalid, env: name, fix: fix}
}

// planStartup parses the startup environment strictly, loads the alias table and
// applies the exposure policy, in the startup order. Every malformed value
// is refused with exit 3 and a fix that names the variable, never its value.
func planStartup() (startupPlan, *startupRefusal) {
	var plan startupPlan

	// Env parse.
	var optIn bool
	if v := os.Getenv(envAllowNonLoopback); v != "" {
		if v != "1" {
			return plan, envRefusal(envAllowNonLoopback, envAllowNonLoopback+" must be empty or exactly 1")
		}
		optIn = true
	}
	if _, ok := parseLogLevel(os.Getenv(envLogLevel)); !ok {
		return plan, envRefusal(envLogLevel, envLogLevel+" must be one of debug, info, warn, error")
	}
	if v := os.Getenv(envRateLimitRPM); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return plan, envRefusal(envRateLimitRPM, envRateLimitRPM+" must be an integer (a negative value disables rate limiting)")
		}
		plan.rpm = n
	}
	deadline, err := stream.ParseCommitDeadline(os.Getenv(envCommitDeadline))
	if err != nil {
		return plan, envRefusal(envCommitDeadline, envCommitDeadline+" must be an integer number of seconds from "+
			strconv.Itoa(stream.MinCommitDeadlineSeconds)+" to "+strconv.Itoa(stream.MaxCommitDeadlineSeconds))
	}
	plan.commitDeadline = deadline
	plan.pingInterval = stream.DefaultPingInterval
	base, err := ollama.ParseBaseURL(os.Getenv(envOllamaBaseURL))
	if err != nil {
		// The parse error names the violated rule and never echoes the input.
		return plan, envRefusal(envOllamaBaseURL, err.Error())
	}
	plan.ollamaBase = base
	plan.egress = &egressSource{base: base}
	plan.codex = &codexInfo{}
	// The store-location variable is parsed with the rest of the env: an
	// absolute path, or unset. Only the store package reads it.
	if err := chatgpt.ValidateEnv(); err != nil {
		var se *chatgpt.StartupError
		if errors.As(err, &se) {
			return plan, envRefusal(se.EnvVar(), se.Fix())
		}
		return plan, envRefusal("", "the ChatGPT login store location could not be parsed")
	}

	addr := os.Getenv(envAddr)
	if addr == "" {
		addr = defaultAddr
	}
	plan.addr = addr

	// The alias table.
	table, refusal := loadAliasTable()
	if refusal != nil {
		return plan, refusal
	}
	plan.table = table

	// Exposure.
	plan.keys = auth.KeysFromEnv()
	ex, ref := auth.EvaluateExposure(auth.ExposureInput{
		ListenAddr:     addr,
		Keys:           plan.keys,
		OptIn:          optIn,
		ChatGPTEnabled: kindEnabled(table, upstream.KindChatGPT),
	})
	if ref != nil {
		return plan, &startupRefusal{
			reason: reasonExposure, exitCode: exitExposure, rule: ref.Rule, env: ref.EnvVar, fix: ref.Fix,
		}
	}
	plan.exposure = ex
	return plan, nil
}

// loadAliasTable resolves the alias file path (GATEWAY_ALIAS_FILE, else the
// per-user default) and loads it. A path that cannot be determined is refused, and so is a
// missing, unreadable, over-permissive, oversized or invalid file. Both
// are exit 3 and bind nothing.
func loadAliasTable() (*models.Table, *startupRefusal) {
	path := os.Getenv(envAliasFile)
	if path == "" {
		p, err := models.DefaultAliasPath(os.UserConfigDir)
		if err != nil {
			return nil, &startupRefusal{
				reason: reasonAliasPath, exitCode: exitEnvInvalid, env: envAliasFile, fix: err.Error(),
			}
		}
		path = p
	}
	table, err := models.Load(path)
	if err != nil {
		return nil, &startupRefusal{
			reason: reasonAliasTable, exitCode: exitEnvInvalid, env: envAliasFile, fix: err.Error(),
		}
	}
	return table, nil
}

// kindEnabled reports whether the table routes anything to kind.
func kindEnabled(t *models.Table, kind upstream.Kind) bool {
	for _, k := range t.EnabledKinds() {
		if k == kind {
			return true
		}
	}
	return false
}

// logRefusal writes the startup_refused record: event, log_schema, reason, exit
// code, the exposure rule when it applies, the variable concerned and the fix.
func logRefusal(logger *slog.Logger, r *startupRefusal) {
	attrs := []any{
		slog.String("event", observability.EventStartupRefused),
		slog.Int("log_schema", logSchema),
		slog.String("reason", r.reason),
		slog.Int("exit_code", r.exitCode),
	}
	if r.rule != "" {
		attrs = append(attrs, slog.String("exposure_rule", string(r.rule)))
	}
	attrs = append(attrs, slog.String("env", r.env), slog.String("fix", r.fix))
	logger.Error(observability.EventStartupRefused, attrs...)
}

// logExposureStart writes the start-time exposure record, if any: the WARN
// for a keyless non-loopback start, or the INFO saying Mode 2 is off.
func logExposureStart(logger *slog.Logger, ex auth.Exposure) {
	switch {
	case ex.Warn:
		logger.Warn("warn_exposure",
			slog.String("event", "warn_exposure"),
			slog.Int("log_schema", logSchema),
			slog.Bool("exposure_warning", true),
			slog.String("text", exposureWarnText))
	case !ex.Mode2Enabled:
		logger.Info("info_mode2_off",
			slog.String("event", "info_mode2_off"),
			slog.Int("log_schema", logSchema),
			slog.String("mode2_off_reason", string(ex.Mode2OffReason)),
			slog.String("text", mode2OffText))
	}
}

// buildServerConfig assembles the object graph from the startup plan: the
// client-facing auth gate, one upstream per enabled kind, and the route table.
// The Ollama adapter is built when the table routes anything to it. The ChatGPT
// adapter is built only when the table routes anything to it, and building it is
// the credential step: it reads and checks the login
// store, so it runs after the exposure checks (which precede any store access) and
// before any bind. When the table does not enable ChatGPT the store is never
// opened.
func buildServerConfig(logger *slog.Logger, plan startupPlan) (server.Config, *startupRefusal) {
	ups := map[upstream.Kind]upstream.Upstream{}
	if kindEnabled(plan.table, upstream.KindChatGPT) {
		ad, ref := newChatGPT(context.Background(), logger)
		if ref != nil {
			return server.Config{}, ref
		}
		ups[upstream.KindChatGPT] = ad
		plan.codex.path = ad.StorePath()
	}
	if kindEnabled(plan.table, upstream.KindOllama) {
		ad, err := ollama.New(ollama.Config{BaseURL: plan.ollamaBase, Version: version, Logger: logger})
		if err != nil {
			return server.Config{}, envRefusal(envOllamaBaseURL, "the Ollama adapter could not be built from this configuration")
		}
		ups[upstream.KindOllama] = ad
		plan.egress.ad = ad // the egress source reads the adapter's overlay cache
	}
	return server.Config{
		Addr:              plan.addr,
		Logger:            logger,
		Gate:              auth.NewGate(plan.keys, plan.exposure.GateOptions()...),
		Table:             plan.table,
		Upstreams:         ups,
		AuthorizeRoute:    authorizeRoute,
		Egress:            plan.egressFor,
		RequestsPerMinute: plan.rpm,
		CommitDeadline:    plan.commitDeadline,
		PingInterval:      plan.pingInterval,
	}, nil
}

// egressSource classifies Ollama routes. It reads the adapter's
// overlay cache when the adapter has been built, and classifies with no overlay
// facts before then (an unlisted model on a loopback base is "unknown").
type egressSource struct {
	base ollama.BaseURL
	ad   *ollama.Adapter
}

func (e *egressSource) classify(model string) upstream.Egress {
	if e == nil {
		return upstream.EgressUnknown
	}
	if e.ad != nil {
		return e.ad.Egress(model)
	}
	return ollama.ClassifyEgress(e.base, model, ollama.EgressFacts{})
}

// refresh is the startup overlay read: best effort, bounded by the
// adapter's own 2 s timeouts, and never fatal. With no adapter (the table routes
// nothing to Ollama) it does nothing.
func (e *egressSource) refresh(ctx context.Context) {
	if e != nil && e.ad != nil {
		e.ad.RefreshOverlay(ctx)
	}
}

// egressFor classifies a route's egress: a ChatGPT route leaves for OpenAI; an
// Ollama route is classified from the base URL and the overlay cache.
func (p startupPlan) egressFor(kind upstream.Kind, model string) upstream.Egress {
	switch kind {
	case upstream.KindChatGPT:
		return upstream.EgressOpenAI
	case upstream.KindOllama:
		return p.egress.classify(model)
	}
	return upstream.EgressUnknown
}
