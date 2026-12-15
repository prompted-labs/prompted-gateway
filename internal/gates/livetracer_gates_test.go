package gates

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// liveTestTree returns the real live runner package as a planted module: the real
// files of the directory, a go.mod carrying the real module path, and one importer
// of an unrelated package so the importer scan has something to read.
func liveTestTree(t *testing.T) (map[string]string, string) {
	t.Helper()
	root := repoRoot(t)
	module, err := credModulePath(root)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"go.mod":              "module " + module + "\n",
		"internal/other/o.go": "package other\n",
	}
	ents, err := os.ReadDir(filepath.Join(root, filepath.FromSlash(liveGDir)))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(liveGDir), e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		files[liveGDir+"/"+e.Name()] = string(b)
	}
	if len(files) < 8 {
		t.Fatal("the real live runner package was not read")
	}
	return files, module
}

func liveRunTree(t *testing.T, files map[string]string) []Hit {
	t.Helper()
	hits, err := RunLiveRunnerGate(writeTree(t, files))
	if err != nil {
		t.Fatal(err)
	}
	return hits
}

// liveWantHit asserts that some hit has the text.
func liveWantHit(t *testing.T, hits []Hit, text string) {
	t.Helper()
	for _, h := range hits {
		if strings.Contains(h.Text, text) {
			return
		}
	}
	t.Errorf("expected a hit containing %q, got %v", text, hits)
}

// TestLiveRunnerGateOnRealSource is the unmutated control: the real package passes.
func TestLiveRunnerGateOnRealSource(t *testing.T) {
	hits, err := RunLiveRunnerGate(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 0 {
		t.Fatalf("the live runner gate flags the real package: %v", hits)
	}
	files, _ := liveTestTree(t)
	if hits := liveRunTree(t, files); len(hits) != 0 {
		t.Fatalf("the unmutated copy is flagged: %v", hits)
	}
}

// liveEdit is one planted change: old == "" appends repl to the file.
type liveEdit struct{ file, old, repl string }

type liveCase struct {
	name  string
	edits []liveEdit
	want  string
}

// liveRunCases plants each case in a fresh copy of the real package and requires
// the gate to turn red with the named reason. Each edit must apply exactly once (or
// append), so a refactor that moves the text fails loudly instead of leaving a
// mutation that tests nothing.
func liveRunCases(t *testing.T, cases []liveCase) {
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			files, module := liveTestTree(t)
			for _, e := range tc.edits {
				old, repl := e.old, strings.ReplaceAll(e.repl, "{MODULE}", module)
				cur, existed := files[e.file]
				switch {
				case old == "" && !existed:
					files[e.file] = repl
				case old == "":
					files[e.file] = cur + repl
				default:
					if strings.Count(cur, old) != 1 {
						t.Fatalf("the text to replace is present %d times in %s: %q", strings.Count(cur, old), e.file, old)
					}
					files[e.file] = strings.Replace(cur, old, repl, 1)
				}
			}
			hits := liveRunTree(t, files)
			if tc.want == "" {
				if len(hits) == 0 {
					t.Errorf("the planted violation was not caught")
				}
				return
			}
			liveWantHit(t, hits, tc.want)
		})
	}
}

