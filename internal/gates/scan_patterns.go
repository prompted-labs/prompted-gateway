package gates

import (
	"regexp"
	"strings"
)

// This file holds the line patterns the credential coverage matrix (coverage.go)
// names for its two scanning columns: `secret-scan` and `content-scan`.
// The redactor's own value and key patterns live next to the redactor
// (internal/observability/redact.go), because they carry replacement semantics;
// the matrix cites them by name and the redactor's tests check the names.
//
// Every pattern text here is written in the common subset of RE2 and POSIX
// ERE (no \s, no lookaround, no inline flags in the text), so the same text
// compiles in Go and is a valid `grep -E` expression. The first character of
// each literal is bracketed (see Bracket), so this file does not match its own
// patterns and needs no allowlist entry.
//
// Every pattern has a name of the form PAT-* (PAT-SK, PAT-PEM and so on); the
// matrix cites patterns by that name.

// SyntheticMarker starts every synthetic `encrypted_content` value (the base64
// of the word that names it). A match whose value starts with it is excluded,
// so fixtures can carry the field without tripping the scan.
const SyntheticMarker = "U1lOVEhFVElD"

// Consumer names the scanner a pattern is being applied for.
type Consumer int

const (
	// ConsumerSecretScan is `make secret-scan` and its staged-diff mode.
	ConsumerSecretScan Consumer = iota
	// ConsumerContentScan is the content scanner (its engine is contentscan.go;
	// the pattern table is shared so the matrix has one definition).
	ConsumerContentScan
)

// Scope limits where a pattern applies in the `make secret-scan` walk.
type Scope int

const (
	// ScopeAll applies the pattern to every file in the scan scope.
	ScopeAll Scope = iota
	// ScopeGoSource applies it to non-test .go files only.
	ScopeGoSource
)

// Pattern is one named line pattern of the matrix.
type Pattern struct {
	Name string
	// Text is the pattern in the RE2/ERE common subset (see the file comment).
	Text string
	// Fold makes the match case-insensitive. A folded pattern is not part of the
	// line-level ERE rendering (SecretPatternERE), which is case-sensitive.
	Fold bool
	// Value is the capture group holding the value part of a key/value
	// pattern, or 0. Exclusions look at the value only (match level).
	Value int
	Scope Scope
	// SkipGoComments drops lines whose first non-space text is a Go line
	// comment (the source-scope bearer rule does this).
	SkipGoComments bool
	// markerExempt excludes a match whose value starts with SyntheticMarker.
	markerExempt bool
	// excludeValue is an extra match-level exclusion on the value.
	excludeValue func(v string) bool

	re *regexp.Regexp
}

func newPattern(p Pattern) *Pattern {
	text := p.Text
	if p.Fold {
		text = "(?i)" + text
	}
	p.re = regexp.MustCompile(text)
	return &p
}

// Find returns the text of every match of p in line that survives the
// match-level exclusion for consumer c. A hit is excluded only when its own
// value is a redaction placeholder or carries the synthetic marker; a
// real secret that shares the line with a placeholder is still reported.
func (p *Pattern) Find(line string, c Consumer) []string {
	var out []string
	for _, m := range p.re.FindAllStringSubmatch(line, -1) {
		v := ""
		if p.Value > 0 && p.Value < len(m) {
			v = m[p.Value]
		}
		if p.excluded(v, c) {
			continue
		}
		out = append(out, m[0])
	}
	return out
}

func (p *Pattern) excluded(v string, c Consumer) bool {
	if v == "" {
		return false
	}
	// An elision ("...") in documentation carries no credential material.
	if elision.MatchString(v) {
		return true
	}
	if p.markerExempt && strings.HasPrefix(v, SyntheticMarker) {
		return true
	}
	if c == ConsumerContentScan && strings.Contains(strings.ToLower(v), "redacted") {
		return true
	}
	return p.excludeValue != nil && p.excludeValue(v)
}

// elision matches a value made only of dots or the ellipsis character.
var elision = regexp.MustCompile(`^[.\x{2026}]+$`)

// Placeholder values start with "<" or "$" (the class below leaves them out of
// the match) or contain "redacted" (content-scan only).
const notPlaceholder = `[^"<$]`

