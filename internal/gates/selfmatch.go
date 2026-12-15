package gates

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// Join concatenates token fragments at run time. A watched token written as
// Join("ab", "cd") does not appear whole in the source text of the gate, so the
// gate does not match itself (the self-match rule in doc.go).
func Join(parts ...string) string {
	return strings.Join(parts, "")
}

// Bracket wraps the first character of s in a one-member character class, so
// the result still matches s as a regular expression but the source text of the
// pattern does not contain s (the self-match rule in doc.go). Bracket("word") is "[w]ord".
func Bracket(s string) string {
	if s == "" {
		return s
	}
	_, n := utf8.DecodeRuneInString(s)
	return "[" + regexp.QuoteMeta(s[:n]) + "]" + s[n:]
}

// Fold compiles a case-insensitive pattern built from the given fragments.
// Fragments are joined as regular expression text; use Join for literals that
// need no regexp operators and Bracket for single tokens.
func Fold(fragments ...string) *regexp.Regexp {
	return regexp.MustCompile("(?i)" + Join(fragments...))
}