// TestLiveRunnerGateOnPlantedViolations plants one violation at a time in a copy of
// the real package (mode switch, ceiling, one run, confinement, environment,
// terminal).
func TestLiveRunnerGateOnPlantedViolations(t *testing.T) {
	const (
		live = liveGDir + "/live_test.go"
		main = liveGDir + "/main_test.go"
		dns  = liveGDir + "/dns_test.go"
		opn  = liveGDir + "/opener_test.go"
		rep  = liveGDir + "/report_test.go"
		doc  = liveGDir + "/doc.go"
	)
	liveRunCases(t, []liveCase{
		// the mode switch
		{"the opt-in is no longer exact", []liveEdit{{main, `optIn == "1"`, `optIn != ""`}}, "liveModeFor is not exactly"},
		{"the run name becomes a prefix test", []liveEdit{{main, `given["test.run"] == liveRunPattern`, `strings.HasPrefix(given["test.run"], "^TestLive")`}}, "liveModeFor is not exactly"},
		{"the count condition is dropped", []liveEdit{{main, ` && given["test.count"] == "1"`, ``}}, "liveModeFor is not exactly"},
		{"the conditions are or-ed", []liveEdit{{main, `"1" && given["test.run"]`, `"1" || given["test.run"]`}}, "liveModeFor is not exactly"},
		{"the run name constant is loosened", []liveEdit{{main, `liveTestName   = "TestLiveTracer"`, `liveTestName   = "TestLive"`}}, "liveTestName does not hold its pinned value"},
		{"the pattern loses its anchors", []liveEdit{{main, `liveRunPattern = "^" + liveTestName + "$"`, `liveRunPattern = liveTestName`}}, "liveRunPattern does not hold its pinned value"},
		{"the opt-in variable is another name", []liveEdit{{main, `liveOptInVar   = "GATEWAY_LIVE_TESTS"`, `liveOptInVar   = "GATEWAY_LIVE"`}}, "liveOptInVar does not hold its pinned value"},
		{"the mode is decided another way", []liveEdit{{main, `return liveModeFor(os.Getenv(liveOptInVar), given)`, `return true`}}, "liveRealMode does not decide through"},
		{"TestMain no longer asks liveRealMode", []liveEdit{{main, `real := liveRealMode()`, `real := true`}}, "does not decide the mode through liveRealMode"},
		{"the live test no longer skips outside real mode", []liveEdit{{live, `if !realMode {`, `if realMode {`}}, "does not begin by skipping"},
		{"a second live test", []liveEdit{{live, ``, "\nfunc TestLiveAgain(t *testing.T) {}\n"}}, "a test other than TestLiveTracer"},
		{"a file loses its build tag", []liveEdit{{live, "//go:build live\n", ""}}, "not the build constraint"},
		{"a file widens its build tag", []liveEdit{{opn, "//go:build live\n", "//go:build live || ignore\n"}}, "not the build constraint"},
		{"a non-test source file is added", []liveEdit{{liveGDir + "/export.go", ``, "//go:build live\n\npackage livetracer\n"}}, "not a _test.go file"},
		{"doc.go gains an import", []liveEdit{{doc, "package livetracer", "package livetracer\n\nimport \"os\"\n\nvar _ = os.Args"}}, "doc.go must hold"},
		{"doc.go gains a declaration", []liveEdit{{doc, "", "\nvar x = 1\n"}}, "doc.go must hold"},
		{"a subdirectory appears", []liveEdit{{liveGDir + "/sub/x.txt", ``, "x"}}, "subdirectory"},
		{"a non-Go file appears", []liveEdit{{liveGDir + "/notes.txt", ``, "x"}}, "not Go source"},

		// the ceiling, the deadline, one run
		{"the ceiling is raised past the cap", []liveEdit{{live, `liveMaxOpens = 18`, `liveMaxOpens = 26`}}, "outside the allowed range"},
		{"the ceiling is zero", []liveEdit{{live, `liveMaxOpens = 18`, `liveMaxOpens = 0`}}, "outside the allowed range"},
		{"the ceiling is computed", []liveEdit{{live, `liveMaxOpens = 18`, `liveMaxOpens = 7 * 2`}}, "not an integer literal"},
		{"the DNS ceiling is decoupled", []liveEdit{{dns, `liveDNSCeiling = liveMaxOpens + 1`, `liveDNSCeiling = 100`}}, "liveDNSCeiling is not"},
		{"the deadline is lifted", []liveEdit{{live, `liveDeadline = 30 * time.Minute`, `liveDeadline = 300 * time.Minute`}}, "liveDeadline is outside"},
		{"the deadline is not a duration", []liveEdit{{live, `liveDeadline = 30 * time.Minute`, `liveDeadline = 30 * time.Second`}}, "liveDeadline is not"},
		{"the wrapper gets another ceiling", []liveEdit{{live, `newCountingOpener(next, liveMaxOpens`, `newCountingOpener(next, 99`}}, "not built with the ceiling constant"},
		{"the wrapper takes no slot by compare-and-swap", []liveEdit{{opn, `o.opens.CompareAndSwap(cur, cur+1)`, `true`}}, "compare-and-swap"},
		{"a second run call", []liveEdit{{live, `results, runErr = runner.RunAll(ctx)`, "results, runErr = runner.RunAll(ctx)\n\tif runErr != nil {\n\t\tresults, runErr = runner.RunAll(ctx)\n\t}"}}, "RunAll"},
		{"the run is repeated in a loop", []liveEdit{{live, `results, runErr = runner.RunAll(ctx)`, "for i := 0; i < 2; i++ {\n\t\t\tresults, runErr = runner.RunAll(ctx)\n\t\t}"}}, "RunAll"},
		{"the run happens in a closure", []liveEdit{{live, `results, runErr = runner.RunAll(ctx)`, "func() { results, runErr = runner.RunAll(ctx) }()"}}, "RunAll"},
		{"the store is not attested after", []liveEdit{{live, `after, aerr := harness.AttestStore(store.Path())`, `after, aerr := before, berr`}}, "AttestStore exactly twice"},
		{"the credentials are not loaded", []liveEdit{{live, `h.LoadCredentials(ctx, store)`, `error(nil)`}}, "LoadCredentials"},
		{"the fixture directory check is dropped", []liveEdit{{live, `checkLiveFixDir(d.fixDir`, `checkLiveFixDirX(d.fixDir`}}, "runLive does not call"},
		{"the deadline is not set", []liveEdit{{live, `context.WithTimeout(parent, liveDeadline)`, `context.WithCancel(parent)`}}, "WithTimeout"},

		// confinement
		{"net/http is imported", []liveEdit{{live, "import (\n", "import (\n\t\"net/http\"\n"}}, "closed list"},
		{"os/exec is imported", []liveEdit{{live, "import (\n", "import (\n\t\"os/exec\"\n"}}, "closed list"},
		{"a logger is imported", []liveEdit{{live, "import (\n", "import (\n\t\"log\"\n"}}, "closed list"},
		{"another module package is imported", []liveEdit{{live, "import (\n", "import (\n\t\"" + "{MODULE}" + "/internal/upstream/chatgpt/internal/gates\"\n"}}, "closed list"},
		{"the chatgpt root package is imported", []liveEdit{{live, "import (\n", "import (\n\t_ \"{MODULE}/internal/upstream/chatgpt\"\n"}}, "closed list"},
		{"a dot import", []liveEdit{{live, "import (\n", "import (\n\t. \"strings\"\n"}}, "dot import"},
		{"a connection is dialled", []liveEdit{{opn, ``, "\nfunc plantedDial() { net.Dial(\"tcp\", \"x\") }\n"}, {opn, "import (\n", "import (\n\t\"net\"\n"}}, "opens a connection"},
		{"a dialer outside the nameserver dial", []liveEdit{{opn, ``, "\nfunc plantedDialer() { _ = net.Dialer{} }\n"}, {opn, "import (\n", "import (\n\t\"net\"\n"}}, "opens a connection"},
		{"a listener", []liveEdit{{opn, ``, "\nfunc plantedListen() { net.Listen(\"tcp\", \"x\") }\n"}, {opn, "import (\n", "import (\n\t\"net\"\n"}}, "opens a connection"},
		{"a header is set", []liveEdit{{opn, ``, "\nfunc plantedHeader(r struct{ Header map[string]string }) { r.Header.Set(\"a\", \"b\") }\n"}}, "sets a header"},
		{"the transport test seam is named", []liveEdit{{opn, ``, "\nvar plantedSeam = transportSeam\n"}}, "test seam"},
		{"the test round tripper is named", []liveEdit{{opn, ``, "\nvar plantedRT TestRoundTripper\n"}}, "test seam"},
		{"the version names another client", []liveEdit{{live, `liveVersion = "dev"`, `liveVersion = "codex_cli_rs/1"`}}, "plain gateway version"},
		{"the transport takes another version", []liveEdit{{live, `tracer.NewTransport(store, liveVersion)`, `tracer.NewTransport(store, "x")`}}, "one version constant"},
		{"the store package is used beyond its errors", []liveEdit{{opn, ``, "\nvar plantedStore = codexstore.OpenStore\n"}}, "only for its error values"},
		{"the store is written", []liveEdit{{live, `before, berr := harness.AttestStore(store.Path())`, "before, berr := harness.AttestStore(store.Path())\n\tos.WriteFile(store.Path(), nil, 0o600)"}}, "writes to the filesystem"},
		{"a path is removed in the live test", []liveEdit{{live, `before, berr := harness.AttestStore(store.Path())`, "before, berr := harness.AttestStore(store.Path())\n\tos.Remove(store.Path())"}}, "never writes the store"},
		{"the pin tree call is widened", []liveEdit{{main, `os.RemoveAll(root)`, `os.Remove(root)`}}, "only the temporary pin tree"},

		// environment
		{"a second environment variable is read", []liveEdit{{main, ``, "\nvar plantedEnv = os.Getenv(\"HOME\")\n"}}, "variable other than the two pinned"},
		{"the fixture variable is read in the wrong file", []liveEdit{{main, ``, "\nvar plantedFix = os.Getenv(liveFixDirVar)\n"}}, "wrong file"},
		{"the opt-in is read in the live test", []liveEdit{{live, ``, "\nvar plantedOpt = os.Getenv(liveOptInVar)\n"}}, "wrong file"},
		{"an environment name that is not a constant", []liveEdit{{main, ``, "\nfunc plantedName(n string) string { return os.Getenv(n) }\n"}}, "not a constant"},
		{"LookupEnv", []liveEdit{{main, ``, "\nvar _, plantedLookup = os.LookupEnv(\"X\")\n"}}, "reads the environment"},
		{"Environ", []liveEdit{{live, ``, "\nvar plantedEnviron = os.Environ()\n"}}, "reads the environment"},
		{"the environment is changed outside main_test.go", []liveEdit{{live, ``, "\nfunc plantedSet() { os.Setenv(\"X\", \"y\") }\n"}}, "outside main_test.go"},

		// the terminal
		{"fmt.Println", []liveEdit{{rep, ``, "\nfunc plantedPrint() { fmt.Println(\"x\") }\n"}, {rep, "import (\n", "import (\n\t\"fmt\"\n"}}, "prints"},
		{"fmt.Fprintf to a stream", []liveEdit{{rep, ``, "\nfunc plantedFprint() { fmt.Fprintf(os.Stderr, \"x\") }\n"}, {rep, "import (\n", "import (\n\t\"fmt\"\n\t\"os\"\n"}}, "prints"},
		{"os.Stdout is named", []liveEdit{{rep, ``, "\nvar plantedOut = os.Stdout\n"}, {rep, "import (\n", "import (\n\t\"os\"\n"}}, "os.Stdout"},
		{"the builtin println", []liveEdit{{rep, ``, "\nfunc plantedBuiltin() { println(\"x\") }\n"}}, "builtin println"},
		{"a format off the closed list", []liveEdit{{live, `liveEmit("live: store %s", liveWord(out.Store))`, `liveEmit("live: store %s extra", liveWord(out.Store))`}}, "not on the closed list"},
		{"a format that is not a literal", []liveEdit{{live, `liveEmit("live: store %s", liveWord(out.Store))`, `liveEmit(out.Store)`}}, "not a string literal"},
		{"an argument that is not bounded", []liveEdit{{live, `liveEmit("live: store %s", liveWord(out.Store))`, `liveEmit("live: store %s", out.Store)`}}, "not a call to one of the six bounding"},
		{"an argument bounded by another function", []liveEdit{{live, `liveEmit("live: store %s", liveWord(out.Store))`, `liveEmit("live: store %s", strings.ToUpper(out.Store))`}}, "not a call to one of the six bounding"},
		{"a wrong argument count", []liveEdit{{live, `liveEmit("live: store %s", liveWord(out.Store))`, `liveEmit("live: store %s", liveWord(out.Store), liveWord("x"))`}}, "number of arguments"},
		{"a failed line with an argument", []liveEdit{{live, `liveEmit("live: failed: fixture_dir")`, `liveEmit("live: failed: fixture_dir %s", liveWord("x"))`}}, ""},
		{"t.Fatal takes a value", []liveEdit{{live, `t.Fatal("live: failed: root")`, `t.Fatal(err)`}}, "not a string literal"},
		{"t.Logf takes a value", []liveEdit{{live, `t.Fatal("live: failed: root")`, `t.Logf("%v", err)`}}, "not a string literal"},
		{"a printing method taken as a value elsewhere", []liveEdit{{opn, ``, "\nfunc plantedLogf(t *testing.T) { f := t.Logf; _ = f }\n"}, {opn, "import (\n", "import (\n\t\"testing\"\n"}}, "used as a value"},
		{"liveSink is pointed elsewhere", []liveEdit{{live, `liveSink = t.Logf`, `liveSink = nil; liveSink = func(string, ...any) {}`}}, "liveSink is assigned"},
		{"liveSink is assigned in another file", []liveEdit{{opn, ``, "\nfunc plantedSink() { liveSink = nil }\n"}}, "liveSink is assigned"},
		{"the nameserver dial is replaced outside a proof", []liveEdit{{opn, ``, "\nfunc plantedDNS() { liveDNSDial = nil }\n"}}, "liveDNSDial is assigned"},
	})
}

