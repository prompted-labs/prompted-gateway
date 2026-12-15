package gates

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const (
	tportOutside   = tportChatGPTDir + "route/r.go"
	tportInside    = tportDir + "extra.go"
	tportGoodInDir = tportDir + "good.go"
)

// tportRun plants tree, runs the gate and returns every hit that carries no
// allowance.
func tportRun(t *testing.T, tree map[string]string, run func(string) ([]Hit, error)) []Hit {
	t.Helper()
	hits, err := run(writeTree(t, credPlanted(tree)))
	if err != nil {
		t.Fatal(err)
	}
	return CredentialViolations(hits)
}

// tportExpect fails unless the run flagged want (a substring of some hit's text;
// empty means any hit) when bad is set, or flagged nothing when it is not.
func tportExpect(t *testing.T, tree map[string]string, run func(string) ([]Hit, error), bad bool, want string) {
	t.Helper()
	got := tportRun(t, tree, run)
	if !bad {
		if len(got) != 0 {
			t.Errorf("expected no violation, got %v", got)
		}
		return
	}
	if len(got) == 0 {
		t.Errorf("expected a violation containing %q, got none", want)
		return
	}
	for _, h := range got {
		if strings.Contains(h.Text, want) {
			return
		}
	}
	t.Errorf("expected a violation containing %q, got %v", want, got)
}

// tportRequireScanned fails closed: the real-source tests may not pass because a
// wrong prefix matched nothing. The target directory must exist in the repository,
// and the population the gates read (shipped non-test Go) must hold at least one
// file under it.
func tportRequireScanned(t *testing.T, dir string) {
	t.Helper()
	if err := tportScannedErr(repoRoot(t), dir); err != nil {
		t.Fatal(err)
	}
}

// tportScannedErr is the check itself, so a test can prove it bites.
func tportScannedErr(root, dir string) error {
	st, err := os.Stat(filepath.Join(root, filepath.FromSlash(dir)))
	if err != nil || !st.IsDir() {
		return fmt.Errorf("fail closed: the target directory %s does not exist in the repository: %v", dir, err)
	}
	files, err := credShippedGoSources(root)
	if err != nil {
		return err
	}
	for _, rel := range files {
		if strings.HasPrefix(rel, dir) {
			return nil
		}
	}
	return fmt.Errorf("fail closed: no non-test Go file under %s was scanned; a gate over it would pass vacuously", dir)
}

// The fail-closed check fails on a prefix that matches nothing (a misspelled
// directory such as "chatgpttransport/"), on a directory holding only test
// files, and passes on the real transport directory.
func TestTportFailClosedCheckBites(t *testing.T) {
	root := repoRoot(t)
	if err := tportScannedErr(root, tportDir); err != nil {
		t.Errorf("the real transport directory must pass: %v", err)
	}
	if err := tportScannedErr(root, "internal/upstream/chatgpttransport/"); err == nil {
		t.Error("a wrong prefix that matches nothing must fail")
	}
	tree := credPlanted(map[string]string{
		tportDir + "only_test.go": "package transport\n",
		"internal/other/o.go":     "package other\n",
	})
	if err := tportScannedErr(writeTree(t, tree), tportDir); err == nil {
		t.Error("a directory with only test files must fail")
	}
	tree[tportDir+"real.go"] = "package transport\n"
	if err := tportScannedErr(writeTree(t, tree), tportDir); err != nil {
		t.Errorf("one non-test file is enough: %v", err)
	}
}

// tportRealSources reads the real non-test sources of dir (slash form, trailing
// slash) into a map keyed by repository path.
func tportRealSources(t *testing.T, dir string) map[string]string {
	t.Helper()
	tportRequireScanned(t, dir)
	out := map[string]string{}
	ents, err := os.ReadDir(filepath.Join(repoRoot(t), filepath.FromSlash(dir)))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(repoRoot(t), filepath.FromSlash(dir), e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[dir+e.Name()] = string(b)
	}
	if len(out) == 0 {
		t.Fatalf("no source found under %s", dir)
	}
	return out
}

