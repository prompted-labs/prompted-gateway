package apierr

import (
	"net/http"
	"strings"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/envelope"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

type want struct {
	id    upstream.MessageID
	typ   envelope.ErrorType
	stat  int
	class upstream.ErrorClass
}

func check(t *testing.T, name string, got *upstream.Error, w want) {
	t.Helper()
	if got.MessageID() != w.id || got.Type != w.typ || got.Status != w.stat || got.Class != w.class {
		t.Errorf("%s: got id=%s type=%s status=%d class=%s; want id=%s type=%s status=%d class=%s",
			name, got.MessageID(), got.Type, got.Status, got.Class, w.id, w.typ, w.stat, w.class)
	}
}

func TestStatusTable(t *testing.T) {
	r := Replay{ReasoningInputs: []int{2}}
	cases := []struct {
		name string
		in   HTTPStatus
		w    want
	}{
		{"401 after re-read", HTTPStatus{Status: 401}, want{upstream.MsgChatGPTLoginExpired, envelope.ErrorAuthentication, 401, upstream.ClassStoreExpired}},
		{"403", HTTPStatus{Status: 403}, want{upstream.MsgChatGPTForbidden, envelope.ErrorPermission, 403, upstream.ClassUpstreamForbidden}},
		{"identity-like word on 400", HTTPStatus{Status: 400, Code: "unsupported_client"}, want{upstream.MsgChatGPTForbidden, envelope.ErrorPermission, 403, upstream.ClassUpstreamForbidden}},
		{"context length", HTTPStatus{Status: 400, Code: "context_length_exceeded"}, want{upstream.MsgPromptTooLong, envelope.ErrorInvalidRequest, 400, upstream.ClassPromptTooLong}},
		{"replayed reasoning item", HTTPStatus{Status: 400, Param: "input[2]"}, want{upstream.MsgChatGPTThinkingSignature, envelope.ErrorInvalidRequest, 400, upstream.ClassReasoningRejected}},
		{"replayed reasoning item field", HTTPStatus{Status: 400, Param: "input[2].encrypted_content"}, want{upstream.MsgChatGPTThinkingSignature, envelope.ErrorInvalidRequest, 400, upstream.ClassReasoningRejected}},
		{"other input item", HTTPStatus{Status: 400, Param: "input[1]"}, want{upstream.MsgChatGPT4xx, envelope.ErrorInvalidRequest, 400, upstream.ClassUpstream4xx}},
		{"429 usage by type", HTTPStatus{Status: 429, Type: "usage_limit_reached", RetryAfterSeconds: 7200}, want{upstream.MsgChatGPTUsageLimit, envelope.ErrorRateLimit, 429, upstream.ClassUpstreamUsageLimit}},
		{"429 usage by code", HTTPStatus{Status: 429, Code: "insufficient_quota"}, want{upstream.MsgChatGPTUsageLimit, envelope.ErrorRateLimit, 429, upstream.ClassUpstreamUsageLimit}},
		{"429 other", HTTPStatus{Status: 429, Code: "rate_limit_exceeded"}, want{upstream.MsgChatGPTRateLimited, envelope.ErrorRateLimit, 429, upstream.ClassUpstreamRateLimit}},
		{"429 bare", HTTPStatus{Status: 429}, want{upstream.MsgChatGPTRateLimited, envelope.ErrorRateLimit, 429, upstream.ClassUpstreamRateLimit}},
		{"500", HTTPStatus{Status: 500}, want{upstream.MsgChatGPT5xx, envelope.ErrorAPI, 502, upstream.ClassUpstream5xx}},
		{"503", HTTPStatus{Status: 503, Code: "server_is_overloaded"}, want{upstream.MsgChatGPT5xx, envelope.ErrorAPI, 502, upstream.ClassUpstream5xx}},
		{"404", HTTPStatus{Status: 404, Code: "model_not_found"}, want{upstream.MsgChatGPT4xx, envelope.ErrorInvalidRequest, 400, upstream.ClassUpstream4xx}},
		{"422", HTTPStatus{Status: 422}, want{upstream.MsgChatGPT4xx, envelope.ErrorInvalidRequest, 400, upstream.ClassUpstream4xx}},
		{"quota word on 402", HTTPStatus{Status: 402, Code: "usage_not_included"}, want{upstream.MsgChatGPTUsageLimit, envelope.ErrorRateLimit, 429, upstream.ClassUpstreamUsageLimit}},
	}
	for _, c := range cases {
		check(t, c.name, FromStatus(c.in, r), c.w)
	}
	// A reasoning rejection needs a replayed reasoning item: with none replayed
	// the same status and param are an ordinary 4xx.
	check(t, "no replay", FromStatus(HTTPStatus{Status: 400, Param: "input[2]"}, Replay{}),
		want{upstream.MsgChatGPT4xx, envelope.ErrorInvalidRequest, 400, upstream.ClassUpstream4xx})
}

func TestFailureTable(t *testing.T) {
	cases := []struct {
		name      string
		code, typ string
		w         want
	}{
		{"context length", "context_length_exceeded", "", want{upstream.MsgPromptTooLong, envelope.ErrorInvalidRequest, 400, upstream.ClassPromptTooLong}},
		{"quota", "insufficient_quota", "", want{upstream.MsgChatGPTUsageLimit, envelope.ErrorRateLimit, 429, upstream.ClassUpstreamUsageLimit}},
		{"spend limit", "project_spend_limit_exceeded", "", want{upstream.MsgChatGPTUsageLimit, envelope.ErrorRateLimit, 429, upstream.ClassUpstreamUsageLimit}},
		{"usage by type", "", "usage_limit_reached", want{upstream.MsgChatGPTUsageLimit, envelope.ErrorRateLimit, 429, upstream.ClassUpstreamUsageLimit}},
		{"rate", "rate_limit_exceeded", "", want{upstream.MsgChatGPTRateLimited, envelope.ErrorRateLimit, 429, upstream.ClassUpstreamRateLimit}},
		{"slow down", "slow_down", "", want{upstream.MsgChatGPTRateLimited, envelope.ErrorRateLimit, 429, upstream.ClassUpstreamRateLimit}},
		{"overload", "server_is_overloaded", "", want{upstream.MsgChatGPT5xx, envelope.ErrorAPI, 502, upstream.ClassUpstream5xx}},
		{"auth word", "runtime_instance_revoked", "", want{upstream.MsgChatGPTForbidden, envelope.ErrorPermission, 403, upstream.ClassUpstreamForbidden}},
		{"identity word", "", "invalid_client", want{upstream.MsgChatGPTForbidden, envelope.ErrorPermission, 403, upstream.ClassUpstreamForbidden}},
		{"model", "model_not_found", "", want{upstream.MsgChatGPT4xx, envelope.ErrorInvalidRequest, 400, upstream.ClassUpstream4xx}},
		{"policy", "content_policy_violation", "", want{upstream.MsgChatGPT4xx, envelope.ErrorInvalidRequest, 400, upstream.ClassUpstream4xx}},
		{"unknown", "server_error", "", want{upstream.MsgChatGPT5xx, envelope.ErrorAPI, 502, upstream.ClassUpstream5xx}},
		{"empty", "", "", want{upstream.MsgChatGPT5xx, envelope.ErrorAPI, 502, upstream.ClassUpstream5xx}},
	}
	for _, c := range cases {
		check(t, c.name, FromFailure(c.code, c.typ), c.w)
	}
}

func TestKinds(t *testing.T) {
	check(t, "unreachable", FromKind(Unreachable), want{upstream.MsgChatGPTUnreachable, envelope.ErrorAPI, 502, upstream.ClassUpstreamUnreach})
	check(t, "timeout", FromKind(Timeout), want{upstream.MsgChatGPTTimeout, envelope.ErrorAPI, 504, upstream.ClassUpstreamTimeout})
	check(t, "truncated", FromKind(Truncated), want{upstream.MsgUpstreamTruncated, envelope.ErrorAPI, 502, upstream.ClassUpstreamTruncated})
	check(t, "cap", FromKind(Cap), want{upstream.MsgStreamCap, envelope.ErrorAPI, 502, upstream.ClassCapExceeded})
	check(t, "protocol", FromKind(Protocol), want{upstream.MsgUpstreamProtocol, envelope.ErrorAPI, 502, upstream.ClassUpstreamProtocol})
	if e := FromKind(Internal); e.Class != upstream.ClassInternal || e.Msg != "internal error" {
		t.Errorf("internal kind: %+v", e)
	}
	if e := FromKind(0); e.Class != upstream.ClassInternal {
		t.Errorf("unknown kind: %+v", e)
	}
	check(t, "login expired", LoginExpired(), want{upstream.MsgChatGPTLoginExpired, envelope.ErrorAuthentication, 401, upstream.ClassStoreExpired})
	check(t, "login unusable", LoginUnusable(), want{upstream.MsgChatGPTLoginUnusable, envelope.ErrorAuthentication, 401, upstream.ClassStoreInvalid})
}

// TestRetryHeaders: retry-after rides the 429 and 5xx
// rows only when a whole-second figure was derived (values over 60 are sent
// as-is), and x-should-retry: false rides exactly the non-retryable rows.
func TestRetryHeaders(t *testing.T) {
	render := func(e *upstream.Error) http.Header {
		rec := &headerRecorder{h: http.Header{}}
		upstream.WriteHTTP(rec, e)
		return rec.h
	}
	long := FromStatus(HTTPStatus{Status: 429, Type: "usage_limit_reached", RetryAfterSeconds: 7200}, Replay{})
	if h := render(long); h.Get("retry-after") != "7200" || h.Get("x-should-retry") != "" {
		t.Errorf("usage limit headers = %v", h)
	}
	short := FromStatus(HTTPStatus{Status: 429, RetryAfterSeconds: 3}, Replay{})
	if h := render(short); h.Get("retry-after") != "3" {
		t.Errorf("rate limit headers = %v", h)
	}
	if h := render(FromStatus(HTTPStatus{Status: 429}, Replay{})); h.Get("retry-after") != "" {
		t.Errorf("retry-after must be absent when not derivable: %v", h)
	}
	if h := render(FromStatus(HTTPStatus{Status: 503, RetryAfterSeconds: 9}, Replay{})); h.Get("retry-after") != "9" {
		t.Errorf("5xx retry-after = %v", h)
	}
	// A status that is neither 429 nor 5xx never carries retry-after.
	if h := render(FromStatus(HTTPStatus{Status: 400, RetryAfterSeconds: 9}, Replay{})); h.Get("retry-after") != "" {
		t.Errorf("a 4xx must not carry retry-after: %v", h)
	}
	noRetry := []*upstream.Error{
		LoginExpired(), LoginUnusable(),
		FromStatus(HTTPStatus{Status: 403}, Replay{}),
		FromStatus(HTTPStatus{Status: 400, Code: "context_length_exceeded"}, Replay{}),
		FromStatus(HTTPStatus{Status: 400, Param: "input[0]"}, Replay{ReasoningInputs: []int{0}}),
		FromStatus(HTTPStatus{Status: 422}, Replay{}),
	}
	for _, e := range noRetry {
		if h := render(e); h.Get("x-should-retry") != "false" {
			t.Errorf("%s: x-should-retry missing", e.MessageID())
		}
	}
	retryable := []*upstream.Error{
		FromStatus(HTTPStatus{Status: 429}, Replay{}), FromStatus(HTTPStatus{Status: 502}, Replay{}),
		FromKind(Unreachable), FromKind(Timeout), FromKind(Truncated), FromKind(Cap), FromKind(Protocol),
	}
	for _, e := range retryable {
		if h := render(e); h.Get("x-should-retry") != "" {
			t.Errorf("%s: x-should-retry must be absent", e.MessageID())
		}
	}
}

type headerRecorder struct {
	h    http.Header
	code int
	body strings.Builder
}

func (r *headerRecorder) Header() http.Header         { return r.h }
func (r *headerRecorder) WriteHeader(c int)           { r.code = c }
func (r *headerRecorder) Write(b []byte) (int, error) { return r.body.Write(b) }

// TestSelectionNeverReadsMessages: the package has no input that could carry an
// upstream sentence, and a code that fails the charset never reaches the error.
func TestSelectionNeverReadsMessages(t *testing.T) {
	e := FromStatus(HTTPStatus{Status: 400, Code: "Bad Code With Spaces"}, Replay{})
	if e.Code != "" {
		t.Fatalf("a code outside the charset was kept: %q", e.Code)
	}
	e = FromFailure("context_length_exceeded", "")
	if e.Code != "context_length_exceeded" {
		t.Fatalf("a valid code is kept for the log: %q", e.Code)
	}
}
