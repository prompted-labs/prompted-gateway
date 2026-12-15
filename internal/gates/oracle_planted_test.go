package gates

import (
	"strings"
	"testing"
)

// TestOraclePlantedFabricationNamesFileAndLine is the source-level negative
// control of the genuine-thinking gates: a planted fabricated-thinking path is
// reported by the construction rule with its file and line, both where the
// construction is forbidden (a server file) and where it is allowed but built
// from a literal (a decoder file). The dynamic half, a wrong decoder failing the
// oracle with case and line, is in oracle_test.go and in
// internal/upstream/ollama.
func TestOraclePlantedFabricationNamesFileAndLine(t *testing.T) {
	thinkingKind := Join("EvThinking", "Delta")
	material := Join("Reasoning", "Material")
	stub := "package stream\n\ntype EventType int\n\nconst " + thinkingKind + " EventType = 1\n\n" +
		"type " + material + " struct{ v string }\n\n" +
		"type Event struct {\n\tType EventType\n\tText string\n\tMaterial " + material + "\n}\n"
	planted := func() string {
		return "package p\n\nimport \"planted/internal/stream\"\n\nfunc fabricate() stream.Event {\n" +
			"\treturn stream.Event{Type: stream." + thinkingKind + ", Text: \"made up\"}\n}\n"
	}
	for _, tc := range []struct{ rel, wantFile, wantText string }{
		{"internal/server/fab.go", "internal/server/fab.go", "constructed outside the decoder packages"},
		{"internal/upstream/ollama/fab.go", "internal/upstream/ollama/fab.go", "built from a string literal"},
	} {
		hits, err := CheckReasoningConstruction(writeTree(t, map[string]string{
			"go.mod":                      plantedMod,
			"internal/stream/currency.go": stub,
			tc.rel:                        planted(),
		}))
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) == 0 {
			t.Fatalf("%s: a planted fabricated thinking event was not reported", tc.rel)
		}
		h := hits[0]
		if h.File != tc.wantFile || h.N != 6 || !strings.Contains(h.Text, tc.wantText) {
			t.Errorf("%s: hit = %+v, want file %q line 6 saying %q", tc.rel, h, tc.wantFile, tc.wantText)
		}
	}
}
