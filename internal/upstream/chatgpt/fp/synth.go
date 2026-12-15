package fp

import (
	"errors"
	"strings"
	"unicode/utf8"
)

// Errors a projection can end with. Each text is fixed: no input value is ever
// part of one.
var (
	// ErrExhausted: the alphabet of some byte length and class mask has no unused
	// synthetic value left (a very short string kind seen too many times). The
	// projector refuses to emit the fixture rather than reuse a value.
	ErrExhausted = errors.New("fp: no unused synthetic value of that shape is left")
	// ErrEncrypted: an encrypted payload that cannot take the synthetic marker form
	// (shorter than the marker, or not base64 text).
	ErrEncrypted = errors.New("fp: an encrypted payload cannot take the synthetic marker form")
	// ErrMalformed: the capture is not an event stream of JSON data.
	ErrMalformed = errors.New("fp: the capture is malformed")
)

// SyntheticMarker starts every synthetic encrypted payload: the base64 of the
// word it spells, so the value keeps the charset class of the real one. It is the
// same value as gates.SyntheticMarker; a test pins the two together.
const SyntheticMarker = "U1lOVEhFVElD"

// class is a character class of the synthetic-value mapping.
type class uint8

const (
	cDigit class = iota
	cLower
	cUpper
	cSep   // _ - . : / space
	cPunct // any other printable ASCII
	cEsc   // needs a JSON escape: kept as itself, so escape behaviour is preserved
	cMB2   // a two-byte UTF-8 character
	cMB3
	cMB4
)

const (
	sepChars   = "_-.: /"
	punctChars = "!#$%&'()*+,;<=>?@[]^`{|}~"
)

func classOf(r rune) class {
	switch {
	case r >= '0' && r <= '9':
		return cDigit
	case r >= 'a' && r <= 'z':
		return cLower
	case r >= 'A' && r <= 'Z':
		return cUpper
	case strings.ContainsRune(sepChars, r):
		return cSep
	case r == '"' || r == '\\' || r < 0x20:
		return cEsc
	case r < 0x80:
		return cPunct
	}
	switch utf8.RuneLen(r) {
	case 2:
		return cMB2
	case 3:
		return cMB3
	}
	return cMB4
}

// poolSize is the number of values a class can take (an escape position takes
// exactly one: itself).
func poolSize(c class) uint64 {
	switch c {
	case cDigit:
		return 10
	case cLower, cUpper:
		return 26
	case cSep:
		return uint64(len(sepChars))
	case cPunct:
		return uint64(len(punctChars))
	case cEsc:
		return 1
	case cMB2:
		return 64
	}
	return 128
}

// pick returns the class's value number x (any x, reduced by the pool size).
func pick(c class, x uint64) rune {
	n := poolSize(c)
	k := x % n
	switch c {
	case cDigit:
		return '0' + rune(k)
	case cLower:
		return 'a' + rune(k)
	case cUpper:
		return 'A' + rune(k)
	case cSep:
		return rune(sepChars[k])
	case cPunct:
		return rune(punctChars[k])
	case cMB2:
		return 0xC0 + rune(k)
	case cMB3:
		return 0x4E00 + rune(k)
	}
	return 0x1F300 + rune(k)
}

// mix is splitmix64 over (idx, pos): the only input of a synthetic character is
// the first-seen index and the position, never the input's bytes.
func mix(idx, pos uint64) uint64 {
	z := idx*0x9E3779B97F4A7C15 + pos*0xD1B54A32D192ED03 + 0x8CB92BA72F3D8DD7
	z = (z ^ (z >> 30)) * 0xBF58476D1CE4E5B9
	z = (z ^ (z >> 27)) * 0x94D049BB133111EB
	return z ^ (z >> 31)
}

