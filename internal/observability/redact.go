package observability

import (
	"context"
	"log/slog"
	"regexp"
	"strings"
)

// redactedValue is what a redacted attribute or matched substring becomes. It
// intentionally carries no length/shape metadata (contrast with
// a credential holder's own length-preserving String form): this is a generic,
// key-name- and shape-driven scrub applied to arbitrary log attributes across
// the whole gateway, not a single well-understood struct, so it errs toward
// the simplest safe replacement.
const redactedValue = "<redacted>"

// sensitiveKeySubstrings names attribute-key fragments (case-insensitive,
// separator-insensitive — see normalizeKey) that are ALWAYS fully redacted
// regardless of the value's shape. This is the key-based half of the
// defense-in-depth: a value logged under a key like "access_token",
// "Authorization", or "x-api-key" is redacted even if it doesn't happen to
// match one of the value-shape patterns below (e.g. a short or
// non-standard-shaped token). Fragments are written pre-normalized (no
// hyphens/underscores/spaces) since normalizeKey strips those from the
// candidate key before comparison.
var sensitiveKeySubstrings = []string{
	"authorization",
	"bearer",
	"token",
	"apikey",
	"secret",
	"password",
	"credential",
	"cookie",
	// CoverageMatrix key layer: the ChatGPT account id, the id_token email
	// claim, a seal's signature and an encrypted reasoning payload.
	"accountid",
	"chatgptaccountid",
	"email",
	"signature",
	"encryptedcontent",
}

