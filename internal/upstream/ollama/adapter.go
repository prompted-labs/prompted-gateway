package ollama

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net/http"
	"net/http/httptrace"
	"strings"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/stream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// Config configures an Adapter. Every zero field takes its documented default.
type Config struct {
	// BaseURL is the validated daemon base URL (ParseBaseURL). The zero value
	// means DefaultBaseURL.
	BaseURL BaseURL
	// Version is the gateway version for User-Agent: prompted-gateway/<version>.
	// Empty means "dev".
	Version string
	// Clock drives the first-event, idle and total timers. Nil means
	// stream.RealClock. The connect timeout is real time (the dialer's).
	Clock stream.Clock
	// HTTPClient is for tests only. Nil builds the adapter's own client (no
	// proxy, redirects refused, connect timeout ConnectTimeout).
	HTTPClient *http.Client
	// Logger receives the overlay's upstream_call records and the
	// warn_ollama_unreachable and warn_truncation_suspected records. Nil writes no
	// log (tests). cmd passes the redacting logger.
	Logger *slog.Logger
	// OverlayTimeout is the total timeout of one /api/tags or /api/ps read, one
	// attempt each. Zero means 2 s.
	OverlayTimeout time.Duration

	ConnectTimeout    time.Duration // default 5 s, real time
	FirstEventTimeout time.Duration // default 300 s
	IdleTimeout       time.Duration // default 120 s, on raw body bytes
	TotalTimeout      time.Duration // default 30 min

	MaxLineBytes   int   // default 1 MiB
	MaxEventBytes  int   // default 4 MiB
	MaxStreamBytes int64 // default 256 MiB
}

// Adapter is the Ollama upstream.Upstream. It is safe for concurrent use; each
// Open is independent.
type Adapter struct {
	cfg    Config
	client *http.Client
	url    string
	ua     string
	ov     *overlayCache
}

var _ upstream.Upstream = (*Adapter)(nil)

// New validates cfg and builds an Adapter.
func New(cfg Config) (*Adapter, error) {
	if cfg.BaseURL.IsZero() {
		b, err := ParseBaseURL("")
		if err != nil {
			return nil, err
		}
		cfg.BaseURL = b
	}
	if cfg.Version == "" {
		cfg.Version = "dev"
	}
	for _, r := range cfg.Version {
		if r < 0x21 || r > 0x7e {
			return nil, errors.New("ollama adapter: version must be printable ASCII without spaces")
		}
	}
	if cfg.Clock == nil {
		cfg.Clock = stream.RealClock
	}
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = defaultConnectTimeout
	}
	if cfg.FirstEventTimeout <= 0 {
		cfg.FirstEventTimeout = defaultFirstEventTimeout
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = defaultIdleTimeout
	}
	if cfg.OverlayTimeout <= 0 {
		cfg.OverlayTimeout = defaultOverlayTimeout
	}
	if cfg.TotalTimeout <= 0 {
		cfg.TotalTimeout = defaultTotalTimeout
	}
	if cfg.MaxLineBytes <= 0 {
		cfg.MaxLineBytes = defaultMaxLineBytes
	}
	if cfg.MaxEventBytes <= 0 {
		cfg.MaxEventBytes = defaultMaxEventBytes
	}
	if cfg.MaxStreamBytes <= 0 {
		cfg.MaxStreamBytes = defaultMaxStreamBytes
	}
	client := cfg.HTTPClient
	if client == nil {
		client = newHTTPClient(cfg.ConnectTimeout)
	}
	return &Adapter{
		cfg:    cfg,
		client: client,
		url:    cfg.BaseURL.MessagesURL(),
		ua:     fmt.Sprintf("prompted-gateway/%s", cfg.Version),
		ov:     &overlayCache{},
	}, nil
}

// Kind implements upstream.Upstream.
func (a *Adapter) Kind() upstream.Kind { return upstream.KindOllama }

// HostPort returns the daemon's host:port, the only form of the address that is
// ever logged or echoed.
func (a *Adapter) HostPort() string { return a.cfg.BaseURL.HostPort() }

