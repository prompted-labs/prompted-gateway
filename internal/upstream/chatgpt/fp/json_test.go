package fp

import (
	"strings"
	"testing"
)

func TestJSONParseAndSerialiseRoundTrip(t *testing.T) {
	for _, in := range []string{
		`{}`, `[]`, `{"a":[1,2.5,-3e+7,true,false,null],"b":{"c":"d"}}`, `"x"`, `0`, `-0.5E-2`,
		`{"s":"tab\tquote\"back\\slash\nnl\u0001x"}`, `{"u":"é中😀"}`,
	} {
		n, err := parseJSON([]byte(in))
		if err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		if got := string(n.appendTo(nil)); got != in && !strings.Contains(in, `\u0001`) {
			t.Errorf("round trip %s -> %s", in, got)
		}
	}
	// Escapes decode and re-encode minimally.
	n, err := parseJSON([]byte(`"é😀\/\b\f"`))
	if err != nil || n.str != "é😀/\b\f" {
		t.Fatalf("decode: %q %v", n.str, err)
	}
	if got := string(n.appendTo(nil)); got != `"é😀/\b\f"` {
		t.Errorf("encode: %s", got)
	}
	// A lone surrogate becomes the replacement character, as the standard decoder does.
	n, err = parseJSON([]byte(`"\ud800x"`))
	if err != nil || n.str != "�x" {
		t.Errorf("lone surrogate: %q %v", n.str, err)
	}
	// Order and duplicates are kept.
	n, _ = parseJSON([]byte(`{"b":1,"a":2,"b":3}`))
	if len(n.members) != 3 || n.members[0].key != "b" || n.members[2].key != "b" {
		t.Errorf("members: %v", n.members)
	}
}

func TestJSONParseRefusesMalformedInput(t *testing.T) {
	for _, in := range []string{
		``, `{`, `{"a"}`, `{"a":}`, `{"a":1,}`, `[1,]`, `[1 2]`, `01`, `1.`, `1e`, `+1`, `"unterminated`, `"bad\x"`, `"\u12"`,
		"\"raw\nnewline\"", `tru`, `nul`, `{"a":1} x`, `{'a':1}`, "\xff", `"\ud800A"`[:0] + `{`,
		strings.Repeat("[", maxDepth+2) + strings.Repeat("]", maxDepth+2),
	} {
		if _, err := parseJSON([]byte(in)); err == nil {
			t.Errorf("accepted %q", in)
		}
	}
	// The depth limit is exact.
	if _, err := parseJSON([]byte(strings.Repeat("[", maxDepth) + strings.Repeat("]", maxDepth))); err != nil {
		t.Errorf("depth %d refused: %v", maxDepth, err)
	}
}

func TestClassRulesAndFixedShapes(t *testing.T) {
	cases := map[rune]class{
		'0': cDigit, 'z': cLower, 'Z': cUpper, '_': cSep, '-': cSep, '.': cSep, ':': cSep, '/': cSep, ' ': cSep,
		'"': cEsc, '\\': cEsc, '\n': cEsc, '\x00': cEsc, '@': cPunct, '<': cPunct, 'é': cMB2, '中': cMB3, '😀': cMB4,
	}
	for r, want := range cases {
		if got := classOf(r); got != want {
			t.Errorf("classOf(%q) = %d, want %d", r, got, want)
		}
	}
	// Every pool value of a class has the class and the byte length of the class.
	for c := cDigit; c <= cMB4; c++ {
		if c == cEsc {
			continue
		}
		for x := uint64(0); x < 300; x++ {
			r := pick(c, x)
			if classOf(r) != c {
				t.Fatalf("pick(%d, %d) = %q has class %d", c, x, r, classOf(r))
			}
		}
	}
	// Only the first-seen index and the position feed a character.
	if mix(3, 4) != mix(3, 4) || mix(3, 4) == mix(4, 3) {
		t.Error("mix is not a function of (index, position)")
	}
}
