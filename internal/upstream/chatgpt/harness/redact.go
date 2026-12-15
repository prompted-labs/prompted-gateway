package harness

import (
	"bytes"
	"regexp"
	"strings"
)

// The redactor: before writing, it redacts credential shapes, seals and
// encrypted_content values, and the run-time home prefix becomes a tilde. It is
// the harness's own rendering of the credential shapes. The matrix in
// internal/gates is the one definition; a test here iterates its content-scan
// cells and requires this output to pass the real content scan.
//
// Rules run in a fixed order. A replacement is a placeholder that no scan reads
// as a value (it starts with an angle bracket), and the structure around a
// replaced value (keys, quotes, escapes) is kept so a JSON record stays JSON.

const (
	// redactedText is what a redacted value becomes.
	redactedText = "<redacted>"
	// homeText replaces the run-time home directory.
	homeText = "~"
	// userText replaces the account name.
	userText = "<user>"
)

// shortName is the longest account name that is replaced only as a whole word:
// replacing "ann" inside "channel" would shred ordinary text. Longer names are
// replaced wherever they occur, so an account name inside a home path or a longer
// word is still removed.
const shortName = 5

// nameRE returns the expression that finds name in data under the rule above.
func nameRE(name string) *regexp.Regexp {
	q := regexp.QuoteMeta(name)
	if len(name) > shortName {
		return regexp.MustCompile(q)
	}
	return regexp.MustCompile(`(^|[^A-Za-z0-9_])` + q + `([^A-Za-z0-9_]|$)`)
}

// replaceName replaces every occurrence of name under the nameRE rule.
func replaceName(data []byte, name string) []byte {
	re := nameRE(name)
	if len(name) > shortName {
		return re.ReplaceAll(data, []byte(userText))
	}
	// the boundary characters are consumed, so adjacent occurrences need a
	// second pass
	for i := 0; i < 2; i++ {
		data = re.ReplaceAll(data, []byte("${1}"+userText+"${2}"))
	}
	return data
}

// rule is one value-layer redaction. repl is a regexp replacement template.
type rule struct {
	re   *regexp.Regexp
	repl string
}

// The JSON string body: any run of non-quote, non-backslash bytes or escapes.
const jsonBody = `(?:[^"\\]|\\[^"])*`

