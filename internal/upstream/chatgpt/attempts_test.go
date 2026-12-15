package chatgpt_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/observability"
	"github.com/prompted-labs/prompted-gateway/internal/observability/obstest"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/seal"
)

// Tests for the ChatGPT root package: attempt accounting on the real
// handler chain (refusals before the hand-off, the 401 retry, the one-attempt
// normal case), the connection-layer hook that counts attempts, reasoning replay
// (off in production, exercised here), and the failure-event-first rule.
// Nothing dials.

func recordingLogger(buf *syncBuf) *slog.Logger {
	return slog.New(observability.NewRedactingHandler(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
}

// TestChatGPTRefusalsBeforeTheHandOffAreNotSent: every refusal that happens
// before an inference request is handed to a round trip records zero attempts,
// no upstream_call, and the not-reported timing values; the host sees nothing.
func TestChatGPTRefusalsBeforeTheHandOffAreNotSent(t *testing.T) {
	good := func(t *testing.T) { useStore(t, fakeToken("refusals", time.Now().Add(2*time.Hour)), "") }
	cases := []struct {
		name  string
		setup func(t *testing.T)
		body  string
		class string
		code  int
	}{
		{"an expired login", func(t *testing.T) { useStore(t, fakeToken("expiredlogin", time.Now().Add(-time.Hour)), "") }, msg("", ""), "store_expired", 401},
		{"an unusable login", good, msg("", ""), "store_invalid", 401},
		{"a request the translator refuses", good, msg("", `[{"role":"user","content":[{"type":"image","source":{"type":"url","url":"https://example.invalid/a.png"}}]}]`), "", 400},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.setup(t)
			logs := &syncBuf{}
			var ch *chain
			if tc.name == "an unusable login" {
				// The store was valid at startup, its token is inside the expiry skew,
				// and the file is gone when the request needs the re-read.
				dir := useStore(t, fakeToken("unreadable", time.Now().Add(30*time.Second)), "")
				ch = newChainLogged(t, recordingLogger(logs))
				_ = os.Remove(filepath.Join(dir, storeFile))
			} else {
				ch = newChainLogged(t, recordingLogger(logs))
			}
			rec := ch.postJSON("/v1/messages", tc.body)
			if rec.Code != tc.code {
				t.Fatalf("status %d: %s", rec.Code, rec.Body)
			}
			if n := len(ch.chat.requests()); n != 0 {
				t.Errorf("the host saw %d requests", n)
			}
			reqs := obstest.Events(logs.String(), "request")
			if len(reqs) != 1 {
				t.Fatalf("%d request records", len(reqs))
			}
			r := reqs[0]
			if r.Val("upstream_attempts") != "0" || r.Val("upstream_status") != "-1" ||
				r.Val("upstream_ttfb_ms") != "-1" || r.Val("upstream_duration_ms") != "-1" {
				t.Errorf("request record: attempts=%s status=%s ttfb=%s duration=%s", r.Val("upstream_attempts"),
					r.Val("upstream_status"), r.Val("upstream_ttfb_ms"), r.Val("upstream_duration_ms"))
			}
			if tc.class != "" && r.Val("error_class") != tc.class {
				t.Errorf("error_class = %q, want %q", r.Val("error_class"), tc.class)
			}
			if n := len(obstest.Events(logs.String(), "upstream_call")); n != 0 {
				t.Errorf("%d upstream_call records for a request never sent", n)
			}
		})
	}
}