// hazardous reports whether a candidate, by shape alone, would read as a secret
// to one of the scans (a key prefix, a token prefix, a PEM or seal marker).
func hazardous(s string) bool {
	for _, p := range []string{"sk-", "eyJ", "AKIA", "pgw1.", "U1lO"} {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	for _, w := range []string{"BEGIN", "Bearer", "bearer"} {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

const maxAttempts = 4096

// state is one projection run's mapping.
type state struct {
	n        uint64 // distinct strings mapped so far (the first-seen counter)
	memo     map[string]string
	taken    map[string]bool // synthetic values already issued
	usedMask map[string]uint64
}

func newState() *state {
	return &state{memo: map[string]string{}, taken: map[string]bool{}, usedMask: map[string]uint64{}}
}

// shape returns the class of each rune of s, the mask key (classes, plus the
// escape characters themselves) and the number of distinct values the shape has
// (saturated).
func shape(s string) (runes []rune, classes []class, key string, capacity uint64) {
	capacity = 1
	var kb strings.Builder
	for _, r := range s {
		c := classOf(r)
		runes = append(runes, r)
		classes = append(classes, c)
		kb.WriteByte('a' + byte(c))
		if c == cEsc {
			kb.WriteRune(r)
		}
		if p := poolSize(c); capacity > (1<<62)/p {
			capacity = 1 << 62
		} else {
			capacity *= p
		}
	}
	return runes, classes, kb.String(), capacity
}

// synth maps s to its synthetic value. A candidate that equals a catalogue word
// (so a replaced field name could become a known one), that was issued before, or
// that by shape alone would read as a secret is skipped: the index advances.
func (st *state) synth(s string) (string, error) {
	if s == "" {
		return "", nil
	}
	if v, ok := st.memo[s]; ok {
		return v, nil
	}
	prefix := idPrefix(s)
	body := s[len(prefix):]
	runes, classes, key, capacity := shape(body)
	if allEsc(classes) {
		st.memo[s] = s
		return s, nil
	}
	if st.usedMask[key] >= capacity {
		return "", ErrExhausted
	}
	var sb strings.Builder
	for attempt := uint64(0); attempt < maxAttempts; attempt++ {
		idx := st.n + attempt
		sb.Reset()
		sb.WriteString(prefix)
		for j, r := range runes {
			if classes[j] == cEsc {
				sb.WriteRune(r)
				continue
			}
			sb.WriteRune(pick(classes[j], mix(idx, uint64(j))))
		}
		cand := sb.String()
		if st.taken[cand] || reservedWords[cand] || hazardous(cand) {
			continue
		}
		st.n++
		st.taken[cand] = true
		st.usedMask[key]++
		st.memo[s] = cand
		return cand, nil
	}
	return "", ErrExhausted
}

func allEsc(cs []class) bool {
	for _, c := range cs {
		if c != cEsc {
			return false
		}
	}
	return true
}

const (
	b64Std = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	b64URL = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
)

// synthEncrypted maps an encrypted payload to the marker form: the marker, then
// filler from the payload's own alphabet, the same total length, the same count
// of trailing padding characters.
func (st *state) synthEncrypted(s string) (string, error) {
	if s == "" {
		return "", nil
	}
	key := "enc\x00" + s
	if v, ok := st.memo[key]; ok {
		return v, nil
	}
	if len(s) < len(SyntheticMarker) {
		return "", ErrEncrypted
	}
	alpha := b64Std
	if strings.ContainsAny(s, "-_") {
		alpha = b64URL
	}
	pad := 0
	for pad < 2 && pad < len(s) && s[len(s)-1-pad] == '=' {
		pad++
	}
	for i := 0; i < len(s)-pad; i++ {
		if c := s[i]; !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.IndexByte("+/-_", c) >= 0) {
			return "", ErrEncrypted
		}
	}
	for attempt := uint64(0); attempt < maxAttempts; attempt++ {
		idx := st.n + attempt
		b := make([]byte, len(s))
		copy(b, SyntheticMarker)
		for j := len(SyntheticMarker); j < len(s)-pad; j++ {
			b[j] = alpha[mix(idx, uint64(j))%64]
		}
		for j := len(s) - pad; j < len(s); j++ {
			b[j] = '='
		}
		cand := string(b)
		if st.taken[cand] {
			continue
		}
		st.n++
		st.taken[cand] = true
		st.memo[key] = cand
		return cand, nil
	}
	return "", ErrExhausted
}
