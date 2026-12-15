package gates

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// credPlanted adds a go.mod to a file set for writeTree.
func credPlanted(files map[string]string) map[string]string {
	if _, ok := files["go.mod"]; !ok {
		files["go.mod"] = "module credPlanted\n"
	}
	return files
}

func credSrc(body string) string {
	return "package p\n\nimport \"net/http\"\n\nvar _ http.Header\n\nfunc f(r *http.Request, h http.Header) {\n" + body + "}\n"
}

const (
	credPathOther = "internal/upstream/other/o.go"
	credPathStore = credCodexstoreDir + "s.go"
)

func credCountViolations(t *testing.T, tree map[string]string, run func(string) ([]Hit, error)) []Hit {
	t.Helper()
	hits, err := run(writeTree(t, credPlanted(tree)))
	if err != nil {
		t.Fatal(err)
	}
	return CredentialViolations(hits)
}

func TestInboundCredentialGate(t *testing.T) {
	t.Run("repo tree has no violation", func(t *testing.T) {
		hits, err := RunInboundCredentialGate(repoRoot(t))
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range CredentialViolations(hits) {
			t.Errorf("violation: %s", h)
		}
		names := map[string]bool{}
		for _, e := range inboundAllowlist {
			names[e.name] = true
		}
		for _, h := range hits {
			if h.Allowance != "" && !names[h.Allowance] {
				t.Errorf("allowance %q is not one of the pinned entries: %s", h.Allowance, h)
			}
		}
	})

	a, x, c, b := Join("Author", "ization"), Join("x-api", "-key"), Join("Coo", "kie"), Join("Basic", "Auth")
	account := Join("ChatGPT-", "Account-ID")
	violations := map[string]string{
		"Get":                 "\t_ = r.Header.Get(\"" + a + "\")\n",
		"index":               "\t_ = r.Header[\"" + a + "\"]\n",
		"Values":              "\t_ = r.Header.Values(\"" + x + "\")\n",
		"BasicAuth":           "\t_, _, _ = r." + b + "()\n",
		"Cookie selector":     "\t_, _ = r." + c + "(\"s\")\n",
		"Cookies selector":    "\t_ = r." + Join("Coo", "kies") + "()\n",
		"upper case":          "\t_ = r.Header.Get(\"" + strings.ToUpper(a) + "\")\n",
		"const decl":          "\tconst k = \"" + a + "\"\n\t_ = k\n",
		"proxy header":        "\t_ = h.Get(\"" + Join("Proxy-", "Authorization") + "\")\n",
		"cookie header":       "\t_ = h.Get(\"" + c + "\")\n",
		"account header":      "\t_ = h.Get(\"" + account + "\")\n",
		"account header Set":  "\th.Set(\"" + account + "\", \"v\")\n",
		"Set of the cred":     "\th.Set(\"" + a + "\", \"v\")\n",
		"second arg of Set":   "\th.Set(\"v\", \"" + a + "\")\n",
		"Del":                 "\th.Del(\"" + a + "\")\n",
		"Add":                 "\th.Add(\"" + a + "\", \"v\")\n",
		"Set through a const": "\tconst k = \"" + a + "\"\n\th.Set(k, \"v\")\n",
		"Del x-api-key":       "\th.Del(\"" + x + "\")\n",
		"folded Del":          "\th.Del(\"" + a[:6] + "\" + \"" + a[6:] + "\")\n",
		"delete builtin":      "\tdelete(h, \"" + a + "\")\n",
		"delete builtin key":  "\tdelete(r.Header, \"" + x + "\")\n",
		"helper call":         "\tstrip(h, \"" + a + "\")\n",
		"folded two parts":    "\t_ = r.Header.Get(\"" + a[:6] + "\" + \"" + a[6:] + "\")\n",
		"folded three parts":  "\t_ = r.Header.Get(\"" + a[:2] + "\" + \"" + a[2:7] + "\" + \"" + a[7:] + "\")\n",
		"folded in parens":    "\t_ = r.Header.Get((\"" + a[:6] + "\" + \"" + a[6:] + "\"))\n",
		"folded index":        "\t_ = r.Header[\"" + x[:5] + "\" + \"" + x[5:] + "\"]\n",
		"folded account":      "\t_ = h.Get(\"" + account[:8] + "\" + \"" + account[8:] + "\")\n",
		"folded const":        "\tconst k = \"" + a[:6] + "\" + \"" + a[6:] + "\"\n\t_ = k\n",
		"folded upper case":   "\t_ = r.Header.Get(\"" + strings.ToUpper(a[:6]) + "\" + \"" + a[6:] + "\")\n",
	}
	for name, body := range violations {
		t.Run("violation in a non-allowed file: "+name, func(t *testing.T) {
			if got := credCountViolations(t, map[string]string{credPathOther: credSrc(body)}, RunInboundCredentialGate); len(got) == 0 {
				t.Errorf("not flagged: %s", body)
			}
		})
	}
	t.Run("the same constructs pass in the allowed places", func(t *testing.T) {
		for name, body := range violations {
			for _, p := range []string{"internal/auth/a.go", "internal/observability/redact_x.go"} {
				if got := credCountViolations(t, map[string]string{p: credSrc(body)}, RunInboundCredentialGate); len(got) != 0 {
					t.Errorf("%s in %s flagged: %v", name, p, got)
				}
			}
		}
	})
	t.Run("observability outside redact*.go is not allowed", func(t *testing.T) {
		if got := credCountViolations(t, map[string]string{"internal/observability/other.go": credSrc(violations["Get"])}, RunInboundCredentialGate); len(got) == 0 {
			t.Error("not flagged")
		}
	})
	t.Run("codexstore: only the first argument of Set", func(t *testing.T) {
		ok := "\th.Set(\"" + a + "\", \"v\")\n\th.Set(\"" + account + "\", \"v\")\n"
		if got := credCountViolations(t, map[string]string{credPathStore: credSrc(ok)}, RunInboundCredentialGate); len(got) != 0 {
			t.Errorf("Set flagged: %v", got)
		}
		folded := "\th.Set(\"" + a[:6] + "\" + \"" + a[6:] + "\", \"v\")\n\th.Set((\"" + account[:8] + "\" + \"" + account[8:] + "\"), \"v\")\n"
		if got := credCountViolations(t, map[string]string{credPathStore: credSrc(folded)}, RunInboundCredentialGate); len(got) != 0 {
			t.Errorf("a folded Set first argument flagged: %v", got)
		}
		for _, name := range []string{"Get", "index", "Values", "BasicAuth", "Cookie selector", "second arg of Set", "Del", "Add", "const decl", "Set through a const", "account header", "folded two parts", "folded three parts", "folded in parens", "folded index", "folded const", "Del x-api-key", "folded Del", "delete builtin", "delete builtin key", "helper call"} {
			if got := credCountViolations(t, map[string]string{credPathStore: credSrc(violations[name])}, RunInboundCredentialGate); len(got) == 0 {
				t.Errorf("codexstore %s not flagged", name)
			}
		}
	})
	t.Run("comments and test files are ignored", func(t *testing.T) {
		tree := map[string]string{
			credPathOther:                 credSrc("\t// mentions " + a + " and " + x + " and " + b + "\n"),
			"internal/upstream/o_test.go": credSrc(violations["Get"] + violations["BasicAuth"]),
		}
		if got := credCountViolations(t, tree, RunInboundCredentialGate); len(got) != 0 {
			t.Errorf("flagged: %v", got)
		}
	})
	t.Run("the tooling package is out of scope", func(t *testing.T) {
		if got := credCountViolations(t, map[string]string{"internal/gates/g.go": credSrc(violations["Get"])}, RunInboundCredentialGate); len(got) != 0 {
			t.Errorf("flagged: %v", got)
		}
	})
	t.Run("inbound credential: the strip is a call into internal/auth, never a name", func(t *testing.T) {
		for _, body := range []string{
			"\tauth.StripClientCredentials(r.Header)\n",
			"\th.Del(\"X-Request-Id\")\n",
			"\th.Del(\"" + a + "-extra\")\n", // a longer word starting with the credential name
			"\th.Del(\"" + x + "-extra\")\n",
		} {
			for _, p := range []string{credPathOther, credPathStore} {
				if got := credCountViolations(t, map[string]string{p: credSrc(body)}, RunInboundCredentialGate); len(got) != 0 {
					t.Errorf("control flagged in %s: %s -> %v", p, body, got)
				}
			}
		}
	})
	t.Run("inbound credential: the Get, Del, Set re-introduction sequence", func(t *testing.T) {
		seq := "\tv := h.Get(\"" + a + "\")\n\th.Del(\"" + a + "\")\n\th.Set(\"" + a + "\", v)\n"
		if got := credCountViolations(t, map[string]string{credPathOther: credSrc(seq)}, RunInboundCredentialGate); len(got) < 3 {
			t.Errorf("outside the allowed places want at least 3 violations, got %d: %v", len(got), got)
		}
		// In codexstore only the Set first argument is allowed: exactly Get and Del are hits.
		got := credCountViolations(t, map[string]string{credPathStore: credSrc(seq)}, RunInboundCredentialGate)
		if len(got) != 2 {
			t.Errorf("in codexstore want exactly 2 violations (Get, Del), got %d: %v", len(got), got)
		}
		// Control: the same sequence is not flagged in internal/auth.
		if got := credCountViolations(t, map[string]string{"internal/auth/a.go": credSrc(seq)}, RunInboundCredentialGate); len(got) != 0 {
			t.Errorf("internal/auth flagged: %v", got)
		}
	})
	t.Run("controls: constants that do not fold to a credential name", func(t *testing.T) {
		for _, body := range []string{
			"\t_ = r.Header.Get(\"X-Req\" + \"uest-Id\")\n",
			"\t_ = r.Header.Get(\"" + a[:6] + "\")\n",   // half a name is not a name
			"\t_ = r.Header.Get(\"" + a + "-extra\")\n", // a longer word is not the name
			"\t_ = r.Header.Get(\"x\" + \"" + a + "\")\n",
		} {
			if got := credCountViolations(t, map[string]string{credPathOther: credSrc(body)}, RunInboundCredentialGate); len(got) != 0 {
				t.Errorf("control flagged: %s -> %v", body, got)
			}
		}
	})
}

