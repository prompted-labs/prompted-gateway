package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/models"
	"github.com/prompted-labs/prompted-gateway/internal/observability/obstest"
	"github.com/prompted-labs/prompted-gateway/internal/stream"
	"github.com/prompted-labs/prompted-gateway/internal/stream/streamtest"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// This file covers the request pipeline: resolve-before-open, the route
// authorization stage, the count_tokens bucket and query handling, and the
// commit deadline, pings and cancellation as the server wires them.

// nativeOffTable is the test table with native names switched off.
func nativeOffTable(t *testing.T) *models.Table {
	t.Helper()
	tbl, err := models.NewTable("aliases.json", nil, []models.Alias{
		{Name: "claude-sonnet-4-5", Kind: upstream.KindOllama, Model: stubModel},
	})
	if err != nil {
		t.Fatal(err)
	}
	return tbl
}

// createBatch posts a batch whose items all carry params and returns its id.
func createBatch(t *testing.T, l *lgServer, params string, n int) string {
	t.Helper()
	var items []string
	for i := 0; i < n; i++ {
		items = append(items, `{"custom_id":"item-`+strconv.Itoa(i)+`","params":`+params+`}`)
	}
	rec := l.do(http.MethodPost, "/v1/messages/batches", `{"requests":[`+strings.Join(items, ",")+`]}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("batch create status = %d: %s", rec.Code, rec.Body.String())
	}
	var b struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil || b.ID == "" {
		t.Fatalf("batch create body: %s", rec.Body.String())
	}
	return b.ID
}

// TestRefusedNamesMakeZeroUpstreamCalls: names that fail validation, name a
// native kind that is off, or match nothing make zero upstream
// calls on /v1/messages, count_tokens and batch items, and answer the typed
// status from Resolve.
func TestRefusedNamesMakeZeroUpstreamCalls(t *testing.T) {
	cases := []struct {
		name   string
		model  string
		status int
		class  string
	}{
		{"outcome 0: invalid name", "bad\x01name", http.StatusBadRequest, "model_name_invalid"},
		{"outcome 0: too long", strings.Repeat("a", 129), http.StatusBadRequest, "model_name_invalid"},
		{"outcome 3: native kind off", "ollama/anything", http.StatusNotFound, "model_unknown"},
		{"outcome 4: unknown", "no-such-model", http.StatusNotFound, "model_unknown"},
		{"outcome 3: chatgpt native off", "chatgpt/gpt-5", http.StatusNotFound, "model_unknown"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			up := newStub("never")
			l := newLG(t, up, func(cfg *Config) { cfg.Table = nativeOffTable(t) })
			body := lgModelBody(c.model)

			for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens"} {
				rec := l.do(http.MethodPost, path, body, nil)
				if rec.Code != c.status {
					t.Errorf("%s: status = %d, want %d: %s", path, rec.Code, c.status, rec.Body.String())
				}
				if strings.Contains(rec.Body.String(), "bad\\u0001name") || strings.Contains(rec.Body.String(), strings.Repeat("a", 129)) {
					t.Errorf("%s: an invalid name was echoed to the client", path)
				}
			}
			// Batch items resolve like requests: every item errors, nothing is called.
			id := createBatch(t, l, body, 2)
			waitBatchEnded(t, l.h, id)
			rec := l.do(http.MethodGet, "/v1/messages/batches/"+id+"/results", "", nil)
			if n := strings.Count(rec.Body.String(), `"type":"errored"`); n != 2 {
				t.Errorf("batch results show %d errored items, want 2: %s", n, rec.Body.String())
			}
			if up.Calls() != 0 {
				t.Errorf("%d upstream calls for a refused name", up.Calls())
			}
			reqs := l.requests()
			found := false
			for _, r := range reqs {
				if r.Val("path") == "/v1/messages" && r.Val("error_class") == c.class && r.Val("route_upstream") == "" {
					found = true
				}
			}
			if !found {
				t.Errorf("no request record with error_class=%s and no route:\n%s", c.class, l.buf.String())
			}
		})
	}
}

// TestServedRouteEqualsLoggedRoute: the (kind, model) the upstream received
// equals the route_* fields on the request record and the route header, for an
// alias and for a native name.
func TestServedRouteEqualsLoggedRoute(t *testing.T) {
	for _, c := range []struct {
		requested, wantModel, wantVia string
	}{
		{"claude-sonnet-4-5", stubModel, "alias"},
		{"claude-haiku-4-5", "stub-small", "alias"},
		{"ollama/qwen3:8b", "qwen3:8b", "native"},
	} {
		t.Run(c.requested, func(t *testing.T) {
			up := newStub("ok")
			l := newLG(t, up, func(cfg *Config) {
				cfg.Egress = func(upstream.Kind, string) upstream.Egress { return upstream.EgressLocal }
			})
			for _, streamed := range []bool{false, true} {
				before := up.Calls()
				body := `{"model":"` + c.requested + `","max_tokens":16,"stream":` + strconv.FormatBool(streamed) + `,"messages":[{"role":"user","content":"hi"}]}`
				rec := l.do(http.MethodPost, "/v1/messages", body, nil)
				if rec.Code != http.StatusOK {
					t.Fatalf("streamed=%v status = %d: %s", streamed, rec.Code, rec.Body.String())
				}
				if up.Calls() != before+1 {
					t.Fatalf("streamed=%v: %d upstream calls", streamed, up.Calls()-before)
				}
				got := up.Last().Route
				if got.Kind != upstream.KindOllama || got.Model != c.wantModel || got.Via.String() != c.wantVia {
					t.Errorf("streamed=%v: stub received route %+v", streamed, got)
				}
				if h := rec.Header().Get(routeHeader); h != "ollama/"+c.wantModel {
					t.Errorf("streamed=%v: route header = %q", streamed, h)
				}
			}
			recs := l.requests()
			if len(recs) != 2 {
				t.Fatalf("%d request records", len(recs))
			}
			for _, r := range recs {
				if r.Val("requested_model") != c.requested || r.Val("route_upstream") != "ollama" || r.Val("route_model") != c.wantModel ||
					r.Val("route_via") != c.wantVia || r.Val("route_egress") != "local" || r.Val("upstream_protocol") != "anthropic_messages" {
					t.Errorf("request record route fields: %v", r.Pairs)
				}
			}
			for _, u := range obstestEvents(l, "upstream_call") {
				if u.Val("route_upstream") != "ollama" || u.Val("route_model") != c.wantModel || u.Val("upstream_protocol") != "anthropic_messages" {
					t.Errorf("upstream_call route fields: %v", u.Pairs)
				}
			}
		})
	}
}

// TestAliasAndNativeNamesServed: both name forms are accepted and served, and
// discovery shows the alias with its route in display_name (stub upstream only;
// a live Claude Code run is a separate check).
func TestAliasAndNativeNamesServed(t *testing.T) {
	up := newStub("ok")
	l := newLG(t, up)
	for _, name := range []string{"claude-sonnet-4-5", "ollama/some-model:7b"} {
		if rec := l.do(http.MethodPost, "/v1/messages", lgModelBody(name), nil); rec.Code != http.StatusOK {
			t.Errorf("%s: status = %d: %s", name, rec.Code, rec.Body.String())
		}
	}
	rec := l.do(http.MethodGet, "/v1/models", "", nil)
	if !strings.Contains(rec.Body.String(), `"display_name":"claude-sonnet-4-5 `) || !strings.Contains(rec.Body.String(), "ollama:"+stubModel) {
		t.Errorf("discovery does not show the alias route: %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "some-model") {
		t.Error("a native name is accepted but never enumerated")
	}
}

// TestRouteAuthorizerRunsAfterResolveBeforeOpen: the authorization stage sees only
// resolved routes, runs before any call, and a refusal makes zero upstream calls
// on messages, count_tokens and batch items.
func TestRouteAuthorizerRunsAfterResolveBeforeOpen(t *testing.T) {
	var mu sync.Mutex
	var seen []upstream.Route
	up := newStub("never")
	l := newLG(t, up, func(cfg *Config) {
		cfg.AuthorizeRoute = func(_ *http.Request, r upstream.Route) *upstream.Error {
			mu.Lock()
			seen = append(seen, r)
			mu.Unlock()
			if r.Model == "stub-small" {
				return upstream.NewError(upstream.MsgForbidPeer)
			}
			return nil
		}
	})
	// A refused route: 403 from the table row, no call, class route_forbidden.
	for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens"} {
		rec := l.do(http.MethodPost, path, lgModelBody("claude-haiku-4-5"), nil)
		want := upstream.NewError(upstream.MsgForbidPeer)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), want.Msg) {
			t.Errorf("%s: status %d body %s", path, rec.Code, rec.Body.String())
		}
	}
	id := createBatch(t, l, lgModelBody("claude-haiku-4-5"), 1)
	waitBatchEnded(t, l.h, id)
	if up.Calls() != 0 {
		t.Errorf("%d upstream calls for a forbidden route", up.Calls())
	}
	for _, r := range l.requests() {
		if r.Val("path") == "/v1/messages" && r.Val("error_class") != "route_forbidden" {
			t.Errorf("error_class = %q, want route_forbidden", r.Val("error_class"))
		}
	}
	// An allowed route reaches the upstream; an unknown name never reaches the hook.
	mu.Lock()
	seen = nil
	mu.Unlock()
	if rec := l.do(http.MethodPost, "/v1/messages", lgModelBody("claude-sonnet-4-5"), nil); rec.Code != http.StatusOK {
		t.Fatalf("allowed route status = %d", rec.Code)
	}
	l.do(http.MethodPost, "/v1/messages", lgModelBody("no-such-model"), nil)
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 || seen[0].Model != stubModel || seen[0].Kind != upstream.KindOllama {
		t.Errorf("authorizer saw %+v, want exactly the one resolved route", seen)
	}
}