// normalizeKey lowercases k and strips separators (-, _, space) so key
// variants like "x-api-key", "api_key", and "APIKey" all compare equal to the
// "apikey" fragment above — attribute-key conventions vary by call site, and
// the redaction bar must hold regardless of which convention was used.
func normalizeKey(k string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(k) {
		if r == '-' || r == '_' || r == ' ' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// valuePattern is one named pattern of the redactor's value layer. The names
// are the CoverageMatrix names (internal/gates/coverage.go), which the matrix cites and a test
// checks.
type valuePattern struct {
	name string
	re   *regexp.Regexp
	repl string
}

// valuePatterns are the value-based half of the defense-in-depth: regexes for
// credential-shaped substrings that must never appear in a log line
// REGARDLESS of which attribute key carried them (e.g. embedded in a free-text
// error message or the log message itself). They are the redactor's value
// column of the credential coverage matrix. Order matters: the JWT
// pattern runs first so a token inside a bearer value or a JSON field is
// replaced whole, signature segment included.
var valuePatterns = []valuePattern{
	// The whole three-segment JWT. The old pattern stopped at the first dot and
	// left the signature segment in the log.
	{"PAT-JWT-R", regexp.MustCompile(`eyJ[A-Za-z0-9_-]*(\.[A-Za-z0-9_-]*){0,2}`), redactedValue},
	// sk- keys with a LEFT BOUNDARY, so an ordinary hyphenated word such as
	// "risk-management-queue-handler-name-x" is untouched. RE2 has no
	// lookbehind: the boundary is a consumed group that the replacement emits
	// again unchanged.
	{"PAT-SK", regexp.MustCompile(`(^|[^A-Za-z0-9_-])sk-[A-Za-z0-9_-]{20,}`), "${1}" + redactedValue},
	// Mode 2 client tokens, kept for values shorter than PAT-SK's floor.
	{"PAT-OAT", regexp.MustCompile(`sk-ant-oat[0-9][A-Za-z0-9_-]*`), redactedValue},
	// Any non-placeholder value after the scheme word. The scans use a
	// 20-character floor for noise; the redactor has no reason to.
	{"PAT-BEARER", regexp.MustCompile(`(?i)Bearer\s+[^\s<]+`), redactedValue},
	// A JSON field that carries a token, whatever its shape.
	{"PAT-JSONKEY", regexp.MustCompile(`(?i)"?(access_token|refresh_token|id_token)"?\s*:\s*"[^"<]+"`), redactedValue},
}

// scrubString applies every value pattern to s, replacing each match with the
// redacted marker. It is safe to call on arbitrary free text (log messages,
// error strings) since it only ever removes matched substrings, never the
// surrounding non-matching text.
func scrubString(s string) string {
	for _, p := range valuePatterns {
		s = p.re.ReplaceAllString(s, p.repl)
	}
	return s
}

// invalidValue is what a bounded identifier field becomes when its value is
// over the bound or outside its charset. It starts with "<", so no
// scan reads it as a value, and it does not contain "redacted", so it is not
// mistaken for a redaction placeholder.
const invalidValue = "<invalid>"

// boundedFields are log fields whose value is chosen by the upstream and so is
// untrusted: the longest accepted value, in bytes. A value that is
// longer or holds a byte outside [A-Za-z0-9_.:-] is logged as invalidValue.
// The call site that sets the field applies the same rule; this is the
// backstop that holds even if a site does not.
var boundedFields = map[string]int{
	"upstream_response_id":       128,
	"upstream_reasoning_context": 64,
}

// validBounded reports whether s is acceptable for a bounded field: empty, the
// invalid sentinel itself (idempotent), or within max bytes and the charset.
func validBounded(s string, max int) bool {
	if s == "" || s == invalidValue {
		return true
	}
	if len(s) > max {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '_', c == '.', c == ':', c == '-':
		default:
			return false
		}
	}
	return true
}

// isSensitiveKey reports whether attribute key k names credential-shaped
// material by convention, case- and separator-insensitively (so
// "upstream_access_token", "Authorization", "x-api-key" etc. all match).
func isSensitiveKey(k string) bool {
	nk := normalizeKey(k)
	for _, frag := range sensitiveKeySubstrings {
		if strings.Contains(nk, frag) {
			return true
		}
	}
	return false
}

// redactAttr returns a copy of a with credential-shaped material scrubbed.
// Group values are recursed into so nested slog.Group attrs are covered too.
// Non-string-shaped scalars (bool/int/uint/float/duration/time) are passed
// through UNCHANGED regardless of key name: fields like the auth package's
// bearer_len (int) or credential_presented (bool) carry no free-form text a
// secret could hide in, and blanking them on a key-name substring match (e.g.
// "bearer_len" containing "bearer") would destroy safe, load-bearing
// diagnostic signal for zero security benefit. Only string-shaped values
// (KindString) and arbitrary values (KindAny — e.g. slog.Any("error", err))
// get the key-based full-redact / value-shape-scrub treatment, since those are
// the kinds that can actually carry free-form text.
func redactAttr(a slog.Attr) slog.Attr {
	// Resolve a LogValuer first: a holder type decides what it logs, and what it
	// returns (a string, a group) must pass through the same scrub.
	a.Value = a.Value.Resolve()
	switch a.Value.Kind() {
	case slog.KindGroup:
		attrs := a.Value.Group()
		red := make([]slog.Attr, len(attrs))
		for i, ga := range attrs {
			red[i] = redactAttr(ga)
		}
		return slog.Attr{Key: a.Key, Value: slog.GroupValue(red...)}
	case slog.KindBool, slog.KindInt64, slog.KindUint64, slog.KindFloat64, slog.KindDuration, slog.KindTime:
		return a
	default: // KindString, KindAny, and anything else with free-form text.
		if max, bounded := boundedFields[a.Key]; bounded && !validBounded(a.Value.String(), max) {
			return slog.Attr{Key: a.Key, Value: slog.StringValue(invalidValue)}
		}
		if isSensitiveKey(a.Key) {
			return slog.Attr{Key: a.Key, Value: slog.StringValue(redactedValue)}
		}
		s := a.Value.String()
		scrubbed := scrubString(s)
		if scrubbed == s {
			return a // nothing matched; leave the original value/type untouched
		}
		return slog.Attr{Key: a.Key, Value: slog.StringValue(scrubbed)}
	}
}

// requestIDKey is the one correlation key on every record.
const requestIDKey = "request_id"

// RedactingHandler wraps an slog.Handler and scrubs credential-shaped material
// from every record before it reaches the wrapped handler, and stamps the
// request's id (the correlation ID the record's context carries, via
// WithCorrelationID) onto every record as request_id. This is the gateway's
// single centralized logging-policy point: server.New wraps whatever logger its
// caller supplies in one of these, so redaction-by-default holds structurally
// — no call site has to remember to redact by hand, and no future log call can
// silently regress the credential-hygiene bar. It is defense-in-depth layered
// on top of each credential holder's own String()/GoString() redaction, not a
// replacement for it.
type RedactingHandler struct {
	next slog.Handler
}

// NewRedactingHandler wraps next. A nil next falls back to slog.Default's handler.
func NewRedactingHandler(next slog.Handler) *RedactingHandler {
	if next == nil {
		next = slog.Default().Handler()
	}
	return &RedactingHandler{next: next}
}

// Enabled delegates to the wrapped handler so level filtering is unaffected by
// this wrapper.
func (h *RedactingHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

// Handle scrubs the message and every attribute, stamps request_id from the
// correlation ID carried by ctx (empty when none), and forwards the redacted
// record to the wrapped handler. It never returns the raw record to the
// caller-supplied handler.
func (h *RedactingHandler) Handle(ctx context.Context, r slog.Record) error {
	out := slog.NewRecord(r.Time, r.Level, scrubString(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(redactAttr(a))
		return true
	})
	// request_id is stamp-only: this is the one writer of the key,
	// and no call site passes it as an attribute (that would be a duplicate key).
	// A record with no request in context (startup, an overlay fetch) carries it
	// as the empty string, so every record has exactly one request_id key.
	out.AddAttrs(slog.String(requestIDKey, CorrelationID(ctx)))
	return h.next.Handle(ctx, out)
}

// WithAttrs redacts attrs bound ahead of time (e.g. via logger.With(...))
// before handing them to the wrapped handler, so pre-bound attributes get the
// same treatment as per-call attributes.
func (h *RedactingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	red := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		red[i] = redactAttr(a)
	}
	return &RedactingHandler{next: h.next.WithAttrs(red)}
}

// WithGroup delegates group-scoping to the wrapped handler; attribute
// redaction still applies to every attr added within the group via Handle/
// WithAttrs above.
func (h *RedactingHandler) WithGroup(name string) slog.Handler {
	return &RedactingHandler{next: h.next.WithGroup(name)}
}