// tportMutate returns a copy of files in which re has been applied to the one
// file that matches it; it fails when no file matches, so a renamed construct in
// the real source cannot silently turn a mutation into a no-op.
func tportMutate(t *testing.T, files map[string]string, re *regexp.Regexp, repl string) map[string]string {
	t.Helper()
	mut := credCopyOf(files)
	changed := false
	for p, s := range mut {
		if re.MatchString(s) {
			mut[p] = re.ReplaceAllLiteralString(s, repl)
			changed = true
		}
	}
	if !changed {
		t.Fatalf("pattern %q matched nothing in the real source", re)
	}
	return mut
}

// tportAppend returns a copy of files with text appended to the named file.
func tportAppend(files map[string]string, rel, text string) map[string]string {
	mut := credCopyOf(files)
	mut[rel] += "\n" + text
	return mut
}

// ---------------------------------------------------------------------------
// Test-seam gate.

func TestTransportSeamGate(t *testing.T) {
	t.Run("repo tree has no violation", func(t *testing.T) {
		hits, err := RunTransportSeamGate(repoRoot(t))
		if err != nil {
			t.Fatal(err)
		}
		if v := CredentialViolations(hits); len(v) != 0 {
			t.Errorf("violations: %v", v)
		}
	})

	const head = "package p\n\nimport \"net/http\"\n\n"
	configDecl := "package transport\n\nimport \"net/http\"\n\ntype Config struct {\n\tVersion string\n\tTestRoundTripper http.RoundTripper\n}\n\n"
	outside := func(body string) map[string]string { return map[string]string{tportOutside: head + body} }

	controls := map[string]map[string]string{
		"declaration and read inside the transport": {tportInside: configDecl +
			"func New(cfg Config) {\n\tvar rt http.RoundTripper\n\tif cfg.TestRoundTripper != nil {\n\t\trt = cfg.TestRoundTripper\n\t}\n\t_ = rt\n}\n"},
		"the one literal form outside":     outside("var transportSeam http.RoundTripper\n\nfunc f() { _ = transport.Config{Version: \"v\", TestRoundTripper: transportSeam} }\n"),
		"the literal behind an address-of": outside("var transportSeam http.RoundTripper\n\nfunc f() { _ = &transport.Config{TestRoundTripper: transportSeam} }\n"),
		"var with an explicit nil":         outside("var transportSeam http.RoundTripper = nil\n"),
		"var in a grouped block":           outside("var (\n\ttransportSeam http.RoundTripper\n\tother int\n)\n"),
		"mentioned in a comment only":      outside("// c.TestRoundTripper = x and transportSeam are not code\nfunc f() {}\n"),
	}
	for name, tree := range controls {
		t.Run("control: "+name, func(t *testing.T) { tportExpect(t, credCopyOf(tree), RunTransportSeamGate, false, "") })
	}

	planted := map[string]map[string]string{
		"assignment":                         outside("func f(c transport.Config, x http.RoundTripper) { c.TestRoundTripper = x }\n"),
		"assignment to a field of a pointer": outside("func f(c *transport.Config, x http.RoundTripper) { c.TestRoundTripper = x }\n"),
		"op-assignment":                      outside("func f(c transport.Config, x int) { c.TestRoundTripper += x }\n"),
		"short declaration list":             outside("func f(c transport.Config, x http.RoundTripper) { c.TestRoundTripper, y := x, 1; _ = y }\n"),
		"increment":                          outside("func f(c transport.Config) { c.TestRoundTripper++ }\n"),
		"decrement":                          outside("func f(c transport.Config) { c.TestRoundTripper-- }\n"),
		"address-of":                         outside("func f(c transport.Config) { p := &c.TestRoundTripper; _ = p }\n"),
		"range target":                       outside("func f(c transport.Config, xs []http.RoundTripper) { for _, c.TestRoundTripper = range xs {} }\n"),
		"literal with another value":         outside("func f(x http.RoundTripper) { _ = transport.Config{TestRoundTripper: x} }\n"),
		"literal valued nil":                 outside("func f() { _ = transport.Config{TestRoundTripper: nil} }\n"),
		"literal of a bare Config":           outside("var transportSeam http.RoundTripper\n\nfunc f() { _ = Config{TestRoundTripper: transportSeam} }\n"),
		"literal of another type":            outside("var transportSeam http.RoundTripper\n\nfunc f() { _ = transport.Options{TestRoundTripper: transportSeam} }\n"),
		"literal without a type":             outside("var transportSeam http.RoundTripper\n\nvar _ = []transport.Config{{TestRoundTripper: transportSeam}}\n"),
		"read outside the transport":         outside("func f(c transport.Config) http.RoundTripper { return c.TestRoundTripper }\n"),
		"read of a package member":           outside("var _ = transport.TestRoundTripper\n"),
		"field declared outside":             outside("type Config struct{ TestRoundTripper http.RoundTripper }\n"),
		"local variable":                     outside("func f() { TestRoundTripper := 1; _ = TestRoundTripper }\n"),
		"seam var assigned":                  outside("var transportSeam http.RoundTripper\n\nfunc f(x http.RoundTripper) { transportSeam = x }\n"),
		"seam var read":                      outside("var transportSeam http.RoundTripper\n\nfunc f() http.RoundTripper { return transportSeam }\n"),
		"seam var passed":                    outside("var transportSeam http.RoundTripper\n\nfunc f() { g(transportSeam) }\n"),
		"seam var initialised":               outside("var transportSeam http.RoundTripper = http.DefaultTransport\n"),
		"seam var in a function":             outside("func f() { var transportSeam http.RoundTripper; _ = transportSeam }\n"),
		"seam var as another key":            outside("var transportSeam http.RoundTripper\n\nvar _ = transport.Config{Version: transportSeam}\n"),
		"seam var as a constant":             outside("const transportSeam = 1\n"),
		"inside: assignment": {tportInside: configDecl +
			"func New(cfg Config, x http.RoundTripper) { cfg.TestRoundTripper = x }\n"},
		"inside: literal": {tportInside: configDecl +
			"func New(x http.RoundTripper) Config { return Config{TestRoundTripper: x} }\n"},
		"inside: literal with the seam var": {tportInside: configDecl +
			"var transportSeam http.RoundTripper\n\nfunc New() transport.Config { return transport.Config{TestRoundTripper: transportSeam} }\n"},
		"inside: a second struct declares it": {tportInside: configDecl +
			"type Other struct{ TestRoundTripper http.RoundTripper }\n"},
		"inside: address-of": {tportInside: configDecl +
			"func New(cfg Config) { p := &cfg.TestRoundTripper; _ = p }\n"},
	}
	for name, tree := range planted {
		t.Run("planted: "+name, func(t *testing.T) { tportExpect(t, credCopyOf(tree), RunTransportSeamGate, true, "") })
	}

	t.Run("test files are out of scope", func(t *testing.T) {
		tree := map[string]string{
			tportDir + "x_test.go":              head + "func f(c Config, x http.RoundTripper) { c.TestRoundTripper = x }\n",
			tportChatGPTDir + "route/r_test.go": head + "var transportSeam http.RoundTripper\n\nfunc init() { transportSeam = nil }\n",
		}
		tportExpect(t, tree, RunTransportSeamGate, false, "")
	})
}

