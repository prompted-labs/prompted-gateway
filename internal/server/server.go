package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/auth"
	"github.com/prompted-labs/prompted-gateway/internal/batches"
	"github.com/prompted-labs/prompted-gateway/internal/models"
	"github.com/prompted-labs/prompted-gateway/internal/observability"
	"github.com/prompted-labs/prompted-gateway/internal/stream"
	"github.com/prompted-labs/prompted-gateway/internal/tokens"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// RouteAuthorizer is the route authorization stage of the pipeline (authn, cap,
// parse, Resolve, authz, Open). It runs after Resolve and before Open, once per
// request and once per batch item, and may refuse a route with a typed error. The
// server itself knows no per-upstream rule: the ChatGPT loopback and Host-port
// rule plugs in here. A nil authorizer allows every route.
type RouteAuthorizer func(r *http.Request, route upstream.Route) *upstream.Error

// Config holds the server's construction parameters. Everything the handlers
// depend on is injected here so cmd assembles the object graph once and the
// handlers stay testable.
type Config struct {
	// Addr is the listen address (informational for the handler; the actual
	// net/http.Server owns binding). Defaulted by the caller.
	Addr string
	// Logger is the structured logger; a nil logger falls back to slog.Default.
	Logger *slog.Logger
	// Gate is the client-facing auth gate. nil => a keyless gate (Mode-1
	// disabled, Mode-2 shape-check active) so an unauthenticated request is still
	// rejected rather than silently allowed.
	Gate *auth.Gate
	// Table is the loaded alias table every request is resolved against
	// (models.Resolve). nil behaves as an empty table with no native kinds: every
	// model name is then unknown.
	Table *models.Table
	// Upstreams maps an upstream kind to the adapter that serves it. A route whose
	// kind has no entry is answered with a fixed typed error before any call.
	Upstreams map[upstream.Kind]upstream.Upstream
	// AuthorizeRoute is the route authorization stage; nil allows every route.
	AuthorizeRoute RouteAuthorizer
	// Egress classifies where a route's traffic leaves to, for /v1/models and the
	// request record. nil => "unknown" for every route.
	Egress func(kind upstream.Kind, model string) upstream.Egress
	// Estimator produces the count_tokens estimate. nil => tokens.NewEstimator().
	Estimator tokens.Estimator
	// RequestsPerMinute configures the shared rate limiter. 0 => a generous
	// default; negative => limiting disabled (count_tokens has its own bucket and
	// is disabled by the same negative value).
	RequestsPerMinute int
	// CommitDeadline and PingInterval apply to streamed responses only. Zero uses
	// stream.DefaultCommitDeadline and stream.DefaultPingInterval.
	CommitDeadline time.Duration
	PingInterval   time.Duration
	// BaseContext is the server base context, cancelled (with
	// observability.ErrShutdown as its cause) when shutdown begins. Batch contexts
	// derive from it, so a shutdown ends in-flight items. nil
	// => context.Background(), which is never cancelled.
	BaseContext context.Context

	// Test seams (unexported-effect via zero values): nil uses production defaults.
	now          func() time.Time
	newRequestID func() string
	relayClock   stream.Clock
	// messagesReadDeadline and batchReadDeadline shorten the body-read deadlines
	// (messagesReadDeadline, batchReadDeadline) in tests; zero uses the constants.
	messagesReadDeadline time.Duration
	batchReadDeadline    time.Duration
}

// countTokensRequestsPerMinute is the count_tokens bucket: fixed, never
// configurable, and independent of the shared bucket.
const countTokensRequestsPerMinute = 600

// Server holds the wired HTTP surface and its injected dependencies.
type Server struct {
	cfg    Config
	logger *slog.Logger

	gate      *auth.Gate
	table     *models.Table
	upstreams map[upstream.Kind]upstream.Upstream
	estimator tokens.Estimator
	// limiter is the shared request bucket; countLimiter is the count_tokens
	// bucket. A request is charged to exactly one of them.
	limiter      *tokenBucket
	countLimiter *tokenBucket
	newRequestID func() string

	// batchMgr owns the in-memory Message Batches surface. Its fan-out runs each
	// item through this server's own single-request pipeline (processBatchItem) so
	// a batch is genuinely N real Messages requests, never a fabricated shape.
	batchMgr *batches.Manager

	// unknownNames bounds the unknown-name WARN class.
	unknownNames *observability.UnknownNames
}

