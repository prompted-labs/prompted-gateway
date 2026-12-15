// Package apierr is the ChatGPT error table's row selection and its
// retry headers. The rows themselves are in the one closed message
// table (internal/upstream/messages.go); this package decides which row a
// failure selects and sets the retry-after seconds.
//
// Selection keys on a status and on structured fields only (the code, the type
// and the param, each already charset-checked by whoever read them), never on an
// upstream message text. Nothing here receives a message: an upstream sentence
// cannot reach a client through this package because it never enters it.
//
// The package is pure: it imports no transport and no login store, so the
// adapter does the type switch on transport errors and passes plain values in.
package apierr

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// HTTPStatus is the structured part of a non-success HTTP answer.
type HTTPStatus struct {
	Status int
	// Code, Type and Param are the upstream's structured error fields, or "".
	Code, Type, Param string
	// RetryAfterSeconds is the Retry-After header as whole seconds, or 0.
	RetryAfterSeconds int
}

// Replay says which items of the request's input array are replayed reasoning
// items. A 400 whose param points at one of them is the rejected-replay row.
type Replay struct {
	ReasoningInputs []int
}

// Kind classifies a failure of the connection layer.
type Kind uint8

// The connection-layer failure kinds (closed).
const (
	Internal Kind = iota + 1
	Unreachable
	Timeout
	Truncated
	Cap
	Protocol
)

// Code words. Exact matches only.
var (
	usageWords = map[string]bool{
		"usage_limit_reached": true, "insufficient_quota": true, "credit_balance_exhausted": true,
		"usage_not_included": true, "budget_reached": true, "flex_unavailable": true,
		"api_key_spend_limit_exceeded": true, "project_spend_limit_exceeded": true,
		"organization_spend_limit_exceeded": true,
	}
	rateWords = map[string]bool{
		"rate_limit_exceeded": true, "slow_down": true, "route_rate_limit_exceeded": true,
	}
	overloadWords = map[string]bool{
		"server_is_overloaded": true, "policy_capacity_unavailable": true,
	}
	authWords = map[string]bool{
		"runtime_assertion_invalid": true, "runtime_instance_paused": true,
		"runtime_instance_revoked": true, "invalid_agent_instance_assertion": true,
	}
	identityParts = []string{"client", "identity", "user_agent", "user-agent"}
)

const contextLength = "context_length_exceeded"

func has(m map[string]bool, words ...string) bool {
	for _, w := range words {
		if m[w] {
			return true
		}
	}
	return false
}

// identityLike is an auth denial or a rejection whose structured fields name the
// client: an identity rejection, surfaced as the 403 row.
func identityLike(code, typ, param string) bool {
	if authWords[code] {
		return true
	}
	all := strings.ToLower(code + " " + typ + " " + param)
	for _, p := range identityParts {
		if strings.Contains(all, p) {
			return true
		}
	}
	return false
}

var paramInputRe = regexp.MustCompile(`^input\[([0-9]{1,6})\]`)

// pointsAtReasoning reports whether param names an item in r.ReasoningInputs.
func pointsAtReasoning(param string, r Replay) bool {
	m := paramInputRe.FindStringSubmatch(param)
	if m == nil {
		return false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return false
	}
	for _, i := range r.ReasoningInputs {
		if i == n {
			return true
		}
	}
	return false
}

// LoginExpired is the expired-store error: the store is expired, or the upstream
// rejected it and the re-read found nothing new (authentication_error, 401,
// x-should-retry: false).
func LoginExpired() *upstream.Error { return upstream.NewError(upstream.MsgChatGPTLoginExpired) }

// LoginUnusable is a store that became unusable after startup.
func LoginUnusable() *upstream.Error { return upstream.NewError(upstream.MsgChatGPTLoginUnusable) }

// InternalError is the fixed internal error (a gateway defect, never an upstream one).
func InternalError() *upstream.Error { return upstream.NewError("internal") }

