package ollama

import "strings"

// NormalizeName is the model-name normalization. It takes the last
// '/'-separated segment; when that segment has no ':' it appends ":latest" to
// the WHOLE string, otherwise it returns s unchanged. A ':' in an earlier
// segment (a registry host:port/ns/model) is not a tag. Matching after
// normalization is exact equality: no case folding (case behaviour is unknown).
//
// The daemon lists and loads an untagged name under its ":latest" tag, so both
// sides of every overlay comparison are normalized before they are compared.
func NormalizeName(s string) string {
	last := s
	if i := strings.LastIndexByte(s, '/'); i >= 0 {
		last = s[i+1:]
	}
	if strings.IndexByte(last, ':') >= 0 {
		return s
	}
	return s + ":latest"
}