// TestInboundGateCoversEveryShippedDirectory: the gate reads every shipped
// directory, not only the one the planted cases above happen to use. A mutant
// that skips a directory (internal/server, internal/upstream/ollama, cmd, ...)
// must fail here, because the real tree is clean and would hide the skip.
func TestInboundGateCoversEveryShippedDirectory(t *testing.T) {
	a := Join("Author", "ization")
	body := credSrc("\t_ = r.Header.Get(\"" + a + "\")\n")
	for _, rel := range []string{
		"cmd/gateway/zz_plant.go",
		"internal/server/zz_plant.go",
		"internal/batches/zz_plant.go",
		"internal/upstream/zz_plant.go",
		"internal/upstream/ollama/zz_plant.go",
		"internal/upstream/chatgpt/zz_plant.go",
		"internal/upstream/chatgpt/transport/zz_plant.go",
		"internal/observability/zz_plant.go", // beside redact*.go, but not one of them
		"internal/translate/zz_plant.go",
		"internal/stream/zz_plant.go",
	} {
		t.Run(rel, func(t *testing.T) {
			got := credCountViolations(t, map[string]string{rel: body}, RunInboundCredentialGate)
			if len(got) != 1 || got[0].File != rel {
				t.Errorf("a planted violation in %s must be reported once, got %v", rel, got)
			}
		})
	}
	// Control: the same body in the three allowed places is not a violation.
	for _, rel := range []string{"internal/auth/zz_plant.go", "internal/observability/redact_zz.go"} {
		if got := credCountViolations(t, map[string]string{rel: body}, RunInboundCredentialGate); len(got) != 0 {
			t.Errorf("%s flagged: %v", rel, got)
		}
	}
	// The planted trees above hold nothing else, so a missing report cannot be
	// explained by an empty population: the same tree with a second file is scanned.
	two := map[string]string{"internal/server/zz_plant.go": body, "internal/server/zz_ok.go": credSrc("")}
	if got := credCountViolations(t, two, RunInboundCredentialGate); len(got) != 1 {
		t.Errorf("want one violation in a two-file directory, got %v", got)
	}
}

