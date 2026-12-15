package translate

import (
	"strings"
	"unicode/utf8"
)

// charsPerToken is the coarse output-token estimate divisor, matching the honest
// gateway-side estimate the count_tokens endpoint uses (internal/tokens). Output
// usage is a genuine estimate, never a claimed upstream count.
const charsPerToken = 4

// earliestStopSequence returns the byte index of the earliest occurrence of any
// stop sequence in text and the matched sequence, or (-1, "") when none matches.
func earliestStopSequence(text string, sequences []string) (int, string) {
	best := -1
	bestSeq := ""
	for _, seq := range sequences {
		if seq == "" {
			continue
		}
		if idx := strings.Index(text, seq); idx >= 0 && (best < 0 || idx < best) {
			best = idx
			bestSeq = seq
		}
	}
	return best, bestSeq
}

// maxTokensCut returns the byte index at which text should be truncated to respect
// maxTokens, or -1 when no truncation is needed. The ceiling is a coarse
// char-based estimate (charsPerToken), matching the honest estimate the rest of
// the gateway uses: it is a real gateway-side enforcement, not a precise
// tokenizer cut, and is documented as approximate.
func maxTokensCut(text string, maxTokens int) int {
	if maxTokens <= 0 {
		return -1
	}
	budgetRunes := maxTokens * charsPerToken
	if utf8.RuneCountInString(text) <= budgetRunes {
		return -1
	}
	// Walk to the budget-th rune boundary.
	count := 0
	for i := range text {
		if count == budgetRunes {
			return i
		}
		count++
	}
	return len(text)
}

// EstimateOutputTokens returns the honest gateway-side output-token estimate for
// the assembled assistant text. It is deliberately coarse (charsPerToken) and
// documented as an estimate: an upstream that reports no count leaves only this.
func EstimateOutputTokens(text string) int {
	if text == "" {
		return 0
	}
	n := utf8.RuneCountInString(text) / charsPerToken
	if n < 1 {
		n = 1
	}
	return n
}