// The gate must also bite on the real transport source: mutate a copy.
func TestTransportSeamGateOnRealSource(t *testing.T) {
	files := tportRealSources(t, tportDir)
	tportExpect(t, credCopyOf(files), RunTransportSeamGate, false, "")
	// A non-test file of the transport assigns the field.
	mut := tportAppend(files, tportDir+"transport.go", "func tportRogue(cfg Config, x http.RoundTripper) { cfg.TestRoundTripper = x }\n")
	tportExpect(t, mut, RunTransportSeamGate, true, "written")
	// The same through a field of a pointer, in another file.
	mut = tportAppend(files, tportDir+"client.go", "func tportRogue(c *Config) { c.TestRoundTripper = nil }\n")
	tportExpect(t, mut, RunTransportSeamGate, true, "written")
	// The real read is the only form the transport package may hold.
	mut = tportMutate(t, files, regexp.MustCompile(`rt = cfg\.TestRoundTripper`), "rt = cfg.TestRoundTripper; _ = &cfg.TestRoundTripper")
	tportExpect(t, mut, RunTransportSeamGate, true, "written")
}

// ---------------------------------------------------------------------------
// Transport contract gate.

// tportGood is a faithful sample of the transport package: the pinned URL as a
// const, the explicit transport and client literals, the three-header allowlist
// and the honest user agent.
func tportGood() string {
	return "package transport\n\n" +
		"import (\n\t\"net/http\"\n\n\t\"example.test/internal/upstream/chatgpt/internal/" + Join("co", "dex") + "store\"\n)\n\n" +
		"const (\n\tbaseURL = \"https://" + tportHost() + tportPinnedPath() + "\"\n\tresponsesURL = baseURL + \"/responses\"\n)\n\n" +
		"func newBase() *http.Transport {\n\treturn &http.Transport{\n\t\tProxy: nil,\n\t\tDisableCompression: true,\n\t\tDisableKeepAlives: true,\n\t}\n}\n\n" +
		"func newClient(rt http.RoundTripper) *http.Client {\n\treturn &http.Client{\n\t\tTransport: rt,\n\t\tCheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },\n\t}\n}\n\n" +
		"func req(ctx context.Context, v string) {\n\tr, _ := http.NewRequestWithContext(ctx, http.MethodPost, responsesURL, nil)\n" +
		"\tr.Header.Set(\"Content-Type\", \"application/json\")\n\tr.Header.Set(\"accept\", \"text/event-stream\")\n" +
		"\tr.Header.Set(\"User-Agent\", \"prompted-gateway/\"+v)\n\tr.Header.Del(\"Accept\")\n\t_ = r.Header.Get(\"Retry-After\")\n}\n"
}

