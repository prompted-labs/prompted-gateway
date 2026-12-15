package auth

import "testing"

// TestModeConstantsDistinct guards that the auth modes are distinct sentinels so
// route wiring can branch on them unambiguously.
func TestModeConstantsDistinct(t *testing.T) {
	modes := map[Mode]struct{}{ModeUnknown: {}, ModeAPIKey: {}, ModeOAuthPassthrough: {}}
	if len(modes) != 3 {
		t.Fatalf("auth modes not distinct: got %d unique values, want 3", len(modes))
	}
}