// FromStatus selects the row for a non-success HTTP answer.
func FromStatus(s HTTPStatus, r Replay) *upstream.Error {
	e := fromStatus(s, r)
	return e.WithCode(s.Code)
}

func fromStatus(s HTTPStatus, r Replay) *upstream.Error {
	switch {
	case s.Status == http.StatusUnauthorized:
		// The store consumes a 401 (re-read rule); one that arrives here is the
		// same expired-store case.
		return LoginExpired()
	case s.Status == http.StatusForbidden || (identityLike(s.Code, s.Type, s.Param) && s.Status >= 400 && s.Status < 500):
		return upstream.NewError(upstream.MsgChatGPTForbidden)
	case s.Code == contextLength:
		return upstream.NewError(upstream.MsgPromptTooLong)
	case s.Status == http.StatusBadRequest && pointsAtReasoning(s.Param, r):
		return upstream.NewError(upstream.MsgChatGPTThinkingSignature)
	case s.Status == http.StatusTooManyRequests:
		if has(usageWords, s.Code, s.Type) {
			return upstream.NewError(upstream.MsgChatGPTUsageLimit).WithRetryAfter(s.RetryAfterSeconds)
		}
		return upstream.NewError(upstream.MsgChatGPTRateLimited).WithRetryAfter(s.RetryAfterSeconds)
	case s.Status >= 500:
		return upstream.NewError(upstream.MsgChatGPT5xx).WithRetryAfter(s.RetryAfterSeconds)
	case has(usageWords, s.Code):
		// A quota word on a status other than 429 is the same condition.
		return upstream.NewError(upstream.MsgChatGPTUsageLimit).WithRetryAfter(s.RetryAfterSeconds)
	}
	return upstream.NewError(upstream.MsgChatGPT4xx)
}

// FromFailure selects the row for an in-stream failure event from its two
// bounded words (code, then type). Either may be "". The mapping is the status
// mapping's counterpart for a stream that has no status.
func FromFailure(code, typ string) *upstream.Error {
	return fromFailure(code, typ).WithCode(code)
}

func fromFailure(code, typ string) *upstream.Error {
	switch {
	case identityLike(code, typ, ""):
		return upstream.NewError(upstream.MsgChatGPTForbidden)
	case code == contextLength:
		return upstream.NewError(upstream.MsgPromptTooLong)
	case has(usageWords, code, typ):
		return upstream.NewError(upstream.MsgChatGPTUsageLimit)
	case has(rateWords, code, typ):
		return upstream.NewError(upstream.MsgChatGPTRateLimited)
	case has(overloadWords, code):
		return upstream.NewError(upstream.MsgChatGPT5xx)
	case code == "model_not_found" || strings.HasSuffix(code, "_policy_violation") || strings.HasSuffix(code, "_policy") ||
		code == "invalid_prompt" || code == "inference_hook_denied" || typ == "invalid_request_error":
		return upstream.NewError(upstream.MsgChatGPT4xx)
	}
	return upstream.NewError(upstream.MsgChatGPT5xx)
}

// FromIncomplete is a response.incomplete terminal whose reason has no stop
// mapping: the upstream ended the response early.
func FromIncomplete() *upstream.Error { return upstream.NewError(upstream.MsgUpstreamTruncated) }

// FromKind selects the row for a connection-layer failure.
func FromKind(k Kind) *upstream.Error {
	switch k {
	case Unreachable:
		return upstream.NewError(upstream.MsgChatGPTUnreachable)
	case Timeout:
		return upstream.NewError(upstream.MsgChatGPTTimeout)
	case Truncated:
		return upstream.NewError(upstream.MsgUpstreamTruncated)
	case Cap:
		return upstream.NewError(upstream.MsgStreamCap)
	case Protocol:
		return upstream.NewError(upstream.MsgUpstreamProtocol)
	}
	return InternalError()
}
