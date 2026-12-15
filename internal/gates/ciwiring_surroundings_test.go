package gates

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCIWiringSurroundings: the neighbours of the two required steps that switch
// them off without touching them. The real workflow stays clean; each planted
// neutraliser is reported and each harmless near-miss is not.
func TestCIWiringSurroundings(t *testing.T) {
	root := repoRoot(t)
	b, err := os.ReadFile(filepath.Join(root, CIWorkflowPath))
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if p := CheckCIWiring(src); len(p) != 0 {
		t.Fatalf("real workflow is not clean: %v", p)
	}

	const trigger = "on:\n  push:\n  pull_request:\n  workflow_dispatch:\n"
	jobPlant := func(job, add string) func(string) string {
		return func(s string) string { return ciPlant(t, s, "\n  "+job+":\n", "\n  "+job+":\n"+add, 1) }
	}
	top := func(add string) func(string) string {
		return func(s string) string { return ciPlant(t, s, "\njobs:\n", "\n"+add+"jobs:\n", 1) }
	}
	rep := func(old, repl string) func(string) string {
		return func(s string) string { return ciPlant(t, s, old, repl, 1) }
	}

	red := []struct {
		name string
		mut  func(string) string
		want string
	}{
		{"on reduced to workflow_dispatch", rep(trigger, "on:\n  workflow_dispatch:\n"), "does not list push"},
		{"on without pull_request", rep(trigger, "on:\n  push:\n  workflow_dispatch:\n"), "does not list pull_request"},
		{"on without push", rep(trigger, "on:\n  pull_request:\n"), "does not list push"},
		{"on inline word", rep(trigger, "on: workflow_dispatch\n"), "does not list push"},
		{"on inline list missing pull_request", rep(trigger, "on: [push, workflow_dispatch]\n"), "does not list pull_request"},
		{"on flow map missing push", rep(trigger, "on: {pull_request: {}}\n"), "does not list push"},
		{"on block list missing push", rep(trigger, "on:\n  - pull_request\n"), "does not list push"},
		{"on removed", rep(trigger, ""), "on"},
		{"workflow-level defaults", top("defaults:\n  run:\n    shell: \"true {0}\"\n"), "defaults:"},
		{"job-level defaults on check", jobPlant("check", "    defaults:\n      run:\n        shell: \"true {0}\"\n"), "defaults:"},
		{"workflow-level MAKEFLAGS", top("env:\n  MAKEFLAGS: -n\n"), "MAKEFLAGS"},
		{"workflow-level MAKE", top("env:\n  MAKE: true\n"), "MAKE"},
		{"workflow-level SHELL", top("env:\n  SHELL: /bin/true\n"), "SHELL"},
		{"workflow-level BASH_ENV", top("env:\n  BASH_ENV: x.sh\n"), "BASH_ENV"},
		{"workflow-level flow-map MAKEFLAGS", top("env: {MAKEFLAGS: -n}\n"), "MAKEFLAGS"},
		{"job-level MAKEFLAGS on check", jobPlant("check", "    env:\n      MAKEFLAGS: -n\n"), "MAKEFLAGS"},
		{"job-level MAKEFLAGS on secret-scan", jobPlant("secret-scan", "    env:\n      MAKEFLAGS: -n\n"), "MAKEFLAGS"},
		{"job-level BASH_ENV", jobPlant("check", "    env:\n      BASH_ENV: x.sh\n"), "BASH_ENV"},
		{"job-level permissions write", jobPlant("check", "    permissions:\n      contents: write\n"), "not read-only"},
		{"job-level permissions write-all", jobPlant("check", "    permissions: write-all\n"), "not read-only"},
		{"job-level permissions id-token", jobPlant("supply-chain", "    permissions:\n      contents: read\n      id-token: write\n"), "not read-only"},
		{"job-level permissions flow write", jobPlant("check", "    permissions: {contents: write}\n"), "not read-only"},
		{"job-level timeout-minutes 1", jobPlant("check", "    timeout-minutes: 1\n"), "below the floor"},
		{"job-level timeout-minutes 9", jobPlant("secret-scan", "    timeout-minutes: 9\n"), "below the floor"},
		{"job-level timeout-minutes an expression", jobPlant("check", "    timeout-minutes: ${{ vars.T }}\n"), "not a plain number"},
	}
	for _, c := range red {
		t.Run(c.name, func(t *testing.T) {
			got := CheckCIWiring(c.mut(src))
			if len(got) == 0 {
				t.Fatal("planted neutraliser not reported")
			}
			if !strings.Contains(strings.Join(got, "\n"), c.want) {
				t.Errorf("want a problem containing %q, got %v", c.want, got)
			}
		})
	}

	green := []struct {
		name string
		mut  func(string) string
	}{
		{"on as an inline list with both events", rep(trigger, "on: [push, pull_request]\n")},
		{"on as a block list with both events", rep(trigger, "on:\n  - push\n  - pull_request\n")},
		{"an unrelated workflow-level env", top("env:\n  GOFLAGS: -mod=readonly\n")},
		{"an env name that only contains the letters", top("env:\n  MAKE_JOBS_NOTE: x\n  SHELLCHECK_OPTS: x\n")},
		{"a read-only job permission", jobPlant("check", "    permissions:\n      contents: read\n")},
		{"a none job permission", jobPlant("check", "    permissions:\n      contents: read\n      actions: none\n")},
		{"a timeout at the floor", jobPlant("check", "    timeout-minutes: 10\n")},
		{"a timeout above the floor", jobPlant("check", "    timeout-minutes: 45\n")},
	}
	for _, c := range green {
		t.Run("passes: "+c.name, func(t *testing.T) {
			if got := CheckCIWiring(c.mut(src)); len(got) != 0 {
				t.Errorf("a harmless shape was reported: %v", got)
			}
		})
	}
}