// TestLiveRunnerGatePingPhase plants violations of the ping phase (the model
// list, the loop, the runners, the chosen model, the stand-in hooks, the DNS name) and
// of the runner surface (no init, no parallel test, no stray opener or transport).
func TestLiveRunnerGatePingPhase(t *testing.T) {
	const (
		live = liveGDir + "/live_test.go"
		main = liveGDir + "/main_test.go"
		dns  = liveGDir + "/dns_test.go"
		opn  = liveGDir + "/opener_test.go"
		rep  = liveGDir + "/report_test.go"
		doc  = liveGDir + "/doc.go"
	)
	liveRunCases(t, []liveCase{
		// the ping phase
		{"a model id is added to the list", []liveEdit{{live, `"gpt-6.3-astra"}`, `"gpt-6.3-astra", "gpt-7"}`}}, "not exactly the four pinned ids"},
		{"the list order is changed", []liveEdit{{live, `"gpt-6-luna", "gpt-6.1-terra"`, `"gpt-6.1-terra", "gpt-6-luna"`}}, "not exactly the four pinned ids"},
		{"an id of the list is changed", []liveEdit{{live, `"gpt-6.2-sol"`, `"gpt-5.5"`}}, "not exactly the four pinned ids"},
		{"the list becomes a slice", []liveEdit{{live, `liveModels = [...]string{`, `liveModels = []string{`}}, "not an array literal"},
		{"the list is built from something else", []liveEdit{{live, `var liveModels = [...]string{"gpt-6-luna", "gpt-6.1-terra", "gpt-6.2-sol", "gpt-6.3-astra"}`, `var liveModels = [...]string{os.Getenv(liveFixDirVar), "gpt-6.1-terra", "gpt-6.2-sol", "gpt-6.3-astra"}`}}, "not exactly the four pinned ids"},
		{"the list is reassigned", []liveEdit{{opn, ``, "\nfunc plantedList() { liveModels[0] = \"x\" }\n"}}, "liveModels is assigned"},
		{"the list is sliced", []liveEdit{{opn, ``, "\nvar plantedSlice = liveModels[:]\n"}}, "sliced"},
		{"the list address is taken", []liveEdit{{opn, ``, "\nvar plantedAddr = &liveModels\n"}}, "address of liveModels"},
		{"a model id literal elsewhere", []liveEdit{{opn, ``, "\nvar plantedModel = \"gpt-6-luna\"\n"}}, "outside liveModels"},
		{"a single model constant is reintroduced", []liveEdit{{live, `liveVersion = "dev"`, "liveVersion = \"dev\"\n\tliveModel = \"gpt-5.5\""}}, "outside liveModels"},
		{"a runner over a literal model", []liveEdit{{live, `tracer.Config{Model: out.Chosen}`, `tracer.Config{Model: "x"}`}}, "other than the loop's id"},
		{"a runner over the first list entry only", []liveEdit{{live, `tracer.Config{Model: out.Chosen}`, `tracer.Config{Model: liveModels[0]}`}}, "other than the loop's id"},
		{"a runner with another setting", []liveEdit{{live, `tracer.Config{Model: out.Chosen}`, `tracer.Config{Model: out.Chosen, Effort: "high"}`}}, "field other than Model"},
		{"a third runner", []liveEdit{{live, `op.setPinging(false)`, "op.setPinging(false)\n\t_, _ = tracer.NewRunner(tracer.Config{Model: out.Chosen}, op)"}}, "exactly twice"},
		{"the ping loop is not over the list", []liveEdit{{live, `for _, id := range liveModels {`, `for _, id := range []string{"x"} {`}}, "exactly two ranges over liveModels"},
		{"the ping loop sends twice", []liveEdit{{live, `p, perr := send(ctx, op, id)`, "send(ctx, op, id)\n\t\tp, perr := send(ctx, op, id)"}}, "exactly one sender"},
		{"a second ping loop", []liveEdit{{live, `op.setPinging(false)`, "op.setPinging(false)\n\tfor _, id := range liveModels {\n\t\t_ = id\n\t}"}}, "exactly two ranges over liveModels"},
		{"a Run other than the one ping", []liveEdit{{live, `res, runErr := r.Run(ctx, id)`, `res, runErr := r.Run(ctx, tracer.T2)`}}, "a Run call other than"},
		{"the model list is set from the environment", []liveEdit{{live, `chosenWord := out.Chosen`, "chosenWord := out.Chosen\n\tout.Chosen = os.Getenv(liveFixDirVar)"}}, "chosen model"},
		{"the chosen model comes from a flag-shaped value", []liveEdit{{live, `out.Chosen = id`, `out.Chosen = p.Model`}}, "assigned from something other"},
		{"the chosen model is assigned outside the loop", []liveEdit{{live, `op.setPinging(false)`, "op.setPinging(false)\n\tout.Chosen = \"x\""}}, "chosen model"},
		{"the fixture variable is read inside the composition", []liveEdit{{live, `checkLiveFixDir(d.fixDir, d.root)`, `checkLiveFixDir(os.Getenv(liveFixDirVar), d.root)`}}, "environment is read other than"},
		{"a stand-in opener set by the live test", []liveEdit{{live, `opens:  &liveOpens,`, "opens:  &liveOpens,\n\t\topener: nil,"}}, "stand-in hook"},
		{"a stand-in ping assigned in the composition", []liveEdit{{live, `send := d.ping`, "d.ping = nil\n\tsend := d.ping"}}, "stand-in hook"},
		{"the DNS name is a literal", []liveEdit{{dns, `var pinnedHost = strings.Join([]string{"chatgpt", "com"}, ".")`, `var pinnedHost = "other.example"`}}, "pinnedHost is not the one name"},
		{"the DNS name has another half", []liveEdit{{dns, `[]string{"chatgpt", "com"}`, `[]string{"chatgpt", "net"}`}}, "pinnedHost is not the one name"},
		{"the process guard is built from another name", []liveEdit{{dns, `newDNSGuard(pinnedHost, liveDNSCeiling)`, `newDNSGuard("x", liveDNSCeiling)`}}, "liveDNS is not built"},
		{"a second guard is built", []liveEdit{{opn, ``, "\nvar plantedGuard = newDNSGuard(pinnedHost, 3)\n"}}, "outside the one process-wide"},
		{"the host is named elsewhere", []liveEdit{{opn, ``, "\nvar plantedHost = \"chatgpt.com\"\n"}}, "names the pinned host"},
		{"the ceiling is the old 14 plus the pings but the cap is raised", []liveEdit{{live, `liveMaxOpens = 18`, `liveMaxOpens = 21`}}, "outside the allowed range"},

		// the runner surface
		{"a func init", []liveEdit{{opn, ``, "\nfunc init() {}\n"}}, "func init"},
		{"a func init in a proof file", []liveEdit{{liveGDir + "/proof_ping_test.go", ``, "\nfunc init() {}\n"}}, "func init"},
		{"t.Parallel", []liveEdit{{live, `liveSink = t.Logf`, "t.Parallel()\n\tliveSink = t.Logf"}}, "t.Parallel"},
		{"t.Parallel in a proof", []liveEdit{{liveGDir + "/proof_ping_test.go", `func TestProofModelListIsFixed(t *testing.T) {`, "func TestProofModelListIsFixed(t *testing.T) {\n\tt.Parallel()"}}, "t.Parallel"},
		{"an Open outside the opener and the live test", []liveEdit{{rep, ``, "\nfunc plantedOpen(o interface{ Open(int) }) { o.Open(1) }\n"}}, "outside the counting opener"},
		{"a transport built in a proof", []liveEdit{{liveGDir + "/proof_ping_test.go", ``, "\nfunc plantedTransport() { tracer.NewTransport(nil, \"x\") }\n"}}, "outside the live composition"},
		{"RunAll in a proof file", []liveEdit{{liveGDir + "/proof_ping_test.go", ``, "\nfunc plantedRunAll(r *tracer.Runner) { r.RunAll(nil) }\n"}}, "RunAll in a proof file"},
	})
}

