package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/auth"
	"github.com/prompted-labs/prompted-gateway/internal/models"
	"github.com/prompted-labs/prompted-gateway/internal/stream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// The neutral test doubles for the server package. The server knows only the
// upstream.Upstream seam, so a stub that yields neutral events stands in for any
// adapter; no wire format of any provider appears in these tests.

// stubModel is the upstream model every default test alias is served on.
const stubModel = "stub-model"

// stubOpen is a stub's behaviour: it returns a source or a typed error.
type stubOpen func(ctx context.Context, req *upstream.Request) (stream.Source, error)

// stubUpstream is a recording upstream.Upstream.
type stubUpstream struct {
	kind upstream.Kind
	open stubOpen

	mu   sync.Mutex
	reqs []*upstream.Request
}

func (s *stubUpstream) Kind() upstream.Kind { return s.kind }

func (s *stubUpstream) Open(ctx context.Context, req *upstream.Request) (stream.Source, error) {
	s.mu.Lock()
	s.reqs = append(s.reqs, req)
	s.mu.Unlock()
	return s.open(ctx, req)
}

// Capabilities states what the gateway-side enforcement should be: stop
// sequences are enforced on non-streamed responses, max_tokens is the
// upstream's.
func (s *stubUpstream) Capabilities(string) upstream.CapabilitySet {
	return upstream.CapabilitySet{
		Kind:    s.kind,
		Items:   map[upstream.Item]upstream.Disposition{upstream.ItemCountTokens: {Status: upstream.StatusDegrade, Note: "estimated by the gateway"}},
		Enforce: upstream.Enforcement{StopSequences: true},
	}
}

// Calls is the number of Open calls so far.
func (s *stubUpstream) Calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.reqs)
}

// Last is the most recent request the stub received, or nil.
func (s *stubUpstream) Last() *upstream.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.reqs) == 0 {
		return nil
	}
	return s.reqs[len(s.reqs)-1]
}

// textEvents is a complete one-block text reply: usage then the terminal stop.
func textEvents(text string) []stream.Event {
	return []stream.Event{
		{Type: stream.EvBlockStart, Block: stream.BlockText},
		{Type: stream.EvTextDelta, Text: text},
		{Type: stream.EvBlockStop},
		{Type: stream.EvUsage, Usage: stream.Usage{InputTokens: 7, InputReported: true, OutputTokens: 3, OutputReported: true}},
		{Type: stream.EvStop, StopReason: "end_turn"},
	}
}

// sliceOpen serves a fixed event list.
func sliceOpen(evs []stream.Event, final error) stubOpen {
	return func(context.Context, *upstream.Request) (stream.Source, error) {
		return &stream.SliceSource{Events: evs, Final: final}, nil
	}
}

// failOpen fails Open with a typed closed-table error.
func failOpen(id upstream.MessageID, args ...string) stubOpen {
	return func(context.Context, *upstream.Request) (stream.Source, error) {
		return nil, upstream.NewError(id, args...)
	}
}

// newStub is an Ollama-kind stub that answers every call with text.
func newStub(text string) *stubUpstream {
	return &stubUpstream{kind: upstream.KindOllama, open: sliceOpen(textEvents(text), nil)}
}

// stubOf is an Ollama-kind stub with the given behaviour.
func stubOf(open stubOpen) *stubUpstream {
	return &stubUpstream{kind: upstream.KindOllama, open: open}
}

// testTable is the alias table used by the default test server: two Ollama
// aliases (Claude-Code style names), one ChatGPT alias, native Ollama names on.
func testTable(t testing.TB) *models.Table {
	t.Helper()
	tbl, err := models.NewTable("aliases.json", []upstream.Kind{upstream.KindOllama}, []models.Alias{
		{Name: "claude-sonnet-4-5", Kind: upstream.KindOllama, Model: stubModel},
		{Name: "claude-haiku-4-5", Kind: upstream.KindOllama, Model: "stub-small"},
		{Name: "gpt-alias", Kind: upstream.KindChatGPT, Model: "gpt-stub"},
	})
	if err != nil {
		t.Fatalf("test table: %v", err)
	}
	return tbl
}

// baseConfig is a test server config: the test alias table, the key gate and the
// given Ollama-kind stub (nil means no upstream is wired at all).
func baseConfig(t testing.TB, up *stubUpstream) Config {
	cfg := Config{
		Addr:  ":0",
		Gate:  auth.NewGate([]string{testAPIKey}),
		Table: testTable(t),
	}
	if up != nil {
		cfg.Upstreams = map[upstream.Kind]upstream.Upstream{upstream.KindOllama: up}
	}
	return cfg
}

// serverWithUpstream builds an authenticated test server wired to a stub.
func serverWithUpstream(t testing.TB, up *stubUpstream, opts ...func(*Config)) *Server {
	cfg := baseConfig(t, up)
	for _, o := range opts {
		o(&cfg)
	}
	return New(cfg)
}

// postMessages posts body to /v1/messages with the test key.
func postMessages(t *testing.T, srv *Server, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("x-api-key", testAPIKey)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}
