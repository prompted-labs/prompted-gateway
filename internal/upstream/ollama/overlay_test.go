package ollama

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/observability"
	"github.com/prompted-labs/prompted-gateway/internal/observability/obstest"
	"github.com/prompted-labs/prompted-gateway/internal/stream"
	"github.com/prompted-labs/prompted-gateway/internal/stream/streamtest"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// logBuf is a concurrency-safe log sink and the logger over it.
type logBuf struct {
	mu sync.Mutex
	sb strings.Builder
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sb.Write(p)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sb.String()
}

func (l *logBuf) logger() *slog.Logger {
	return slog.New(slog.NewTextHandler(l, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// daemonAdapter is an adapter on the stub daemon with a fake clock and a captured
// log, so the 30 s and 60 s windows are driven without waiting.
func daemonAdapter(t *testing.T, d *daemon, mod func(*Config)) (*Adapter, *streamtest.FakeClock, *logBuf) {
	t.Helper()
	clk := streamtest.NewFakeClock()
	lb := &logBuf{}
	a := newAdapter(t, d.srv, func(c *Config) {
		c.Clock = clk
		c.Logger = lb.logger()
		c.OverlayTimeout = 2 * time.Second
		if mod != nil {
			mod(c)
		}
	})
	return a, clk, lb
}

func openErr(t *testing.T, a *Adapter, req *upstream.Request) *upstream.Error {
	t.Helper()
	src, err := a.Open(context.Background(), req)
	if err == nil {
		src.Close()
		t.Fatal("want a refusal, got a stream")
	}
	// A refusal made before the round trip is marked not
	// sent; the callers that follow assert the daemon's inference counter is zero,
	// which is what keeps the marker honest.
	if !upstream.IsNotSent(err) {
		t.Errorf("a refusal before the round trip is not marked not sent: %v", err)
	}
	return mustUpErr(t, err)
}

func openOK(t *testing.T, a *Adapter, req *upstream.Request) []stream.Event {
	t.Helper()
	src, err := a.Open(context.Background(), req)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer src.Close()
	evs, err := drain(src)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	return evs
}

// TestCapabilityPreflights: a model the overlay knows cannot do the request
// is refused with a typed 400 and the daemon sees no inference call.
func TestCapabilityPreflights(t *testing.T) {
	d := newDaemon(t)
	d.setTags(tagsOf(
		tagEntry("nomic-embed-text:latest", "embedding"),
		tagEntry("plain:latest", "completion"),
		tagEntry("full:latest", "completion", "tools", "vision", "thinking"),
	))
	a, _, _ := daemonAdapter(t, d, nil)

	chat := reqFor("nomic-embed-text", 10) // the bare name matches :latest
	ue := openErr(t, a, chat)
	if ue.MessageID() != upstream.MsgOllamaNotChat || ue.Status != http.StatusBadRequest || ue.Class != upstream.ClassCapabilityRefused {
		t.Errorf("non-chat: %q %d %q", ue.MessageID(), ue.Status, ue.Class)
	}

	withTools := reqFor("plain", 10)
	withTools.Tools = []upstream.Tool{{Name: "t", InputSchema: []byte(`{"type":"object"}`)}}
	ue = openErr(t, a, withTools)
	if ue.MessageID() != upstream.MsgOllamaNoTools || ue.Status != http.StatusBadRequest {
		t.Errorf("tools: %q %d", ue.MessageID(), ue.Status)
	}

	img := reqFor("plain", 10)
	img.Messages[0].Content = append(img.Messages[0].Content, upstream.Block{Type: upstream.BlockImage,
		Source: &upstream.MediaSource{Kind: upstream.SourceBase64, MediaType: "image/png", Data: "iVBORw0KGgo="}})
	ue = openErr(t, a, img)
	if ue.MessageID() != upstream.MsgImagesUnsupportedModel || ue.Status != http.StatusBadRequest {
		t.Errorf("image: %q %d", ue.MessageID(), ue.Status)
	}

	if n := d.inferences.Load(); n != 0 {
		t.Fatalf("a refusal cost %d inference calls, want 0", n)
	}

	// Controls: the same shapes to a model that can do them go through.
	ok := reqFor("full", 10)
	ok.Tools = withTools.Tools
	ok.Messages = img.Messages
	openOK(t, a, ok)
	openOK(t, a, reqFor("plain", 10))
	if n := d.inferences.Load(); n != 2 {
		t.Fatalf("controls: %d inference calls, want 2", n)
	}
}

// TestUnknownOverlayPassesThrough: with no overlay (an older daemon, or
// /api/tags failing) nothing is refused and /v1/models-style reads trigger no
// fetch: Capabilities and Egress are pure cache reads.
func TestUnknownOverlayPassesThrough(t *testing.T) {
	d := newDaemon(t) // /api/tags answers 404
	a, _, _ := daemonAdapter(t, d, nil)

	if ov := a.Capabilities("qwen3:4b").Overlay; ov.Known {
		t.Fatalf("overlay known before any fetch: %+v", ov)
	}
	if got := a.Egress("qwen3:4b"); got != upstream.EgressUnknown {
		t.Errorf("egress before any fetch = %q", got)
	}
	if d.tags.Load()+d.ps.Load() != 0 {
		t.Fatal("Capabilities or Egress performed I/O")
	}

	req := reqFor("qwen3:4b", 100)
	req.Tools = []upstream.Tool{{Name: "t", InputSchema: []byte(`{"type":"object"}`)}}
	openOK(t, a, req)
	if n := d.inferences.Load(); n != 1 {
		t.Fatalf("pass-through: %d inference calls, want 1", n)
	}

	// With an unknown overlay an image is passed, not refused.
	img := reqFor("qwen3:4b", 100)
	img.Messages[0].Content = append(img.Messages[0].Content, upstream.Block{Type: upstream.BlockImage,
		Source: &upstream.MediaSource{Kind: upstream.SourceBase64, MediaType: "image/png", Data: "iVBORw0KGgo="}})
	openOK(t, a, img)
	if n := d.inferences.Load(); n != 2 || !strings.Contains(d.lastBody(t), "iVBORw0KGgo=") {
		t.Fatalf("an image to an unknown overlay must reach the daemon: %d calls", n)
	}

	// An entry without a capabilities array (an older daemon) is also unknown.
	d.setTags(`{"models":[{"name":"qwen3:4b"}]}`)
	a2, _, _ := daemonAdapter(t, d, nil)
	a2.RefreshOverlay(context.Background())
	if ov := a2.Capabilities("qwen3:4b").Overlay; ov.Known {
		t.Errorf("an entry with no capabilities array must stay unknown: %+v", ov)
	}
	openOK(t, a2, req)
}

// TestOverlayRefreshWindows: tags is fetched at most once per 60 s and only for a
// model the cache does not list; ps is fetched at most once per 30 s; a listed
// model never costs a tags fetch.
func TestOverlayRefreshWindows(t *testing.T) {
	d := newDaemon(t)
	d.setTags(tagsOf(tagEntry("a:latest", "completion")))
	a, clk, _ := daemonAdapter(t, d, nil)

	openOK(t, a, reqFor("a", 5))
	if d.tags.Load() != 1 || d.ps.Load() != 1 {
		t.Fatalf("first request: tags=%d ps=%d, want 1/1", d.tags.Load(), d.ps.Load())
	}
	openOK(t, a, reqFor("a", 5))
	if d.tags.Load() != 1 || d.ps.Load() != 1 {
		t.Fatalf("a listed model within 30 s: tags=%d ps=%d, want 1/1", d.tags.Load(), d.ps.Load())
	}

	// An unlisted model inside the 60 s window costs no tags fetch.
	openOK(t, a, reqFor("b", 5))
	if d.tags.Load() != 1 {
		t.Fatalf("tags re-fetched inside 60 s: %d", d.tags.Load())
	}
	// ps goes stale after 30 s.
	clk.Advance(31 * time.Second)
	openOK(t, a, reqFor("a", 5))
	if d.ps.Load() != 2 || d.tags.Load() != 1 {
		t.Fatalf("after 31 s: tags=%d ps=%d, want 1/2", d.tags.Load(), d.ps.Load())
	}
	// After 60 s an unlisted model may refresh tags, and the new list is used.
	clk.Advance(30 * time.Second)
	d.setTags(tagsOf(tagEntry("a:latest", "completion"), tagEntry("b:latest", "completion", "tools")))
	openOK(t, a, reqFor("b", 5))
	if d.tags.Load() != 2 {
		t.Fatalf("tags after 61 s for an unlisted model: %d, want 2", d.tags.Load())
	}
	if ov := a.Capabilities("b").Overlay; !ov.Known || !ov.Tools {
		t.Errorf("overlay for b: %+v", ov)
	}
}

// TestOverlayFailureKeepsCache: a failing refresh never empties what was known.
func TestOverlayFailureKeepsCache(t *testing.T) {
	d := newDaemon(t)
	d.setTags(tagsOf(tagEntry("a:latest", "completion", "tools")))
	a, clk, _ := daemonAdapter(t, d, nil)
	a.RefreshOverlay(context.Background())
	d.setTags("") // 404 from now on
	clk.Advance(61 * time.Second)
	openOK(t, a, reqFor("zzz", 5)) // unlisted: tries a refresh, fails, passes through
	if ov := a.Capabilities("a").Overlay; !ov.Known || !ov.Tools {
		t.Fatalf("the cache was emptied by a failed refresh: %+v", ov)
	}
	if got := a.Egress("a"); got != upstream.EgressLocal {
		t.Errorf("egress after failed refresh = %q", got)
	}
}

// TestOverlayNameNormalization: m, m:latest and m:q4 are matched exactly as the
// daemon matches them, and a refusal for one does not leak to another tag.
func TestOverlayNameNormalization(t *testing.T) {
	d := newDaemon(t)
	d.setTags(tagsOf(tagEntry("m:latest", "embedding"), tagEntry("m:q4", "completion"), tagEntry("lib/m:latest", "completion")))
	a, _, _ := daemonAdapter(t, d, nil)
	for _, tc := range []struct {
		model   string
		refused bool
	}{
		{"m", true}, {"m:latest", true}, {"m:q4", false}, {"lib/m", false}, {"lib/m:latest", false},
	} {
		src, err := a.Open(context.Background(), reqFor(tc.model, 5))
		if tc.refused {
			if err == nil {
				src.Close()
				t.Errorf("%s: want the non-chat refusal", tc.model)
			} else if mustUpErr(t, err).MessageID() != upstream.MsgOllamaNotChat {
				t.Errorf("%s: %v", tc.model, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tc.model, err)
			continue
		}
		_, _ = drain(src)
		src.Close()
	}
}

// TestOverflowPreflight: a loaded model and an estimate over its context
// is a typed 400 with the exact client-recognized token and no inference call.
// The boundary is strict (estimate == context passes), not-loaded and stale-ps
// requests are not refused, and the refusal does not depend on the model name
// spelling.
func TestOverflowPreflight(t *testing.T) {
	d := newDaemon(t)
	d.setTags(tagsOf(tagEntry("m:latest", "completion")))
	d.setPS(psOf("m:latest", 4096))
	a, clk, _ := daemonAdapter(t, d, nil)

	ue := openErr(t, a, reqFor("m", 4097))
	if ue.MessageID() != upstream.MsgPromptTooLong || ue.Status != http.StatusBadRequest || ue.Class != upstream.ClassPromptTooLong {
		t.Fatalf("over: %q %d %q", ue.MessageID(), ue.Status, ue.Class)
	}
	if ue.Msg != "capability_rejected: prompt_too_long" {
		t.Errorf("the token must be exact, got %q", ue.Msg)
	}
	if d.inferences.Load() != 0 {
		t.Fatal("the overflow refusal cost an inference call")
	}
	for _, name := range []string{"m:latest"} {
		openErr(t, a, reqFor(name, 9000))
	}
	// The boundary: equal passes, one over refuses (mutation guard for > vs >=).
	openOK(t, a, reqFor("m", 4096))
	openErr(t, a, reqFor("m", 4097))

	// A model that is not loaded is not refused, whatever the estimate.
	d.setPS(emptyPS)
	clk.Advance(31 * time.Second)
	openOK(t, a, reqFor("m", 90000))

	// Loaded again after the 30 s window: the fresh read refuses.
	d.setPS(psOf("m:latest", 4096))
	clk.Advance(31 * time.Second)
	openErr(t, a, reqFor("m", 5000))
}

// TestPSFetchFailureDoesNotRefuse: when ps cannot be read the request is
// not refused on a stale or absent value.
func TestPSFetchFailureDoesNotRefuse(t *testing.T) {
	d := newDaemon(t)
	d.setTags(tagsOf(tagEntry("m:latest", "completion")))
	d.setPS(psOf("m:latest", 4096))
	a, clk, _ := daemonAdapter(t, d, nil)
	openErr(t, a, reqFor("m", 5000))
	d.setPS(`not json`)
	clk.Advance(31 * time.Second)
	openOK(t, a, reqFor("m", 5000)) // the fetch fails and the old entry is older than 30 s
}

// TestThinkingPlan: thinking is forwarded and emitted only when the client enabled
// it and the model can think; otherwise it is omitted and hidden.
func TestThinkingPlan(t *testing.T) {
	stream1 := msgStart() + thinkStart(0) + thinkDelta(0, "reasoning here") + blockStop(0) +
		textStart(1) + textDelta(1, "answer") + blockStop(1) +
		msgDelta("end_turn", `{"input_tokens":5,"output_tokens":4}`) + msgStop()
	for _, tc := range []struct {
		name     string
		tags     string
		enable   bool
		wantSent bool
		wantEmit bool
	}{
		{"enabled, model can think", tagsOf(tagEntry("m:latest", "completion", "thinking")), true, true, true},
		{"enabled, model cannot think", tagsOf(tagEntry("m:latest", "completion")), true, false, false},
		{"not enabled, model can think", tagsOf(tagEntry("m:latest", "completion", "thinking")), false, false, false},
		{"enabled, overlay unknown", "", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDaemon(t)
			d.setTags(tc.tags)
			d.setInfer(sseHandler(stream1))
			a, _, _ := daemonAdapter(t, d, nil)
			req := reqFor("m", 5)
			if tc.enable {
				budget := 1024
				req.Thinking = &upstream.ThinkingConfig{Type: upstream.ThinkingEnabled, BudgetTokens: &budget}
			}
			evs := openOK(t, a, req)
			if got := strings.Contains(d.lastBody(t), `"thinking"`); got != tc.wantSent {
				t.Errorf("thinking config sent = %v, want %v: %s", got, tc.wantSent, d.lastBody(t))
			}
			if got := textOf(evs, stream.EvThinkingDelta) == "reasoning here"; got != tc.wantEmit {
				t.Errorf("thinking emitted = %v, want %v", got, tc.wantEmit)
			}
			if textOf(evs, stream.EvTextDelta) != "answer" {
				t.Errorf("text lost: %v", types(evs))
			}
		})
	}
}

// TestOverlayHangIsBoundedAndWarnsOnce: a hanging /api/tags costs at most the
// overlay timeout, never fails the request, and writes one warn_ollama_unreachable
// per 60 s however many fetches fail.
func TestOverlayHangIsBoundedAndWarnsOnce(t *testing.T) {
	d := newDaemon(t)
	d.setTagsHangForTest()
	a, clk, lb := daemonAdapter(t, d, func(c *Config) { c.OverlayTimeout = 50 * time.Millisecond })

	start := time.Now()
	openOK(t, a, reqFor("m", 5))
	if el := time.Since(start); el > 5*time.Second {
		t.Fatalf("the hanging fetch was not bounded: %v", el)
	}
	if n := len(obstest.Events(lb.String(), observability.EventWarnOllamaUnreached)); n != 1 {
		t.Fatalf("got %d warn_ollama_unreachable after one failure, want 1", n)
	}
	clk.Advance(61 * time.Second)
	openOK(t, a, reqFor("m", 5)) // tags retried (60 s), fails again
	// Inside the window a second failure writes nothing more: ps has not failed, but
	// the tags failure at +61 s is a new window.
	if n := len(obstest.Events(lb.String(), observability.EventWarnOllamaUnreached)); n != 2 {
		t.Fatalf("got %d records after a second window, want 2", n)
	}
	calls := obstest.Events(lb.String(), "upstream_call")
	kinds := map[string]int{}
	for _, c := range calls {
		kinds[c.Val("call_kind")]++
	}
	if kinds["tags"] != 2 {
		t.Errorf("upstream_call kinds: %v", kinds)
	}
	rec := obstest.Events(lb.String(), observability.EventWarnOllamaUnreached)[0]
	if rec.Val("ollama_base") == "" || strings.Contains(lb.String(), "/api/tags") {
		t.Errorf("record fields: %v", rec.Pairs)
	}
}

func (d *daemon) setTagsHangForTest() { d.setHang(true) }

// TestEgressClassification is the egress classification table, including the cloud
// suffix without any overlay and the least-local-wins order.
func TestEgressClassification(t *testing.T) {
	mk := func(raw string) BaseURL {
		b, err := ParseBaseURL(raw)
		if err != nil {
			t.Fatalf("%q: %v", raw, err)
		}
		return b
	}
	listed := EgressFacts{Listed: true}
	for _, tc := range []struct {
		name  string
		base  string
		model string
		facts EgressFacts
		want  upstream.Egress
	}{
		{"loopback listed", "http://127.0.0.1:11434", "m", listed, upstream.EgressLocal},
		{"localhost listed", "http://localhost:11434", "m", listed, upstream.EgressLocal},
		{"ipv6 loopback listed", "http://[::1]:11434", "m", listed, upstream.EgressLocal},
		{"loopback unlisted", "http://127.0.0.1:11434", "m", EgressFacts{}, upstream.EgressUnknown},
		{"remote host listed", "http://host.docker.internal:11434", "m", listed, upstream.EgressOllamaRemoteHost},
		{"remote host unlisted", "http://host.docker.internal:11434", "m", EgressFacts{}, upstream.EgressOllamaRemoteHost},
		{"private ip", "http://192.0.2.7:11434", "m", listed, upstream.EgressOllamaRemoteHost},
		{"remote_host entry", "http://127.0.0.1:11434", "m", EgressFacts{Listed: true, Remote: true}, upstream.EgressOllamaCloud},
		{":cloud suffix, no overlay", "http://127.0.0.1:11434", "m:cloud", EgressFacts{}, upstream.EgressOllamaCloud},
		{"-cloud suffix, no overlay", "http://127.0.0.1:11434", "m-cloud", EgressFacts{}, upstream.EgressOllamaCloud},
		{"cloud suffix, mixed case", "http://127.0.0.1:11434", "m:CLOUD", listed, upstream.EgressOllamaCloud},
		{"cloud beats remote host", "http://host.docker.internal:11434", "m:cloud", listed, upstream.EgressOllamaCloud},
		{"cloud-like name is local", "http://127.0.0.1:11434", "cloudy:latest", listed, upstream.EgressLocal},
	} {
		if got := ClassifyEgress(mk(tc.base), tc.model, tc.facts); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}

	// Through the adapter: the overlay's remote_host marker drives the class.
	d := newDaemon(t)
	d.setTags(`{"models":[{"name":"c:latest","capabilities":["completion"],"remote_host":"https://x.invalid"},` +
		`{"name":"l:latest","capabilities":["completion"]}]}`)
	a, _, _ := daemonAdapter(t, d, nil)
	if a.Egress("l") != upstream.EgressUnknown {
		t.Error("before the overlay read the class is unknown")
	}
	a.RefreshOverlay(context.Background())
	for model, want := range map[string]upstream.Egress{
		"l": upstream.EgressLocal, "l:latest": upstream.EgressLocal, "c": upstream.EgressOllamaCloud,
		"absent": upstream.EgressUnknown,
	} {
		if got := a.Egress(model); got != want {
			t.Errorf("Egress(%q) = %q, want %q", model, got, want)
		}
	}
}

// TestSentThenFailedIsNotMarkedNotSent: the other half of marker truth. A
// failure after the request was handed to the daemon (an upstream status, an
// unreachable daemon) is NOT marked not sent, so it keeps one attempt.
func TestSentThenFailedIsNotMarkedNotSent(t *testing.T) {
	d := newDaemon(t)
	d.setTags(tagsOf(tagEntry("m:latest", "completion")))
	d.setInfer(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) })
	a, _, _ := daemonAdapter(t, d, nil)
	_, err := a.Open(context.Background(), reqFor("m", 5))
	if err == nil || upstream.IsNotSent(err) {
		t.Fatalf("a 5xx from the daemon: err=%v notSent=%v", err, upstream.IsNotSent(err))
	}
	if d.inferences.Load() != 1 {
		t.Errorf("the daemon saw %d inference calls, want 1", d.inferences.Load())
	}
}