// New constructs a Server from cfg, filling every dependency with a safe default
// when the caller leaves it nil so the server is always fully wired.
func New(cfg Config) *Server {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	// Wrap whatever handler the caller supplied in the centralized
	// redaction-by-default handler. This is the single point every
	// gateway logger passes through, so no future log call site can regress
	// credential hygiene by forgetting to redact.
	//
	// Idempotent: main wraps its top-level logger in a RedactingHandler so the
	// fail-closed startup path is redacted BEFORE the server exists. Re-wrapping an
	// already-redacting handler would double every record's scrub AND stamp the
	// correlation id twice, so the wrap is skipped when the caller's handler is
	// already a RedactingHandler.
	if _, already := logger.Handler().(*observability.RedactingHandler); !already {
		logger = slog.New(observability.NewRedactingHandler(logger.Handler()))
	}
	gate := cfg.Gate
	if gate == nil {
		gate = auth.NewGate(nil) // Mode-1 disabled; unauth requests still 401
	}
	estimator := cfg.Estimator
	if estimator == nil {
		estimator = tokens.NewEstimator()
	}
	newID := cfg.newRequestID
	if newID == nil {
		newID = newRequestID
	}
	ups := make(map[upstream.Kind]upstream.Upstream, len(cfg.Upstreams))
	for k, u := range cfg.Upstreams {
		if u != nil {
			ups[k] = u
		}
	}
	countRPM := countTokensRequestsPerMinute
	if cfg.RequestsPerMinute < 0 {
		countRPM = -1 // one switch disables both buckets
	}

	s := &Server{
		cfg:          cfg,
		logger:       logger,
		gate:         gate,
		table:        cfg.Table,
		upstreams:    ups,
		estimator:    estimator,
		limiter:      newTokenBucket(rateLimitConfig{RequestsPerMinute: cfg.RequestsPerMinute}, cfg.now),
		countLimiter: newTokenBucket(rateLimitConfig{RequestsPerMinute: countRPM}, cfg.now),
		newRequestID: newID,
		unknownNames: observability.NewUnknownNames(),
	}
	// Construct the batches Manager last so its injected ProcessFunc closes over the
	// fully-wired server (route table, upstreams, estimator): genuine reuse of the
	// single-request pipeline for every batch item.
	s.batchMgr = s.newBatchManager()
	return s
}

// Handler builds the HTTP router. It uses net/http's method-aware pattern routing
// (Go 1.22+), keeping the dependency surface at stdlib per the repo convention.
//
// Middleware layering: withCommon (request-id + rate-limit headers)
// wraps every route; the three Anthropic routes additionally sit behind withAuth
// (auth gate, then error envelope). Health is intentionally unauthenticated.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.Handle("GET /healthz", s.withCommon(http.HandlerFunc(s.handleHealth)))
	mux.Handle("POST /v1/messages", s.withCommon(s.withAuth(http.HandlerFunc(s.handleMessages))))
	mux.Handle("POST /v1/messages/count_tokens", s.withCommon(s.withAuth(http.HandlerFunc(s.handleCountTokens))))
	mux.Handle("GET /v1/models", s.withCommon(s.withAuth(http.HandlerFunc(s.handleModels))))

	// Message Batches: the Manager exposes a self-contained sub-mux matching
	// the full `/v1/messages/batches...` patterns (create, list, retrieve, results,
	// cancel). We mount it behind the SAME withCommon(withAuth(...)) stack as the
	// other Anthropic routes — forwarding both the exact path and the trailing-slash
	// subtree is all the sub-mux needs to match every batch verb. These patterns are
	// strictly more specific than `POST /v1/messages`, so there is no route conflict.
	bh := s.batchMgr.Handler()
	mux.Handle("/v1/messages/batches", s.withCommon(s.withAuth(s.withBatchCreateBody(bh))))
	mux.Handle("/v1/messages/batches/", s.withCommon(s.withAuth(s.withBatchCreateBody(bh))))

	return mux
}

// handleHealth is a liveness probe. It lets deployment tooling confirm the
// process is serving.
func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// handleModels serves the Anthropic-shaped /v1/models list. Auth (dual
// x-api-key/Bearer) is already enforced by withAuth. The body is built from the
// alias table and the static capability sets alone: no upstream call is made
// Native names are accepted by Resolve but are not enumerated. The
// response is served directly with no redirect (clients treat any redirect as a
// failure).
func (s *Server) handleModels(w http.ResponseWriter, _ *http.Request) {
	caps := func(kind upstream.Kind, model string) upstream.CapabilitySet {
		if up, ok := s.upstreams[kind]; ok {
			return up.Capabilities(model)
		}
		return upstream.CapabilitySet{Kind: kind}
	}
	body, err := json.Marshal(models.NewAliasList(s.table, caps, s.egressOf))
	if err != nil {
		upstream.WriteHTTP(w, internalError())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// egressOf classifies a route's egress through the injected function.
func (s *Server) egressOf(kind upstream.Kind, model string) upstream.Egress {
	if s.cfg.Egress != nil {
		if e := s.cfg.Egress(kind, model); e != "" {
			return e
		}
	}
	return upstream.EgressUnknown
}

// aliasFile is the path of the loaded alias table, "" when none was loaded.
func (s *Server) aliasFile() string {
	if s.table == nil {
		return ""
	}
	return s.table.Path
}

// internalRow is deliberately not a table row: upstream.NewError turns an unknown
// id into the fixed internal-class error, which is the answer wanted here.
const internalRow upstream.MessageID = "internal"

// internalError is the fixed 500 for a gateway-side failure. It carries no Go
// error text.
func internalError() *upstream.Error { return upstream.NewError(internalRow) }

// extractModel pulls the "model" field from a body, returning "" when absent or
// unparseable.
func extractModel(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	var shape struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &shape)
	return shape.Model
}
