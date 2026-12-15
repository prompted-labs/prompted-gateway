package ollama

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/observability"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// The per-model capability overlay: what the daemon
// says about each model, read from GET /api/tags (capabilities, remote_host,
// remote_model) and GET /api/ps (the loaded runner's context_length).
//
// Rules this file keeps:
//
//   - Every fetch has a 2 s total timeout and exactly one attempt.
//   - A failed fetch keeps the previous cache; it never empties it. A failed tags
//     fetch leaves what was known known; a failed ps fetch is not retried before
//     its 30 s window ends, and an entry older than that window is not used.
//   - tags is re-fetched at most once per 60 s, and only when a request targets a
//     model the cache does not list. ps is re-fetched when the cache is more than
//     30 s old, by a request that reaches the preflight.
//   - Nothing here runs for /v1/models, and nothing runs for a name Resolve
//     refused: the cache is read there, never filled.
//   - Every fetch writes one upstream_call record (call_kind tags or ps), and an
//     unreachable daemon writes one warn_ollama_unreachable per 60 s.

const (
	defaultOverlayTimeout = 2 * time.Second
	tagsRefetchInterval   = 60 * time.Second
	psTTL                 = 30 * time.Second
	unreachableWarnEvery  = 60 * time.Second
	maxOverlayBody        = 8 << 20
)

const (
	pathTags = "/api/tags"
	pathPS   = "/api/ps"
)

// tagFacts is what /api/tags says about one model.
type tagFacts struct {
	// capsKnown is false when the entry carried no capabilities array (an older
	// daemon). The overlay is then unknown for capability decisions, because
	// refusing every model on a missing field would be wrong.
	capsKnown                           bool
	completion, tools, thinking, vision bool
	// remote: the entry has remote_host or remote_model (a cloud model).
	remote bool
}

type tagsWire struct {
	Models []struct {
		Name         string    `json:"name"`
		Capabilities *[]string `json:"capabilities"`
		RemoteHost   string    `json:"remote_host"`
		RemoteModel  string    `json:"remote_model"`
	} `json:"models"`
}

type psWire struct {
	Models []struct {
		Name          string `json:"name"`
		Model         string `json:"model"`
		ContextLength int    `json:"context_length"`
	} `json:"models"`
}

// overlayCache holds the two caches and the fetch bookkeeping. mu guards every
// field; no fetch runs under it.
type overlayCache struct {
	mu sync.Mutex

	tagsOK      bool // a tags fetch has succeeded
	tags        map[string]tagFacts
	tagsAttempt time.Time
	tagsTried   bool

	psOK      bool
	ps        map[string]int
	psAt      time.Time // the last successful fetch
	psAttempt time.Time
	psTried   bool

	warnAt   time.Time
	warnDone bool
}

// overlayFetcher is the adapter's side of the overlay: where to fetch, how to
// log, and what time it is.
type overlayFetcher struct {
	a *Adapter
}

// dueTags reports, and records, that a tags fetch should run now for a model that
// the cache does not list: none has been tried in the last 60 s.
func (c *overlayCache) dueTags(now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tagsTried && now.Sub(c.tagsAttempt) < tagsRefetchInterval {
		return false
	}
	c.tagsTried, c.tagsAttempt = true, now
	return true
}

// duePS reports, and records, that a ps fetch should run now: none has been tried
// in the last 30 s.
func (c *overlayCache) duePS(now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.psTried && now.Sub(c.psAttempt) < psTTL {
		return false
	}
	c.psTried, c.psAttempt = true, now
	return true
}

// forceAttempt records an attempt without the interval check (the startup read).
func (c *overlayCache) forceAttempt(now time.Time) {
	c.mu.Lock()
	c.tagsTried, c.tagsAttempt = true, now
	c.psTried, c.psAttempt = true, now
	c.mu.Unlock()
}

func (c *overlayCache) setTags(m map[string]tagFacts) {
	c.mu.Lock()
	c.tags, c.tagsOK = m, true
	c.mu.Unlock()
}

func (c *overlayCache) setPS(m map[string]int, now time.Time) {
	c.mu.Lock()
	c.ps, c.psOK, c.psAt = m, true, now
	c.mu.Unlock()
}

// lookup returns the tags facts for a normalized model name and whether the model
// is listed. An unfetched or failed cache lists nothing.
func (c *overlayCache) lookup(norm string) (tagFacts, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.tagsOK {
		return tagFacts{}, false
	}
	f, ok := c.tags[norm]
	return f, ok
}