func tportGoodTree(extra string) map[string]string {
	tree := map[string]string{tportGoodInDir: tportGood()}
	if extra != "" {
		tree[tportInside] = "package transport\n\n" + extra
	}
	return tree
}

func TestTransportContractGate(t *testing.T) {
	t.Run("repo tree has no violation", func(t *testing.T) {
		hits, err := RunTransportContractGate(repoRoot(t))
		if err != nil {
			t.Fatal(err)
		}
		if v := CredentialViolations(hits); len(v) != 0 {
			t.Errorf("violations: %v", v)
		}
	})
	t.Run("the faithful sample passes", func(t *testing.T) {
		tportExpect(t, tportGoodTree(""), RunTransportContractGate, false, "")
	})

	type plant struct{ body, rule string }
	cases := map[string]plant{
		// Environment reads.
		"env: Getenv":    {"func f() { _ = os.Getenv(\"A\") }\n", "no env"},
		"env: LookupEnv": {"func f() { _, _ = os.LookupEnv(\"A\") }\n", "no env"},
		"env: Environ":   {"func f() { _ = os.Environ() }\n", "no env"},
		"env: ExpandEnv": {"func f() { _ = os.ExpandEnv(\"$A\") }\n", "no env"},
		// Ambient network defaults.
		"ambient: DefaultClient":                    {"var _ = http.DefaultClient\n", "ambient network"},
		"ambient: DefaultTransport":                 {"var _ = http.DefaultTransport\n", "ambient network"},
		"ambient: ProxyFromEnvironment":             {"var _ = http.ProxyFromEnvironment\n", "ambient network"},
		"ambient: ProxyURL":                         {"func f(u *url.URL) { _ = http.ProxyURL(u) }\n", "ambient network"},
		"ambient: Get":                              {"func f() { _, _ = http.Get(\"x\") }\n", "ambient network"},
		"ambient: Post":                             {"func f() { _, _ = http.Post(\"x\", \"\", nil) }\n", "ambient network"},
		"ambient: PostForm":                         {"func f() { _, _ = http.PostForm(\"x\", nil) }\n", "ambient network"},
		"ambient: Head":                             {"func f() { _, _ = http.Head(\"x\") }\n", "ambient network"},
		"ambient: transport without keys":           {"var _ = &http.Transport{}\n", "ambient network"},
		"ambient: transport proxy missing":          {"var _ = http.Transport{DisableCompression: true}\n", "ambient network"},
		"ambient: transport proxy from environment": {"var _ = http.Transport{Proxy: http.ProxyFromEnvironment, DisableCompression: true}\n", "ambient network"},
		"ambient: transport proxy a function":       {"var _ = http.Transport{Proxy: pick, DisableCompression: true}\n", "ambient network transport literal"},
		"ambient: transport compression missing":    {"var _ = http.Transport{Proxy: nil}\n", "ambient network transport literal"},
		"ambient: transport compression false":      {"var _ = http.Transport{Proxy: nil, DisableCompression: false}\n", "ambient network transport literal"},
		"ambient: new transport":                    {"var _ = new(http.Transport)\n", "ambient network"},
		"ambient: transport var":                    {"var tr http.Transport\n", "ambient network"},
		"ambient: client without redirect policy":   {"var _ = &http.Client{}\n", "ambient network redirects"},
		"ambient: client with a timeout only":       {"var _ = http.Client{Timeout: 1}\n", "ambient network redirects"},
		// Header allowlist.
		"header: Set variable":           {"func f(r *http.Request, n string) { r.Header.Set(n, \"v\") }\n", "header allowlist"},
		"header: Set other literal":      {"func f(r *http.Request) { r.Header.Set(\"X-Other\", \"v\") }\n", "header allowlist"},
		"header: Add other literal":      {"func f(r *http.Request) { r.Header.Add(\"X-Other\", \"v\") }\n", "header allowlist"},
		"header: Add variable":           {"func f(r *http.Request, n string) { r.Header.Add(n, \"v\") }\n", "header allowlist"},
		"header: Del other":              {"func f(r *http.Request) { r.Header.Del(\"Authorization\") }\n", "header allowlist"},
		"header: Del variable":           {"func f(r *http.Request, n string) { r.Header.Del(n) }\n", "header allowlist"},
		"header: Set concatenation":      {"func f(r *http.Request) { r.Header.Set(\"Content-\"+\"Type\", \"v\") }\n", "header allowlist"},
		"header: Set constant":           {"const hn = \"Accept\"\n\nfunc f(r *http.Request) { r.Header.Set(hn, \"v\") }\n", "header allowlist"},
		"header: Set parenthesised":      {"func f(r *http.Request) { r.Header.Set((\"Accept\"), \"v\") }\n", "header allowlist"},
		"header: Header assigned":        {"func f(r *http.Request, h http.Header) { r.Header = h }\n", "header allowlist"},
		"header: Header indexed":         {"func f(r *http.Request) { r.Header[\"X\"] = nil }\n", "header allowlist"},
		"header: Header in a literal":    {"func f(h http.Header) *http.Request { return &http.Request{Header: h} }\n", "header allowlist"},
		"header: range over Header":      {"func f(r *http.Request) { for k := range r.Header { _ = k } }\n", "header allowlist"},
		"header: range over Header call": {"func f(r *http.Request) { for k := range r.Header.Values(\"x\") { _ = k } }\n", "header allowlist"},
		"header: Header cloned":          {"func f(r *http.Request) { _ = r.Header.Clone() }\n", "header allowlist"},
		// Identity words.
		"identity: brand word":        {"var _ = \"my-" + Join("co", "dex") + "-thing\"\n", "identity:"},
		"identity: brand word cased":  {"var _ = \"" + strings.ToUpper(Join("co", "dex")) + "\"\n", "identity:"},
		"identity: originator":        {"var _ = \"" + Join("Origi", "nator") + "\"\n", "identity:"},
		"identity: originator folded": {"var _ = \"" + Join("orig") + "\" + \"" + Join("ina", "tor") + "\"\n", "identity:"},
		"identity: in a struct tag":   {"type T struct {\n\tA string `json:\"" + Join("origi", "nator") + "\"`\n}\n", "identity:"},
		// Compile-time host.
		"host: in a var":               {"var u = \"https://" + tportHost() + "/x\"\n", "compile-time host"},
		"host: in a function":          {"func f() string { return \"" + tportHost() + "\" }\n", "compile-time host"},
		"host: in a struct tag":        {"type T struct {\n\tA string `x:\"" + tportHost() + "\"`\n}\n", "compile-time host"},
		"host: in a literal":           {"var m = map[string]string{\"h\": \"" + tportHost() + "\"}\n", "compile-time host"},
		"host: in a var block":         {"var (\n\tu = \"https://" + tportHost() + "\"\n)\n", "compile-time host"},
		"host: http URL":               {"func f() string { return \"http://example.test/x\" }\n", "compile-time host"},
		"host: https URL in a var":     {"var u = \"https://example.test/x\"\n", "compile-time host"},
		"host: https URL in a literal": {"var _ = []string{\"https://example.test\"}\n", "compile-time host"},
	}
	for name, c := range cases {
		t.Run("planted: "+name, func(t *testing.T) {
			tportExpect(t, tportGoodTree(c.body), RunTransportContractGate, true, c.rule)
		})
	}

	// Controls: constructs near each rule that must stay allowed.
	controls := map[string]string{
		"other methods on headers":    "func f(r *http.Response) { _ = r.Header.Get(\"Retry-After\"); _ = r.Header.Values(\"X\") }\n",
		"a Set with another arity":    "func f(m *M) { m.Set(\"a\", \"b\", \"c\") }\n",
		"an env-like name elsewhere":  "func f(x *T) { _ = x.Getenv(\"A\") }\n",
		"https in a const":            "const other = \"https://example.test/x\"\n",
		"the host in a const":         "const h = \"" + tportHost() + "\"\n",
		"a literal with the name Get": "func f() { _ = \"http.Get\" }\n",
		"a transport with all keys":   "var _ = &http.Transport{Proxy: nil, DisableCompression: true}\n",
		"a plain word":                "var _ = \"original\"\n",
		"each allowlisted header":     "func f(r *http.Request) { r.Header.Add(\"CONTENT-TYPE\", \"a\"); r.Header.Del(\"user-agent\") }\n",
	}
	for name, body := range controls {
		t.Run("control: "+name, func(t *testing.T) { tportExpect(t, tportGoodTree(body), RunTransportContractGate, false, "") })
	}

	t.Run("planted: no honest user agent", func(t *testing.T) {
		good := strings.Replace(tportGood(), "prompted-gateway/", "agent/", 1)
		tportExpect(t, map[string]string{tportGoodInDir: good}, RunTransportContractGate, true, "no honest user-agent literal")
	})
	t.Run("planted: no compile-time host constant", func(t *testing.T) {
		good := strings.Replace(tportGood(), tportHost(), "example.test", 1)
		tportExpect(t, map[string]string{tportGoodInDir: good}, RunTransportContractGate, true, "no compile-time host constant")
	})
	t.Run("planted: the pinned path outside a const is flagged by both rules", func(t *testing.T) {
		got := tportRun(t, tportGoodTree("var u = \"https://"+tportHost()+tportPinnedPath()+"\"\n"), RunTransportContractGate)
		var identityHit, hostHit bool
		for _, h := range got {
			identityHit = identityHit || strings.Contains(h.Text, "identity:")
			hostHit = hostHit || strings.Contains(h.Text, "compile-time host")
		}
		if !identityHit || !hostHit {
			t.Errorf("identityHit=%v hostHit=%v: %v", identityHit, hostHit, got)
		}
	})
	t.Run("planted: a second path word next to the pinned path", func(t *testing.T) {
		good := strings.Replace(tportGood(), tportPinnedPath(), tportPinnedPath()+tportPinnedPath(), 1)
		tportExpect(t, map[string]string{tportGoodInDir: good}, RunTransportContractGate, true, "identity:")
	})
	t.Run("test files and other directories are out of scope", func(t *testing.T) {
		tree := tportGoodTree("")
		tree[tportDir+"x_test.go"] = "package transport\n\nfunc f() { _ = os.Getenv(\"A\"); _ = http.DefaultClient; _ = \"" + Join("co", "dex") + "\" }\n"
		tree[tportChatGPTDir+"route/r.go"] = "package route\n\nfunc f() { _ = os.Getenv(\"A\"); _ = \"http://example.test\" }\n"
		tportExpect(t, tree, RunTransportContractGate, false, "")
	})
	t.Run("a tree without a transport directory is flagged", func(t *testing.T) {
		tportExpect(t, map[string]string{"internal/x/x.go": "package x\n"}, RunTransportContractGate, true, "no honest user-agent literal")
	})
}