// TestLiveRunnerGateProtocolDiagnostics plants violations of the protocol-refusal
// diagnostics (the closed protocol line, the bounds, the ping clause, no
// decision on the facts), each with a control: the same place edited in a way the
// rules allow, which must stay clean.
func TestLiveRunnerGateProtocolDiagnostics(t *testing.T) {
	const (
		live = liveGDir + "/live_test.go"
		opn  = liveGDir + "/opener_test.go"
		rep  = liveGDir + "/report_test.go"
	)
	const (
		obsFacts  = `rec.Status, rec.Media, rec.HeaderNames = liveStatus(pr.Status()), liveMedia(string(pr.Media())), liveNames(pr.HeaderNames())`
		pingFacts = `rec.Status, rec.Media, rec.HeaderNames = liveStatus(sr.Status), liveMedia(sr.Media), liveNames(sr.HeaderNames)`
		pingLine  = `liveEmit("live: protocol ping status=%d media=%s names=%d body=%s", liveInt(p.Status), liveMedia(p.Media), liveInt(len(p.HeaderNames)), liveBody(p.Body))`
		clause    = "case pinging && liveIsProtocolRefusal(err):\n\t\treturn"
	)
	type pc struct {
		name           string
		plant, control []liveEdit
		want           string
	}
	cases := []pc{
		{"the media word is stored unbounded (opener)", []liveEdit{{opn, obsFacts, `rec.Status, rec.Media, rec.HeaderNames = liveStatus(pr.Status()), string(pr.Media()), liveNames(pr.HeaderNames())`}},
			[]liveEdit{{opn, obsFacts, `rec.Status, rec.Media, rec.HeaderNames = liveStatus(pr.Status()), liveMedia("none"), liveNames(pr.HeaderNames())`}}, "assigned other than through liveMedia"},
		{"the media word is stored unbounded (ping record)", []liveEdit{{live, pingFacts, `rec.Status, rec.Media, rec.HeaderNames = liveStatus(sr.Status), sr.Media, liveNames(sr.HeaderNames)`}},
			[]liveEdit{{live, pingFacts, `rec.Status, rec.Media, rec.HeaderNames = liveStatus(sr.Status), liveMedia("none"), liveNames(sr.HeaderNames)`}}, "assigned other than through liveMedia"},
		{"the media word is a literal", []liveEdit{{opn, obsFacts, `rec.Status, rec.Media, rec.HeaderNames = liveStatus(pr.Status()), "x", liveNames(pr.HeaderNames())`}},
			[]liveEdit{{opn, obsFacts, `rec.Status, rec.Media, rec.HeaderNames = liveStatus(pr.Status()), liveMedia("x"), liveNames(pr.HeaderNames())`}}, "assigned other than through liveMedia"},
		{"the header names are stored unbounded", []liveEdit{{opn, obsFacts, `rec.Status, rec.Media, rec.HeaderNames = liveStatus(pr.Status()), liveMedia(string(pr.Media())), pr.HeaderNames()`}},
			[]liveEdit{{opn, obsFacts, `rec.Status, rec.Media, rec.HeaderNames = liveStatus(pr.Status()), liveMedia(string(pr.Media())), liveNames(nil)`}}, "assigned other than through liveNames"},
		{"the status is stored unbounded", []liveEdit{{opn, obsFacts, `rec.Status, rec.Media, rec.HeaderNames = pr.Status(), liveMedia(string(pr.Media())), liveNames(pr.HeaderNames())`}},
			[]liveEdit{{opn, obsFacts, `rec.Status, rec.Media, rec.HeaderNames = liveStatus(liveStatus(pr.Status())), liveMedia(string(pr.Media())), liveNames(pr.HeaderNames())`}}, "Status() call that is not the argument of liveStatus"},
		{"the terminal line names a header", []liveEdit{{live, pingLine, `liveEmit("live: protocol ping status=%d media=%s names=%d body=%s", liveInt(p.Status), liveMedia(p.Media), liveWord(p.HeaderNames[0]), liveBody(p.Body))`}},
			[]liveEdit{{live, pingLine, `liveEmit("live: protocol ping status=%d media=%s names=%d body=%s", liveInt(p.Status), liveMedia(p.Media), liveInt(len(p.HeaderNames[:0])), liveBody(p.Body))`}}, "names argument is not liveInt(len(names))"},
		{"the terminal line prints the names count unbounded", []liveEdit{{live, pingLine, `liveEmit("live: protocol ping status=%d media=%s names=%d body=%s", liveInt(p.Status), liveMedia(p.Media), len(p.HeaderNames), liveBody(p.Body))`}},
			[]liveEdit{{live, pingLine, `liveEmit("live: protocol ping status=%d media=%s names=%d body=%s", liveInt(p.Status), liveMedia(p.Media), liveInt(len(p.HeaderNames)), liveBody(p.Body))`}}, "not a call to one of the six bounding"},
		{"the terminal line takes the media word through liveWord", []liveEdit{{live, pingLine, `liveEmit("live: protocol ping status=%d media=%s names=%d body=%s", liveInt(p.Status), liveWord(p.Media), liveInt(len(p.HeaderNames)), liveBody(p.Body))`}},
			[]liveEdit{{live, pingLine, `liveEmit("live: protocol ping status=%d media=%s names=%d body=%s", liveInt(p.Status), liveMedia(p.Media), liveInt(len(p.HeaderNames)), liveBody(p.Body))`}}, "media word is not bounded by liveMedia"},
		{"the terminal line takes the status through liveWord", []liveEdit{{live, pingLine, `liveEmit("live: protocol ping status=%d media=%s names=%d body=%s", liveWord("x"), liveMedia(p.Media), liveInt(len(p.HeaderNames)), liveBody(p.Body))`}},
			[]liveEdit{{live, pingLine, `liveEmit("live: protocol ping status=%d media=%s names=%d body=%s", liveInt(0), liveMedia(p.Media), liveInt(len(p.HeaderNames)), liveBody(p.Body))`}}, "status is not bounded by liveInt"},
		{"the terminal line is printed with %v", []liveEdit{{live, pingLine, `liveEmit("live: protocol ping status=%v media=%s names=%d body=%s", liveInt(p.Status), liveMedia(p.Media), liveInt(len(p.HeaderNames)), liveBody(p.Body))`}},
			[]liveEdit{{live, pingLine, `liveEmit("live: protocol ping status=%d media=%s names=%d body=%s", liveInt(p.Status), liveMedia(p.Media), liveInt(len(p.HeaderNames)), liveBody(p.Body))`}}, "not on the closed list"},
		{"the terminal line gains a field", []liveEdit{{live, pingLine, `liveEmit("live: protocol ping status=%d media=%s names=%d body=%s extra", liveInt(p.Status), liveMedia(p.Media), liveInt(len(p.HeaderNames)), liveBody(p.Body))`}},
			[]liveEdit{{live, pingLine, `liveEmit("live: protocol ping status=%d media=%s names=%d body=%s", liveInt(p.Status), liveMedia(p.Media), liveInt(len(p.HeaderNames)), liveBody(p.Body))`}}, "not on the closed list"},
		{"the terminal line gains an argument", []liveEdit{{live, pingLine, `liveEmit("live: protocol ping status=%d media=%s names=%d body=%s", liveInt(p.Status), liveMedia(p.Media), liveInt(len(p.HeaderNames)), liveWord("x"), liveBody(p.Body))`}},
			[]liveEdit{{live, pingLine, `liveEmit("live: protocol ping status=%d media=%s names=%d body=%s", liveInt(p.Status), liveMedia(p.Media), liveInt(len(p.HeaderNames)), liveBody(p.Body))`}}, "number of arguments"},
		{"the ping clause loses its guard", []liveEdit{{opn, clause, "case liveIsProtocolRefusal(err):\n\t\treturn // a protocol refusal"}},
			[]liveEdit{{opn, clause, "case pinging && liveIsProtocolRefusal(err):\n\t\treturn // the same clause, another comment"}}, "ping clause is not exactly"},
		{"the ping clause tests the class string", []liveEdit{{opn, clause, "case pinging && liveClassOf(err) == \"upstream_protocol\":\n\t\treturn // by class"}},
			[]liveEdit{{opn, clause, "case pinging && liveIsProtocolRefusal(err):\n\t\treturn // the same clause, another comment"}}, "exactly one protocol-refusal ping clause"},
		{"the ping clause does more than return", []liveEdit{{opn, clause, "case pinging && liveIsProtocolRefusal(err):\n\t\to.failures = 0\n\t\treturn // reset"}},
			[]liveEdit{{opn, clause, "case pinging && liveIsProtocolRefusal(err):\n\t\treturn // the same clause, another comment"}}, "ping clause is not exactly"},
		{"a second protocol clause", []liveEdit{{opn, `case pinging && errors.As(err, &se) && liveModelRefused(se):`, "case pinging && liveIsProtocolRefusal(err):\n\t\treturn\n\tcase pinging && errors.As(err, &se) && liveModelRefused(se):"}},
			[]liveEdit{{opn, `case pinging && errors.As(err, &se) && liveModelRefused(se):`, "case pinging && errors.As(err, &se) && liveModelRefused(se):"}}, "exactly one protocol-refusal ping clause"},
		{"the kind is no longer tested", []liveEdit{{opn, `pr.Kind() == transport.KindProtocol`, `pr.Kind() != 0`}},
			[]liveEdit{{opn, `pr.Kind() == transport.KindProtocol`, `transport.KindProtocol == pr.Kind()`}}, "must be named exactly once"},
		{"the protocol kind is named elsewhere", []liveEdit{{opn, ``, "\nvar plantedKind = transport.KindProtocol\n"}},
			[]liveEdit{{opn, ``, "\nvar plantedKind = transport.KindTimeout\n"}}, "named outside liveProtocolOf"},
		{"the class string is named", []liveEdit{{opn, ``, "\nvar plantedClass = \"upstream_protocol\"\n"}},
			[]liveEdit{{opn, ``, "\nvar plantedClass = \"upstream_other\"\n"}}, "the typed kind, never the class string"},
		{"a stop keyed on the media word", []liveEdit{{opn, `case ctx.Err() != nil:`, `case ctx.Err() != nil || rec.Media == "html":`}},
			[]liveEdit{{opn, `case ctx.Err() != nil:`, `case ctx.Err() != nil || rec.Accepted && !rec.Accepted:`}}, "feed no decision"},
		{"a stop keyed on the status accessor", []liveEdit{{opn, `case ctx.Err() != nil:`, `case ctx.Err() != nil || o.Status() == 302:`}},
			[]liveEdit{{opn, `case ctx.Err() != nil:`, `case ctx.Err() != nil || o.opens == nil:`}}, "feed no decision"},
		{"a stop keyed on the header names", []liveEdit{{opn, `case ctx.Err() != nil:`, `case ctx.Err() != nil || len(rec.HeaderNames) > 3:`}},
			[]liveEdit{{opn, `case ctx.Err() != nil:`, `case ctx.Err() != nil || len(rec.Class) > 300:`}}, "feed no decision"},
		{"a choice keyed on the media word", []liveEdit{{live, `if p.Accepted && out.Chosen == "" {`, `if p.Accepted && out.Chosen == "" && p.Media == "" {`}},
			[]liveEdit{{live, `if p.Accepted && out.Chosen == "" {`, `if p.Accepted && out.Chosen == "" && p.Model != "" {`}}, "feed no decision"},
		{"a break keyed on the names in the ping loop", []liveEdit{{live, `p, perr := send(ctx, op, id)`, "p, perr := send(ctx, op, id)\n\t\tif len(p.HeaderNames) > 0 {\n\t\t\tbreak\n\t\t}"}},
			[]liveEdit{{live, `p, perr := send(ctx, op, id)`, "p, perr := send(ctx, op, id)\n\t\tif len(p.Model) < 0 {\n\t\t\tbreak\n\t\t}"}}, "feed no decision"},
		{"a final stop keyed on a protocol fact", []liveEdit{{opn, `case runErr == nil:`, `case runErr == nil && len(o.obs) > 0 && o.obs[0].Media == "html":`}},
			[]liveEdit{{opn, `case runErr == nil:`, `case runErr == nil && len(o.obs) > 0 && o.obs[0].Class == "html":`}}, "feed no decision"},
	}
	_ = rep
	for _, c := range cases {
		c := c
		t.Run("planted: "+c.name, func(t *testing.T) { liveRunCases(t, []liveCase{{c.name, c.plant, c.want}}) })
		t.Run("control: "+c.name, func(t *testing.T) {
			files, module := liveTestTree(t)
			for _, e := range c.control {
				repl := strings.ReplaceAll(e.repl, "{MODULE}", module)
				cur, existed := files[e.file]
				switch {
				case e.old == "" && !existed:
					files[e.file] = repl
				case e.old == "":
					files[e.file] = cur + repl
				default:
					if strings.Count(cur, e.old) != 1 {
						t.Fatalf("the text to replace is present %d times in %s: %q", strings.Count(cur, e.old), e.file, e.old)
					}
					files[e.file] = strings.Replace(cur, e.old, repl, 1)
				}
			}
			if hits := liveRunTree(t, files); len(hits) != 0 {
				t.Errorf("the control is flagged: %v", hits)
			}
		})
	}
}

