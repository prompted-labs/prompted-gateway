package gates

import (
	"regexp"
	"testing"
)

// Tests of the transport caps gate (the transport's caps and timers). This file
// uses the prefix transportCaps for its own names and the shared helpers
// tportExpect, tportMutate, tportAppend, tportRealSources, tportRequireScanned and
// credCopyOf.

// TestTransportCapsGateRealTree: the real transport source has no violation, the
// scan is not vacuous, and an empty tree is flagged, not passed.
func TestTransportCapsGateRealTree(t *testing.T) {
	tportRequireScanned(t, transportCapsDir)
	hits, err := RunTransportCapsGate(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	if v := CredentialViolations(hits); len(v) != 0 {
		t.Errorf("violations: %v", v)
	}
	tportExpect(t, map[string]string{"internal/x/x.go": "package x\n"}, RunTransportCapsGate, true, "transport caps")
	tportExpect(t, map[string]string{transportCapsDir + "x_test.go": "package transport\n"}, RunTransportCapsGate, true, "transport caps")
}

// TestTransportCapsGateOnRealSource: every cap and timer raised (and lowered), a
// default scaled at the point of use, a field added to Config and an environment
// read, each planted into a copy of the real source and each red, each with a
// control that stays green.
func TestTransportCapsGateOnRealSource(t *testing.T) {
	files := tportRealSources(t, transportCapsDir)
	tportExpect(t, credCopyOf(files), RunTransportCapsGate, false, "")
	type plant struct{ name, re, bad, ok string }
	rx := regexp.MustCompile
	var plants []plant
	raise := func(name, re, bad, ok string) { plants = append(plants, plant{name, re, bad, ok}) }
	raise("the line cap is raised", `defaultMaxLineBytes   = 1 << 20  `, `defaultMaxLineBytes   = 2 << 20  `, `defaultMaxLineBytes   = 1 << 20  `)
	raise("the event cap is raised", `defaultMaxEventBytes  = 4 << 20  `, `defaultMaxEventBytes  = 8 << 20  `, `defaultMaxEventBytes  = 4 << 20  `)
	raise("the stream cap is raised", `defaultMaxStreamBytes = 256 << 20`, `defaultMaxStreamBytes = 512 << 20`, `defaultMaxStreamBytes = 256 << 20`)
	raise("the stream cap is lowered", `defaultMaxStreamBytes = 256 << 20`, `defaultMaxStreamBytes = 128 << 20`, `defaultMaxStreamBytes = 256 << 20`)
	raise("the first-event timer is raised", `defaultFirstEventTimeout = 120 \* time\.Second`, `defaultFirstEventTimeout = 121 * time.Second`, `defaultFirstEventTimeout = 120 * time.Second`)
	raise("the idle timer is raised", `defaultIdleTimeout       = 300 \* time\.Second`, `defaultIdleTimeout       = 301 * time.Second`, `defaultIdleTimeout       = 300 * time.Second`)
	raise("the total timer is raised", `defaultTotalTimeout      = 30 \* time\.Minute`, `defaultTotalTimeout      = 31 * time.Minute`, `defaultTotalTimeout      = 30 * time.Minute`)
	raise("the connect timer is raised", `defaultConnectTimeout    = 10 \* time\.Second`, `defaultConnectTimeout    = 11 * time.Second`, `defaultConnectTimeout    = 10 * time.Second`)
	raise("the error body bound is raised", `errorBodyLimit = 64 << 10`, `errorBodyLimit = 65 << 10`, `errorBodyLimit = 64 << 10`)
	raise("a cap is written as an expression the gate cannot evaluate", `defaultMaxLineBytes   = 1 << 20  `, `defaultMaxLineBytes   = transportCapsSomething`, `defaultMaxLineBytes   = 1 << 20  `)
	raise("a default is scaled where it is applied", `cfg\.MaxStreamBytes = defaultMaxStreamBytes`, `cfg.MaxStreamBytes = defaultMaxStreamBytes * 2`, `cfg.MaxStreamBytes = defaultMaxStreamBytes`)
	raise("a default is replaced by a literal where it is applied", `cfg\.IdleTimeout = defaultIdleTimeout`, `cfg.IdleTimeout = 1 << 40`, `cfg.IdleTimeout = defaultIdleTimeout`)
	raise("Config gains a switch", `MaxStreamBytes int64 `, "MaxStreamBytes int64 \n\tSniff bool\n\t", `MaxStreamBytes int64 `)
	raise("the window is made a field", `TestRoundTripper http\.RoundTripper`, "Window int\n\tTestRoundTripper http.RoundTripper", `TestRoundTripper http.RoundTripper`)
	raise("the environment is read", `return cfg, nil\n\}`, "_ = os.Getenv(\"X\")\n\treturn cfg, nil\n}", "_ = len(\"X\")\n\treturn cfg, nil\n}")
	for _, p := range plants {
		t.Run("planted: "+p.name, func(t *testing.T) {
			tportExpect(t, tportMutate(t, files, rx(p.re), p.bad), RunTransportCapsGate, true, "transport caps")
		})
		t.Run("control: "+p.name, func(t *testing.T) {
			tportExpect(t, tportMutate(t, files, rx(p.re), p.ok), RunTransportCapsGate, false, "")
		})
	}
	t.Run("planted: the environment is read in another file", func(t *testing.T) {
		tportExpect(t, tportAppend(files, transportCapsDir+"transport.go", "func transportCapsRogue() string { return os.Getenv(\"X\") }\n"), RunTransportCapsGate, true, "environment: ")
	})
	t.Run("control: another file reads nothing", func(t *testing.T) {
		tportExpect(t, tportAppend(files, transportCapsDir+"transport.go", "func transportCapsRogue() int { return len(\"X\") }\n"), RunTransportCapsGate, false, "")
	})
}