// The gate must also bite on the real transport source: mutate a copy.
func TestTransportContractGateOnRealSource(t *testing.T) {
	files := tportRealSources(t, tportDir)
	tportExpect(t, credCopyOf(files), RunTransportContractGate, false, "")

	mutations := []struct {
		name string
		mut  func() map[string]string
		rule string
	}{
		{"an env read", func() map[string]string {
			return tportAppend(files, tportDir+"client.go", "func tportRogue() string { return os.Getenv(\"X\") }\n")
		}, "no env"},
		{"the proxy taken from the environment", func() map[string]string {
			return tportMutate(t, files, regexp.MustCompile(`Proxy:\s+nil,`), "Proxy: http.ProxyFromEnvironment,")
		}, "ambient network"},
		{"compression turned on", func() map[string]string {
			return tportMutate(t, files, regexp.MustCompile(`DisableCompression:\s+true,`), "DisableCompression: false,")
		}, "ambient network"},
		{"the redirect policy deleted", func() map[string]string {
			return tportMutate(t, files, regexp.MustCompile(`(?s)\tCheckRedirect: func.*?\n\t\t\},\n`), "")
		}, "ambient network redirects"},
		{"an extra header", func() map[string]string {
			return tportMutate(t, files, regexp.MustCompile(`req\.Header\.Set\("Accept", "text/event-stream"\)`),
				"req.Header.Set(\"Accept\", \"text/event-stream\")\n\treq.Header.Set(\"X-Other\", \"v\")")
		}, "header allowlist"},
		{"a header name from a variable", func() map[string]string {
			return tportMutate(t, files, regexp.MustCompile(`req\.Header\.Set\("User-Agent", t\.ua\)`), "req.Header.Set(name, t.ua)")
		}, "header allowlist"},
		{"the header map replaced", func() map[string]string {
			return tportMutate(t, files, regexp.MustCompile(`req\.Header\.Set\("Content-Type"`), "req.Header = in\n\treq.Header.Set(\"Content-Type\"")
		}, "header allowlist"},
		{"a brand word in a literal", func() map[string]string {
			return tportAppend(files, tportDir+"client.go", "var tportRogue = \"x-"+Join("Co", "dex")+"-y\"\n")
		}, "identity:"},
		{"the honest user agent removed", func() map[string]string {
			return tportMutate(t, files, regexp.MustCompile(`"prompted-gateway/"`), `"agent/"`)
		}, "no honest user-agent literal"},
		{"the base URL turned into a var", func() map[string]string {
			return tportMutate(t, files, regexp.MustCompile(`(?s)const \(\n\tbaseURL.*?\n\)\n`),
				"var baseURL = \"https://"+tportHost()+tportPinnedPath()+"\"\nvar responsesURL = baseURL + \"/responses\"\n")
		}, "compile-time host"},
		{"the base URL const removed", func() map[string]string {
			return tportMutate(t, files, regexp.MustCompile(`(?s)const \(\n\tbaseURL.*?\n\)\n`), "var baseURL, responsesURL string\n")
		}, "no compile-time host constant"},
	}
	for _, m := range mutations {
		t.Run(m.name, func(t *testing.T) { tportExpect(t, m.mut(), RunTransportContractGate, true, m.rule) })
	}
}

