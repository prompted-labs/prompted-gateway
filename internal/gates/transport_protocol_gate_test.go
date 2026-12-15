package gates

import (
	"regexp"
	"strings"
	"testing"
)

// Tests of the protocol-refusal gate (diagnostics through the transport). This
// file uses the prefix tpc for its own names and the shared helpers tportRun,
// tportExpect, tportMutate, tportAppend, tportRealSources, tportRequireScanned and
// credCopyOf.

// TestTransportProtocolGateRealTree: the real transport source has no violation, the
// scan is not vacuous, and an empty tree is flagged, not passed.
func TestTransportProtocolGateRealTree(t *testing.T) {
	tportRequireScanned(t, tpcDir)
	hits, err := RunTransportProtocolGate(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	if v := CredentialViolations(hits); len(v) != 0 {
		t.Errorf("violations: %v", v)
	}
	tportExpect(t, map[string]string{"internal/x/x.go": "package x\n"}, RunTransportProtocolGate, true, "protocol refusal")
	tportExpect(t, map[string]string{tpcDir + "x_test.go": "package transport\n"}, RunTransportProtocolGate, true, "protocol refusal")
}

// tpcPlant is one planted violation of the real source with its clean control: the
// control is an edit of the same place that the rule allows.
type tpcPlant struct {
	name    string
	want    string // the rule tag the gate must report
	gate    func(string) ([]Hit, error)
	plant   func(t *testing.T, files map[string]string) map[string]string
	control func(t *testing.T, files map[string]string) map[string]string
}

// TestTransportProtocolGateOnRealSource: the planted violations, each applied to a
// copy of the real transport source and each turning its gate red, each with a
// control that stays green.
func TestTransportProtocolGateOnRealSource(t *testing.T) {
	files := tportRealSources(t, tpcDir)
	tportExpect(t, credCopyOf(files), RunTransportProtocolGate, false, "")
	tportExpect(t, credCopyOf(files), RunTransportHeaderNamesGate, false, "")
	tportExpect(t, credCopyOf(files), RunTransportContractGate, false, "")
	rx := func(s string) *regexp.Regexp { return regexp.MustCompile(s) }
	mut := func(re, repl string) func(*testing.T, map[string]string) map[string]string {
		return func(t *testing.T, f map[string]string) map[string]string {
			return tportMutate(t, f, rx(re), repl)
		}
	}
	app := func(rel, text string) func(*testing.T, map[string]string) map[string]string {
		return func(_ *testing.T, f map[string]string) map[string]string { return tportAppend(f, rel, text) }
	}
	const (
		proto  = tpcDir + "protocol.go"
		trans  = tpcDir + "transport.go"
		stream = tpcDir + "stream.go"
	)
	plants := []tpcPlant{
		{"the mapper returns the raw media value", "media-set rule", RunTransportProtocolGate,
			mut(`return MediaOther\n`, "return Media(v)\n"), mut(`return MediaOther\n`, "return MediaText\n")},
		{"the mapper returns a variable", "media-set rule", RunTransportProtocolGate,
			mut(`return MediaOther\n`, "m := MediaOther\n\treturn m\n"), mut(`return MediaOther\n`, "return MediaHTML\n")},
		{"the mapper returns the parsed type", "media-set rule", RunTransportProtocolGate,
			mut(`return MediaOther\n`, "return Media(mt)\n"), mut(`return MediaOther\n`, "return MediaJSON\n")},
		{"a media word is added", "media-set rule", RunTransportProtocolGate,
			app(proto, "const MediaExtra Media = \"extra\"\n"), app(proto, "const tpcOnlyAString = \"extra\"\n")},
		{"a media word is removed", "media-set rule", RunTransportProtocolGate,
			mut(`MediaMalformed\s+Media = "malformed"`, ""), mut(`MediaMalformed\s+Media = "malformed"`, `MediaMalformed Media = "malformed"`)},
		{"the Content-Type value goes to fmt inside the mapper", "content-type rule", RunTransportProtocolGate,
			mut(`\tmt, _, err := mime\.ParseMediaType\(v\)\n`, "\t_ = fmt.Sprintf(\"%s\", v)\n\tmt, _, err := mime.ParseMediaType(v)\n"),
			mut(`\tmt, _, err := mime\.ParseMediaType\(v\)\n`, "\t_ = fmt.Sprintf(\"%s\", \"x\")\n\tmt, _, err := mime.ParseMediaType(v)\n")},
		{"the parsed type goes to fmt", "content-type rule", RunTransportProtocolGate,
			mut(`switch \{\n`, "_ = fmt.Sprint(mt)\n\tswitch {\n"), mut(`switch \{\n`, "_ = fmt.Sprint(\"x\")\n\tswitch {\n")},
		{"the Content-Type value is stored in a field", "content-type rule", RunTransportProtocolGate,
			mut(`\tm := mediaClass\(resp\.Header\.Get\("Content-Type"\)\)\n\tswitch \{`,
				"\thold.ct = resp.Header.Get(\"Content-Type\")\n\tm := mediaClass(resp.Header.Get(\"Content-Type\"))\n\tswitch {"),
			mut(`\tm := mediaClass\(resp\.Header\.Get\("Content-Type"\)\)\n\tswitch \{`,
				"\thold.ct = resp.Header.Get(\"Retry-After\")\n\tm := mediaClass(resp.Header.Get(\"Content-Type\"))\n\tswitch {")},
		{"ParseMediaType is called outside the mapper", "content-type rule", RunTransportProtocolGate,
			app(trans, "func tpcRogue(resp *http.Response) { _, _, _ = mime.ParseMediaType(\"x\") }\n"), app(trans, "func tpcRogue(resp *http.Response) { _ = mediaClass(\"x\") }\n")},
		{"Error gains a string field", "error-fields rule", RunTransportProtocolGate,
			mut(`names  \[\]string\n`, "names  []string\n\tnote   string\n"), mut(`names  \[\]string\n`, "names  []string\n")},
		{"Error gains a field named msg", "error-fields rule", RunTransportProtocolGate,
			mut(`names  \[\]string\n`, "names  []string\n\tmsg    string\n"), mut(`names  \[\]string\n`, "names  []string\n")},
		{"Error's status is retyped", "error-fields rule", RunTransportProtocolGate,
			mut(`status int\n`, "status string\n"), mut(`status int\n`, "status int\n")},
		{"the refusal path reads the body (Read)", "body-access rule", RunTransportProtocolGate,
			mut(`// 3xx \(a refused redirect\), 1xx or another 2xx: not a stream\.\n`, "// not a stream.\n\t\t_, _ = resp.Body.Read(nil)\n"),
			mut(`// 3xx \(a refused redirect\), 1xx or another 2xx: not a stream\.\n`, "// not a stream.\n\t\t_ = resp.Header.Get(\"Retry-After\")\n")},
		{"the 200 path reads the body (io.ReadAll)", "body-access rule", RunTransportProtocolGate,
			mut(`\tm := mediaClass\(`, "\t_, _ = io.ReadAll(resp.Body)\n\tm := mediaClass("), mut(`\tm := mediaClass\(`, "\t_ = resp.Header.Get(\"Retry-After\")\n\tm := mediaClass(")},
		{"Open reads the refused body (Peek)", "body-access rule", RunTransportProtocolGate,
			mut(`_ = resp\.Body\.Close\(\)\n\t\tc\.release\(\)\n\t\treturn nil, e`, "_, _ = bufio.NewReader(resp.Body).Peek(1)\n\t\t_ = resp.Body.Close()\n\t\tc.release()\n\t\treturn nil, e"),
			mut(`_ = resp\.Body\.Close\(\)\n\t\tc\.release\(\)\n\t\treturn nil, e`, "_ = resp.Body.Close()\n\t\tc.release()\n\t\treturn nil, e")},
		{"a second protocol-constructor call site", "constructor rule", RunTransportProtocolGate,
			app(trans, "func tpcRogue() error { return newProtocolError(0, MediaNone, nil) }\n"), app(trans, "func tpcRogue() error { return newError(KindInternal) }\n")},
		{"newError is given the protocol kind", "constructor rule", RunTransportProtocolGate,
			app(trans, "func tpcRogue() error { return newError(KindProtocol) }\n"), app(trans, "func tpcRogue() error { return newError(KindCap) }\n")},
		{"an exported protocol constructor", "constructor rule", RunTransportProtocolGate,
			app(proto, "func NewProtocolError(s int) *Error { return newProtocolError(s, MediaNone, nil) }\n"), app(proto, "func buildProtocolError(s int) *Error { return nil }\n")},
		{"an Error literal outside the constructor with the protocol kind", "constructor rule", RunTransportProtocolGate,
			app(trans, "func tpcRogue() error { return &Error{kind: KindProtocol} }\n"), app(trans, "func tpcRogue() error { return &Error{kind: KindCap} }\n")},
		{"an Error literal outside the constructor sets a status", "constructor rule", RunTransportProtocolGate,
			app(trans, "func tpcRogue() error { return &Error{kind: KindTimeout, status: 302} }\n"), app(trans, "func tpcRogue() error { return &Error{kind: KindTimeout} }\n")},
		{"the redirect header is read", "redirect-header rule", RunTransportProtocolGate,
			mut(`\tm := mediaClass\(`, "\t_ = resp.Header.Get(\""+Join("Loc", "ation")+"\")\n\tm := mediaClass("), mut(`\tm := mediaClass\(`, "\t_ = resp.Header.Get(\"Retry-After\")\n\tm := mediaClass(")},
		{"an identifier names the redirect header", "redirect-header rule", RunTransportProtocolGate,
			app(trans, "var "+Join("redirect", "Loc", "ation")+" int\n"), app(trans, "var redirectTarget int\n")},
		{"Error() text includes the status", "error-text rule", RunTransportProtocolGate,
			mut(`func \(e \*Error\) Error\(\) string \{ return kindText\[e\.kind\] \}`, "func (e *Error) Error() string { return kindText[e.kind] + strconv.Itoa(e.status) }"),
			mut(`func \(e \*Error\) Error\(\) string \{ return kindText\[e\.kind\] \}`, "func (e *Error) Error() string { return kindText[e.kind] }")},
		// The response-header-names gate owns the single names call: a second call is red there.
		{"a second call of responseHeaderNames", "response header names", RunTransportHeaderNamesGate,
			app(trans, "func tpcRogue(resp *http.Response) { _ = responseHeaderNames(resp.Header) }\n"), app(trans, "func tpcRogue(resp *http.Response) { _ = len(resp.Header) }\n")},

		// Candidate rule: the candidate decision is the status literal 200 and
		// MediaNone, nothing else. Each declared type accepted, a non-200 accepted
		// with none, and a changed blank mapping are red; the literal 200 form is the
		// control.
		{"a declared json is accepted as a candidate", "candidate rule", RunTransportProtocolGate,
			mut(`case sc == http\.StatusOK && m == MediaNone:`, "case sc == http.StatusOK && (m == MediaNone || m == MediaJSON):"),
			mut(`case sc == http\.StatusOK && m == MediaNone:`, "case sc == 200 && m == MediaNone:")},
		{"a declared html is accepted as a candidate", "candidate rule", RunTransportProtocolGate,
			mut(`case sc == http\.StatusOK && m == MediaNone:`, "case sc == http.StatusOK && (m == MediaNone || m == MediaHTML):"),
			mut(`case sc == http\.StatusOK && m == MediaNone:`, "case sc == http.StatusOK && m == MediaNone:")},
		{"a declared text is accepted as a candidate", "candidate rule", RunTransportProtocolGate,
			mut(`case sc == http\.StatusOK && m == MediaNone:`, "case sc == http.StatusOK && (m == MediaNone || m == MediaText):"),
			mut(`case sc == http\.StatusOK && m == MediaNone:`, "case sc == http.StatusOK && m == MediaNone:")},
		{"a declared other is accepted as a candidate", "candidate rule", RunTransportProtocolGate,
			mut(`case sc == http\.StatusOK && m == MediaNone:`, "case sc == http.StatusOK && (m == MediaNone || m == MediaOther):"),
			mut(`case sc == http\.StatusOK && m == MediaNone:`, "case sc == http.StatusOK && m == MediaNone:")},
		{"a declared malformed is accepted as a candidate", "candidate rule", RunTransportProtocolGate,
			mut(`case sc == http\.StatusOK && m == MediaNone:`, "case sc == http.StatusOK && (m == MediaNone || m == MediaMalformed):"),
			mut(`case sc == http\.StatusOK && m == MediaNone:`, "case sc == http.StatusOK && m == MediaNone:")},
		{"a second case accepts a declared type", "candidate rule", RunTransportProtocolGate,
			mut(`case sc == http\.StatusOK && m == MediaNone:\n\t\treturn true, nil\n`, "case sc == http.StatusOK && m == MediaNone:\n\t\treturn true, nil\n\tcase m == MediaHTML:\n\t\treturn true, nil\n"),
			mut(`case sc == http\.StatusOK && m == MediaNone:\n\t\treturn true, nil\n`, "case sc == http.StatusOK && m == MediaNone:\n\t\treturn true, nil\n\tcase m == MediaHTML:\n\t\treturn false, newProtocolError(sc, m, names)\n")},
		{"a non-200 with none is accepted (the status test is dropped)", "candidate rule", RunTransportProtocolGate,
			mut(`case sc == http\.StatusOK && m == MediaNone:`, "case m == MediaNone:"),
			mut(`case sc == http\.StatusOK && m == MediaNone:`, "case sc == 200 && m == MediaNone:")},
		{"a non-200 with none is accepted (the status test is widened)", "candidate rule", RunTransportProtocolGate,
			mut(`case sc == http\.StatusOK && m == MediaNone:`, "case sc >= 200 && m == MediaNone:"),
			mut(`case sc == http\.StatusOK && m == MediaNone:`, "case sc == 200 && m == MediaNone:")},
		{"the candidate flag is computed, not literal", "candidate rule", RunTransportProtocolGate,
			mut(`case sc == http\.StatusOK && m == MediaNone:\n\t\treturn true, nil`, "case sc == http.StatusOK && m == MediaNone:\n\t\treturn m == MediaNone, nil"),
			mut(`case sc == http\.StatusOK && m == MediaNone:\n\t\treturn true, nil`, "case sc == http.StatusOK && m == MediaNone:\n\t\treturn true, nil")},
		{"the mapper's blank value is not none", "candidate rule", RunTransportProtocolGate,
			mut(`if strings\.TrimSpace\(v\) == "" \{\n\t\treturn MediaNone`, "if strings.TrimSpace(v) == \"\" {\n\t\treturn MediaText"),
			mut(`if strings\.TrimSpace\(v\) == "" \{\n\t\treturn MediaNone`, "if strings.TrimSpace(v) == \"\" { // blank\n\t\treturn MediaNone")},
		{"the mapper's blank test is changed (untrimmed)", "candidate rule", RunTransportProtocolGate,
			mut(`if strings\.TrimSpace\(v\) == ""`, `if v == ""`),
			mut(`if strings\.TrimSpace\(v\) == ""`, `if strings.TrimSpace(v) == ""`)},
		{"the mapper returns none for a malformed type", "candidate rule", RunTransportProtocolGate,
			mut(`return MediaMalformed\n`, "return MediaNone\n"), mut(`return MediaMalformed\n`, "return MediaMalformed\n")},

		// Body-access rule: the examination is one function, one Peek, a window of 64
		// at most, and nothing examined leaves it.
		{"a second function touches the body (Peek)", "body-access rule", RunTransportProtocolGate,
			app(stream, "func (s *Stream) tpcRogue() { _, _ = s.br.Peek(1) }\n"), app(stream, "func (s *Stream) tpcRogue() int { return s.br.Buffered() }\n")},
		{"a second function touches the body (Read)", "body-access rule", RunTransportProtocolGate,
			app(stream, "func (s *Stream) tpcRogue(p []byte) { _, _ = s.body.Read(p) }\n"), app(stream, "func (s *Stream) tpcRogue() { _ = s.body.Close() }\n")},
		{"a second function touches the body (ReadByte)", "body-access rule", RunTransportProtocolGate,
			app(trans, "func (st *Stream) tpcRogue() { _, _ = st.br.ReadByte() }\n"), app(trans, "func (st *Stream) tpcRogue() { _ = st.br.Buffered() }\n")},
		{"the window is above 64", "body-access rule", RunTransportProtocolGate,
			mut(`const candidateWindow = 64`, "const candidateWindow = 65"), mut(`const candidateWindow = 64`, "const candidateWindow = 64 // unchanged value, trailing comment")},
		{"the window is below 64", "body-access rule", RunTransportProtocolGate,
			mut(`const candidateWindow = 64`, "const candidateWindow = 32"), mut(`const candidateWindow = 64`, "const candidateWindow = 64")},
		{"the loop is bounded by a literal", "body-access rule", RunTransportProtocolGate,
			mut(`k <= candidateWindow`, "k <= 128"), mut(`k <= candidateWindow`, "k <= candidateWindow")},
		{"a second Peek is added", "body-access rule", RunTransportProtocolGate,
			mut(`rest := b\[i:\]`, "rest := b[i:]\n\t\t_, _ = s.br.Peek(k)"), mut(`rest := b\[i:\]`, "rest := b[i:]")},
		{"the examined bytes are assigned to a field", "body-access rule", RunTransportProtocolGate,
			mut(`rest := b\[i:\]`, "rest := b[i:]\n\t\ts.line = rest"), mut(`rest := b\[i:\]`, "rest := b[i:]\n\t\tcount := len(rest)\n\t\t_ = count")},
		{"the examined bytes are assigned to a field (the raw peek)", "body-access rule", RunTransportProtocolGate,
			mut(`rest := b\[i:\]`, "rest := b[i:]\n\t\ts.data = b"), mut(`rest := b\[i:\]`, "rest := b[i:]")},
		{"the examined bytes go to fmt", "body-access rule", RunTransportProtocolGate,
			mut(`rest := b\[i:\]`, "rest := b[i:]\n\t\t_ = fmt.Sprint(rest)"), mut(`rest := b\[i:\]`, "rest := b[i:]\n\t\t_ = errors.Is(err, io.EOF)")},
		{"the examined bytes go to errors", "body-access rule", RunTransportProtocolGate,
			mut(`return s\.call\.classifyRead\(err\)\n\t\t\}\n\t\ti := 0`, "return s.call.classifyRead(err)\n\t\t}\n\t\t_ = errors.New(string(b))\n\t\ti := 0"), mut(`return s\.call\.classifyRead\(err\)\n\t\t\}\n\t\ti := 0`, "return s.call.classifyRead(err)\n\t\t}\n\t\ti := 0")},
		{"the examined bytes are returned", "body-access rule", RunTransportProtocolGate,
			mut(`return s\.call\.classifyRead\(err\)\n\t\t\}\n\t\ti := 0`, "return s.call.classifyRead(err)\n\t\t}\n\t\t_ = b\n\t\ti := 0"), mut(`return s\.call\.classifyRead\(err\)\n\t\t\}\n\t\ti := 0`, "return s.call.classifyRead(err)\n\t\t}\n\t\ti := 0")},
		{"the examined bytes are appended elsewhere", "body-access rule", RunTransportProtocolGate,
			mut(`rest := b\[i:\]`, "rest := b[i:]\n\t\t_ = append([]byte(nil), rest...)"), mut(`rest := b\[i:\]`, "rest := b[i:]")},
		{"the examined bytes are converted to a string", "body-access rule", RunTransportProtocolGate,
			mut(`rest := b\[i:\]`, "rest := b[i:]\n\t\tlast := string(rest)\n\t\t_ = last"), mut(`rest := b\[i:\]`, "rest := b[i:]")},
		{"the first-line check takes a header", "body-access rule", RunTransportProtocolGate,
			mut(`checkFirstLine\(\) error \{`, "checkFirstLine(h http.Header) error {"), mut(`checkFirstLine\(\) error \{`, "checkFirstLine() error {")},

		// Constructor rule: one more call site of the constructor, in Open, and no third.
		{"a second constructor call inside Open", "constructor rule", RunTransportProtocolGate,
			mut(`err = newProtocolError\(st\.status, MediaNone, names\)`, "err = newProtocolError(st.status, MediaNone, names)\n\t\t\t\t_ = newProtocolError(0, MediaNone, nil)"),
			mut(`err = newProtocolError\(st\.status, MediaNone, names\)`, "err = newProtocolError(st.status, MediaNone, names)")},
		{"a constructor call in another method named Open", "constructor rule", RunTransportProtocolGate,
			app(trans, "func (s *Stream) Open() error { return newProtocolError(0, MediaNone, nil) }\n"), app(trans, "func (s *Stream) Opened() error { return nil }\n")},
		{"a constructor call in the first-line check", "constructor rule", RunTransportProtocolGate,
			mut(`rest := b\[i:\]`, "rest := b[i:]\n\t\t_ = newProtocolError(0, MediaNone, nil)"), mut(`rest := b\[i:\]`, "rest := b[i:]")},
		{"Open does not call the first-line check", "constructor rule", RunTransportProtocolGate,
			mut(`if err := st\.checkFirstLine\(\); err != nil \{`, "if err := error(nil); err != nil {"), mut(`if err := st\.checkFirstLine\(\); err != nil \{`, "if err := st.checkFirstLine(); err != nil {")},
	}
	for _, p := range plants {
		t.Run("planted: "+p.name, func(t *testing.T) {
			tportExpect(t, p.plant(t, files), p.gate, true, p.want)
		})
		t.Run("control: "+p.name, func(t *testing.T) {
			tportExpect(t, p.control(t, files), p.gate, false, "")
		})
	}
	// the names gate and this gate read the same directory
	if !strings.HasPrefix(tnDir, tpcDir) {
		t.Error("the names gate and this gate read different directories")
	}
}

// TestTransportProtocolGateCandidatePins pins three rules: the candidate decision,
// the examination window and the second constructor call site. Each is reachable
// on the real source by one planted edit and absent on the unedited source. (The
// full table of plants, with controls, is TestTransportProtocolGateOnRealSource.)
func TestTransportProtocolGateCandidatePins(t *testing.T) {
	files := tportRealSources(t, tpcDir)
	tportExpect(t, credCopyOf(files), RunTransportProtocolGate, false, "")
	for _, p := range []struct{ rule, re, repl string }{
		{"candidate rule", `case sc == http\.StatusOK && m == MediaNone:`, "case m == MediaNone:"},
		{"body-access rule", `const candidateWindow = 64`, "const candidateWindow = 65"},
		{"constructor rule", `err = newProtocolError\(st\.status, MediaNone, names\)`, "err = newProtocolError(st.status, MediaNone, names)\n\t\t\t\t_ = newProtocolError(0, MediaNone, nil)"},
	} {
		t.Run(p.rule, func(t *testing.T) {
			tportExpect(t, tportMutate(t, files, regexp.MustCompile(p.re), p.repl), RunTransportProtocolGate, true, p.rule)
		})
	}
}
