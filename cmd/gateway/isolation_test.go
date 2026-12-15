package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/auth"
	"github.com/prompted-labs/prompted-gateway/internal/gates"
	"github.com/prompted-labs/prompted-gateway/internal/server"
)

// recordedUpstreamRequest is what the stub Ollama daemon saw.
type recordedUpstreamRequest struct {
	path    string
	headers http.Header
	body    string
}

// stubOllama is a recording Ollama daemon: it answers every POST with a short
// Anthropic-shaped event stream.
type stubOllama struct {
	srv  *httptest.Server
	mu   sync.Mutex
	seen []recordedUpstreamRequest
}

const stubOllamaStream = `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"stub-model","content":[],"usage":{"input_tokens":5,"output_tokens":0}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}

event: message_stop
data: {"type":"message_stop"}

`

func newStubOllama(t *testing.T) *stubOllama {
	t.Helper()
	s := &stubOllama{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.seen = append(s.seen, recordedUpstreamRequest{path: r.URL.Path, headers: r.Header.Clone(), body: string(b)})
		s.mu.Unlock()
		switch r.URL.Path {
		case "/api/tags":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"models":[{"name":"stub-model:latest","capabilities":["completion","tools"]},{"name":"stub-small:latest","capabilities":["completion","tools"]}]}`)
			return
		case "/api/ps":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"models":[]}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, stubOllamaStream)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *stubOllama) requests() []recordedUpstreamRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]recordedUpstreamRequest(nil), s.seen...)
}

// inferenceCount counts the POST /v1/messages calls among reqs; the overlay reads
// (GET /api/tags and /api/ps) are the other requests a daemon sees.
func inferenceCount(reqs []recordedUpstreamRequest) int {
	n := 0
	for _, r := range reqs {
		if r.path == "/v1/messages" {
			n++
		}
	}
	return n
}

// realChain builds the real handler chain: the alias table and the real Ollama
// adapter from the startup plan, aimed at the stub daemon, behind the real auth
// gate, middleware and pipeline.
func realChain(t *testing.T, ollamaURL string) http.Handler {
	t.Helper()
	clearStartupEnv(t)
	t.Setenv(envOllamaBaseURL, ollamaURL)
	t.Setenv(auth.EnvAPIKeys, key32)
	plan, ref := planStartup()
	if ref != nil {
		t.Fatalf("refused: %+v", ref)
	}
	cfg, ref := buildServerConfig(redactingTestLogger(&safeBuf{}), plan)
	if ref != nil {
		t.Fatalf("refused: %+v", ref)
	}
	return server.New(cfg).Handler()
}

// TestOllamaClientTokenIsolation: sentinels in every client credential header never reach the Ollama daemon, the
// daemon gets no Authorization header at all, and a sentinel OPENAI_API_KEY in the
// process environment never appears upstream. It runs against the real
// handler chain and the real adapter.
func TestOllamaClientTokenIsolation(t *testing.T) {
	const (
		sentKey     = key32 // the configured Mode 1 key, used as the bearer
		sentCookie  = "SENTINEL-cookie-9f3a"
		sentProxy   = "SENTINEL-proxy-auth-5c1e"
		sentBeta    = "SENTINEL-beta-flag-7b2d"
		sentVersion = "2023-06-01"
		sentEnvKey  = "SENTINEL-openai-env-key-1a2b3c"
	)
	t.Setenv("OPENAI_API_KEY", sentEnvKey)
	daemon := newStubOllama(t)
	h := realChain(t, daemon.srv.URL)

	body := `{"model":"claude-sonnet-4-5","max_tokens":16,"messages":[{"role":"user","content":"hello"}]}`
	for _, tc := range []struct {
		name string
		set  func(*http.Request)
	}{
		{"x-api-key", func(r *http.Request) { r.Header.Set("x-api-key", sentKey) }},
		{"bearer", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+sentKey) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(daemon.requests())
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
			tc.set(req)
			req.Header.Set("Cookie", "session="+sentCookie)
			req.Header.Set("Proxy-Authorization", "Basic "+sentProxy)
			req.Header.Set("anthropic-beta", sentBeta)
			req.Header.Set("anthropic-version", sentVersion)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
			}
			got := daemon.requests()
			if n := inferenceCount(got) - inferenceCount(got[:before]); n != 1 {
				t.Fatalf("daemon saw %d new inference requests, want 1", n)
			}
			seen := got[len(got)-1]
			for _, q := range got[before:] { // the overlay reads are covered too
				if q.path != "/v1/messages" && q.path != "/api/tags" && q.path != "/api/ps" {
					t.Errorf("unexpected daemon path %q", q.path)
				}
				if v := q.headers.Get("Authorization"); v != "" {
					t.Errorf("the daemon received an Authorization header on %s: %q", q.path, v)
				}
				dump := fmt.Sprintf("%v\n%s", q.headers, q.body)
				for _, sentinel := range []string{sentKey, sentCookie, sentProxy, sentBeta, sentEnvKey} {
					if strings.Contains(dump, sentinel) {
						t.Errorf("sentinel %q reached the Ollama daemon on %s:\n%s", sentinel, q.path, dump)
					}
				}
			}
			if seen.path != "/v1/messages" {
				t.Fatalf("last daemon request path = %q, want the inference call", seen.path)
			}
			if !strings.Contains(seen.body, `"model":"stub-model"`) {
				t.Errorf("the daemon was not sent the resolved upstream model: %s", seen.body)
			}
			if got := rec.Header().Get("x-prompted-gateway-route"); got != "ollama/stub-model" {
				t.Errorf("route header = %q", got)
			}
			if !strings.Contains(rec.Body.String(), `"text":"ok"`) {
				t.Errorf("the adapter's reply did not reach the client: %s", rec.Body.String())
			}
		})
	}
}

// TestNoOpenAIKeyReads: no non-test Go reads OPENAI_API_KEY (provider policy). The
// environment-read inventory is the same one the .env.example check compares.
func TestNoOpenAIKeyReads(t *testing.T) {
	rep, err := gates.RunEnvKeys(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rep.Reads {
		if strings.Contains(strings.ToUpper(r), "OPENAI") {
			t.Errorf("non-test code reads %s", r)
		}
	}
}

// TestAdaptersTakeUpstreamRequestNotHTTPRequest: an adapter's Open takes
// *upstream.Request, and no exported function under internal/upstream takes an
// inbound http.ResponseWriter, *http.Request or any other carrier of the client's
// headers into its surface (the inbound request cannot reach an
// adapter).
//
// Shape of the rules:
//   - The seam rule, Open(ctx, *Request), binds exported Open methods in every
//     directory under internal/upstream EXCEPT exactly chatgpt/transport and
//     chatgpt/internal/codexstore. It is an exclusion list, so a new adapter
//     directory is covered by default; an inclusion list would be fail-open.
//   - The ChatGPT transport is a part inside the ChatGPT adapter. Its Open takes
//     the already-translated body, which carries no credential, because
//     codexstore stamps the credential inside Store.Do, and the live tracer
//     uses the production transport with a hand-built body.
//     So the two excluded directories are pinned instead: transport.Open takes
//     exactly (context.Context, []byte) and Store.Do exactly the three parameters
//     named below. Each must exist, so a rename cannot drop the pin.
//   - The ban on http.Request, http.ResponseWriter, http.Header, url.Values and
//     map[string][]string in an exported parameter stays recursive over all of
//     internal/upstream/**. Func-typed parameters are checked through their own
//     parameters and results; Store.Do is the one named exception, because it is
//     the callback seam that carries the request.
func TestAdaptersTakeUpstreamRequestNotHTTPRequest(t *testing.T) {
	root := filepath.Join("..", "..", "internal", "upstream")
	problems, found, err := adapterIsolationProblems(root, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		t.Error(p)
	}
	if found == 0 {
		t.Fatal("found no adapter Open method to check")
	}
}

// The two directories (relative to internal/upstream) the seam rule does not
// cover, and what is pinned in each.
const (
	transportSeamDir  = "chatgpt/transport"
	codexstoreSeamDir = "chatgpt/internal/codexstore"
)

// Pinned exported signatures of the two excluded directories (rendered by
// typeString). Do's callbacks are the sanctioned func-typed parameters.
var (
	pinnedTransportOpen = []string{"context.Context", "[]byte"}
	pinnedStoreDo       = []string{"context.Context", "func() (*http.Request, error)", "func(*http.Request) (*http.Response, error)"}
)

// bannedParamTypes are the exported-parameter types that may carry the client's
// request or headers.
var bannedParamTypes = []string{"http.Request", "http.ResponseWriter", "http.Header", "url.Values", "map[string][]string"}

// adapterIsolationProblems applies the rules to the non-test Go files under root
// (the internal/upstream directory). It reports the problems and how many seam
// Open parameters it checked. With requirePins set, the two pinned signatures must
// be present; a planted tree sets it false and the pins still bind where present.
func adapterIsolationProblems(root string, requirePins bool) (problems []string, found int, err error) {
	pinsSeen := map[string]int{}
	err = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return err
		}
		rel, rerr := filepath.Rel(root, filepath.Dir(p))
		if rerr != nil {
			return rerr
		}
		dir := filepath.ToSlash(rel)
		f, perr := parser.ParseFile(token.NewFileSet(), p, nil, 0)
		if perr != nil {
			return perr
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || !fn.Name.IsExported() {
				continue
			}
			recv := ""
			if fn.Recv != nil && len(fn.Recv.List) == 1 {
				recv = typeString(fn.Recv.List[0].Type)
			}
			var types []string
			for _, field := range fn.Type.Params.List {
				n := len(field.Names)
				if n == 0 {
					n = 1
				}
				for i := 0; i < n; i++ {
					types = append(types, typeString(field.Type))
				}
			}
			isStoreDo := dir == codexstoreSeamDir && fn.Name.Name == "Do" && recv == "*Store"
			isTransportOpen := dir == transportSeamDir && fn.Name.Name == "Open" && recv != ""
			switch {
			case isStoreDo:
				pinsSeen["Store.Do"]++
				if !equalStrings(types, pinnedStoreDo) {
					problems = append(problems, fmt.Sprintf("%s: Store.Do takes %q, pinned %q", p, types, pinnedStoreDo))
				}
			case isTransportOpen:
				pinsSeen["transport.Open"]++
				if !equalStrings(types, pinnedTransportOpen) {
					problems = append(problems, fmt.Sprintf("%s: transport Open takes %q, pinned %q", p, types, pinnedTransportOpen))
				}
			case fn.Name.Name == "Open" && recv != "" && dir != transportSeamDir && dir != codexstoreSeamDir:
				for _, ty := range types {
					found++
					if !strings.HasSuffix(ty, "upstream.Request") && ty != "context.Context" && ty != "*Request" {
						problems = append(problems, fmt.Sprintf("%s: Open takes %s", p, ty))
					}
				}
			}
			for _, ty := range types {
				if isStoreDo && strings.HasPrefix(ty, "func(") {
					continue // the one named func-typed-parameter exception
				}
				for _, banned := range bannedParamTypes {
					if strings.Contains(ty, banned) {
						if fn.Name.Name == "WriteHTTP" && (banned == "http.Request" || banned == "http.ResponseWriter") {
							continue // the typed error's own HTTP renderer lives at the seam
						}
						problems = append(problems, fmt.Sprintf("%s: exported %s takes %s", p, fn.Name.Name, ty))
						break
					}
				}
			}
		}
		return nil
	})
	if err == nil && requirePins {
		for _, name := range []string{"transport.Open", "Store.Do"} {
			if pinsSeen[name] != 1 {
				problems = append(problems, fmt.Sprintf("pinned signature %s found %d times, want exactly 1", name, pinsSeen[name]))
			}
		}
	}
	return problems, found, err
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestAdapterIsolationRuleScope pins the shape of the rules on planted trees: the
// seam rule covers every directory but the two excluded ones, those two are pinned
// to the real signatures, and the banned-type rule binds everything.
func TestAdapterIsolationRuleScope(t *testing.T) {
	write := func(files map[string]string) string {
		root := t.TempDir()
		for rel, src := range files {
			full := filepath.Join(root, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(src), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return root
	}
	const head = "package p\n\nimport (\n\t\"context\"\n\t\"net/http\"\n\t\"net/url\"\n)\n\nvar _ = context.Background\nvar _ http.Header\nvar _ url.Values\n\ntype T struct{}\n\ntype Store struct{}\n\n"
	const realDo = "func (s *Store) Do(ctx context.Context, build func() (*http.Request, error), send func(*http.Request) (*http.Response, error)) (*http.Response, error) { return nil, nil }\n"
	cases := []struct {
		name     string
		files    map[string]string
		problems int
		seamOpen bool // a seam Open parameter was checked
	}{
		// the seam rule
		{"seam Open with the upstream request passes", map[string]string{"ollama/a.go": head + "func (T) Open(ctx context.Context, req *upstream.Request) error { return nil }\n"}, 0, true},
		{"a seam Open with a byte slice in ollama fails", map[string]string{"ollama/a.go": head + "func (T) Open(ctx context.Context, body []byte) error { return nil }\n"}, 1, true},
		{"a seam Open with a byte slice in the chatgpt root fails", map[string]string{"chatgpt/a.go": head + "func (T) Open(ctx context.Context, body []byte) error { return nil }\n"}, 1, true},
		{"a seam Open in another chatgpt directory fails", map[string]string{"chatgpt/other/a.go": head + "func (T) Open(ctx context.Context, body []byte) error { return nil }\n"}, 1, true},
		{"a NEW adapter directory is covered by default: Open(ctx, http.Header) fails", map[string]string{"gemini/a.go": head + "func (T) Open(ctx context.Context, h http.Header) error { return nil }\n"}, 2, true},
		{"a NEW adapter directory with a byte slice Open fails", map[string]string{"gemini/a.go": head + "func (T) Open(ctx context.Context, body []byte) error { return nil }\n"}, 1, true},
		{"a seam Open that takes the http request fails twice over", map[string]string{"ollama/a.go": head + "func (T) Open(ctx context.Context, r *http.Request) error { return nil }\n"}, 2, true},
		// the pinned directories
		{"control: the real transport Open signature passes", map[string]string{"chatgpt/transport/a.go": head + "func (T) Open(ctx context.Context, body []byte) error { return nil }\n"}, 0, false},
		{"transport.Open(ctx, body, http.Header) fails", map[string]string{"chatgpt/transport/a.go": head + "func (T) Open(ctx context.Context, body []byte, h http.Header) error { return nil }\n"}, 2, false},
		{"transport.Open(ctx, *http.Request) fails", map[string]string{"chatgpt/transport/a.go": head + "func (T) Open(ctx context.Context, r *http.Request) error { return nil }\n"}, 2, false},
		{"transport.Open with a string body fails the pin", map[string]string{"chatgpt/transport/a.go": head + "func (T) Open(ctx context.Context, body string) error { return nil }\n"}, 1, false},
		{"control: the real Store.Do signature passes", map[string]string{"chatgpt/internal/codexstore/a.go": head + realDo}, 0, false},
		{"Store.Do with an extra header parameter fails the pin", map[string]string{"chatgpt/internal/codexstore/a.go": head + "func (s *Store) Do(ctx context.Context, build func() (*http.Request, error), send func(*http.Request) (*http.Response, error), extra http.Header) (*http.Response, error) { return nil, nil }\n"}, 2, false},
		{"Store.Do with a different callback shape fails the pin", map[string]string{"chatgpt/internal/codexstore/a.go": head + "func (s *Store) Do(ctx context.Context, build func() *http.Request, send func(*http.Request) (*http.Response, error)) (*http.Response, error) { return nil, nil }\n"}, 1, false},
		{"the Store.Do exception does not extend to another method", map[string]string{"chatgpt/internal/codexstore/a.go": head + "func (s *Store) Other(ctx context.Context, send func(*http.Request) (*http.Response, error)) {}\n"}, 1, false},
		{"the Store.Do exception does not extend to a function elsewhere", map[string]string{"x/a.go": head + "func Do(ctx context.Context, send func(*http.Request) (*http.Response, error)) {}\n"}, 1, false},
		// the banned types, recursive
		{"an http.Request in the transport still fails", map[string]string{"chatgpt/transport/a.go": head + "func Serve(r *http.Request) {}\n"}, 1, false},
		{"an http.Request in codexstore still fails", map[string]string{"chatgpt/internal/codexstore/a.go": head + "func Stamp(r *http.Request) error { return nil }\n"}, 1, false},
		{"an http.ResponseWriter anywhere fails", map[string]string{"x/y/a.go": head + "func Serve(w http.ResponseWriter) {}\n"}, 1, false},
		{"http.Header anywhere fails", map[string]string{"x/y/a.go": head + "func Serve(h http.Header) {}\n"}, 1, false},
		{"*http.Header fails", map[string]string{"x/y/a.go": head + "func Serve(h *http.Header) {}\n"}, 1, false},
		{"url.Values fails", map[string]string{"x/y/a.go": head + "func Serve(v url.Values) {}\n"}, 1, false},
		{"map[string][]string fails", map[string]string{"x/y/a.go": head + "func Serve(m map[string][]string) {}\n"}, 1, false},
		{"a variadic http.Header fails", map[string]string{"x/y/a.go": head + "func Serve(hs ...http.Header) {}\n"}, 1, false},
		{"a func-typed parameter holding the request fails", map[string]string{"x/y/a.go": head + "func Serve(f func(*http.Request)) {}\n"}, 1, false},
		{"a func-typed parameter returning the request fails", map[string]string{"x/y/a.go": head + "func Serve(f func() *http.Request) {}\n"}, 1, false},
		{"control: a func parameter with no http type passes", map[string]string{"x/y/a.go": head + "func Serve(f func(string) error) {}\n"}, 0, false},
		{"control: unrelated maps pass", map[string]string{"x/y/a.go": head + "func Serve(m map[string]string, n map[string][]int) {}\n"}, 0, false},
		{"control: WriteHTTP may take the writer", map[string]string{"x/y/a.go": head + "func (T) WriteHTTP(w http.ResponseWriter) {}\n"}, 0, false},
		{"control: a lower-case function is not exported", map[string]string{"x/y/a.go": head + "func serve(r *http.Request, h http.Header) {}\n"}, 0, false},
		{"control: a test file is not scanned", map[string]string{"ollama/a_test.go": head + "func (T) Open(ctx context.Context, body http.Header) error { return nil }\n"}, 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			problems, found, err := adapterIsolationProblems(write(c.files), false)
			if err != nil {
				t.Fatal(err)
			}
			if len(problems) != c.problems {
				t.Errorf("problems = %d %v, want %d", len(problems), problems, c.problems)
			}
			if c.seamOpen != (found > 0) {
				t.Errorf("seam Open checked = %v, want %v", found > 0, c.seamOpen)
			}
		})
	}
	t.Run("a tree without the pinned signatures fails when they are required", func(t *testing.T) {
		root := write(map[string]string{"ollama/a.go": head + "func (T) Open(ctx context.Context, req *upstream.Request) error { return nil }\n"})
		problems, _, err := adapterIsolationProblems(root, true)
		if err != nil || len(problems) != 2 {
			t.Errorf("want the two missing pins, got %v (err %v)", problems, err)
		}
	})
	t.Run("a tree with both real signatures meets the pins", func(t *testing.T) {
		root := write(map[string]string{
			"ollama/a.go":                      head + "func (T) Open(ctx context.Context, req *upstream.Request) error { return nil }\n",
			"chatgpt/transport/a.go":           head + "func (T) Open(ctx context.Context, body []byte) error { return nil }\n",
			"chatgpt/internal/codexstore/a.go": head + realDo,
		})
		problems, found, err := adapterIsolationProblems(root, true)
		if err != nil || len(problems) != 0 || found == 0 {
			t.Errorf("problems %v found %d err %v", problems, found, err)
		}
	})
}

// typeString renders a parameter type in a stable source-like form, descending into
// slices, maps, variadics and func types (a func type is where a request could hide).
func typeString(e ast.Expr) string {
	switch v := e.(type) {
	case *ast.StarExpr:
		return "*" + typeString(v.X)
	case *ast.SelectorExpr:
		return typeString(v.X) + "." + v.Sel.Name
	case *ast.Ident:
		return v.Name
	case *ast.ParenExpr:
		return typeString(v.X)
	case *ast.ArrayType:
		if v.Len != nil {
			return "[N]" + typeString(v.Elt)
		}
		return "[]" + typeString(v.Elt)
	case *ast.Ellipsis:
		return "..." + typeString(v.Elt)
	case *ast.MapType:
		return "map[" + typeString(v.Key) + "]" + typeString(v.Value)
	case *ast.InterfaceType:
		return "interface{}"
	case *ast.FuncType:
		out := "func(" + fieldList(v.Params) + ")"
		if v.Results != nil && len(v.Results.List) > 0 {
			r := fieldList(v.Results)
			if len(v.Results.List) > 1 || len(v.Results.List[0].Names) > 1 {
				r = "(" + r + ")"
			}
			out += " " + r
		}
		return out
	}
	return fmt.Sprintf("%T", e)
}

func fieldList(fl *ast.FieldList) string {
	if fl == nil {
		return ""
	}
	var parts []string
	for _, f := range fl.List {
		n := len(f.Names)
		if n == 0 {
			n = 1
		}
		for i := 0; i < n; i++ {
			parts = append(parts, typeString(f.Type))
		}
	}
	return strings.Join(parts, ", ")
}