// TestCountTokensBetaQueryAccepted: `?beta=true` (and any other query) is accepted,
// ignored, and never logged; the request record's path carries no query.
func TestCountTokensBetaQueryAccepted(t *testing.T) {
	up := newStub("never")
	l := newLG(t, up)
	rec := l.do(http.MethodPost, "/v1/messages/count_tokens?beta=true&probe=QUERYSENTINEL", lgModelBody("claude-sonnet-4-5"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get(tokenCountHeader) != "estimate" || up.Calls() != 0 {
		t.Errorf("header %q, %d upstream calls", rec.Header().Get(tokenCountHeader), up.Calls())
	}
	var out struct {
		InputTokens int `json:"input_tokens"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out.InputTokens <= 0 {
		t.Errorf("input_tokens = %d", out.InputTokens)
	}
	if strings.Contains(l.buf.String(), "QUERYSENTINEL") || strings.Contains(l.buf.String(), "beta=true") {
		t.Errorf("the query reached the log:\n%s", l.buf.String())
	}
	// count_tokens has no max_tokens requirement; messages does.
	noMax := `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}]}`
	if rec := l.do(http.MethodPost, "/v1/messages/count_tokens", noMax, nil); rec.Code != http.StatusOK {
		t.Errorf("count_tokens without max_tokens: %d", rec.Code)
	}
	if rec := l.do(http.MethodPost, "/v1/messages", noMax, nil); rec.Code != http.StatusBadRequest {
		t.Errorf("messages without max_tokens: %d", rec.Code)
	}
}

// ipRPMHeaders reads the ratelimit headers off a response.
func ipRPMHeaders(rec *httptest.ResponseRecorder) (limit, remaining string) {
	return rec.Header().Get(headerRateLimitReqLimit), rec.Header().Get(headerRateLimitReqRemaining)
}

// frozen is a clock that never advances, so a bucket never refills during a test.
func frozen() func() time.Time {
	t0 := time.Unix(1_700_000_000, 0)
	return func() time.Time { return t0 }
}

// TestCountTokensBucket: five tests of the count_tokens bucket.
func TestCountTokensBucket(t *testing.T) {
	ct := func(l *lgServer, query string) *httptest.ResponseRecorder {
		return l.do(http.MethodPost, "/v1/messages/count_tokens"+query, lgModelBody("claude-sonnet-4-5"), nil)
	}

	t.Run("own fixed 600 per minute bucket, independent of the shared limit", func(t *testing.T) {
		l := newLG(t, newStub("x"), func(c *Config) { c.RequestsPerMinute = 5; c.now = frozen() })
		limit, rem := ipRPMHeaders(ct(l, ""))
		if limit != "600" || rem != "599" {
			t.Errorf("count_tokens limit/remaining = %s/%s, want 600/599", limit, rem)
		}
		limit, _ = ipRPMHeaders(l.do(http.MethodPost, "/v1/messages", lgModelBody("claude-sonnet-4-5"), nil))
		if limit != "5" {
			t.Errorf("messages limit = %s, want the shared 5", limit)
		}
	})

	t.Run("the shared bucket is not charged for count_tokens", func(t *testing.T) {
		l := newLG(t, newStub("x"), func(c *Config) { c.RequestsPerMinute = 3; c.now = frozen() })
		for i := 0; i < 50; i++ {
			if rec := ct(l, ""); rec.Code != http.StatusOK {
				t.Fatalf("count_tokens %d: %d", i, rec.Code)
			}
		}
		for i := 0; i < 3; i++ {
			if rec := l.do(http.MethodGet, "/v1/models", "", nil); rec.Code != http.StatusOK {
				t.Fatalf("shared request %d: %d (count_tokens must not have charged it)", i, rec.Code)
			}
		}
		if rec := l.do(http.MethodGet, "/v1/models", "", nil); rec.Code != http.StatusTooManyRequests {
			t.Errorf("fourth shared request: %d, want 429", rec.Code)
		}
	})

	t.Run("exhausts at 600 with a real 429 and retry-after from its own bucket", func(t *testing.T) {
		l := newLG(t, newStub("x"), func(c *Config) { c.now = frozen() })
		for i := 0; i < 600; i++ {
			if rec := ct(l, ""); rec.Code != http.StatusOK {
				t.Fatalf("request %d: %d", i, rec.Code)
			}
		}
		rec := ct(l, "")
		if rec.Code != http.StatusTooManyRequests || rec.Header().Get(headerRetryAfter) == "" {
			t.Fatalf("601st: %d retry-after=%q", rec.Code, rec.Header().Get(headerRetryAfter))
		}
		if limit, rem := ipRPMHeaders(rec); limit != "600" || rem != "0" {
			t.Errorf("429 headers come from the count_tokens bucket: limit/remaining = %s/%s", limit, rem)
		}
		// The shared bucket is untouched and a messages request still passes.
		if rec := l.do(http.MethodPost, "/v1/messages", lgModelBody("claude-sonnet-4-5"), nil); rec.Code != http.StatusOK {
			t.Errorf("messages after count_tokens exhaustion: %d", rec.Code)
		}
	})

	t.Run("a negative limit disables both buckets", func(t *testing.T) {
		l := newLG(t, newStub("x"), func(c *Config) { c.RequestsPerMinute = -1; c.now = frozen() })
		for i := 0; i < 700; i++ {
			rec := ct(l, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("request %d: %d", i, rec.Code)
			}
			if limit, _ := ipRPMHeaders(rec); limit != "" {
				t.Fatalf("a disabled limiter must send no ratelimit headers, got limit %q", limit)
			}
		}
	})

	t.Run("the bucket is chosen by method and path before auth; the query is ignored", func(t *testing.T) {
		l := newLG(t, newStub("x"), func(c *Config) { c.RequestsPerMinute = 10; c.now = frozen() })
		noKey := map[string]string{}
		// Unauthenticated count_tokens requests (with and without a query) are
		// charged to the count_tokens bucket, never the shared one.
		for _, q := range []string{"", "?beta=true", "?beta=true&x=1"} {
			rec := l.do(http.MethodPost, "/v1/messages/count_tokens"+q, lgModelBody("claude-sonnet-4-5"), noKey)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("unauthenticated count_tokens%s: %d", q, rec.Code)
			}
			if limit, _ := ipRPMHeaders(rec); limit != "600" {
				t.Errorf("count_tokens%s limit = %s, want the 600 bucket", q, limit)
			}
		}
		_, rem := ipRPMHeaders(l.do(http.MethodGet, "/v1/models", "", nil))
		if rem != "9" {
			t.Errorf("shared remaining after three count_tokens = %s, want 9 (only this request charged)", rem)
		}
		// Any other path, here the sibling /v1/messages, is the shared bucket.
		limit, _ := ipRPMHeaders(l.do(http.MethodPost, "/v1/messages", lgModelBody("claude-sonnet-4-5"), noKey))
		if limit != "10" {
			t.Errorf("POST /v1/messages charged the bucket with limit %s, want the shared 10", limit)
		}
	})
}

// liveStreamServer serves a real listener so a streamed body can be read as it is
// written.
func liveStreamServer(t *testing.T, up *stubUpstream, clk *streamtest.FakeClock, deadline time.Duration) string {
	t.Helper()
	cfg := baseConfig(t, up)
	cfg.RequestsPerMinute = -1
	cfg.CommitDeadline = deadline
	if clk != nil { // a typed nil would otherwise become a non-nil interface
		cfg.relayClock = clk
	}
	srv := httptest.NewServer(New(cfg).Handler())
	t.Cleanup(srv.Close)
	return srv.URL
}

func postStream(ctx context.Context, t *testing.T, url string, streamed bool) (*http.Response, error) {
	t.Helper()
	body := `{"model":"claude-sonnet-4-5","max_tokens":16,"stream":` + strconv.FormatBool(streamed) + `,"messages":[{"role":"user","content":"hi"}]}`
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, url+"/v1/messages", strings.NewReader(body))
	req.Header.Set("x-api-key", testAPIKey)
	return http.DefaultClient.Do(req)
}

// TestServerWiresCommitDeadlineAndPings: through the real handler chain, a
// streamed request whose upstream stays silent is committed at the configured
// deadline (200 and message_start) and then receives pings; a non-streamed
// request in the same silence arms no timer and is neither committed nor pinged.
func TestServerWiresCommitDeadlineAndPings(t *testing.T) {
	t.Run("streamed", func(t *testing.T) {
		clk := streamtest.NewFakeClock()
		release := make(chan struct{})
		opened := make(chan struct{}, 1)
		up := stubOf(func(ctx context.Context, _ *upstream.Request) (stream.Source, error) {
			opened <- struct{}{}
			select {
			case <-release:
				return &stream.SliceSource{Events: textEvents("late")}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
		url := liveStreamServer(t, up, clk, 5*time.Second)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		type res struct {
			resp *http.Response
			err  error
		}
		got := make(chan res, 1)
		go func() { r, err := postStream(ctx, t, url, true); got <- res{r, err} }()
		<-opened
		if !clk.BlockUntilArmed(1) {
			t.Fatal("the commit timer never armed")
		}
		select {
		case r := <-got:
			t.Fatalf("response before the deadline: %+v", r)
		default:
		}
		clk.Advance(5 * time.Second)
		r := <-got
		if r.err != nil || r.resp.StatusCode != http.StatusOK {
			t.Fatalf("commit: %+v", r)
		}
		defer r.resp.Body.Close()
		buf := make([]byte, 4096)
		n, _ := r.resp.Body.Read(buf)
		if !strings.Contains(string(buf[:n]), "event: message_start") {
			t.Fatalf("first bytes after commit: %q", buf[:n])
		}
		// 8 s of silence after the commit: a ping, then the stream completes late.
		if !clk.BlockUntilArmed(1) {
			t.Fatal("the ping timer never armed")
		}
		clk.Advance(8 * time.Second)
		n, _ = r.resp.Body.Read(buf)
		if !strings.Contains(string(buf[:n]), "event: ping") {
			t.Fatalf("expected a ping after 8s of silence, got %q", buf[:n])
		}
		close(release)
		rest, _ := io.ReadAll(r.resp.Body)
		if !strings.Contains(string(rest), "event: message_stop") {
			t.Errorf("stream did not complete: %q", rest)
		}
	})

	t.Run("non-streamed arms no timer and sends nothing early", func(t *testing.T) {
		clk := streamtest.NewFakeClock()
		release := make(chan struct{})
		opened := make(chan struct{}, 1)
		up := stubOf(func(ctx context.Context, _ *upstream.Request) (stream.Source, error) {
			opened <- struct{}{}
			select {
			case <-release:
				return &stream.SliceSource{Events: textEvents("late")}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
		url := liveStreamServer(t, up, clk, 5*time.Second)
		type res struct {
			resp *http.Response
			err  error
		}
		got := make(chan res, 1)
		go func() { r, err := postStream(context.Background(), t, url, false); got <- res{r, err} }()
		<-opened
		if n := clk.Armed(); n != 0 {
			t.Fatalf("%d timers armed on a non-streamed request, want 0", n)
		}
		clk.Advance(60 * time.Second)
		select {
		case r := <-got:
			t.Fatalf("a non-streamed request answered before the upstream did: %+v", r)
		default:
		}
		close(release)
		r := <-got
		if r.err != nil || r.resp.StatusCode != http.StatusOK {
			t.Fatalf("result: %+v", r)
		}
		b, _ := io.ReadAll(r.resp.Body)
		r.resp.Body.Close()
		if strings.Contains(string(b), "ping") || !strings.Contains(string(b), `"text":"late"`) {
			t.Errorf("body: %s", b)
		}
	})
}

// TestServerClientDisconnectCancelsUpstream: a client that goes away cancels
// the context the adapter was opened with, within one second, for a streamed and a
// non-streamed request. The wait is on the stub's own cancellation signal.
func TestServerClientDisconnectCancelsUpstream(t *testing.T) {
	for _, streamed := range []bool{true, false} {
		name := "non-streamed"
		if streamed {
			name = "streamed"
		}
		t.Run(name, func(t *testing.T) {
			opened := make(chan struct{})
			cancelled := make(chan struct{})
			up := stubOf(func(ctx context.Context, _ *upstream.Request) (stream.Source, error) {
				close(opened)
				<-ctx.Done()
				close(cancelled)
				return nil, ctx.Err()
			})
			url := liveStreamServer(t, up, nil, 0)
			ctx, cancel := context.WithCancel(context.Background())
			errc := make(chan error, 1)
			go func() {
				resp, err := postStream(ctx, t, url, streamed)
				if resp != nil {
					resp.Body.Close()
				}
				errc <- err
			}()
			<-opened
			cancel()
			select {
			case <-cancelled:
			case <-time.After(time.Second):
				t.Fatal("the upstream context was not cancelled within 1s of the client going away")
			}
			<-errc
		})
	}
}

// obstestEvents returns the records of one event from the server log.
func obstestEvents(l *lgServer, event string) []obstest.Record {
	return obstest.Events(l.buf.String(), event)
}

// TestRequestIDCorrelation: the request-id response header equals the
// request record's request_id, and every batch_item record and every item
// upstream_call carries the creating request's id, the batch id and its index.
func TestRequestIDCorrelation(t *testing.T) {
	l := newLG(t, newStub("ok"))
	rec := l.do(http.MethodPost, "/v1/messages", lgModelBody("claude-sonnet-4-5"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	rid := rec.Header().Get(headerRequestID)
	if got := l.only(t, "request").Val("request_id"); rid == "" || got != rid {
		t.Errorf("header %q != record %q", rid, got)
	}

	l = newLG(t, newStub("ok"))
	create := l.do(http.MethodPost, "/v1/messages/batches", `{"requests":[`+
		`{"custom_id":"a","params":`+lgModelBody("claude-sonnet-4-5")+`},`+
		`{"custom_id":"b","params":`+lgModelBody("claude-haiku-4-5")+`}]}`, nil)
	creatingID := create.Header().Get(headerRequestID)
	var b struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(create.Body.Bytes(), &b)
	waitBatchEnded(t, l.h, b.ID)

	items := obstestEvents(l, "batch_item")
	if len(items) != 2 {
		t.Fatalf("%d batch_item records, want 2\n%s", len(items), l.buf.String())
	}
	seen := map[string]bool{}
	for _, it := range items {
		if it.Val("request_id") != creatingID || it.Val("batch_id") != b.ID {
			t.Errorf("batch_item correlation: %v (creating %s, batch %s)", it.Pairs, creatingID, b.ID)
		}
		seen[it.Val("batch_item_index")] = true
	}
	if !seen["0"] || !seen["1"] {
		t.Errorf("batch_item indices = %v", seen)
	}
	calls := 0
	for _, u := range obstestEvents(l, "upstream_call") {
		if u.Val("batch_id") == "" {
			continue
		}
		calls++
		if u.Val("request_id") != creatingID || u.Val("batch_id") != b.ID || (u.Val("batch_item_index") != "0" && u.Val("batch_item_index") != "1") {
			t.Errorf("item upstream_call correlation: %v", u.Pairs)
		}
	}
	if calls != 2 {
		t.Errorf("%d item upstream_call records, want 2", calls)
	}
}