var valueRules = []rule{
	// PEM: the whole block when it is whole, else the marker alone.
	{regexp.MustCompile(`(?s)-{5}BEGIN [A-Z ]*-{5}.*?-{5}END [A-Z ]*-{5}`), "<redacted-pem>"},
	{regexp.MustCompile(`-{5}BEGIN`), "<redacted-pem>"},
	// Seals: the prefix and its body.
	{regexp.MustCompile(`pgw1\.chatgpt\.[^\s"<$\\]{8,}`), redactedText},
	// The whole JWT, signature segment included.
	{regexp.MustCompile(`eyJ[A-Za-z0-9_-]*(?:\.[A-Za-z0-9_-]*){0,2}`), redactedText},
	// A JSON field that carries a token, whatever its shape, plain or inside an
	// escaped JSON string (a transcript line).
	{regexp.MustCompile(`(?i)(\\?"(?:access_token|refresh_token|id_token)\\?"\s*:\s*\\?")([^"\\<$][^"\\]*)(\\?")`), "${1}" + redactedText + "${3}"},
	// sk- keys, with a consumed left boundary re-emitted (RE2 has no lookbehind),
	// and the Mode 2 client token.
	{regexp.MustCompile(`sk-ant-oat[0-9][A-Za-z0-9_-]*`), redactedText},
	{regexp.MustCompile(`(?m)(^|[^A-Za-z0-9_-])sk-[A-Za-z0-9_-]{20,}`), "${1}" + redactedText},
	// A bearer value of the content scan's own shape.
	{regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._~+/=-]{20,}`), "${1}" + redactedText},
	// AWS access key ids.
	{regexp.MustCompile(`AKIA[0-9A-Z]{16}`), redactedText},
	// The operator's key list, any non-placeholder value.
	{regexp.MustCompile(`(GATEWAY_API_KEYS\\?"?\s*[:=]\s*\\?"?)[^\s",<$\\][^\s",\\]*`), "${1}" + redactedText},
}

// encRules find encrypted_content values (row C-13 of the credential coverage
// matrix in internal/gates: values the gateway handles but must never log or
// commit). Group 2 is the value; it is registered for the verbatim scan and
// replaced.
var encRules = []*regexp.Regexp{
	regexp.MustCompile(`(?i)("encrypted_content"\s*:\s*")(` + jsonBody + `)(")`),
	regexp.MustCompile(`(?i)(\\"encrypted_content\\"\s*:\s*\\")(` + jsonBody + `)(\\")`),
}

// keyFragments is the key layer's fragment list, as one expression: a key whose
// normalized form contains one of them carries a credential. It is one literal
// on purpose: this package names the fragments as data to redact, which is not
// an inbound read.
const keyFragments = "token|authorization|apikey|accountid|chatgptaccountid|email|signature|encryptedcontent"

var (
	keyFragRE = regexp.MustCompile(keyFragments)
	// key<separator>value, in JSON, env and header text, also inside an escaped
	// JSON string. Group 1 is everything up to the value, 2 the key, 3 the value.
	keyValueRE = regexp.MustCompile(`(\\?"?([A-Za-z0-9_-]+)\\?"?\s*[:=]\s*\\?"?)([^"\s,}\\]+)`)
	numericRE  = regexp.MustCompile(`^[0-9.eE+-]+$`)
	// syntheticMarker starts every synthetic encrypted_content value (the
	// base64 of the word that names it).
	syntheticMarker = "U1lOVEhFVElD"
)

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

// keepValue reports whether a key's value is left alone: short, placeholder,
// numeric or boolean, or a synthetic marker.
func keepValue(v string) bool {
	l := strings.ToLower(v)
	return len(v) < 8 || strings.HasPrefix(v, "<") || strings.HasPrefix(v, "$") ||
		strings.Contains(l, "redacted") || l == "true" || l == "false" || l == "null" ||
		numericRE.MatchString(v) || strings.HasPrefix(v, syntheticMarker)
}

// Redact returns data with credential shapes, seals, encrypted_content values,
// the home directory and the account name replaced. It never returns data
// aliasing its argument. encrypted_content values it finds are registered for
// the verbatim scan.
func (h *Harness) Redact(data []byte) []byte {
	if h.redactFn != nil {
		return h.redactFn(h, data)
	}
	out := append([]byte(nil), data...)
	for _, home := range h.homes {
		out = bytes.ReplaceAll(out, []byte(home), []byte(homeText))
		out = bytes.ReplaceAll(out, []byte(strings.ReplaceAll(home, "/", `\/`)), []byte(homeText))
	}
	for _, n := range h.names {
		out = replaceName(out, n)
	}
	for _, re := range encRules {
		out = h.redactEncrypted(out, re)
	}
	for _, r := range valueRules {
		out = r.re.ReplaceAll(out, []byte(r.repl))
	}
	out = h.redactKeyLayer(out)
	return out
}

// redactEncrypted replaces the value (capture group 2) of each match of re. A
// value that is a placeholder or starts with the synthetic marker is kept. Any
// other value is replaced, and registered for the verbatim scan when it is long
// enough to be a real payload.
func (h *Harness) redactEncrypted(data []byte, re *regexp.Regexp) []byte {
	var out []byte
	last := 0
	for _, m := range re.FindAllSubmatchIndex(data, -1) {
		s, e := m[4], m[5]
		v := data[s:e]
		out = append(out, data[last:s]...)
		last = e
		if bytes.HasPrefix(v, []byte("<")) || bytes.HasPrefix(v, []byte(syntheticMarker)) {
			out = append(out, v...)
			continue
		}
		if len(v) >= minEncryptedLen {
			h.AddSecret(kindEncrypt, string(v))
		}
		out = append(out, redactedText...)
	}
	return append(out, data[last:]...)
}

// redactKeyLayer replaces the value of every key<separator>value pair whose
// normalized key contains a fragment and whose value passes the key layer's
// floor (the same rule as the content scan's, a little wider on escapes).
func (h *Harness) redactKeyLayer(data []byte) []byte {
	var out []byte
	last, pos := 0, 0
	for pos < len(data) {
		m := keyValueRE.FindSubmatchIndex(data[pos:])
		if m == nil {
			break
		}
		for i := range m {
			if m[i] >= 0 {
				m[i] += pos
			}
		}
		key := string(data[m[4]:m[5]])
		vs, ve := m[6], m[7]
		v := string(data[vs:ve])
		nk := normalizeKey(key)
		if keepValue(v) || !keyFragRE.MatchString(nk) {
			// Not a credential pair. Resume at the value: it may itself be the
			// next key (a JSON string whose value is "Key: value").
			pos = vs
			continue
		}
		if strings.Contains(nk, "encryptedcontent") && len(v) >= minEncryptedLen {
			h.AddSecret(kindEncrypt, v)
		}
		out = append(out, data[last:vs]...)
		out = append(out, redactedText...)
		last, pos = ve, ve
	}
	return append(out, data[last:]...)
}