// The allowlist is exactly the three pinned entries, in no other shape, and no
// entry may name files that are not there.
func TestInboundAllowlistIsExactlyThePinnedThree(t *testing.T) {
	var got []string
	for _, e := range inboundAllowlist {
		got = append(got, e.name)
	}
	want := []string{"internal/auth", "internal/observability/redact*.go", "codexstore: first argument of Set"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("allowlist = %q, want exactly %q", got, want)
	}
	// Each entry matches what it names and nothing broader.
	match := func(i int, rel string) bool { return inboundAllowlist[i].match(rel) }
	for rel, wantEntry := range map[string]int{
		"internal/auth/a.go": 0, "internal/auth/sub/b.go": 0,
		"internal/observability/redact.go": 1, "internal/observability/redact_value.go": 1,
		credPathStore: 2,
	} {
		for i := range inboundAllowlist {
			if match(i, rel) != (i == wantEntry) {
				t.Errorf("%s: entry %d match = %v", rel, i, match(i, rel))
			}
		}
	}
	for _, rel := range []string{"internal/authx/a.go", "internal/observability/other.go", "internal/observability/sub/redact.go", "internal/server/middleware.go", "internal/upstream/client.go", "cmd/gateway/main.go"} {
		for i := range inboundAllowlist {
			if match(i, rel) {
				t.Errorf("%s must match no entry, matched %d", rel, i)
			}
		}
	}
}

