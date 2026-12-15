package ollama

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// daemon is a stub Ollama daemon with the three endpoints the adapter reads:
// GET /api/tags, GET /api/ps and POST /v1/messages. Tests change what it says
// between requests and count what it was asked.
type daemon struct {
	srv *httptest.Server

	mu       sync.Mutex
	tagsBody string // empty: answer 404 (an older daemon)
	psBody   string
	tagsHang bool // answer /api/tags only when the request is cancelled
	infer    http.HandlerFunc
	bodies   [][]byte // inference request bodies

	tags, ps, inferences atomic.Int64
}

// tagEntry builds one /api/tags entry.
func tagEntry(name string, caps ...string) string {
	cs := make([]string, len(caps))
	for i, c := range caps {
		cs[i] = fmt.Sprintf("%q", c)
	}
	return fmt.Sprintf(`{"name":%q,"capabilities":[%s]}`, name, strings.Join(cs, ","))
}

// tagsOf joins entries into a /api/tags body.
func tagsOf(entries ...string) string {
	return `{"models":[` + strings.Join(entries, ",") + `]}`
}

// psOf is a /api/ps body listing one loaded model with its context length.
func psOf(name string, ctx int) string {
	return fmt.Sprintf(`{"models":[{"name":%q,"model":%q,"context_length":%d}]}`, name, name, ctx)
}

const emptyPS = `{"models":[]}`

func newDaemon(t *testing.T) *daemon {
	t.Helper()
	d := &daemon{psBody: emptyPS}
	d.infer = sseHandler(okStream())
	d.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		d.mu.Lock()
		tagsBody, psBody, hang, infer := d.tagsBody, d.psBody, d.tagsHang, d.infer
		d.mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == pathTags:
			d.tags.Add(1)
			if hang {
				<-r.Context().Done()
				return
			}
			if tagsBody == "" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, tagsBody)
		case r.Method == http.MethodGet && r.URL.Path == pathPS:
			d.ps.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, psBody)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/messages":
			d.inferences.Add(1)
			d.mu.Lock()
			d.bodies = append(d.bodies, b)
			d.mu.Unlock()
			r.Body = io.NopCloser(bytes.NewReader(b))
			infer(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		d.srv.CloseClientConnections()
		d.srv.Close()
	})
	return d
}

func (d *daemon) setTags(s string) { d.mu.Lock(); d.tagsBody = s; d.mu.Unlock() }
func (d *daemon) setPS(s string)   { d.mu.Lock(); d.psBody = s; d.mu.Unlock() }
func (d *daemon) setHang(b bool)   { d.mu.Lock(); d.tagsHang = b; d.mu.Unlock() }
func (d *daemon) setInfer(h http.HandlerFunc) {
	d.mu.Lock()
	d.infer = h
	d.mu.Unlock()
}

func (d *daemon) lastBody(t *testing.T) string {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.bodies) == 0 {
		t.Fatal("the daemon saw no inference request")
	}
	return string(d.bodies[len(d.bodies)-1])
}

// reqFor is simpleReq on a given model with an estimate.
func reqFor(model string, estimate int) *upstream.Request {
	r := simpleReq()
	r.Route.Model = model
	r.InputTokensEstimate = estimate
	return r
}