// contextLength is the loaded runner's context_length for a normalized name, or 0
// when the model is not loaded, the cache is empty, or the entry is older than the
// 30 s window.
func (c *overlayCache) contextLength(norm string, now time.Time) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.psOK || now.Sub(c.psAt) > psTTL {
		return 0
	}
	return c.ps[norm]
}

// overlayFor renders the upstream.Overlay for a normalized model name.
func (c *overlayCache) overlayFor(norm string, now time.Time) upstream.Overlay {
	f, listed := c.lookup(norm)
	if !listed || !f.capsKnown {
		return upstream.Overlay{ContextLength: c.contextLength(norm, now)}
	}
	return upstream.Overlay{
		Known: true, Completion: f.completion, Tools: f.tools, Thinking: f.thinking, Vision: f.vision,
		ContextLength: c.contextLength(norm, now),
	}
}

// warnDue reports whether an unreachable-daemon WARN may be written now (once per
// 60 s) and records it.
func (c *overlayCache) warnDue(now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.warnDone && now.Sub(c.warnAt) < unreachableWarnEvery {
		return false
	}
	c.warnDone, c.warnAt = true, now
	return true
}

// ---- the fetches ----

// getJSON reads one native endpoint: one attempt, the overlay timeout, a
// bounded body. It writes the upstream_call record and, on failure, the rate
// limited WARN. ok is false for every failure; the caller keeps its cache.
func (f overlayFetcher) getJSON(ctx context.Context, kind observability.CallKind, path string, model string, into any) (ok bool) {
	a := f.a
	start := time.Now()
	call := observability.UpstreamCall{
		Kind: kind, RouteUpstream: upstream.KindOllama.String(), RouteModel: model,
		UpstreamProtocol: observability.ProtocolAnthropicMessages,
		Status:           observability.NotReported, TTFBMs: observability.NotReported,
	}
	finish := func(class observability.ErrorClass) {
		call.DurationMs = time.Since(start).Milliseconds()
		call.Class = class
		observability.EmitUpstreamCall(ctx, a.cfg.Logger, call)
	}

	rctx, cancel := context.WithTimeout(ctx, a.cfg.OverlayTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, a.cfg.BaseURL.apiURL(path), nil)
	if err != nil {
		finish(observability.ClassInternal)
		return false
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", a.ua)
	resp, err := a.client.Do(req)
	if err != nil {
		finish(overlayClass(rctx, err))
		f.warnUnreachable(ctx, kind)
		return false
	}
	defer resp.Body.Close()
	call.Status = resp.StatusCode
	call.TTFBMs = time.Since(start).Milliseconds()
	if resp.StatusCode != http.StatusOK {
		finish(statusClass(resp.StatusCode))
		f.warnUnreachable(ctx, kind)
		return false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOverlayBody+1))
	if err != nil {
		finish(overlayClass(rctx, err))
		f.warnUnreachable(ctx, kind)
		return false
	}
	if len(body) > maxOverlayBody || json.Unmarshal(body, into) != nil {
		finish(observability.ClassUpstreamProtocol)
		f.warnUnreachable(ctx, kind)
		return false
	}
	finish(observability.ClassNone)
	return true
}

func overlayClass(rctx context.Context, err error) observability.ErrorClass {
	if cc, ok := observability.CancelClass(rctx); ok {
		return cc
	}
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
		return observability.ClassUpstreamTimeout
	}
	return observability.ClassUpstreamUnreachable
}

func statusClass(sc int) observability.ErrorClass {
	switch {
	case sc >= 500:
		return observability.ClassUpstream5xx
	case sc >= 400:
		return observability.ClassUpstream4xx
	}
	return observability.ClassUpstreamProtocol
}

// warnUnreachable writes warn_ollama_unreachable at most once per 60 s. It names
// the daemon as host:port and the call kind, nothing else.
func (f overlayFetcher) warnUnreachable(ctx context.Context, kind observability.CallKind) {
	a := f.a
	if a.cfg.Logger == nil || !a.ov.warnDue(a.cfg.Clock.Now()) {
		return
	}
	a.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, observability.EventWarnOllamaUnreached,
		slog.String("event", observability.EventWarnOllamaUnreached),
		slog.Int("log_schema", observability.LogSchema),
		slog.String("ollama_base", a.HostPort()),
		slog.String("call_kind", string(kind)),
	)
}

