package observability

import (
	"strconv"
	"strings"
)

// Field bounds for upstream-chosen ids. A value longer than its bound, or holding any
// byte outside the allowed charset, is logged as InvalidSentinel; the key set of a
// record stays fixed. `<` is outside the charset, so the sentinel cannot collide
// with a real value.
const (
	// MaxUpstreamResponseIDBytes bounds `upstream_response_id`.
	MaxUpstreamResponseIDBytes = 128
	// MaxUpstreamReasoningContextBytes bounds `upstream_reasoning_context`.
	MaxUpstreamReasoningContextBytes = 64
	// InvalidSentinel is what an out-of-bounds or out-of-charset value becomes.
	InvalidSentinel = "<invalid>"

	maxRequestedModelBytes = 128
	maxClientWordBytes     = 32
	maxPathBytes           = 256
	maxMethodBytes         = 16
)

// SanitizeUpstreamID is the one sanitizer for every upstream-chosen identifier the
// gateway logs (`upstream_response_id`, `upstream_reasoning_context`). It returns
// raw unchanged when raw is empty or holds at most max bytes, all from
// [A-Za-z0-9_.:-]; otherwise it returns InvalidSentinel. Nothing is derived from
// the raw value of a rejected input: no prefix, no length, no hash.
func SanitizeUpstreamID(raw string, max int) string {
	if raw == "" {
		return ""
	}
	if len(raw) > max {
		return InvalidSentinel
	}
	for i := 0; i < len(raw); i++ {
		if !upstreamIDByte(raw[i]) {
			return InvalidSentinel
		}
	}
	return raw
}

func upstreamIDByte(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	return c == '_' || c == '.' || c == ':' || c == '-'
}

// SanitizeRequestedModel bounds the client-chosen model name before it is logged:
// at most 128 printable ASCII bytes pass unchanged; anything else is escaped to
// printable ASCII and truncated to 128 bytes.
func SanitizeRequestedModel(s string) string { return printable(s, maxRequestedModelBytes) }

// SanitizeClientWord bounds a short client-chosen word (the requested reasoning
// effort) before it is logged: at most 32 printable ASCII bytes pass unchanged;
// anything else is escaped to printable ASCII and truncated to 32 bytes.
func SanitizeClientWord(s string) string { return printable(s, maxClientWordBytes) }

// printable returns s when it is at most max printable ASCII bytes (0x20-0x7e),
// otherwise its ASCII-escaped form cut to max bytes.
func printable(s string, max int) string {
	ok := len(s) <= max
	for i := 0; ok && i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			ok = false
		}
	}
	if ok {
		return s
	}
	q := strconv.QuoteToASCII(s)
	q = strings.TrimSuffix(strings.TrimPrefix(q, `"`), `"`)
	if len(q) > max {
		q = q[:max]
	}
	return q
}