// TestLiveRunnerGatePackageShape covers the fail-closed cases: nothing to scan, a
// directory without a live file, and an importer elsewhere in the module.
func TestLiveRunnerGatePackageShape(t *testing.T) {
	t.Run("the directory is missing", func(t *testing.T) {
		files, _ := liveTestTree(t)
		for k := range files {
			if strings.HasPrefix(k, liveGDir+"/") {
				delete(files, k)
			}
		}
		liveWantHit(t, liveRunTree(t, files), "missing or unreadable")
	})
	t.Run("the directory holds only doc.go", func(t *testing.T) {
		files, _ := liveTestTree(t)
		for k := range files {
			if strings.HasPrefix(k, liveGDir+"/") && !strings.HasSuffix(k, "/doc.go") {
				delete(files, k)
			}
		}
		liveWantHit(t, liveRunTree(t, files), "no live-tagged test file")
	})
	t.Run("a file does not parse", func(t *testing.T) {
		files, _ := liveTestTree(t)
		files[liveGDir+"/broken_test.go"] = "//go:build live\n\npackage livetracer\n\nfunc {"
		liveWantHit(t, liveRunTree(t, files), "does not parse")
	})
	t.Run("a file of the package is empty", func(t *testing.T) {
		files, _ := liveTestTree(t)
		files[liveGDir+"/empty_test.go"] = "\n\n"
		liveWantHit(t, liveRunTree(t, files), "not parse")
	})
	t.Run("another package imports the live runner", func(t *testing.T) {
		files, module := liveTestTree(t)
		files["internal/other/imp.go"] = "package other\n\nimport _ \"" + module + "/" + liveGDir + "\"\n"
		liveWantHit(t, liveRunTree(t, files), "nothing may import it")
	})
	t.Run("a test file of another package imports the live runner", func(t *testing.T) {
		files, module := liveTestTree(t)
		files["internal/other/imp_test.go"] = "package other\n\nimport _ \"" + module + "/" + liveGDir + "\"\n"
		liveWantHit(t, liveRunTree(t, files), "nothing may import it")
	})
	t.Run("no go.mod", func(t *testing.T) {
		files, _ := liveTestTree(t)
		delete(files, "go.mod")
		if _, err := RunLiveRunnerGate(writeTree(t, files)); err == nil {
			t.Error("a tree without go.mod was accepted")
		}
	})
}