var (
	patJWTS = newPattern(Pattern{Name: "PAT-JWT-S",
		Text: `[e]yJ[A-Za-z0-9_-]{20}`})

	patJSONKey = newPattern(Pattern{Name: "PAT-JSONKEY", Value: 2,
		Text: `"([a]ccess_token|[r]efresh_token|[i]d_token)"[[:space:]]*:[[:space:]]*"(` + notPlaceholder + `[^"]*)"`})

	patAcctGrep = newPattern(Pattern{Name: "PAT-ACCT-GREP", Scope: ScopeGoSource,
		Text: "([C]hatGPT-Account-ID|[c]hatgpt-account-id)[\"`]?[[:space:]]*[:,=][[:space:]]*[\"`][^\"`<$]"})

	patSK = newPattern(Pattern{Name: "PAT-SK",
		Text: `(^|[^A-Za-z0-9_-])[s]k-[A-Za-z0-9_-]{20,}`})

	patOAT = newPattern(Pattern{Name: "PAT-OAT",
		Text: `[s]k-ant-oat[0-9]`})

	patPEM = newPattern(Pattern{Name: "PAT-PEM",
		Text: `-----[B]EGIN`})

	patAKIA = newPattern(Pattern{Name: "PAT-AKIA",
		Text: `[A]KIA[0-9A-Z]{16}`})

	patSeal = newPattern(Pattern{Name: "PAT-SEAL",
		Text: `[p]gw1\.chatgpt\.[^[:space:]"<$]{16,}`})

	patEnc = newPattern(Pattern{Name: "PAT-ENC", Value: 2, markerExempt: true,
		Text: `"([e]ncrypted_content)"[[:space:]]*:[[:space:]]*"(` + notPlaceholder + `[^"]*)"`})

	// patBearerSrc is the source-scope bearer rule: any value after the word, in
	// non-test Go source, other than a placeholder or the end of a string
	// literal (header built by concatenation).
	patBearerSrc = newPattern(Pattern{Name: "PAT-BEARER-SRC", Scope: ScopeGoSource, SkipGoComments: true,
		Text: `[B]earer [^<"]`})

	// Content-scan-only patterns: the stricter second layer over docs, fixtures
	// and example config.
	patBearerTok = newPattern(Pattern{Name: "PAT-BEARER", Fold: true, Value: 1,
		Text: `Bearer[[:space:]]+([A-Za-z0-9._~+/=-]{20,})`})

	patAuthKey = newPattern(Pattern{Name: "PAT-AUTH-KEY", Fold: true, Value: 1,
		Text: `authorization"?[[:space:]]*[:=][[:space:]]*"?([^[:space:]",<$][^[:space:]"]{15,})`,
		// PAT-BEARER covers the bearer scheme; this is the other schemes.
		excludeValue: func(v string) bool { return strings.HasPrefix(strings.ToLower(v), "bearer") }})

	patXAPIKey = newPattern(Pattern{Name: "PAT-XAPI-KEY", Fold: true, Value: 1,
		Text: `x-api-key"?[[:space:]]*[:=][[:space:]]*"?([^[:space:]",<$][^[:space:]"]{15,})`})

	patKeysEnv = newPattern(Pattern{Name: "PAT-KEYS-ENV", Value: 1,
		Text: `GATEWAY_API_KEYS"?[[:space:]]*[:=][[:space:]]*"?([^[:space:]",<$][^[:space:]"]*)`})

	patAcctArt = newPattern(Pattern{Name: "PAT-ACCT-ART", Fold: true, Value: 2,
		Text: `(ChatGPT-Account-ID|account_id|chatgpt_account_id)"?[[:space:]]*[:=][[:space:]]*"?([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})`})

	patEmailArt = newPattern(Pattern{Name: "PAT-EMAIL-ART", Fold: true, Value: 1,
		Text: `"?email"?[[:space:]]*[:=][[:space:]]*"?([^[:space:]",<$]*@[^[:space:]"]*)`})
)

// SecretScanPatterns is the `secret-scan` column's pattern set, in report
// order. Case-sensitive and line-level: SecretPatternERE renders it.
func SecretScanPatterns() []*Pattern {
	return []*Pattern{patJWTS, patJSONKey, patAcctGrep, patSK, patOAT, patPEM, patAKIA, patSeal, patEnc, patBearerSrc}
}

// ContentScanPatterns is the `content-scan` column's value-layer pattern set.
// The key layer is ContentKeyLayer.
func ContentScanPatterns() []*Pattern {
	return []*Pattern{patJWTS, patBearerTok, patJSONKey, patAuthKey, patAcctArt, patEmailArt, patSK, patOAT, patXAPIKey, patKeysEnv, patPEM, patAKIA, patSeal, patEnc}
}

// KeyLayerName is the matrix name for the content-scan key layer.
const KeyLayerName = "KEY-LAYER"

// KeyFragments is the key-layer fragment list: a key whose normalized form
// (lowercase, "-" and "_" removed) contains one of these is a credential-bearing
// key. The redactor's own list is a superset; its test checks that every entry
// here is present there.
var KeyFragments = []string{"token", "authorization", "apikey", "accountid", "chatgptaccountid", "email", "signature", "encryptedcontent"}

// NormalizeKey lowercases k and removes "-" and "_" (the key-layer form).
func NormalizeKey(k string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(k) {
		if r == '-' || r == '_' || r == ' ' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// keyValue finds key<separator>value pairs in JSON, env and header text.
var keyValue = regexp.MustCompile(`"?([A-Za-z0-9_-]+)"?[[:space:]]*[:=][[:space:]]*"?([^"[:space:],}]+)`)

// ContentKeyLayer returns the keys on line that the content-scan key layer
// flags: the normalized key contains a KeyFragments entry, and the
// value is a string of at least 8 characters that is not a placeholder and not
// numeric or boolean.
func ContentKeyLayer(line string) []string {
	var keys []string
	for _, m := range keyValue.FindAllStringSubmatch(line, -1) {
		k, v := m[1], m[2]
		if len(v) < 8 || isPlaceholder(v) || isNumericOrBool(v) || strings.HasPrefix(v, SyntheticMarker) {
			continue
		}
		nk := NormalizeKey(k)
		for _, f := range KeyFragments {
			if strings.Contains(nk, f) {
				keys = append(keys, k)
				break
			}
		}
	}
	return keys
}

func isPlaceholder(v string) bool {
	return strings.HasPrefix(v, "<") || strings.HasPrefix(v, "$") || strings.Contains(strings.ToLower(v), "redacted")
}

var numeric = regexp.MustCompile(`^[0-9.eE+-]+$`)

func isNumericOrBool(v string) bool {
	l := strings.ToLower(v)
	return l == "true" || l == "false" || l == "null" || numeric.MatchString(v)
}

// SecretPatternERE renders the secret-scan patterns as one line-level
// extended regular expression: the text the Makefile's SECRET_PATTERN holds,
// for `grep -E` over staged lines. It is a superset of the engine (it has no
// match-level exclusions and no scope), so the engine, not this rendering, is
// the authority; a test keeps the Makefile text equal to this.
func SecretPatternERE() string {
	var parts []string
	for _, p := range SecretScanPatterns() {
		parts = append(parts, p.Text)
	}
	return strings.Join(parts, "|")
}