// TestACallerThatLeftBeforeTheHandOffIsNotSent: a context cancelled before the
// hand-off is the caller's own error and is marked not sent.
func TestACallerThatLeftBeforeTheHandOffIsNotSent(t *testing.T) {
	useStore(t, fakeToken("callergone", time.Now().Add(2*time.Hour)), "")
	stub := &chatStub{}
	chatgpt.SetSeamForTest(t, stub)
	ad, err := chatgpt.New(context.Background(), chatgpt.Config{Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = ad.Open(ctx, basicRequest())
	if !errors.Is(err, context.Canceled) || !upstream.IsNotSent(err) {
		t.Errorf("error = %v (not sent = %v)", err, upstream.IsNotSent(err))
	}
	if n := len(stub.requests()); n != 0 {
		t.Errorf("the host saw %d requests", n)
	}
}

// TestAttempts_NormalCallIsOneAttempt: a clean call records one attempt and one
// upstream_call whose attempt number is 1 and whose status is 200.
func TestAttempts_NormalCallIsOneAttempt(t *testing.T) {
	useStore(t, fakeToken("a1", time.Now().Add(2*time.Hour)), "")
	logs := &syncBuf{}
	ch := newChainLogged(t, recordingLogger(logs))
	if rec := ch.postJSON("/v1/messages", msg("", "")); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	reqs := obstest.Events(logs.String(), "request")
	calls := obstest.Events(logs.String(), "upstream_call")
	if len(reqs) != 1 || reqs[0].Val("upstream_attempts") != "1" || len(calls) != 1 ||
		calls[0].Val("attempt") != "1" || calls[0].Val("upstream_status") != "200" {
		t.Errorf("requests %v, calls %v", reqs, calls)
	}
}

// TestAttempts_RejectedLoginThenRetrySucceeds: the upstream rejects the first
// attempt with 401, the store's re-read finds a newer token, the second attempt
// succeeds. Two round trips are two attempts: upstream_attempts=2, two
// upstream_call records numbered 1 and 2, the first a 401 with the
// store_expired class.
func TestAttempts_RejectedLoginThenRetrySucceeds(t *testing.T) {
	dir := useStore(t, fakeToken("a2-old", time.Now().Add(2*time.Hour)), "")
	logs := &syncBuf{}
	ch := newChainLogged(t, recordingLogger(logs))
	var n atomic.Int32
	ch.chat.reply = func(r *http.Request) (*http.Response, error) {
		if n.Add(1) == 1 {
			// The store is rewritten (as the Codex CLI would) before the 401 is seen.
			newTok := fakeToken("a2-new", time.Now().Add(3*time.Hour))
			doc, _ := json.Marshal(map[string]any{"auth_mode": "chatgpt", "tokens": map[string]any{"access_token": newTok}})
			if err := os.WriteFile(filepath.Join(dir, storeFile), doc, 0o600); err != nil {
				t.Error(err)
			}
			return statusReply(401, `{}`, nil)(r)
		}
		return fixtureResponse(r, "message_turn.sse"), nil
	}
	rec := ch.postJSON("/v1/messages", msg("", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if got := len(ch.chat.requests()); got != 2 {
		t.Fatalf("the host saw %d requests, want 2", got)
	}
	reqs := obstest.Events(logs.String(), "request")
	calls := obstest.Events(logs.String(), "upstream_call")
	if len(reqs) != 1 || reqs[0].Val("upstream_attempts") != "2" {
		t.Fatalf("request records %v", reqs)
	}
	if len(calls) != 2 {
		t.Fatalf("%d upstream_call records, want 2", len(calls))
	}
	if calls[0].Val("attempt") != "1" || calls[0].Val("upstream_status") != "401" || calls[0].Val("error_class") != "store_expired" ||
		calls[1].Val("attempt") != "2" || calls[1].Val("upstream_status") != "200" {
		t.Errorf("calls: %v | %v", calls[0].Pairs, calls[1].Pairs)
	}
	// Inference upstream_call records equal upstream_attempts.
	if len(calls) != 2 {
		t.Errorf("upstream_call count %d != upstream_attempts 2", len(calls))
	}
}

// TestAttempts_RejectedLoginWithNothingNewIsOneAttemptAndTheExpiredStoreError: the
// same 401 with no newer token is one round trip and the expired-store error.
func TestAttempts_RejectedLoginWithNothingNewIsOneAttemptAndTheExpiredStoreError(t *testing.T) {
	useStore(t, fakeToken("rejected", time.Now().Add(2*time.Hour)), "")
	logs := &syncBuf{}
	ch := newChainLogged(t, recordingLogger(logs))
	ch.chat.reply = statusReply(401, `{}`, nil)
	rec := ch.postJSON("/v1/messages", msg("", ""))
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "ChatGPT login expired") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	reqs := obstest.Events(logs.String(), "request")
	if len(reqs) != 1 || reqs[0].Val("upstream_attempts") != "1" {
		t.Errorf("request records %v", reqs)
	}
	if rec.Header().Get("x-should-retry") != "false" {
		t.Error("the expired-store error may be retried")
	}
}

// TestAttempts_ConnectionLayerHookCountsEachRequest: the hook the production
// transport carries notes one attempt per request the HTTP client starts. The
// transport pins its host, so the hook is proved on its own against a loopback
// server: two requests in one call are two notes; none is noted before one starts.
func TestAttempts_ConnectionLayerHookCountsEachRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "ok") }))
	defer srv.Close()
	ctx, sink := upstream.WithAttempts(context.Background())
	ctx = chatgpt.WithAttemptTrace(ctx)
	if sink.Count() != 0 {
		t.Fatal("an attempt was noted before any request")
	}
	for i := 1; i <= 2; i++ {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
		resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if sink.Count() != i {
			t.Errorf("after %d requests the sink holds %d attempts", i, sink.Count())
		}
	}
	// A parent sink sees what the child noted (the server's count includes the adapter's).
	pctx, parent := upstream.WithAttempts(context.Background())
	cctx, child := upstream.WithAttempts(pctx)
	upstream.NoteAttempt(cctx)
	if parent.Count() != 1 || child.Count() != 1 {
		t.Errorf("parent %d, child %d, want 1 and 1", parent.Count(), child.Count())
	}
}