// TestLiveRunnerGateSourceIsClean keeps the gate's own definitions clear of the
// names it forbids in the runner (it reads them by assembling or by listing, never
// by using them).
func TestLiveRunnerGateSourceIsClean(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(repoRoot(t), "internal", "gates", "livetracer_gates.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{Join("GATEWAY_LIVE", "_TESTS=1"), "net/http\"", "os/exec\""} {
		if strings.Contains(string(b), bad) {
			t.Errorf("the gate source holds %q", bad)
		}
	}
}

// TestLiveRunnerGateLiteBody plants violations of the second-arrangement ping rules (the
// trigger, the loop, the body token, the lite_body stop, no body key and no body
// function in the runner), each with a control: the
// same place edited in a way the rules allow, which must stay clean.
func TestLiveRunnerGateLiteBody(t *testing.T) {
	const (
		live = liveGDir + "/live_test.go"
		opn  = liveGDir + "/opener_test.go"
	)
	const (
		trigger = `if runErr == nil && ctx.Err() == nil && op.stopped() == "" && out.Chosen == "" {`
		guard   = `if i >= len(aPings) || !aPings[i].protocol {`
		sendB   = `p, perr := sendLite(ctx, op, id)`
		liteSet = "out.LiteBody = true"
	)
	type pc struct {
		name           string
		plant, control []liveEdit
		want           string
	}
	cases := []pc{
		{"the trigger drops the no-model condition", []liveEdit{{live, trigger, `if runErr == nil && ctx.Err() == nil && op.stopped() == "" {`}},
			[]liveEdit{{live, trigger, "// the trigger, unchanged\n\t" + trigger}}, "one if whose condition is exactly"},
		{"the trigger drops the no-stop condition", []liveEdit{{live, trigger, `if runErr == nil && ctx.Err() == nil && out.Chosen == "" {`}},
			[]liveEdit{{live, trigger, "// the trigger, unchanged\n\t" + trigger}}, "one if whose condition is exactly"},
		{"the guard no longer skips non-protocol ids", []liveEdit{{live, guard, `if i >= len(aPings) {`}},
			[]liveEdit{{live, guard, "// the guard, unchanged\n\t\t\t" + guard}}, "does not start with the guard"},
		{"the guard reads the status instead", []liveEdit{{live, guard, `if i >= len(aPings) || aPings[i].Status == 0 {`}},
			[]liveEdit{{live, guard, "// the guard, unchanged\n\t\t\t" + guard}}, "does not start with the guard"},
		{"the second-arrangement ping is retried", []liveEdit{{live, sendB, "_, _ = sendLite(ctx, op, id)\n\t\t\t" + sendB}},
			[]liveEdit{{live, sendB, "_ = id\n\t\t\t" + sendB}}, "exactly one sender"},
		{"an inner loop in the second-arrangement loop", []liveEdit{{live, sendB, sendB + "\n\t\t\tfor k := 0; k < 2; k++ {\n\t\t\t\t_ = k\n\t\t\t}"}},
			[]liveEdit{{live, sendB, sendB + "\n\t\t\t_ = p.Model"}}, "a loop inside the second-arrangement loop"},
		{"the second-arrangement loop chooses a model", []liveEdit{{live, liteSet, liteSet + "\n\t\t\t\tout.Chosen = id"}},
			[]liveEdit{{live, liteSet, liteSet + " // a body B acceptance chooses nothing"}}, "assigns the chosen model"},
		{"the lite flag is set on any ping", []liveEdit{{live, "if p.Accepted {\n\t\t\t\t" + liteSet, "if true {\n\t\t\t\t" + liteSet}},
			[]liveEdit{{live, "if p.Accepted {\n\t\t\t\t" + liteSet, "if p.Accepted {\n\t\t\t\t" + liteSet + " // noted"}}, "set outside `if p.Accepted`"},
		{"the lite_body stop is assigned unconditionally", []liveEdit{{live, `if out.LiteBody {`, `if true {`}},
			[]liveEdit{{live, `if out.LiteBody {`, "// the stop word of a body B acceptance\n\t\tif out.LiteBody {"}}, "outside the `if out.LiteBody` condition"},
		{"the body label is never switched back", []liveEdit{{live, `op.setBody(liveBodyA)`, `op.setBody(liveBodyB)`}},
			[]liveEdit{{live, `op.setBody(liveBodyA)`, "op.setBody(liveBodyA) // back to the plain label"}}, "body label"},
		{"the stop word changes", []liveEdit{{opn, `stopLiteBody     = "lite_body"`, `stopLiteBody     = "lite body"`}},
			[]liveEdit{{opn, `stopLiteBody     = "lite_body"`, `stopLiteBody     = "lite_" + "body"`}}, "does not hold its pinned value"},
		{"the second ping case is named from the plain caller", []liveEdit{{live, `livePingCase(ctx, op, model, tracer.T1B, liveBodyB)`, `livePingCase(ctx, op, model, tracer.T1, liveBodyB)`}},
			[]liveEdit{{live, `livePingCase(ctx, op, model, tracer.T1B, liveBodyB)`, `livePingCase(ctx, op, model, tracer.T1B, liveBodyB) // the second arrangement`}}, "livePingCase is called other than"},
		{"the body label is wrong for the case", []liveEdit{{live, `livePingCase(ctx, op, model, tracer.T1, liveBodyA)`, `livePingCase(ctx, op, model, tracer.T1, liveBodyB)`}},
			[]liveEdit{{live, `livePingCase(ctx, op, model, tracer.T1, liveBodyA)`, `livePingCase(ctx, op, model, tracer.T1, liveBodyA) // plain`}}, "livePingCase is called other than"},
		{"the protocol flag is read elsewhere", []liveEdit{{opn, ``, "\nvar plantedFlag = func(r pingRec) bool { return r.protocol }\n"}},
			[]liveEdit{{opn, ``, "\nvar plantedFlag = func(r pingRec) bool { return r.Accepted }\n"}}, "protocol flag is used outside"},
		{"a body key in the runner", []liveEdit{{opn, ``, "\nvar plantedKey = \"instructions\"\n"}},
			[]liveEdit{{opn, ``, "\nvar plantedKey = \"instruction\"\n"}}, "request body key or role word"},
		{"a role word in the runner", []liveEdit{{live, ``, "\nvar plantedRole = \"developer\"\n"}},
			[]liveEdit{{live, ``, "\nvar plantedRole = \"developers\"\n"}}, "request body key or role word"},
		{"the runner names the body function", []liveEdit{{live, ``, "\nvar plantedFn = tracer.PingBodyLite\n"}},
			[]liveEdit{{live, ``, "\nvar plantedFn = tracer.T1B\n"}}, "names the tracer's body function"},
		{"the runner marshals a composite literal", []liveEdit{{opn, ``, "\nvar plantedBody, _ = json.Marshal(struct{ A int }{1})\n"}},
			[]liveEdit{{opn, ``, "\nvar plantedBody, _ = json.Marshal(plantedVal)\n"}}, "builds no request body"},
		{"the runner marshals a map literal with indentation", []liveEdit{{opn, ``, "\nvar plantedBody, _ = json.MarshalIndent(map[string]any{\"a\": 1}, \"\", \" \")\n"}},
			[]liveEdit{{opn, ``, "\nvar plantedBody, _ = json.MarshalIndent(liveRecord{}, \"\", \" \")\n"}}, "builds no request body"},
		{"the ping line's body token is unbounded", []liveEdit{{live, `liveInt(p.Events), liveBody(p.Body))`, `liveInt(p.Events), liveWord(p.Body))`}},
			[]liveEdit{{live, `liveInt(p.Events), liveBody(p.Body))`, `liveInt(p.Events), liveBody(liveBodyA))`}}, "ping line's body token"},
		{"the ping line loses the body token", []liveEdit{{live, `events=%d body=%s"`, `events=%d"`}},
			[]liveEdit{{live, `events=%d body=%s"`, `events=%d body=%s"`}}, "not on the closed list"},
		{"the protocol step line's body token is unbounded", []liveEdit{{live, `liveInt(len(sr.HeaderNames)), liveBody(liveBodyA))`, `liveInt(len(sr.HeaderNames)), liveWord("a"))`}},
			[]liveEdit{{live, `liveInt(len(sr.HeaderNames)), liveBody(liveBodyA))`, `liveInt(len(sr.HeaderNames)), liveBody(liveBodyB))`}}, "protocol line's body token"},
	}
	for _, c := range cases {
		c := c
		t.Run("planted: "+c.name, func(t *testing.T) { liveRunCases(t, []liveCase{{c.name, c.plant, c.want}}) })
		t.Run("control: "+c.name, func(t *testing.T) {
			files, module := liveTestTree(t)
			for _, e := range c.control {
				repl := strings.ReplaceAll(e.repl, "{MODULE}", module)
				cur, existed := files[e.file]
				switch {
				case e.old == "" && !existed:
					files[e.file] = repl
				case e.old == "":
					files[e.file] = cur + repl
				default:
					if strings.Count(cur, e.old) != 1 {
						t.Fatalf("the text to replace is present %d times in %s: %q", strings.Count(cur, e.old), e.file, e.old)
					}
					files[e.file] = strings.Replace(cur, e.old, repl, 1)
				}
			}
			if hits := liveRunTree(t, files); len(hits) != 0 {
				t.Errorf("the control is flagged: %v", hits)
			}
		})
	}
}