// ---------------------------------------------------------------------------
// Identity-string gate.

func TestChatGPTIdentityGate(t *testing.T) {
	t.Run("repo tree has no violation", func(t *testing.T) {
		hits, err := RunChatGPTIdentityGate(repoRoot(t))
		if err != nil {
			t.Fatal(err)
		}
		if v := CredentialViolations(hits); len(v) != 0 {
			t.Errorf("violations: %v", v)
		}
	})

	src := func(lit string) map[string]string {
		return map[string]string{tportOutside: "package route\n\nvar _ = " + lit + "\n"}
	}
	orig, xc := Join("origi", "nator"), Join("x-co", "dex")
	for name, lit := range map[string]string{
		"originator":                   `"` + orig + `"`,
		"originator cased":             `"` + Join("Origi", "NATOR") + `"`,
		"originator folded":            `"orig" + "` + Join("ina", "tor") + `"`,
		"originator in parentheses":    `("` + orig + `")`,
		"header prefix":                `"` + xc + `-foo"`,
		"header prefix cased":          `"` + strings.ToUpper(xc) + `"`,
		"header prefix bare":           `"` + xc + `"`,
		"header prefix folded":         `"x-" + "` + Join("co", "dex") + `-session"`,
		"raw string":                   "`" + orig + "`",
		"inside the transport package": `"` + xc + `-foo"`,
	} {
		t.Run("planted: "+name, func(t *testing.T) {
			tree := src(lit)
			if strings.HasPrefix(name, "inside") {
				tree = map[string]string{tportInside: "package transport\n\nvar _ = " + lit + "\n"}
			}
			tportExpect(t, tree, RunChatGPTIdentityGate, true, "identity string")
		})
	}
	for name, lit := range map[string]string{
		"request id":                  `"x-request-id"`,
		"accept":                      `"Accept"`,
		"prose with the word":         `"the ` + orig + ` field is never set"`,
		"prefix inside a longer text": `"see ` + xc + `"`,
		"a longer word":               `"` + orig + `s"`,
		"empty":                       `""`,
		"user agent":                  `"prompted-gateway/1"`,
	} {
		t.Run("control: "+name, func(t *testing.T) { tportExpect(t, src(lit), RunChatGPTIdentityGate, false, "") })
	}

	t.Run("codexstore is out of scope", func(t *testing.T) {
		tree := map[string]string{tportCodexstoreDir + "s.go": "package codexstore\n\nvar _ = \"" + xc + "-foo\"\nvar _ = \"" + orig + "\"\n"}
		tportExpect(t, tree, RunChatGPTIdentityGate, false, "")
	})
	t.Run("test files and other trees are out of scope", func(t *testing.T) {
		tree := map[string]string{
			tportChatGPTDir + "route/r_test.go": "package route\n\nvar _ = \"" + orig + "\"\n",
			tportDir + "x_test.go":              "package transport\n\nvar _ = \"" + xc + "-a\"\n",
			"internal/other/o.go":               "package other\n\nvar _ = \"" + orig + "\"\n",
		}
		tportExpect(t, tree, RunChatGPTIdentityGate, false, "")
	})
	t.Run("the real transport source passes and bites when mutated", func(t *testing.T) {
		files := tportRealSources(t, tportDir)
		tportExpect(t, credCopyOf(files), RunChatGPTIdentityGate, false, "")
		mut := tportAppend(files, tportDir+"client.go", "var tportRogue = \""+xc+"-y\"\n")
		tportExpect(t, mut, RunChatGPTIdentityGate, true, "identity string")
	})
}