// Open implements upstream.Upstream. It runs the overlay preflights (preflight.go),
// projects the request, POSTs it, maps an HTTP failure to a closed-table error,
// then reads ahead past non-substantive events until the first substantive one.
// A failure at or before that point returns from Open as an *upstream.Error; afterwards the
// returned Source is the decoder (plus the replayed read-ahead) with nothing
// wrapped around it.
func (a *Adapter) Open(ctx context.Context, req *upstream.Request) (stream.Source, error) {
	// Every failure up to the round trip below is "not sent" (attempt accounting): no
	// inference request has been handed to the daemon, so the request record says
	// upstream_attempts=0 and no upstream_call record is written.
	if req == nil {
		return nil, upstream.MarkNotSent(errInternal())
	}
	// Refusals that need no overlay come first, so a request the projection would
	// refuse never costs a fetch.
	if err := checkRefusals(req); err != nil {
		return nil, upstream.MarkNotSent(err)
	}
	plan, err := a.preflight(ctx, req)
	if err != nil {
		return nil, upstream.MarkNotSent(err)
	}
	body, err := BuildBody(req, ProjectOpts{EmitThinking: plan.emitThinking})
	if err != nil {
		return nil, upstream.MarkNotSent(err)
	}

	rctx, cancel := context.WithCancelCause(ctx)
	c := &call{parent: ctx, ctx: rctx, cancel: cancel, hostPort: a.HostPort()}
	c.wd = startWatchdog(rctx, a.cfg.Clock, a.cfg.FirstEventTimeout, a.cfg.IdleTimeout, a.cfg.TotalTimeout, cancel)

	// The first-event timer starts once the request body has been written.
	trace := &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) { c.wd.armFirst() }}
	hreq, err := http.NewRequestWithContext(httptrace.WithClientTrace(rctx, trace), http.MethodPost, a.url, bytes.NewReader(body))
	if err != nil {
		c.release()
		return nil, upstream.MarkNotSent(errInternal())
	}
	// The static header allowlist. Nothing from the client is forwarded.
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Accept", "text/event-stream")
	hreq.Header.Set("User-Agent", a.ua)
	hreq.Header.Set("anthropic-version", anthropicVersion)

	resp, err := a.client.Do(hreq)
	if err != nil {
		e := c.classifyDo(err)
		c.release()
		return nil, e
	}
	c.wd.armFirst() // idempotent fallback for a transport that never fires the trace

	if e := a.statusError(resp, req.Route.Model); e != nil {
		_ = resp.Body.Close() // the body is never read: upstream text is never used
		c.release()
		return nil, e
	}

	dec := newDecoder(&meteredBody{rc: resp.Body, wd: c.wd, max: a.cfg.MaxStreamBytes}, c, decoderCfg{
		emitThinking: plan.emitThinking,
		maxLine:      a.cfg.MaxLineBytes,
		maxEvent:     a.cfg.MaxEventBytes,
		onFinish:     plan.onFinish,
	})

	var buffered []stream.Event
	for {
		ev, nerr := dec.Next()
		if nerr != nil {
			_ = dec.Close()
			return nil, nerr
		}
		buffered = append(buffered, ev)
		if ev.Substantive() {
			break
		}
	}
	return stream.Prefixed(buffered, dec), nil
}

// statusError maps the response status and content type. It returns nil for a
// 200 event stream.
func (a *Adapter) statusError(resp *http.Response, upstreamModel string) error {
	sc := resp.StatusCode
	switch {
	case sc == http.StatusNotFound:
		return upstream.NewError(upstream.MsgOllamaModelMissing, upstreamModel)
	case sc >= 400 && sc < 500:
		return upstream.NewError(upstream.MsgOllama4xx)
	case sc >= 500 && sc < 600:
		return upstream.NewError(upstream.MsgOllama5xx)
	case sc != http.StatusOK:
		// 3xx (a refused redirect), 1xx/other 2xx, or out of range.
		return upstream.NewError(upstream.MsgOllamaProtocol)
	}
	mt, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || !strings.EqualFold(mt, "text/event-stream") {
		return upstream.NewError(upstream.MsgOllamaProtocol)
	}
	return nil
}