// TestLiveRunnerGateAcceptedNeedsAnEvent plants violations of the ping rule
// (accepted needs an opened stream and at least one complete event),
// each with a control: the same place edited in a way the rule allows.
func TestLiveRunnerGateAcceptedNeedsAnEvent(t *testing.T) {
	const live = liveGDir + "/live_test.go"
	const (
		assign = `rec.Accepted = livePingAccepted(sr)`
		fn     = `func livePingAccepted(sr *tracer.StepResult) bool { return sr.Accepted && len(sr.Events) > 0 }`
		cond   = `if sr.Accepted && len(sr.Events) == 0 && (class == "" || class == liveClassMalformed) {`
	)
	type pc struct {
		name           string
		plant, control []liveEdit
		want           string
	}
	cases := []pc{
		{"an accepted-but-empty ping chooses a model (the step flag is copied)", []liveEdit{{live, assign, `rec.Accepted = sr.Accepted`}},
			[]liveEdit{{live, assign, assign + " // the accepted decision"}}, "ping accepted assignment:"},
		{"the event test is dropped from the decision", []liveEdit{{live, `sr.Accepted && len(sr.Events) > 0 && sr.ObjectEvents > 0 && !sr.FailureEvent`, `sr.Accepted && sr.ObjectEvents > 0 && !sr.FailureEvent`}},
			[]liveEdit{{live, `sr.Accepted && len(sr.Events) > 0 && sr.ObjectEvents > 0 && !sr.FailureEvent`, "sr.Accepted && len(sr.Events) > 0 && sr.ObjectEvents > 0 && !sr.FailureEvent // accepted needs events"}}, "ping accepted rule:"},
		{"the event test is weakened to zero or more", []liveEdit{{live, `len(sr.Events) > 0 && sr.ObjectEvents > 0`, `len(sr.Events) >= 0 && sr.ObjectEvents > 0`}},
			[]liveEdit{{live, `len(sr.Events) > 0 && sr.ObjectEvents > 0`, `len(sr.Events) > 0 && sr.ObjectEvents > 0`}}, "ping accepted rule:"},
		{"the object-event term is dropped from the decision (a ping of non-object data only would choose a model)", []liveEdit{{live, `len(sr.Events) > 0 && sr.ObjectEvents > 0 && !sr.FailureEvent`, `len(sr.Events) > 0 && !sr.FailureEvent`}},
			[]liveEdit{{live, `len(sr.Events) > 0 && sr.ObjectEvents > 0 && !sr.FailureEvent`, `len(sr.Events) > 0 && sr.ObjectEvents > 0 && !sr.FailureEvent`}}, "ping accepted rule:"},
		{"the object-event term is weakened to zero or more", []liveEdit{{live, `sr.ObjectEvents > 0 && !sr.FailureEvent`, `sr.ObjectEvents >= 0 && !sr.FailureEvent`}},
			[]liveEdit{{live, `sr.ObjectEvents > 0 && !sr.FailureEvent`, `sr.ObjectEvents > 0 && !sr.FailureEvent`}}, "ping accepted rule:"},
		{"the no-failure-event term is dropped from the decision (a failing stream would choose a model)", []liveEdit{{live, `sr.ObjectEvents > 0 && !sr.FailureEvent`, `sr.ObjectEvents > 0`}},
			[]liveEdit{{live, `sr.ObjectEvents > 0 && !sr.FailureEvent`, `sr.ObjectEvents > 0 && !sr.FailureEvent`}}, "ping accepted rule:"},
		{"the no-failure-event term is inverted", []liveEdit{{live, `sr.ObjectEvents > 0 && !sr.FailureEvent`, `sr.ObjectEvents > 0 && sr.FailureEvent`}},
			[]liveEdit{{live, `sr.ObjectEvents > 0 && !sr.FailureEvent`, `sr.ObjectEvents > 0 && !sr.FailureEvent`}}, "ping accepted rule:"},
		{"the ping is accepted by a second assignment", []liveEdit{{live, assign, assign + "\n\t\trec.Accepted = true"}},
			[]liveEdit{{live, assign, assign + "\n\t\t_ = rec.Accepted"}}, "ping accepted assignment:"},
		{"the ping is accepted by an assignment outside livePingCase", []liveEdit{{live, ``, "\nfunc plantedAccept(r *pingRec) { r.Accepted = true }\n"}},
			[]liveEdit{{live, ``, "\nfunc plantedAccept(r *pingRec) bool { return r.Accepted }\n"}}, "ping accepted assignment:"},
		{"a ping record literal sets Accepted", []liveEdit{{live, ``, "\nvar plantedRec = pingRec{Accepted: true}\n"}},
			[]liveEdit{{live, ``, "\nvar plantedRec = pingRec{Model: \"x\"}\n"}}, "ping accepted assignment:"},
		{"the truncation condition is widened", []liveEdit{{live, cond, `if sr.Accepted && len(sr.Events) == 0 {`}},
			[]liveEdit{{live, cond, cond}}, "ping class rule:"},
		{"the truncation word changes", []liveEdit{{live, `liveClassTruncated = "upstream_truncated"`, `liveClassTruncated = "upstream_ok"`}},
			[]liveEdit{{live, `liveClassTruncated = "upstream_truncated"`, `liveClassTruncated = "upstream_" + "truncated"`}}, "ping class rule:"},
		{"the object-less stream rule is widened to any class", []liveEdit{{live, `sr.ObjectEvents == 0 && !sr.FailureEvent && (class == "" || class == liveClassMalformed)`, `sr.ObjectEvents == 0 && !sr.FailureEvent`}},
			[]liveEdit{{live, `sr.ObjectEvents == 0 && !sr.FailureEvent && (class == "" || class == liveClassMalformed)`, `sr.ObjectEvents == 0 && !sr.FailureEvent && (class == "" || class == liveClassMalformed)`}}, "ping class rule:"},
		{"the object-less stream rule names a new class word", []liveEdit{{live, `return tracer.ClassNoObject`, `return "no_object"`}},
			[]liveEdit{{live, `return tracer.ClassNoObject`, `return tracer.ClassNoObject`}}, "ping class rule:"},
		{"the object-less stream rule is dropped", []liveEdit{{live, `	if sr.Accepted && len(sr.Events) > 0 && sr.ObjectEvents == 0 && !sr.FailureEvent && (class == "" || class == liveClassMalformed) {
		return tracer.ClassNoObject
	}
`, ``}},
			[]liveEdit{{live, `	if sr.Accepted && len(sr.Events) > 0 && sr.ObjectEvents == 0 && !sr.FailureEvent && (class == "" || class == liveClassMalformed) {
		return tracer.ClassNoObject
	}
`, `	if sr.Accepted && len(sr.Events) > 0 && sr.ObjectEvents == 0 && !sr.FailureEvent && (class == "" || class == liveClassMalformed) {
		return tracer.ClassNoObject
	}
`}}, "ping class rule:"},
	}
	for _, c := range cases {
		c := c
		t.Run("planted: "+c.name, func(t *testing.T) { liveRunCases(t, []liveCase{{c.name, c.plant, c.want}}) })
		t.Run("control: "+c.name, func(t *testing.T) {
			files, module := liveTestTree(t)
			for _, e := range c.control {
				repl := strings.ReplaceAll(e.repl, "{MODULE}", module)
				cur, existed := files[e.file]
				switch {
				case e.old == "" && !existed:
					files[e.file] = repl
				case e.old == "":
					files[e.file] = cur + repl
				default:
					if strings.Count(cur, e.old) != 1 {
						t.Fatalf("the text to replace is present %d times in %s: %q", strings.Count(cur, e.old), e.file, e.old)
					}
					files[e.file] = strings.Replace(cur, e.old, repl, 1)
				}
			}
			if hits := liveRunTree(t, files); len(hits) != 0 {
				t.Errorf("the control is flagged: %v", hits)
			}
		})
	}
}