// A stale entry is loud: an allowlist entry that matches no file fails.
func TestInboundAllowlistHasNoStaleEntry(t *testing.T) {
	stale, err := StaleInboundAllowances(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(stale) != 0 {
		t.Errorf("allowlist entries that match no file: %q (delete the entry with its files)", stale)
	}
	// Planted: a tree that lacks one entry's files reports exactly that entry.
	full := map[string]string{
		"internal/auth/a.go":               "package a\n",
		"internal/observability/redact.go": "package o\n",
		credPathStore:                      "package c\n",
	}
	for drop, name := range map[string]string{
		"internal/auth/a.go": "internal/auth", "internal/observability/redact.go": "internal/observability/redact*.go",
		credPathStore: "codexstore: first argument of Set",
	} {
		tree := credCopyOf(full)
		delete(tree, drop)
		got, err := StaleInboundAllowances(writeTree(t, credPlanted(tree)))
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0] != name {
			t.Errorf("without %s: stale = %q, want [%q]", drop, got, name)
		}
	}
	// Control: the full tree has none; a test file or a file elsewhere does not count.
	if got, _ := StaleInboundAllowances(writeTree(t, credPlanted(credCopyOf(full)))); len(got) != 0 {
		t.Errorf("full tree: stale = %q", got)
	}
	tree := credCopyOf(full)
	delete(tree, "internal/auth/a.go")
	tree["internal/auth/a_test.go"] = "package a\n"
	tree["internal/other/a.go"] = "package a\n"
	if got, _ := StaleInboundAllowances(writeTree(t, credPlanted(tree))); len(got) != 1 {
		t.Errorf("a test file or another directory must not keep an entry alive: %q", got)
	}
}

// The gate must also bite on the real codexstore source: mutate a copy.
func TestInboundCredentialGateOnRealCodexstoreSource(t *testing.T) {
	files := credRealSources(t, repoRoot(t))
	if len(files) == 0 {
		t.Fatal("no codexstore source found")
	}
	if clean := credCountViolations(t, credCopyOf(files), RunInboundCredentialGate); len(clean) != 0 {
		t.Fatalf("the real source is flagged: %v", clean)
	}
	name := Join("Author", "ization")
	mut := credCopyOf(files)
	changed := false
	for p, s := range mut {
		if strings.Contains(s, `.Set("`+name+`"`) {
			mut[p] = strings.Replace(s, `.Set("`+name+`"`, `.Get("`+name+`"`, 1)
			changed = true
		}
	}
	if !changed {
		t.Fatal("the authorizer's Set was not found in the real source")
	}
	if got := credCountViolations(t, mut, RunInboundCredentialGate); len(got) == 0 {
		t.Error("a Get of the credential header in codexstore was not flagged")
	}
}

func credRealSources(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	dir := filepath.Join(root, filepath.FromSlash(credCodexstoreDir))
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[credCodexstoreDir+e.Name()] = string(b)
	}
	return out
}

func credCopyOf(m map[string]string) map[string]string {
	c := make(map[string]string, len(m))
	for k, v := range m {
		c[k] = v
	}
	return c
}

func TestOpenAIKeyGate(t *testing.T) {
	name := credAPIKeyName()
	t.Run("repo tree", func(t *testing.T) {
		hits, err := RunOpenAIKeyGate(repoRoot(t))
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range CredentialViolations(hits) {
			t.Errorf("violation: %s", h)
		}
	})
	plant := map[string]string{
		"getenv":     "\t_ = os.Getenv(\"" + name + "\")\n",
		"lookup":     "\t_, _ = os.LookupEnv(\"" + name + "\")\n",
		"const":      "\tconst k = \"" + name + "\"\n\t_ = k\n",
		"split":      "\t_ = os.Getenv(\"" + name[:7] + "\" + \"" + name[7:] + "\")\n",
		"embedded":   "\t_ = \"export " + name + "=\"\n",
		"three-part": "\t_ = os.Getenv(\"" + name[:3] + "\" + \"" + name[3:9] + "\" + \"" + name[9:] + "\")\n",
	}
	body := func(b string) string { return "package p\n\nimport \"os\"\n\nfunc f() {\n" + b + "}\n" }
	for k, b := range plant {
		t.Run("flagged: "+k, func(t *testing.T) {
			if got := credCountViolations(t, map[string]string{"cmd/x/m.go": body(b)}, RunOpenAIKeyGate); len(got) == 0 {
				t.Error("not flagged")
			}
			if got := credCountViolations(t, map[string]string{credPathStore: body(b)}, RunOpenAIKeyGate); len(got) == 0 {
				t.Error("not flagged in codexstore (only a struct tag is allowed there)")
			}
		})
	}
	t.Run("a struct tag in codexstore is allowed, elsewhere it is not", func(t *testing.T) {
		tag := "package p\n\ntype s struct {\n\tK string `json:\"" + name + "\"`\n}\n"
		if got := credCountViolations(t, map[string]string{credPathStore: tag}, RunOpenAIKeyGate); len(got) != 0 {
			t.Errorf("flagged: %v", got)
		}
		if got := credCountViolations(t, map[string]string{credPathOther: tag}, RunOpenAIKeyGate); len(got) == 0 {
			t.Error("a tag outside codexstore was not flagged")
		}
	})
	t.Run("comments, test files and the tooling package are ignored", func(t *testing.T) {
		tree := map[string]string{
			"cmd/x/m.go":          body("\t// reads " + name + "\n"),
			"cmd/x/m_test.go":     body(plant["getenv"]),
			"internal/gates/g.go": body(plant["getenv"]),
		}
		if got := credCountViolations(t, tree, RunOpenAIKeyGate); len(got) != 0 {
			t.Errorf("flagged: %v", got)
		}
	})
}

