package observability

import (
	"strings"
	"testing"
)

// TestUpstreamIDBounds is the table for the upstream-id field bounds: a value at
// the bound passes unchanged, anything longer or outside [A-Za-z0-9_.:-] becomes
// the sentinel with no raw byte left.
func TestUpstreamIDBounds(t *testing.T) {
	ok128 := strings.Repeat("a", 128)
	ok64 := strings.Repeat("b", 64)
	for _, tc := range []struct {
		name string
		raw  string
		max  int
		want string
	}{
		{"empty stays empty", "", 128, ""},
		{"exactly 128 valid bytes", ok128, 128, ok128},
		{"exactly 64 valid bytes", ok64, 64, ok64},
		{"129 bytes", ok128 + "a", 128, InvalidSentinel},
		{"65 bytes", ok64 + "b", 64, InvalidSentinel},
		{"real response id", "resp_01:abc-DEF.9_x", 128, "resp_01:abc-DEF.9_x"},
		{"space", "a b", 128, InvalidSentinel},
		{"newline", "a\nb", 128, InvalidSentinel},
		{"quote", `a"b`, 128, InvalidSentinel},
		{"non-ASCII", "café", 128, InvalidSentinel},
		{"ANSI escape", "a\x1b[31mb", 128, InvalidSentinel},
		{"NUL", "a\x00b", 128, InvalidSentinel},
		{"the sentinel itself is not valid input", InvalidSentinel, 128, InvalidSentinel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := SanitizeUpstreamID(tc.raw, tc.max)
			if got != tc.want {
				t.Fatalf("SanitizeUpstreamID = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestOneSanitizerForBothFields shows the accumulator applies the same function to
// both fields, at the bound each has (advisory: one sanitizer function).
func TestOneSanitizerForBothFields(t *testing.T) {
	a := NewAccumulator(timeNow())
	a.SetUpstreamResponseID(strings.Repeat("r", 128))
	a.SetUpstreamReasoningContext(strings.Repeat("c", 64))
	if a.f.upstreamResponseID != strings.Repeat("r", 128) || a.f.upstreamReasoningContext != strings.Repeat("c", 64) {
		t.Fatal("values at the bound must pass unchanged")
	}
	a.SetUpstreamResponseID(strings.Repeat("r", 129))
	a.SetUpstreamReasoningContext(strings.Repeat("c", 65))
	if a.f.upstreamResponseID != InvalidSentinel || a.f.upstreamReasoningContext != InvalidSentinel {
		t.Fatalf("over-bound values must become the sentinel, got %q and %q", a.f.upstreamResponseID, a.f.upstreamReasoningContext)
	}
}

func TestSanitizeRequestedModel(t *testing.T) {
	if got := SanitizeRequestedModel("claude-sonnet-4-5"); got != "claude-sonnet-4-5" {
		t.Errorf("a plain model name changed: %q", got)
	}
	long := SanitizeRequestedModel(strings.Repeat("m", 500))
	if len(long) != 128 {
		t.Errorf("an over-long name must be cut to 128 bytes, got %d", len(long))
	}
	esc := SanitizeRequestedModel("x\ny\x1b[0mé")
	for i := 0; i < len(esc); i++ {
		if esc[i] < 0x20 || esc[i] > 0x7e {
			t.Fatalf("escaped name %q holds a non-printable byte", esc)
		}
	}
	if !strings.Contains(esc, `\n`) {
		t.Errorf("escaped name %q should show the newline escaped", esc)
	}
}

func TestSanitizeUpstreamErrorCode(t *testing.T) {
	for code, want := range map[string]string{
		"max_output_tokens":     "max_output_tokens",
		"content_filter":        "content_filter",
		"rate.limit-1":          "rate.limit-1",
		"":                      "",
		"Has Capitals":          "",
		"with space":            "",
		strings.Repeat("a", 65): "",
		strings.Repeat("a", 64): strings.Repeat("a", 64),
		"line\nbreak":           "",
	} {
		if got := SanitizeUpstreamErrorCode(code); got != want {
			t.Errorf("SanitizeUpstreamErrorCode(%q) = %q, want %q", code, got, want)
		}
	}
}

func TestSanitizeClientWord(t *testing.T) {
	if got := SanitizeClientWord("xhigh"); got != "xhigh" {
		t.Errorf("plain word: %q", got)
	}
	if got := SanitizeClientWord("a\nb"); got != `a\nb` {
		t.Errorf("control byte: %q", got)
	}
	if got := SanitizeClientWord(strings.Repeat("a", 100)); len(got) != 32 {
		t.Errorf("long word: %d bytes", len(got))
	}
}
