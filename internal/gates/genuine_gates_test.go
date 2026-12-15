package gates

import (
	"errors"
	"strings"
	"testing"
)

// Watched tokens are assembled at run time (the self-match rule in doc.go) so
// neither this file nor the planted trees it writes carry them whole in the
// source text.
var (
	spSig  = Join("signa", "ture")
	spSigD = Join("signa", "ture_delta")
	spRed  = Join("redacted_", "thinking")
	spEnc  = Join("encrypted_", "content")

	nmOllama  = Join("olla", "ma")
	nmChatGPT = Join("chat", "gpt")
)

const plantedMod = "module planted\n\ngo 1.22\n"

func capFirst(s string) string { return strings.ToUpper(s[:1]) + s[1:] }

func hitsContain(hs []Hit, file, sub string) bool {
	for _, h := range hs {
		if h.File == file && strings.Contains(h.Text, sub) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Reasoning wire spellings
// ---------------------------------------------------------------------------

// TestReasoningSpellingAllowlist, on the real tree: the four wire spellings
// appear in string literals and struct tags only in the allowlisted files, and
// the transitional set cannot outlive its matches.
func TestReasoningSpellingAllowlist(t *testing.T) {
	res, err := CheckReasoningSpellings(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range res.Violations {
		t.Errorf("reasoning spelling: %s", h)
	}
	for _, p := range res.UnusedInterim {
		t.Errorf("reasoning spelling: transitional entry %s no longer matches; drop the entry", p)
	}
	for _, p := range res.MissingPermanent {
		t.Errorf("reasoning spelling: permanent allowlist entry %s does not exist", p)
	}
}

func TestReasoningSpellingPlantedFailures(t *testing.T) {
	check := func(t *testing.T, files map[string]string) SpellingResult {
		t.Helper()
		files["go.mod"] = plantedMod
		res, err := CheckReasoningSpellings(writeTree(t, files))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	pkg := func(body string) string { return "package p\n\n" + body + "\n" }

	t.Run("each spelling as a whole literal outside the allowlist fails", func(t *testing.T) {
		for _, sp := range []string{spSig, spSigD, spRed, spEnc} {
			res := check(t, map[string]string{"internal/other/o.go": pkg("var v = \"" + sp + "\"")})
			if len(res.Violations) != 1 || !hitsContain(res.Violations, "internal/other/o.go", sp) {
				t.Errorf("want one violation for %q, got %+v", sp, res.Violations)
			}
		}
	})

	t.Run("a struct tag json name fails, with and without options", func(t *testing.T) {
		for _, tag := range []string{"`json:\"" + spSig + "\"`", "`json:\"" + spEnc + ",omitempty\"`"} {
			res := check(t, map[string]string{"internal/other/o.go": pkg("type T struct {\n\tV string " + tag + "\n}")})
			if len(res.Violations) != 1 {
				t.Errorf("want one violation for tag %s, got %+v", tag, res.Violations)
			}
		}
	})

	t.Run("a spelling embedded in a JSON fragment fails", func(t *testing.T) {
		res := check(t, map[string]string{"cmd/x/m.go": "package main\n\nvar v = `{\"type\":\"" + spRed + "\"}`\n\nfunc main() {}\n"})
		if len(res.Violations) != 1 {
			t.Errorf("want one violation, got %+v", res.Violations)
		}
	})

	t.Run("a map key and an index expression fail", func(t *testing.T) {
		res := check(t, map[string]string{"internal/other/o.go": pkg("func f(m map[string]any) { m[\"" + spSig + "\"] = 1 }")})
		if len(res.Violations) != 1 {
			t.Errorf("want one violation, got %+v", res.Violations)
		}
	})

	t.Run("allowlisted files, the chatgpt prefix and the interim set pass", func(t *testing.T) {
		files := map[string]string{}
		for _, e := range SpellingPermanent() {
			p := e.Path
			if strings.HasSuffix(p, "/") {
				p += "any.go"
			}
			files[p] = pkg("var v = \"" + spSig + "\"")
		}
		for _, e := range SpellingInterim() {
			files[e.Path] = pkg("var v = \"" + spRed + "\"")
		}
		res := check(t, files)
		if len(res.Violations) != 0 || len(res.UnusedInterim) != 0 {
			t.Errorf("want clean, got %+v", res)
		}
		if got := len(res.MissingPermanent); got != 0 {
			t.Errorf("planted tree creates every permanent file, missing %v", res.MissingPermanent)
		}
	})

	t.Run("the chatgpt prefix does not cover a sibling directory", func(t *testing.T) {
		res := check(t, map[string]string{"internal/upstream/chatgpt2/x.go": pkg("var v = \"" + spSig + "\"")})
		if len(res.Violations) != 1 {
			t.Errorf("want one violation, got %+v", res.Violations)
		}
	})

	t.Run("compound words, comments and test files do not match", func(t *testing.T) {
		res := check(t, map[string]string{
			"internal/other/o.go":      pkg("// " + spSig + " is never emitted here.\nvar a = \"thinking_" + spSig + "\"\nvar b = \"" + spSig + "s\"\nvar c = \"my" + spEnc + "\""),
			"internal/other/o_test.go": pkg("var v = \"" + spSig + "\""),
		})
		if len(res.Violations) != 0 {
			t.Errorf("want clean, got %+v", res.Violations)
		}
	})

	t.Run("an interim entry with no match left is reported", func(t *testing.T) {
		interim := SpellingInterim()
		if len(interim) == 0 {
			// The interim set is empty today: assert the empty path instead of
			// skipping, so a green run never hides an unexercised subtest. With
			// no interim entry, nothing can be reported unused.
			res := check(t, map[string]string{"internal/other/o.go": pkg("var v = 1")})
			if len(res.UnusedInterim) != 0 {
				t.Errorf("an empty interim set reported unused entries: %v", res.UnusedInterim)
			}
			return
		}
		res := check(t, map[string]string{interim[0].Path: pkg("var v = 1")})
		if len(res.UnusedInterim) != len(interim) {
			t.Errorf("want every interim entry reported unused, got %v", res.UnusedInterim)
		}
	})

	t.Run("a missing permanent file is reported", func(t *testing.T) {
		res := check(t, map[string]string{"internal/other/o.go": pkg("var v = 1")})
		if len(res.MissingPermanent) == 0 {
			t.Error("want missing permanent entries in an empty tree")
		}
	})
}

// ---------------------------------------------------------------------------
// Reasoning construction rule
// ---------------------------------------------------------------------------

// TestReasoningConstructionRule runs the construction rule on the real tree.
func TestReasoningConstructionRule(t *testing.T) {
	hits, err := CheckReasoningConstruction(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		t.Errorf("reasoning construction: %s", h)
	}
}

func TestReasoningConstructionPlantedFailures(t *testing.T) {
	const streamImport = "import \"planted/internal/stream\"\n"
	thinkingKind := Join("EvThinking", "Delta")
	material := Join("Reasoning", "Material")
	seal := Join("Sealed", "Material")

	run := func(t *testing.T, rel, src string) []Hit {
		t.Helper()
		files := map[string]string{
			"go.mod": plantedMod,
			// the definitions the construction rule guards, as the real stream package declares them
			"internal/stream/currency.go": "package stream\n\ntype EventType int\n\nconst " + thinkingKind + " EventType = 1\n\n" +
				"type Event struct {\n\tType EventType\n\tText string\n\tMaterial " + material + "\n}\n\n" +
				"type " + material + " struct {\n\tv  string\n\tok bool\n}\n\n" +
				"func " + seal + "(s string) " + material + " { return " + material + "{v: s, ok: true} }\n\n" +
				"func (m " + material + ") Encoded() string { return m.v }\n",
			"internal/stream/reader.go": "package stream\n\nfunc read(e Event) string {\n\tswitch e.Type {\n\tcase " + thinkingKind + ":\n\t\treturn e.Text\n\t}\n\tif e.Type == " + thinkingKind + " {\n\t\treturn e.Material.Encoded()\n\t}\n\treturn \"\"\n}\n",
			rel:                         src,
		}
		hits, err := CheckReasoningConstruction(writeTree(t, files))
		if err != nil {
			t.Fatal(err)
		}
		return hits
	}
	body := func(stmt string) string {
		return "package p\n\nimport \"fmt\"\n" + streamImport + "\nvar _ = fmt.Sprint\n\nfunc f(s string, r []byte) stream.Event {\n" + stmt + "}\n"
	}
	const dec = "internal/upstream/ollama/d.go"

	t.Run("definition and readers inside package stream are not hits", func(t *testing.T) {
		if hits := run(t, "internal/other/o.go", "package other\n"); len(hits) != 0 {
			t.Errorf("want clean, got %v", hits)
		}
	})

	t.Run("a decoder constructing from a decoded field is clean", func(t *testing.T) {
		src := body("\treturn stream.Event{Type: stream." + thinkingKind + ", Text: s, Material: stream." + seal + "(s)}\n")
		if hits := run(t, dec, src); len(hits) != 0 {
			t.Errorf("want clean, got %v", hits)
		}
	})

	t.Run("a reader of the kind outside a decoder is clean", func(t *testing.T) {
		src := "package p\n\nimport \"planted/internal/stream\"\n\nfunc f(e stream.Event, m stream." + material + ") bool {\n\t_ = m\n\treturn e.Type == stream." + thinkingKind + "\n}\n"
		if hits := run(t, "internal/other/o.go", src); len(hits) != 0 {
			t.Errorf("want clean, got %v", hits)
		}
	})

	sources := map[string]string{
		"a string literal":           "\treturn stream.Event{Type: stream." + thinkingKind + ", Text: \"made up\"}\n",
		"a fmt call":                 "\treturn stream.Event{Type: stream." + thinkingKind + ", Text: fmt.Sprintf(\"%s\", s)}\n",
		"a concatenation":            "\treturn stream.Event{Type: stream." + thinkingKind + ", Text: s + \"x\"}\n",
		"a parenthesised +":          "\treturn stream.Event{Type: stream." + thinkingKind + ", Text: (s + s)}\n",
		"a string(...) of a literal": "\treturn stream.Event{Type: stream." + thinkingKind + ", Text: string(\"x\")}\n",
	}
	for what, stmt := range sources {
		t.Run("a decoder event text from "+what+" fails", func(t *testing.T) {
			hits := run(t, dec, body(stmt))
			if len(hits) != 1 || !strings.Contains(hits[0].Text, "built from") {
				t.Errorf("want one built-from hit, got %v", hits)
			}
		})
	}

	t.Run("a decoder event text from a constant fails", func(t *testing.T) {
		src := "package p\n\nimport \"planted/internal/stream\"\n\nconst c = \"x\"\n\nfunc f() stream.Event {\n\treturn stream.Event{Type: stream." + thinkingKind + ", Text: c}\n}\n"
		if hits := run(t, dec, src); len(hits) != 1 || !strings.Contains(hits[0].Text, "a constant") {
			t.Errorf("want one constant hit, got %v", hits)
		}
	})

	t.Run("sealed material from a literal, fmt call or concatenation fails in the seal package", func(t *testing.T) {
		for _, arg := range []string{"\"lit\"", "fmt.Sprint(s)", "s + \"x\""} {
			src := "package seal\n\nimport \"fmt\"\nimport \"planted/internal/stream\"\n\nvar _ = fmt.Sprint\n\nfunc f(s string) stream." + material + " {\n\treturn stream." + seal + "(" + arg + ")\n}\n"
			hits := run(t, "internal/upstream/chatgpt/seal/s.go", src)
			if len(hits) != 1 || !strings.Contains(hits[0].Text, "built from") {
				t.Errorf("arg %s: want one built-from hit, got %v", arg, hits)
			}
		}
	})

	t.Run("sealed material from a variable passes in the seal package", func(t *testing.T) {
		src := "package seal\n\nimport \"planted/internal/stream\"\n\nfunc f(s string) stream." + material + " {\n\treturn stream." + seal + "(s)\n}\n"
		if hits := run(t, "internal/upstream/chatgpt/seal/s.go", src); len(hits) != 0 {
			t.Errorf("want clean, got %v", hits)
		}
	})

	t.Run("construction in a non-decoder package fails", func(t *testing.T) {
		cases := map[string]string{
			"event literal":    "\treturn stream.Event{Type: stream." + thinkingKind + ", Text: s}\n",
			"kind assignment":  "\tvar e stream.Event\n\te.Type = stream." + thinkingKind + "\n\treturn e\n",
			"sealed call":      "\t_ = stream." + seal + "(s)\n\treturn stream.Event{}\n",
			"material literal": "\t_ = stream." + material + "{}\n\treturn stream.Event{}\n",
		}
		for name, stmt := range cases {
			hits := run(t, "internal/server/s.go", body(stmt))
			if len(hits) != 1 || !strings.Contains(hits[0].Text, "outside") {
				t.Errorf("%s: want one outside-the-decoders hit, got %v", name, hits)
			}
		}
	})

	t.Run("a construction inside package stream other than the definition fails", func(t *testing.T) {
		src := "package stream\n\nfunc g(s string) Event { return Event{Type: " + thinkingKind + ", Text: s} }\n"
		if hits := run(t, "internal/stream/extra.go", src); len(hits) != 1 {
			t.Errorf("want one hit, got %v", hits)
		}
	})

	t.Run("an aliased stream import is resolved", func(t *testing.T) {
		src := "package p\n\nimport st \"planted/internal/stream\"\n\nfunc f(s string) st.Event {\n\treturn st.Event{Type: st." + thinkingKind + ", Text: s}\n}\n"
		if hits := run(t, "internal/server/s.go", src); len(hits) != 1 {
			t.Errorf("want one hit, got %v", hits)
		}
	})

	t.Run("a sibling of an allowed directory is not allowed", func(t *testing.T) {
		src := body("\treturn stream.Event{Type: stream." + thinkingKind + ", Text: s}\n")
		if hits := run(t, "internal/upstream/ollamax/d.go", src); len(hits) != 1 {
			t.Errorf("want one hit, got %v", hits)
		}
	})

	t.Run("test files are exempt", func(t *testing.T) {
		src := body("\treturn stream.Event{Type: stream." + thinkingKind + ", Text: \"x\"}\n")
		if hits := run(t, "internal/server/s_test.go", src); len(hits) != 0 {
			t.Errorf("want clean, got %v", hits)
		}
	})
}

// ---------------------------------------------------------------------------
// Server isolation
// ---------------------------------------------------------------------------

// TestServerNamesNoAdapter runs on the real tree, in two checks: the
// server's non-test dependency closure holds no adapter package, and its source
// names no adapter beyond the two route-kind selectors.
func TestServerNamesNoAdapter(t *testing.T) {
	root := repoRoot(t)
	t.Run("go list deps hold no adapter", func(t *testing.T) {
		adapters, err := ServerAdapterDeps(root)
		if errors.Is(err, ErrNoGoTool) {
			t.Skip("go tool not available: dependency half of the server isolation check not run")
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range adapters {
			t.Errorf("internal/server depends on adapter package %s", a)
		}
	})
	t.Run("source names no adapter", func(t *testing.T) {
		hits, err := CheckServerNames(root)
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range hits {
			t.Errorf("server names: %s", h)
		}
	})
}

func TestServerNamesNoAdapterPlantedFailures(t *testing.T) {
	upstreamPkg := "package upstream\n\ntype Kind int\n\nconst (\n\tKind" + Join("Olla", "ma") + " Kind = iota\n\tKind" + Join("Chat", "GPT") + "\n)\n"
	tree := func(t *testing.T, server string, extra map[string]string) string {
		files := map[string]string{
			"go.mod":                 plantedMod,
			"internal/upstream/u.go": upstreamPkg,
			"internal/upstream/" + nmOllama + "/a.go":       "package " + nmOllama + "\n",
			"internal/upstream/" + nmChatGPT + "/seal/a.go": "package seal\n",
			"internal/server/s.go":                          server,
		}
		for k, v := range extra {
			files[k] = v
		}
		return writeTree(t, files)
	}
	srv := func(body string) string {
		return "package server\n\nimport \"planted/internal/upstream\"\n\nvar _ = upstream.Kind(0)\n\n" + body + "\n"
	}

	t.Run("the two route-kind selectors are the only allowed names", func(t *testing.T) {
		root := tree(t, srv("var a = upstream.Kind"+Join("Olla", "ma")+"\nvar b = upstream.Kind"+Join("Chat", "GPT")+"\n"), nil)
		hits, err := CheckServerNames(root)
		if err != nil || len(hits) != 0 {
			t.Fatalf("want clean, got %v %v", hits, err)
		}
		if deps, err := ServerAdapterDeps(root); err != nil && !errors.Is(err, ErrNoGoTool) {
			t.Fatal(err)
		} else if len(deps) != 0 {
			t.Errorf("want no adapter deps, got %v", deps)
		}
	})

	t.Run("names fail in any case and in any position", func(t *testing.T) {
		cases := map[string]string{
			"identifier":          "var " + strings.ToUpper(nmOllama) + "Client int\n",
			"function name":       "func use" + capFirst(nmChatGPT) + "() {}\n",
			"string literal":      "var s = \"" + strings.ToUpper(nmChatGPT) + " ok\"\n",
			"raw string literal":  "var s = `x " + nmChatGPT + "`\n",
			"struct field":        "type T struct{ " + capFirst(nmOllama) + " int }\n",
			"selector on another": "var x = struct{ " + capFirst(nmChatGPT) + "Mode int }{}\n",
			"other upstream sel":  "var x = upstream." + Join("Is", capFirst(nmOllama)) + "\n",
		}
		for name, body := range cases {
			hits, err := CheckServerNames(tree(t, srv(body), nil))
			if err != nil {
				t.Fatal(err)
			}
			if len(hits) == 0 {
				t.Errorf("%s: want at least one hit", name)
			}
		}
	})

	t.Run("an adapter import path and an import alias fail", func(t *testing.T) {
		src := "package server\n\nimport (\n\t" + nmChatGPT + " \"planted/internal/upstream/" + nmChatGPT + "/seal\"\n)\n\nvar _ = " + nmChatGPT + "." + "X\n"
		hits, err := CheckServerNames(tree(t, src, nil))
		if err != nil {
			t.Fatal(err)
		}
		if !hitsContain(hits, "internal/server/s.go", "import path") || !hitsContain(hits, "internal/server/s.go", "identifier "+nmChatGPT) {
			t.Errorf("want import path and alias hits, got %v", hits)
		}
	})

	t.Run("subdirectories of the server are checked", func(t *testing.T) {
		root := tree(t, srv(""), map[string]string{"internal/server/sub/x.go": "package sub\n\nvar " + nmChatGPT + " = 1\n"})
		hits, _ := CheckServerNames(root)
		if !hitsContain(hits, "internal/server/sub/x.go", "identifier") {
			t.Errorf("want a sub-package hit, got %v", hits)
		}
	})

	t.Run("comments and test files are not checked", func(t *testing.T) {
		root := tree(t, srv("// talks about "+nmOllama+" and "+nmChatGPT+" in prose only\n"), map[string]string{
			"internal/server/s_test.go": "package server\n\nvar " + nmChatGPT + "Fixture = 1\n",
		})
		hits, err := CheckServerNames(root)
		if err != nil || len(hits) != 0 {
			t.Errorf("want clean, got %v %v", hits, err)
		}
	})

	t.Run("an adapter package in the dependency closure fails", func(t *testing.T) {
		for _, imp := range []string{"planted/internal/upstream/" + nmOllama, "planted/internal/upstream/" + nmChatGPT + "/seal"} {
			src := "package server\n\nimport _ \"" + imp + "\"\n"
			deps, err := ServerAdapterDeps(tree(t, src, nil))
			if errors.Is(err, ErrNoGoTool) {
				t.Skip("go tool not available")
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(deps) != 1 || deps[0] != imp {
				t.Errorf("import %s: want it reported, got %v", imp, deps)
			}
		}
	})

	t.Run("a transitive adapter dependency fails", func(t *testing.T) {
		root := tree(t, "package server\n\nimport _ \"planted/internal/glue\"\n", map[string]string{
			"internal/glue/g.go": "package glue\n\nimport _ \"planted/internal/upstream/" + nmOllama + "\"\n",
		})
		deps, err := ServerAdapterDeps(root)
		if errors.Is(err, ErrNoGoTool) {
			t.Skip("go tool not available")
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(deps) != 1 {
			t.Errorf("want the transitive adapter reported, got %v", deps)
		}
	})
}

// ---------------------------------------------------------------------------
// Two implementations
// ---------------------------------------------------------------------------

// TestTwoImplementations runs on the real tree: no third type has the upstream
// shape, the Ollama adapter exists, and upstream declares exactly two route
// kinds.
func TestTwoImplementations(t *testing.T) {
	rep, err := CheckTwoImplementations(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range rep.Violations {
		t.Errorf("two implementations: %s", v)
	}
	t.Logf("implementers: %v; kinds: %v", rep.Implementers, rep.Kinds)
}

func TestTwoImplementationsPlantedFailures(t *testing.T) {
	seam := func(kinds ...string) string {
		s := "package upstream\n\ntype Kind uint8\n\nconst (\n\tKindInvalid Kind = iota\n"
		for _, k := range kinds {
			s += "\t" + k + "\n"
		}
		s += ")\n\nfunc Kinds() []Kind { return []Kind{"
		s += strings.Join(kinds, ", ")
		return s + "} }\n"
	}
	impl := func(pkg, typ string, ptr bool) string {
		r := typ
		if ptr {
			r = "*" + typ
		}
		return "package " + pkg + "\n\ntype " + typ + " struct{}\n\nfunc (a " + r + ") Kind() int { return 0 }\n" +
			"func (a " + r + ") Open() error { return nil }\n" +
			"func (a " + r + ") Capabilities() int { return 0 }\n"
	}
	two := seam("KindOne", "KindTwo")
	base := func() map[string]string {
		return map[string]string{
			"go.mod":                        plantedMod,
			"internal/upstream/seam.go":     two,
			"internal/upstream/ollama/a.go": impl("ollama", "Adapter", true),
		}
	}
	run := func(t *testing.T, files map[string]string) TwoImplReport {
		t.Helper()
		rep, err := CheckTwoImplementations(writeTree(t, files))
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	has := func(rep TwoImplReport, sub string) bool {
		for _, v := range rep.Violations {
			if strings.Contains(v, sub) {
				return true
			}
		}
		return false
	}

	t.Run("the ollama adapter alone passes today", func(t *testing.T) {
		if rep := run(t, base()); !rep.OK() {
			t.Errorf("want clean, got %v", rep.Violations)
		}
	})

	t.Run("the ollama adapter plus any chatgpt-directory type passes", func(t *testing.T) {
		f := base()
		f["internal/upstream/chatgpt/a.go"] = impl("chatgpt", "Adapter", false)
		f["internal/upstream/chatgpt/seal/b.go"] = impl("seal", "Other", true)
		if rep := run(t, f); !rep.OK() {
			t.Errorf("want clean, got %v", rep.Violations)
		}
	})

	t.Run("a third implementation elsewhere fails", func(t *testing.T) {
		f := base()
		f["internal/server/fake.go"] = impl("server", "Fake", true)
		rep := run(t, f)
		if !has(rep, "internal/server.Fake") {
			t.Errorf("want the third type named, got %v", rep.Violations)
		}
	})

	t.Run("a second type in the ollama directory fails", func(t *testing.T) {
		f := base()
		f["internal/upstream/ollama/b.go"] = impl("ollama", "Shadow", false)
		if rep := run(t, f); !has(rep, "ollama.Shadow") {
			t.Errorf("want the extra type named, got %v", rep.Violations)
		}
	})

	t.Run("a type outside cmd and internal-adapter dirs under cmd fails", func(t *testing.T) {
		f := base()
		f["cmd/x/m.go"] = impl("main", "Impl", false)
		if rep := run(t, f); !has(rep, "cmd/x.Impl") {
			t.Errorf("want the cmd type named, got %v", rep.Violations)
		}
	})

	t.Run("methods split across files and a value receiver still count", func(t *testing.T) {
		f := base()
		f["internal/other/a.go"] = "package other\n\ntype T struct{}\n\nfunc (T) Kind() int { return 0 }\n"
		f["internal/other/b.go"] = "package other\n\nfunc (T) Open() error { return nil }\nfunc (T) Capabilities() int { return 0 }\n"
		if rep := run(t, f); !has(rep, "internal/other.T") {
			t.Errorf("want the split type named, got %v", rep.Violations)
		}
	})

	t.Run("a type with only some of the three methods is not an implementation", func(t *testing.T) {
		f := base()
		f["internal/other/a.go"] = "package other\n\ntype T struct{}\n\nfunc (T) Kind() int { return 0 }\nfunc (T) Open() error { return nil }\n"
		if rep := run(t, f); !rep.OK() {
			t.Errorf("want clean, got %v", rep.Violations)
		}
	})

	t.Run("test-only fakes are exempt", func(t *testing.T) {
		f := base()
		f["internal/server/fake_test.go"] = impl("server", "Fake", true)
		if rep := run(t, f); !rep.OK() {
			t.Errorf("want clean, got %v", rep.Violations)
		}
	})

	t.Run("a missing ollama adapter fails", func(t *testing.T) {
		f := base()
		delete(f, "internal/upstream/ollama/a.go")
		f["internal/upstream/ollama/doc.go"] = "package ollama\n"
		if rep := run(t, f); !has(rep, "not present") {
			t.Errorf("want a missing-adapter violation, got %v", rep.Violations)
		}
	})

	t.Run("a third Kind value fails", func(t *testing.T) {
		f := base()
		f["internal/upstream/seam.go"] = seam("KindOne", "KindTwo", "KindThree")
		if rep := run(t, f); !has(rep, "3 route kinds") {
			t.Errorf("want a kind-count violation, got %v", rep.Violations)
		}
	})

	t.Run("a single Kind value fails", func(t *testing.T) {
		f := base()
		f["internal/upstream/seam.go"] = seam("KindOne")
		if rep := run(t, f); !has(rep, "1 route kinds") {
			t.Errorf("want a kind-count violation, got %v", rep.Violations)
		}
	})

	t.Run("a Kinds list out of step with the constants fails", func(t *testing.T) {
		f := base()
		f["internal/upstream/seam.go"] = strings.Replace(two, "KindOne, KindTwo}", "KindOne}", 1)
		if rep := run(t, f); !has(rep, "Kinds() lists 1") {
			t.Errorf("want a Kinds mismatch violation, got %v", rep.Violations)
		}
	})

	t.Run("constants of another type are not route kinds", func(t *testing.T) {
		f := base()
		f["internal/upstream/seam.go"] = two + "\ntype Via uint8\n\nconst (\n\tViaAlias Via = iota + 1\n\tViaNative\n)\n"
		if rep := run(t, f); !rep.OK() {
			t.Errorf("want clean, got %v", rep.Violations)
		}
	})

	t.Run("a missing seam file is an error, not a pass", func(t *testing.T) {
		f := base()
		delete(f, "internal/upstream/seam.go")
		f["internal/upstream/other.go"] = "package upstream\n"
		if _, err := CheckTwoImplementations(writeTree(t, f)); err == nil {
			t.Error("want an error for the missing seam file")
		}
	})
}