// fetchTags reads /api/tags and replaces the tags cache on success.
func (f overlayFetcher) fetchTags(ctx context.Context) bool {
	var w tagsWire
	if !f.getJSON(ctx, observability.CallTags, pathTags, "", &w) {
		return false
	}
	m := make(map[string]tagFacts, len(w.Models))
	for _, e := range w.Models {
		if e.Name == "" {
			continue
		}
		tf := tagFacts{remote: e.RemoteHost != "" || e.RemoteModel != ""}
		if e.Capabilities != nil {
			tf.capsKnown = true
			for _, c := range *e.Capabilities {
				switch c {
				case "completion":
					tf.completion = true
				case "tools":
					tf.tools = true
				case "thinking":
					tf.thinking = true
				case "vision":
					tf.vision = true
				}
			}
		}
		m[NormalizeName(e.Name)] = tf
	}
	f.a.ov.setTags(m)
	return true
}

// psContext reads /api/ps and returns the loaded models' context lengths. It
// does not touch the cache (the caller decides).
func (f overlayFetcher) psContext(ctx context.Context) (map[string]int, bool) {
	var w psWire
	if !f.getJSON(ctx, observability.CallPS, pathPS, "", &w) {
		return nil, false
	}
	m := make(map[string]int, len(w.Models))
	for _, e := range w.Models {
		name := e.Model
		if name == "" {
			name = e.Name
		}
		if name == "" || e.ContextLength <= 0 {
			continue
		}
		m[NormalizeName(name)] = e.ContextLength
	}
	return m, true
}

func (f overlayFetcher) fetchPS(ctx context.Context) bool {
	m, ok := f.psContext(ctx)
	if !ok {
		return false
	}
	f.a.ov.setPS(m, f.a.cfg.Clock.Now())
	return true
}

// ---- the adapter's overlay surface ----

// RefreshOverlay reads /api/tags and /api/ps once each, best effort. It is the
// startup read: a failure is non-fatal, leaves the overlay unknown,
// and writes one warn_ollama_unreachable. ctx carries no request.
func (a *Adapter) RefreshOverlay(ctx context.Context) {
	a.ov.forceAttempt(a.cfg.Clock.Now())
	f := overlayFetcher{a}
	if f.fetchTags(ctx) {
		f.fetchPS(ctx)
	}
}

// Egress classifies where model's traffic goes, from the overlay as
// cached now. It performs no I/O: it is safe on the /v1/models and request-record
// paths. A native ollama/<model> name is classified the same way.
func (a *Adapter) Egress(model string) upstream.Egress {
	tf, listed := a.ov.lookup(NormalizeName(model))
	return ClassifyEgress(a.cfg.BaseURL, model, EgressFacts{Listed: listed, Remote: tf.remote})
}

// preflightFacts is what the overlay says about one request's model, for Open.
type preflightFacts struct {
	ov upstream.Overlay
	// tagsFailed: a tags fetch ran for this request and failed, so the daemon is
	// probably down and a ps fetch would only repeat the wait.
	tagsFailed bool
}

// facts returns the overlay for norm, fetching tags first when the model is not
// listed and the 60 s window allows it.
func (a *Adapter) facts(ctx context.Context, norm string) preflightFacts {
	var pf preflightFacts
	if _, listed := a.ov.lookup(norm); !listed && a.ov.dueTags(a.cfg.Clock.Now()) {
		pf.tagsFailed = !(overlayFetcher{a}).fetchTags(ctx)
	}
	pf.ov = a.ov.overlayFor(norm, a.cfg.Clock.Now())
	return pf
}

// loadedContext returns the loaded runner's context_length for norm, refreshing
// the 30 s ps cache first when it is due; 0 means not loaded or unknown.
func (a *Adapter) loadedContext(ctx context.Context, norm string) int {
	if a.ov.duePS(a.cfg.Clock.Now()) {
		(overlayFetcher{a}).fetchPS(ctx)
	}
	return a.ov.contextLength(norm, a.cfg.Clock.Now())
}

// postCallContext is the truncation detector's one read of /api/ps: it runs only
// when the detector condition already holds, feeds no cache, and returns false
// when the fetch fails.
func (a *Adapter) postCallContext(ctx context.Context, norm string) (int, bool) {
	m, ok := (overlayFetcher{a}).psContext(ctx)
	if !ok {
		return 0, false
	}
	n, loaded := m[norm]
	return n, ok && loaded
}