func TestCodexLiteralGate(t *testing.T) {
	t.Run("repo tree", func(t *testing.T) {
		hits, err := RunCodexLiteralGate(repoRoot(t))
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range hits {
			t.Errorf("violation: %s", h)
		}
	})
	body := func(lit string) string { return "package p\n\nvar _ = \"" + lit + "\"\n" }
	for name, lit := range map[string]string{
		"variable":      Join("CODEX", "_HOME"),
		"file":          Join("auth", ".json"),
		"directory":     Join(".co", "dex"),
		"embedded path": "/home/u/" + Join(".co", "dex") + "/" + Join("auth", ".json"),
	} {
		t.Run("flagged outside codexstore: "+name, func(t *testing.T) {
			if got := credCountViolations(t, map[string]string{"cmd/x/m.go": body(lit)}, RunCodexLiteralGate); len(got) == 0 {
				t.Error("not flagged")
			}
			if got := credCountViolations(t, map[string]string{credPathStore: body(lit)}, RunCodexLiteralGate); len(got) != 0 {
				t.Errorf("flagged inside codexstore: %v", got)
			}
		})
	}
	t.Run("split literal is folded", func(t *testing.T) {
		b := "package p\n\nvar _ = \"CODEX\" + \"_HOME\"\n"
		if got := credCountViolations(t, map[string]string{"cmd/x/m.go": b}, RunCodexLiteralGate); len(got) == 0 {
			t.Error("not flagged")
		}
	})
	t.Run("test files and comments are ignored", func(t *testing.T) {
		tree := map[string]string{"cmd/x/m_test.go": body(Join("CODEX", "_HOME")), "cmd/x/m.go": "package p\n\n// " + Join("CODEX", "_HOME") + "\n"}
		if got := credCountViolations(t, tree, RunCodexLiteralGate); len(got) != 0 {
			t.Errorf("flagged: %v", got)
		}
	})
}

func TestRefreshLiteralGate(t *testing.T) {
	t.Run("repo tree", func(t *testing.T) {
		hits, err := RunRefreshLiteralGate(repoRoot(t))
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range hits {
			t.Errorf("violation: %s", h)
		}
	})
	body := func(lit string) string { return "package p\n\nvar _ = \"" + lit + "\"\n" }
	for _, lit := range []string{
		"https://" + Join("auth.", "openai.com") + "/x", "/" + Join("oauth", "/token"), Join("grant_type", "=refresh_token") + "&x=1",
		strings.ToUpper(Join("auth.", "openai.com")),
	} {
		for _, p := range []string{"cmd/x/m.go", credPathStore, credChatGPTDir + "transport/t.go"} {
			if got := credCountViolations(t, map[string]string{p: body(lit)}, RunRefreshLiteralGate); len(got) == 0 {
				t.Errorf("%q in %s not flagged", lit, p)
			}
		}
	}
	if got := credCountViolations(t, map[string]string{"cmd/x/m_test.go": body(Join("oauth", "/token"))}, RunRefreshLiteralGate); len(got) != 0 {
		t.Error("a test file was flagged")
	}
}

