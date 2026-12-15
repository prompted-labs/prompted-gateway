//go:build live

package ollama

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/stream"
	"github.com/prompted-labs/prompted-gateway/internal/tokens"
	"github.com/prompted-labs/prompted-gateway/internal/translate"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// The live checks: build tag `live`, opt-in GATEWAY_LIVE_TESTS=1, read
// only in this _test.go file. They talk to the local Ollama daemon at its default
// loopback address, only to the local models named below, and are not part of
// CI (CI has no daemon). Every one skips when the daemon is absent.

// The live test models. They are constants here; no env name carries them.
const (
	liveThinkModel  = "qwen3:4b"
	liveSmallModel  = "mbse-gemma4-e2b-16k:latest"
	liveVisionModel = "gemma4:e2b"
	liveEmbedModel  = "nomic-embed-text:latest"
)

func liveRequired(t *testing.T) {
	t.Helper()
	if os.Getenv("GATEWAY_LIVE_TESTS") != "1" {
		t.Skip("live Ollama checks are opt-in: set GATEWAY_LIVE_TESTS=1")
	}
}

// liveAdapter builds an adapter on the default loopback base and runs the
// local-model guard: /api/tags is read first, and the test fails before any inference call
// when a model is absent, is listed with remote_host or remote_model, or carries
// a :cloud or -cloud suffix. An unreachable daemon skips the test.
func liveAdapter(t *testing.T, mod func(*Config), models ...string) *Adapter {
	t.Helper()
	liveRequired(t)
	base, err := ParseBaseURL("")
	if err != nil || !base.IsLoopback() {
		t.Fatalf("the live base must be the loopback default: %v", err)
	}
	cl := &http.Client{Timeout: 5 * time.Second}
	resp, err := cl.Get(base.apiURL(pathTags))
	if err != nil {
		t.Skipf("no local Ollama daemon: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if err := liveGuard(b, models...); err != nil {
		t.Fatalf("live guard: %v; refusing any inference call", err)
	}
	cfg := Config{BaseURL: base, Version: "live-test"}
	if mod != nil {
		mod(&cfg)
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// fillerText is deterministic synthetic prose, n words long.
func fillerText(n int) string {
	var sb strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&sb, "item%d is a plain synthetic note about topic %d. ", i, i%17)
	}
	return sb.String()
}

func liveBody(model, prompt string, withTools bool, extra string) []byte {
	m := map[string]any{
		"model": model, "max_tokens": 16, "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": prompt}},
	}
	if withTools {
		m["tools"] = []any{
			map[string]any{"name": "get_time", "description": "Return the current time in a timezone.",
				"input_schema": map[string]any{"type": "object", "properties": map[string]any{"tz": map[string]any{"type": "string"}}, "required": []string{"tz"}}},
			map[string]any{"name": "add", "description": "Add two integers.",
				"input_schema": map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "integer"}, "b": map[string]any{"type": "integer"}}}},
		}
	}
	b, _ := json.Marshal(m)
	_ = extra
	return b
}

// liveRun parses body like the front door, estimates like the server, opens the
// adapter and drains the stream, returning the events and the request.
func liveRun(t *testing.T, a *Adapter, model string, body []byte) ([]stream.Event, *upstream.Request, error) {
	t.Helper()
	req, err := translate.ParseRequest(body)
	if err != nil {
		t.Fatal(err)
	}
	req.Route = upstream.Route{Kind: upstream.KindOllama, Model: model, Via: upstream.ViaAlias}
	req.InputTokensEstimate, _ = tokens.NewEstimator().Estimate(model, body)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	src, err := a.Open(ctx, req)
	if err != nil {
		return nil, req, err
	}
	defer src.Close()
	evs, err := drain(src)
	return evs, req, err
}

func finalUsage(evs []stream.Event) (stream.Usage, bool) {
	var u stream.Usage
	ok := false
	for _, e := range evs {
		if e.Type == stream.EvUsage {
			u, ok = e.Usage, true
		}
	}
	return u, ok
}

// TestLive_EstimateRatio records, for qwen3:4b, the ratio of the upstream's
// reported total input (input_tokens plus cache_read_input_tokens, the last
// message_delta) to the gateway's estimate, over synthetic prompts of several
// sizes with and without tools. If the estimate runs more than 25 percent
// above the upstream count, the preflight needs recalibrating before it ships.
func TestLive_EstimateRatio(t *testing.T) {
	a := liveAdapter(t, nil, liveThinkModel)
	for _, tc := range []struct {
		name  string
		words int
		tools bool
	}{
		{"small", 40, false}, {"small+tools", 40, true},
		{"medium", 600, false}, {"medium+tools", 600, true},
		{"large", 2500, false}, {"large+tools", 2500, true},
	} {
		// A unique leading line keeps the daemon's prompt cache from serving the
		// prompt, so input_tokens is the real count.
		prompt := fmt.Sprintf("run %s %d. ", tc.name, time.Now().UnixNano()) + fillerText(tc.words)
		evs, req, err := liveRun(t, a, liveThinkModel, liveBody(liveThinkModel, prompt, tc.tools, ""))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		u, ok := finalUsage(evs)
		if !ok || !u.InputReported {
			t.Fatalf("%s: no input usage reported", tc.name)
		}
		total := u.InputTokens + u.CacheReadInputTokens
		t.Logf("ratio %-12s estimate=%6d upstream_total_input=%6d ratio(upstream/estimate)=%.3f", tc.name, req.InputTokensEstimate, total, float64(total)/float64(req.InputTokensEstimate))
	}
}