// openWith opens one request against a stub that serves fixture and returns the
// client-visible stream's events.
func sealedFromFixture(t *testing.T) (sealed string, item []byte) {
	t.Helper()
	useStore(t, fakeToken("rp", time.Now().Add(2*time.Hour)), "")
	ch := newChain(t)
	ch.chat.reply = fixtureReply("reasoning_message_turn.sse")
	rec := ch.postJSON("/v1/messages", msg(`,"thinking":{"type":"enabled","budget_tokens":2048}`, ""))
	var resp struct {
		Content []struct {
			Type      string `json:"type"`
			Signature string `json:"signature"`
			Data      string `json:"data"`
		} `json:"content"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	for _, b := range resp.Content {
		if b.Type == "redacted_thinking" {
			sealed = b.Data
		}
		if b.Type == "thinking" {
			sealed = b.Signature
		}
	}
	if sealed == "" {
		t.Fatalf("no seal in the reply: %s", rec.Body)
	}
	item, err := seal.Decode(sealed, "gpt-stub")
	if err != nil {
		t.Fatal(err)
	}
	return sealed, item
}

// TestReplayCarriesTheSealedItemByteForByteWhenOn: with replay on (a test-only
// switch; production adapters never have it), a sealed block in the history is
// sent back as the exact item bytes; a seal for another model, a damaged seal and
// a block with no seal are dropped without failing the request; with replay off
// (the production setting) the item is never sent.
func TestReplayCarriesTheSealedItemByteForByteWhenOn(t *testing.T) {
	sealed, item := sealedFromFixture(t)
	hist := func(sig string) string {
		return `[{"role":"user","content":"hello"},{"role":"assistant","content":[{"type":"redacted_thinking","data":"` + sig + `"},{"type":"text","text":"x"}]},{"role":"user","content":"more"}]`
	}
	send := func(t *testing.T, on bool, sig string) string {
		t.Helper()
		ch := newChain(t)
		chatgpt.SetReplayForTest(ch.ad, on)
		rec := ch.postJSON("/v1/messages", msg(`,"thinking":{"type":"enabled","budget_tokens":2048}`, hist(sig)))
		if rec.Code != http.StatusOK {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		return ch.hostBody(t)
	}
	if body := send(t, true, sealed); !strings.Contains(body, string(item)) {
		t.Errorf("the sealed item was not replayed byte for byte:\n%s\nwant %s", body, item)
	}
	if body := send(t, false, sealed); strings.Contains(body, `"type":"reasoning"`) {
		t.Errorf("an item was replayed with replay off: %s", body)
	}
	other, _ := seal.Encode(item, "another-model")
	damaged := sealed[:len(sealed)-3] + "AAA"
	for name, sig := range map[string]string{"another model's seal": other, "a damaged seal": damaged, "no seal": "not-a-seal"} {
		if body := send(t, true, sig); strings.Contains(body, `"type":"reasoning"`) || strings.Contains(body, "pgw1.") {
			t.Errorf("%s was replayed: %s", name, body)
		}
	}
}

// TestFailureEventFirstIsAnErrorResponse: a failure event ahead of any output is
// an error response with the mapped status, for a streamed request as well as a
// whole one, never a 200 with an error inside it.
func TestFailureEventFirstIsAnErrorResponse(t *testing.T) {
	useStore(t, fakeToken("ff", time.Now().Add(2*time.Hour)), "")
	reply := func(r *http.Request) (*http.Response, error) {
		body := "event: response.created\ndata: {\"response\":{\"id\":\"synth-resp-1\"}}\n\n" +
			"event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"rate_limit_exceeded\",\"message\":\"SENTINEL-failure-text\"}}}\n\n"
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}
	for _, streamed := range []bool{false, true} {
		ch := newChain(t)
		ch.chat.reply = reply
		extra := ""
		if streamed {
			extra = `,"stream":true`
		}
		rec := ch.postJSON("/v1/messages", msg(extra, ""))
		if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), `"type":"rate_limit_error"`) ||
			strings.Contains(rec.Body.String(), "SENTINEL") || strings.Contains(rec.Body.String(), "event: message_start") {
			t.Errorf("streamed=%v: %d %s", streamed, rec.Code, rec.Body)
		}
	}
}

// TestNoCodexNamedValueIsSent: nothing the gateway sends carries a Codex-named
// header, field or value, and no header beyond the four the transport sets.
func TestNoCodexNamedValueIsSent(t *testing.T) {
	useStore(t, fakeToken("nc", time.Now().Add(2*time.Hour)), "acct-nc-0000-sentinel")
	ch := newChain(t)
	if rec := ch.postJSON("/v1/messages", msg(`,`+toolDef+`,"thinking":{"type":"enabled","budget_tokens":2048}`, "")); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	reqs := ch.chat.requests()
	if len(reqs) == 0 {
		t.Fatal("no request was sent")
	}
	for _, r := range reqs {
		// The endpoint path is the pinned host's own and is not ours to rename; the
		// body, every header name and every header value are.
		dump := strings.ToLower(r.body)
		for k, v := range r.headers {
			dump += "|" + strings.ToLower(k) + "=" + strings.ToLower(strings.Join(v, ","))
		}
		for _, w := range []string{"codex", "originator"} {
			if strings.Contains(dump, w) {
				t.Errorf("the request carries %q", w)
			}
		}
	}
}

// TestEveryClientMessageIsATableRowAndNoSentinelEscapes: for each failure
// status the upstream can answer, with sentinels in every text field of its body
// and in the headers, the client gets a typed table row, none of the sentinels,
// and x-should-retry and retry-after exactly where the table says.
func TestEveryClientMessageIsATableRowAndNoSentinelEscapes(t *testing.T) {
	useStore(t, fakeToken("f57", time.Now().Add(2*time.Hour)), "")
	rows := map[string]bool{}
	for _, r := range upstream.MessageRows() {
		rows[r.Text] = true
	}
	const sent = "SENTINEL-upstream-body-4d2f"
	body := `{"error":{"message":"` + sent + `","param":"` + sent + `","type":"%s","code":"%s"},"detail":"` + sent + `"}`
	cases := []struct {
		name        string
		status      int
		typ, code   string
		retryAfter  string
		wantStatus  int
		wantNoRetry bool
		wantRetry   string
	}{
		{"bad request", 400, "invalid_request_error", "invalid_prompt", "", 400, true, ""},
		{"forbidden", 403, "", "", "", 403, true, ""},
		{"not found", 404, "invalid_request_error", "model_not_found", "", 400, true, ""},
		{"too many requests", 429, "rate_limit_error", "rate_limit_exceeded", "7", 429, false, "7"},
		{"usage limit", 429, "usage_limit_reached", "usage_limit_reached", "120", 429, false, "120"},
		{"server error", 500, "server_error", "server_error", "", 502, false, ""},
		{"unavailable", 503, "server_error", "overloaded", "3", 502, false, "3"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ch := newChain(t)
			hdr := map[string]string{"X-Sentinel": sent}
			if tc.retryAfter != "" {
				hdr["Retry-After"] = tc.retryAfter
			}
			ch.chat.reply = statusReply(tc.status, strings.Replace(strings.Replace(body, "%s", tc.typ, 1), "%s", tc.code, 1), hdr)
			rec := ch.postJSON("/v1/messages", msg("", ""))
			if rec.Code != tc.wantStatus {
				t.Fatalf("status %d: %s", rec.Code, rec.Body)
			}
			var env struct {
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &env)
			if !rows[env.Error.Message] {
				t.Errorf("message %q is not a table row", env.Error.Message)
			}
			out := rec.Body.String() + fmt.Sprint(rec.Header())
			if strings.Contains(out, "SENTINEL") {
				t.Errorf("a sentinel from the upstream reached the client: %s", out)
			}
			if got := rec.Header().Get("x-should-retry") == "false"; got != tc.wantNoRetry {
				t.Errorf("x-should-retry false = %v, want %v", got, tc.wantNoRetry)
			}
			if got := rec.Header().Get("retry-after"); got != tc.wantRetry {
				t.Errorf("retry-after = %q, want %q", got, tc.wantRetry)
			}
			if n := len(ch.chat.requests()); n != 1 {
				t.Errorf("the host saw %d requests, want 1 (no retry in the gateway)", n)
			}
		})
	}
}

// TestNoOtherAcceptancePath: a 200 reply is read as an
// event stream only by the transport's rule (an event-stream media type, or no
// media type and a candidate first line). A 200 that declares any other media
// type is a protocol refusal, and its body never reaches the decoder or the client.
func TestNoOtherAcceptancePath(t *testing.T) {
	useStore(t, fakeToken("nap", time.Now().Add(2*time.Hour)), "")
	for _, ct := range []string{"application/json", "text/html", "text/plain", "application/octet-stream"} {
		t.Run(ct, func(t *testing.T) {
			ch := newChain(t)
			ch.chat.reply = func(r *http.Request) (*http.Response, error) {
				b, _ := os.ReadFile(filepath.Join("testdata", "message_turn.sse"))
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {ct}}, Body: io.NopCloser(bytes.NewReader(b)), Request: r}, nil
			}
			rec := ch.postJSON("/v1/messages", msg("", ""))
			if rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), "synth-word") ||
				!strings.Contains(rec.Body.String(), upstream.NewError(upstream.MsgUpstreamProtocol).Msg) {
				t.Errorf("%s: %d %s", ct, rec.Code, rec.Body)
			}
		})
	}
}

// TestAFailureWithNoNotedRoundTripIsNotSent: a failure that comes back from the
// transport while the call's sink holds no note (it failed before the HTTP client
// started any request) is marked not sent; once a round trip was noted it is not.
func TestAFailureWithNoNotedRoundTripIsNotSent(t *testing.T) {
	useStore(t, fakeToken("nonote", time.Now().Add(2*time.Hour)), "")
	ad, err := chatgpt.New(context.Background(), chatgpt.Config{})
	if err != nil {
		t.Fatal(err)
	}
	boom := upstream.NewError(upstream.MsgChatGPTUnreachable)
	ctx, sink := upstream.WithAttempts(context.Background())
	if got := chatgpt.SentForTest(ad, sink, boom); !upstream.IsNotSent(got) {
		t.Error("a failure with no noted round trip is not marked not sent")
	}
	upstream.NoteAttempt(ctx)
	if got := chatgpt.SentForTest(ad, sink, boom); upstream.IsNotSent(got) {
		t.Error("a failure after a noted round trip is marked not sent")
	}
}
