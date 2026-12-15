package gates

import (
	"regexp"
	"strings"
	"testing"
)

// Tests of the tracer ping-body gate. Unexported names here use the liteBody
// prefix; the only helpers used are those shared in the package (tportExpect,
// tportMutate, tportAppend, tportRealSources, tportRequireScanned, credCopyOf).

func TestTracerLiteBodyGateRealTree(t *testing.T) {
	tportRequireScanned(t, liteBodyDir)
	hits, err := RunTracerLiteBodyGate(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	if v := CredentialViolations(hits); len(v) != 0 {
		t.Errorf("violations: %v", v)
	}
	// fail closed: a tree without the tracer is flagged, not passed
	tportExpect(t, map[string]string{"internal/x/x.go": "package x\n"}, RunTracerLiteBodyGate, true, "tracer ping body")
}

type liteBodyPlant struct {
	name, want     string
	plant, control func(*testing.T, map[string]string) map[string]string
}

// TestTracerLiteBodyGateOnRealSource: each planted violation is an edit of a copy of
// the real tracer source and turns the gate red; each has a control (an edit of the
// same place that the rules allow) that stays green.
func TestTracerLiteBodyGateOnRealSource(t *testing.T) {
	files := tportRealSources(t, liteBodyDir)
	tportExpect(t, credCopyOf(files), RunTracerLiteBodyGate, false, "")
	rx := func(s string) *regexp.Regexp { return regexp.MustCompile(s) }
	mut := func(re, repl string) func(*testing.T, map[string]string) map[string]string {
		return func(t *testing.T, f map[string]string) map[string]string { return tportMutate(t, f, rx(re), repl) }
	}
	app := func(rel, text string) func(*testing.T, map[string]string) map[string]string {
		return func(_ *testing.T, f map[string]string) map[string]string { return tportAppend(f, rel, text) }
	}
	const (
		body  = liteBodyFile
		cases = liteBodyCases
	)
	plants := []liteBodyPlant{
		{"an extra top-level key", "body structs:",
			mut("Include           \\[\\]string\\s+`json:\"include\"`", "Include []string `json:\"include\"`\n\tUser string `json:\"user\"`"),
			mut("Include           \\[\\]string\\s+`json:\"include\"`", "Include []string `json:\"include\"`")},
		{"an instructions key", "body structs:",
			mut("Model             string\\s+`json:\"model\"`", "Instructions string `json:\"instructions\"`\n\tModel string `json:\"model\"`"),
			mut("Model             string\\s+`json:\"model\"`", "Model string `json:\"model\"`")},
		{"a tools key", "body structs:",
			mut("Store             bool\\s+`json:\"store\"`", "Tools []string `json:\"tools\"`\n\tStore bool `json:\"store\"`"),
			mut("Store             bool\\s+`json:\"store\"`", "Store bool `json:\"store\"`")},
		{"the keys are reordered", "body structs:",
			mut("Stream            bool\\s+`json:\"stream\"`\n\tInput             \\[\\]liteMessage\\s+`json:\"input\"`", "Input []liteMessage `json:\"input\"`\n\tStream bool `json:\"stream\"`"),
			mut("Stream            bool\\s+`json:\"stream\"`\n\tInput             \\[\\]liteMessage\\s+`json:\"input\"`", "Stream bool `json:\"stream\"`\n\tInput []liteMessage `json:\"input\"`")},
		{"a message gains a field", "body structs:",
			mut("Role    string        `json:\"role\"`", "Role string `json:\"role\"`\n\tName string `json:\"name\"`"),
			mut("Role    string        `json:\"role\"`", "Role string `json:\"role\"`")},
		{"a tool item in the input", "body values:",
			mut(`Input: \[\]liteMessage\{`, "Input: []liteMessage{\n\t\t\t{Type: \"message\", Role: \"tool\", Content: []liteContent{{Type: \"input_text\", Text: \"x\"}}},"),
			mut(`Input: \[\]liteMessage\{`, "Input: []liteMessage{")},
		{"the developer text comes from a variable", "body values:",
			mut(`Text: liteDeveloperText`, "Text: devVar"), mut(`Text: liteDeveloperText`, "Text: liteDeveloperText")},
		{"the developer text is a literal in the function", "body function:",
			mut(`Text: liteDeveloperText`, `Text: "Answer in one short sentence."`), mut(`Text: liteDeveloperText`, "Text: liteDeveloperText")},
		{"the developer text is too long", "developer text:",
			mut(`liteDeveloperText = "Answer in one short sentence."`, `liteDeveloperText = "`+strings.Repeat("a", 161)+`"`),
			mut(`liteDeveloperText = "Answer in one short sentence."`, `liteDeveloperText = "`+strings.Repeat("a", 160)+`"`)},
		{"the developer text is not ASCII", "developer text:",
			mut(`liteDeveloperText = "Answer in one short sentence."`, `liteDeveloperText = "Answer in one short sentenceé."`),
			mut(`liteDeveloperText = "Answer in one short sentence."`, `liteDeveloperText = "Answer in one short sentence!"`)},
		{"the developer text names a client", "developer text:",
			mut(`liteDeveloperText = "Answer in one short sentence."`, `liteDeveloperText = "You are `+Join("Co", "dex")+`."`),
			mut(`liteDeveloperText = "Answer in one short sentence."`, `liteDeveloperText = "You are helpful."`)},
		{"the developer text names a version", "developer text:",
			mut(`liteDeveloperText = "Answer in one short sentence."`, `liteDeveloperText = "Client version 2."`),
			mut(`liteDeveloperText = "Answer in one short sentence."`, `liteDeveloperText = "Answer plainly."`)},
		{"stream is false", "body values:", mut(`Stream: true,`, `Stream: false,`), mut(`Stream: true,`, `Stream: true,`)},
		{"store is true", "body values:", mut(`Store:             false,`, `Store: true,`), mut(`Store:             false,`, `Store: false,`)},
		{"parallel_tool_calls is true", "body values:", mut(`ParallelToolCalls: false,`, `ParallelToolCalls: true,`), mut(`ParallelToolCalls: false,`, `ParallelToolCalls: false,`)},
		{"tool_choice is a literal", "body values:", mut(`ToolChoice:        liteToolChoice,`, `ToolChoice: "required",`), mut(`ToolChoice:        liteToolChoice,`, `ToolChoice: liteToolChoice,`)},
		{"the tool choice constant changes", "body values:", mut(`liteToolChoice    = "auto"`, `liteToolChoice    = "required"`), mut(`liteToolChoice    = "auto"`, `liteToolChoice    = "auto"`)},
		{"the effort changes", "body values:", mut(`defaultEffort       = "low"`, `defaultEffort       = "high"`), mut(`defaultEffort       = "low"`, `defaultEffort       = "low"`)},
		{"include gains a key", "body values:", mut(`Include:           \[\]string\{includeReasoning\},`, `Include: []string{includeReasoning, "x"},`), mut(`Include:           \[\]string\{includeReasoning\},`, `Include: []string{includeReasoning},`)},
		{"a string literal that is not an item word", "body function:",
			mut(`Type: "message", Role: "user"`, `Type: "message", Role: "system"`), mut(`Type: "message", Role: "user"`, `Type: "message", Role: "user"`)},
		{"the function reads a file", "body function:",
			mut(`func PingBodyLite\(model string\) \(\[\]byte, error\) \{\n`, "func PingBodyLite(model string) ([]byte, error) {\n\t_ = os.Getenv(\"HOME\")\n"),
			mut(`func PingBodyLite\(model string\) \(\[\]byte, error\) \{\n`, "func PingBodyLite(model string) ([]byte, error) {\n")},
		{"body.go imports net/http", "body function:", mut(`import \(\n`, "import (\n\t\"net/http\"\n"), mut(`import \(\n`, "import (\n")},
		{"the function is called a second time in the tracer", "call sites:",
			app(cases, "func rogueCall() { _, _ = PingBodyLite(\"x\") }\n"), app(cases, "func rogueCall() { _ = ErrNoModel }\n")},
		{"the function is called from another tracer file", "call sites:",
			app(liteBodyDir+"run.go", "func rogueCall() { _, _ = PingBodyLite(\"x\") }\n"), app(liteBodyDir+"run.go", "func rogueCall() { _ = ErrNoModel }\n")},
		{"the function is called from another package", "call sites:",
			func(_ *testing.T, f map[string]string) map[string]string {
				m := credCopyOf(f)
				m["internal/upstream/chatgpt/x/x.go"] = "package x\n\nimport \"example.invalid/tracer\"\n\nfunc F() { _, _ = tracer.PingBodyLite(\"m\") }\n"
				return m
			},
			func(_ *testing.T, f map[string]string) map[string]string {
				m := credCopyOf(f)
				m["internal/upstream/chatgpt/x/x.go"] = "package x\n\nfunc F() {}\n"
				return m
			}},
		{"the case table does not call it", "call sites:",
			mut(`b, err := PingBodyLite\(r\.cfg\.Model\)`, "var err error\n\t\t\tb := []byte(nil)"), mut(`b, err := PingBodyLite\(r\.cfg\.Model\)`, "b, err := PingBodyLite(r.cfg.Model)")},
		{"the function is removed", "body function:", mut(`func PingBodyLite\(`, "func pingBodyLite("), mut(`func PingBodyLite\(`, "func PingBodyLite(")},
	}
	for _, p := range plants {
		t.Run("planted: "+p.name, func(t *testing.T) { tportExpect(t, p.plant(t, files), RunTracerLiteBodyGate, true, p.want) })
		t.Run("control: "+p.name, func(t *testing.T) { tportExpect(t, p.control(t, files), RunTracerLiteBodyGate, false, "") })
	}
	_ = body
}