func TestGatesPackageIsNotShipped(t *testing.T) {
	hits, err := GatesImportedByShipped(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		t.Errorf("shipped code imports the tooling package: %s", h)
	}
	tree := credPlanted(map[string]string{
		"cmd/x/m.go":      "package main\n\nimport _ \"credPlanted/internal/gates\"\n",
		"cmd/y/m.go":      "package main\n\nimport _ \"credPlanted/internal/other\"\n",
		"cmd/z/m.go":      "package main\n\nimport _ \"credPlanted/internal/gates/cmd/secretscan\"\n",
		"cmd/x/m_test.go": "package main\n\nimport _ \"credPlanted/internal/gates\"\n",
	})
	got, err := GatesImportedByShipped(writeTree(t, tree))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Errorf("want the two non-test imports, got %v", got)
	}
}

func TestCodexstoreReadOnlyGate(t *testing.T) {
	t.Run("repo tree", func(t *testing.T) {
		hits, err := RunCodexstoreReadOnlyGate(repoRoot(t))
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range hits {
			t.Errorf("violation: %s", h)
		}
	})
	body := func(imports, b string) string {
		return "package p\n\nimport (\n\t\"os\"\n\t\"syscall\"\n" + imports + ")\n\nvar _ = syscall.O_NONBLOCK\n\nfunc f(f2 *os.File) {\n" + b + "}\n"
	}
	run := func(t *testing.T, imports, b string) []Hit {
		t.Helper()
		got, err := RunCodexstoreReadOnlyGate(writeTree(t, credPlanted(map[string]string{credPathStore: body(imports, b)})))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	bad := map[string]string{
		"O_WRONLY":   "\t_, _ = os.OpenFile(\"x\", os.O_WRONLY, 0)\n",
		"O_RDWR":     "\t_, _ = os.OpenFile(\"x\", os.O_RDWR, 0)\n",
		"O_CREATE":   "\t_, _ = os.OpenFile(\"x\", os.O_RDONLY|os.O_CREATE, 0o600)\n",
		"O_TRUNC":    "\t_ = os.O_TRUNC\n",
		"O_APPEND":   "\t_ = syscall.O_APPEND\n",
		"flags var":  "\tvar fl int\n\t_, _ = os.OpenFile(\"x\", fl, 0)\n",
		"flags call": "\t_, _ = os.OpenFile(\"x\", os.O_RDONLY|flags(), 0)\n",
		"one arg":    "\t_, _ = os.OpenFile(\"x\")\n",
		"Create":     "\t_, _ = os.Create(\"x\")\n",
		"CreateTemp": "\t_, _ = os.CreateTemp(\"\", \"x\")\n",
		"Rename":     "\t_ = os.Rename(\"a\", \"b\")\n",
		"WriteFile":  "\t_ = os.WriteFile(\"a\", nil, 0)\n",
		"Chmod":      "\t_ = os.Chmod(\"a\", 0)\n",
		"Remove":     "\t_ = os.Remove(\"a\")\n",
		"Mkdir":      "\t_ = os.Mkdir(\"a\", 0)\n",
		"Flock":      "\t_ = syscall.Flock(1, 2)\n",
		"File.Chmod": "\t_ = f2.Chmod(0)\n",
		"File.Sync":  "\t_ = f2.Sync()\n",
		"Truncate":   "\t_ = f2.Truncate(0)\n",
		"Symlink":    "\t_ = os.Symlink(\"a\", \"b\")\n",
		"Setenv":     "\t_ = os.Setenv(\"a\", \"b\")\n",
	}
	for k, b := range bad {
		t.Run("flagged: "+k, func(t *testing.T) {
			if got := run(t, "", b); len(got) == 0 {
				t.Errorf("not flagged: %s", b)
			}
		})
	}
	t.Run("os/exec import", func(t *testing.T) {
		if got := run(t, "\t\""+Join("os/", "exec")+"\"\n", "\t_ = exec.Command\n"); len(got) == 0 {
			t.Error("not flagged")
		}
	})
	t.Run("controls", func(t *testing.T) {
		for _, b := range []string{
			"\t_, _ = os.OpenFile(\"x\", os.O_RDONLY|syscall.O_NONBLOCK, 0)\n",
			"\t_, _ = os.OpenFile(\"x\", os.O_RDONLY, 0)\n",
			"\t_, _ = os.OpenFile(\"x\", 0, 0)\n",
			"\t_, _ = os.Open(\"x\")\n",
			"\t_, _ = os.ReadFile(\"x\")\n",
			"\t_, _ = os.Stat(\"x\")\n\t_, _ = f2.Stat()\n",
			"\t_, _ = os.LookupEnv(\"x\")\n",
		} {
			if got := run(t, "", b); len(got) != 0 {
				t.Errorf("control flagged: %s -> %v", b, got)
			}
		}
		// a const resolved through the package
		tree := credPlanted(map[string]string{credPathStore: "package p\n\nimport (\n\t\"os\"\n\t\"syscall\"\n)\n\nconst fl = os.O_RDONLY | syscall.O_NONBLOCK\n\nfunc f() { _, _ = os.OpenFile(\"x\", fl, 0) }\n"})
		got, err := RunCodexstoreReadOnlyGate(writeTree(t, tree))
		if err != nil || len(got) != 0 {
			t.Errorf("a read-only const flagged: %v %v", got, err)
		}
		tree[credPathStore] = strings.Replace(tree[credPathStore], "os.O_RDONLY |", "os.O_RDWR |", 1)
		if got, _ := RunCodexstoreReadOnlyGate(writeTree(t, tree)); len(got) == 0 {
			t.Error("a writable const was not flagged")
		}
	})
	t.Run("test files of the package are out of scope, other packages too", func(t *testing.T) {
		tree := credPlanted(map[string]string{
			credCodexstoreDir + "x_test.go": body("", bad["Create"]),
			"internal/other/o.go":           body("", bad["Create"]),
		})
		if got, _ := RunCodexstoreReadOnlyGate(writeTree(t, tree)); len(got) != 0 {
			t.Errorf("flagged: %v", got)
		}
	})
	t.Run("mutation on the real source", func(t *testing.T) {
		mut := credCopyOf(credRealSources(t, repoRoot(t)))
		changed := false
		for p, s := range mut {
			if strings.Contains(s, "os.O_RDONLY | syscall.O_NONBLOCK") {
				mut[p] = strings.Replace(s, "os.O_RDONLY | syscall.O_NONBLOCK", "os.O_RDWR | syscall.O_NONBLOCK", 1)
				changed = true
			}
		}
		if !changed {
			t.Fatal("the open flags were not found in the real source")
		}
		if got, _ := RunCodexstoreReadOnlyGate(writeTree(t, credPlanted(mut))); len(got) == 0 {
			t.Error("a writable open flag in the real source was not flagged")
		}
	})
}

func TestHolderAccessorGate(t *testing.T) {
	t.Run("repo tree", func(t *testing.T) {
		hits, err := RunHolderAccessorGate(repoRoot(t))
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range hits {
			t.Errorf("violation: %s", h)
		}
	})
	run := func(t *testing.T, code string) []Hit {
		t.Helper()
		got, err := RunHolderAccessorGate(writeTree(t, credPlanted(map[string]string{credPathStore: "package p\n\nimport \"encoding/json\"\n\nvar _ json.RawMessage\n\ntype S struct{ v string }\n\ntype T string\n\ntype B []byte\n\n" + code})))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	for name, code := range map[string]string{
		"method string":     "func (s S) Token() string { return s.v }\n",
		"pointer method":    "func (s *S) Value() string { return s.v }\n",
		"method bytes":      "func (s S) Raw() []byte { return nil }\n",
		"function string":   "func Token() string { return \"\" }\n",
		"function any":      "func Token() any { return nil }\n",
		"empty interface":   "func Token() interface{} { return nil }\n",
		"second result":     "func Token() (int, string) { return 0, \"\" }\n",
		"named text":        "func Token() T { return \"\" }\n",
		"named bytes":       "func Token() B { return nil }\n",
		"uint8 slice":       "func Token() []uint8 { return nil }\n",
		"pointer to string": "func Token() *string { return nil }\n",
		"exported field":    "type E struct{ Token string }\n",
		"exported bytes":    "type E struct{ Raw []byte }\n",
		"exported var":      "var Token string\n",
		"raw message":       "type R struct{ V json.RawMessage }\n",
	} {
		t.Run("flagged: "+name, func(t *testing.T) {
			if got := run(t, code); len(got) == 0 {
				t.Errorf("not flagged: %s", code)
			}
		})
	}
	for name, code := range map[string]string{
		"error text":          "func (e E) Error() string { return \"\" }\n",
		"stringer":            "func (s S) String() string { return \"\" }\n",
		"marshal":             "func (s S) MarshalJSON() ([]byte, error) { return nil, nil }\n",
		"marshal text":        "func (s S) MarshalText() ([]byte, error) { return nil, nil }\n",
		"class":               "func (e E) ErrorClass() string { return \"\" }\n",
		"path":                "func (e E) Path() string { return \"\" }\n",
		"unexported accessor": "func (s S) value() string { return s.v }\n",
		"unexported field":    "type F struct{ token string }\n",
		"unexported var":      "var token string\n",
		"unexported function": "func token() string { return \"\" }\n",
		"returns the holder":  "func Hold() S { return S{} }\n",
		"returns bool":        "func (s S) IsSet() bool { return true }\n",
		"returns error":       "func Fail() error { return nil }\n",
	} {
		t.Run("control: "+name, func(t *testing.T) {
			if got := run(t, "type E struct{}\n"+code); len(got) != 0 {
				t.Errorf("flagged: %v", got)
			}
		})
	}
	t.Run("mutation on the real source", func(t *testing.T) {
		mut := credCopyOf(credRealSources(t, repoRoot(t)))
		mut[credCodexstoreDir+"zz_mut.go"] = "package codexstore\n\nfunc (s Secret) Reveal() string { return s.value() }\n"
		if got, _ := RunHolderAccessorGate(writeTree(t, credPlanted(mut))); len(got) != 1 {
			t.Errorf("want exactly the credPlanted accessor, got %v", got)
		}
		mut[credCodexstoreDir+"zz_mut.go"] = "package codexstore\n\ntype Pair struct {\n\tToken Secret\n\tRaw   []byte\n}\n"
		if got, _ := RunHolderAccessorGate(writeTree(t, credPlanted(mut))); len(got) != 1 {
			t.Errorf("want exactly the credPlanted field, got %v", got)
		}
	})
}

func TestChatGPTFormatGate(t *testing.T) {
	t.Run("repo tree", func(t *testing.T) {
		hits, err := RunChatGPTFormatGate(repoRoot(t))
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range hits {
			t.Errorf("violation: %s", h)
		}
	})
	hu := Join("http", "util")
	body := func(imports, b string) string {
		return "package p\n\nimport (\n\t\"fmt\"\n\t\"os\"\n" + imports + ")\n\nvar _ = fmt.Sprint\nvar _ = os.Args\n\nfunc f(a any) {\n" + b + "}\n"
	}
	run := func(t *testing.T, p, imports, b string) []Hit {
		t.Helper()
		got, err := RunChatGPTFormatGate(writeTree(t, credPlanted(map[string]string{p: body(imports, b)})))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	v := "%" + "v"
	for name, b := range map[string]string{
		"%v":         "\t_ = fmt.Sprintf(\"x " + v + "\", a)\n",
		"%+v":        "\t_ = fmt.Sprintf(\"x %+" + "v\", a)\n",
		"%#v":        "\t_ = fmt.Sprintf(\"x %#" + "v\", a)\n",
		"%-10v":      "\t_ = fmt.Sprintf(\"x %-10" + "v\", a)\n",
		"%5.2v":      "\t_ = fmt.Errorf(\"x %5.2" + "v\", a)\n",
		"after %%":   "\t_ = fmt.Sprintf(\"100%% " + v + "\", a)\n",
		"raw string": "\t_ = fmt.Sprintf(`x " + v + "`, a)\n",
		"Environ":    "\t_ = os.Environ()\n",
		"ExpandEnv":  "\t_ = os.ExpandEnv(\"x\")\n",
	} {
		t.Run("flagged: "+name, func(t *testing.T) {
			if got := run(t, credChatGPTDir+"transport/t.go", "", b); len(got) == 0 {
				t.Errorf("not flagged: %s", b)
			}
		})
	}
	t.Run("dump", func(t *testing.T) {
		if got := run(t, credChatGPTDir+"t.go", "\t\"net/http/"+hu+"\"\n", "\t_, _ = "+hu+".DumpRequest(nil, true)\n"); len(got) < 2 {
			t.Errorf("want the import and the call, got %v", got)
		}
	})
	t.Run("controls", func(t *testing.T) {
		for _, b := range []string{
			"\t_ = fmt.Sprintf(\"x %s %d %q %w\", a, a, a, a)\n",
			"\t_ = fmt.Sprintf(\"100%%v\")\n",
			"\t_ = \"a verb-free string\"\n",
			"\t_, _ = os.LookupEnv(\"X\")\n",
		} {
			if got := run(t, credChatGPTDir+"t.go", "", b); len(got) != 0 {
				t.Errorf("control flagged: %s -> %v", b, got)
			}
		}
	})
	t.Run("scope: test files and other trees", func(t *testing.T) {
		if got := run(t, credChatGPTDir+"t_test.go", "", "\t_ = fmt.Sprintf(\"x "+v+"\", a)\n"); len(got) != 0 {
			t.Errorf("a test file was flagged: %v", got)
		}
		if got := run(t, "internal/server/s.go", "", "\t_ = fmt.Sprintf(\"x "+v+"\", a)\n"); len(got) != 0 {
			t.Errorf("another tree was flagged: %v", got)
		}
	})
}