// TestLive_ThinkingEmission: with thinking enabled the daemon's raw reasoning
// reaches the neutral stream unsigned; with it off, none does.
func TestLive_ThinkingEmission(t *testing.T) {
	a := liveAdapter(t, nil, liveThinkModel)
	on := []byte(`{"model":"qwen3:4b","max_tokens":600,"stream":true,"thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":"What is 12 plus 30? Answer with the number."}]}`)
	evs, _, err := liveRun(t, a, liveThinkModel, on)
	if err != nil {
		t.Fatal(err)
	}
	if textOf(evs, stream.EvThinkingDelta) == "" {
		t.Error("thinking enabled but no reasoning text arrived")
	}
	for _, e := range evs {
		if e.Material.Present() {
			t.Errorf("an Ollama block carried sealed material: %+v", e)
		}
	}
	off := []byte(`{"model":"qwen3:4b","max_tokens":600,"stream":true,"messages":[{"role":"user","content":"What is 12 plus 30? Answer with the number."}]}`)
	evs, _, err = liveRun(t, a, liveThinkModel, off)
	if err != nil {
		t.Fatal(err)
	}
	if count(evs, stream.EvThinkingDelta) != 0 {
		t.Error("thinking not requested but reasoning reached the stream")
	}
}

// TestLive_Preflights exercises the overlay refusals against the real daemon:
// the non-chat model and the no-vision model are refused with no inference call.
func TestLive_Preflights(t *testing.T) {
	a := liveAdapter(t, nil, liveThinkModel, liveEmbedModel, liveVisionModel)
	a.RefreshOverlay(context.Background())
	if ov := a.Capabilities(liveEmbedModel).Overlay; !ov.Known || ov.Completion {
		t.Fatalf("embedding model overlay %+v", ov)
	}
	_, _, err := liveRun(t, a, liveEmbedModel, liveBody(liveEmbedModel, "hi", false, ""))
	if ue := mustUpErr(t, err); ue.MessageID() != upstream.MsgOllamaNotChat {
		t.Errorf("embedding model: %v", ue.MessageID())
	}
	img := `{"model":"qwen3:4b","max_tokens":8,"stream":true,"messages":[{"role":"user","content":[{"type":"text","text":"x"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]}]}`
	_, _, err = liveRun(t, a, liveThinkModel, []byte(img))
	if ue := mustUpErr(t, err); ue.MessageID() != upstream.MsgImagesUnsupportedModel {
		t.Errorf("no-vision model: %v", ue.MessageID())
	}
	if !a.Capabilities(liveVisionModel).Overlay.Vision {
		t.Error("the vision model's overlay lacks vision")
	}
}

// TestLive_OverflowPreflight: with the 16k-window model loaded, a request whose
// estimate exceeds the loaded context is answered 400 prompt_too_long by the
// gateway with no inference call (live variant of the overflow preflight test). The
// daemon would have served such a prompt on this architecture; the gateway
// refuses it anyway and the README says so.
func TestLive_OverflowPreflight(t *testing.T) {
	a := liveAdapter(t, nil, liveSmallModel)
	a.RefreshOverlay(context.Background())
	// Load the model with a tiny request.
	if _, _, err := liveRun(t, a, liveSmallModel, liveBody(liveSmallModel, "hi", false, "")); err != nil {
		t.Fatal(err)
	}
	a.ov.mu.Lock()
	a.ov.psTried = false // the 30 s window is a cache rule; this test wants a fresh read now
	a.ov.mu.Unlock()
	big := liveBody(liveSmallModel, fillerText(2600), false, "")
	_, req, err := liveRun(t, a, liveSmallModel, big)
	ue := mustUpErr(t, err)
	if ue.MessageID() != upstream.MsgPromptTooLong || ue.Status != http.StatusBadRequest {
		t.Fatalf("got %v status %d (estimate %d)", ue.MessageID(), ue.Status, req.InputTokensEstimate)
	}
	t.Logf("overflow preflight: estimate=%d loaded_context=%d -> 400 %s", req.InputTokensEstimate, a.Capabilities(liveSmallModel).Overlay.ContextLength, ue.Msg)
}
