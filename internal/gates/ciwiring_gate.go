package gates

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// CI wiring gate. The gate commands (`make check`,
// `make secret-scan`) are only as strong as the CI steps that run them: a step
// replaced by `true`, suffixed with `|| true`, guarded by `if:` or marked
// `continue-on-error` leaves every test green while the closure gates stop
// running. The gate also pins the supply-chain posture of the workflow itself:
// a top-level read-only `permissions:` block and 40-character commit ids on
// every `uses:`.
//
// The gate also covers the neighbours of those two steps that neutralise them
// without touching them: `on:` must still list push and pull_request; no
// `defaults:` key anywhere; no workflow-level or job-level `env:` naming
// MAKEFLAGS, MAKE, SHELL or BASH_ENV; a job-level `permissions:` must be
// read-only; a job-level `timeout-minutes` must not be below ciTimeoutFloor.
//
// The workflow is read as text, line by line (stdlib only, no YAML library, no
// network). It understands exactly the shape this repository's workflow has:
// a top-level `jobs:` map, two-space job names, `steps:` lists of `- key: value`
// items. A shape it cannot read yields a violation, never a pass.

// CIWorkflowPath is the workflow the gate reads, slash-separated from the root.
const CIWorkflowPath = ".github/workflows/ci.yml"

// ciRequiredRuns are the run commands that must each appear as a bare step: the
// whole `run:` value is the command, and the step has no other key than name.
var ciRequiredRuns = []string{"make secret-scan", "make check"}

// ciTimeoutFloor is the smallest job-level timeout-minutes the gate accepts. The
// workflow sets none; a timeout under this would cut the check job off
// before its suite can finish.
const ciTimeoutFloor = 10

// ciEventsRequired are the events `on:` must list so CI runs on every change.
var ciEventsRequired = []string{"push", "pull_request"}

// ciNeutralisingEnv are the environment names that turn a make step into a
// different command (a dry run, another make, another shell).
var ciNeutralisingEnv = regexp.MustCompile(`(?i)\b(MAKEFLAGS|MAKE|SHELL|BASH_ENV)\b`)

var (
	ciUsesLine   = regexp.MustCompile(`^\s*(?:-\s+)?uses:\s*(\S+)`)
	ciPinnedUses = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_./-]+@[0-9a-f]{40}$`)
	ciKeyLine    = regexp.MustCompile(`^(\s*)(?:-\s+)?([A-Za-z_-]+):\s*(.*)$`)
)

// ciStep is one item of a `steps:` list: its keys in order, with the line of the
// item's first key, and the job that holds it.
type ciStep struct {
	line int
	job  string
	keys map[string]string
}

func ciIndent(s string) int { return len(s) - len(strings.TrimLeft(s, " ")) }

// ciSplit returns the workflow's lines with comment-only lines blanked (their
// numbering is kept), and the trailing ` #` comment of each line cut off.
func ciSplit(content string) []string {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "#") {
			lines[i] = ""
			continue
		}
		if j := strings.Index(l, " #"); j >= 0 {
			lines[i] = strings.TrimRight(l[:j], " ")
		}
	}
	return lines
}

// ciSteps reads every step of every job, and the keys of each job at indent 4.
func ciSteps(lines []string) (steps []ciStep, jobKeys map[string]map[string]bool) {
	jobKeys = map[string]map[string]bool{}
	inJobs, job := false, ""
	stepsIndent, stepItemIndent := -1, -1
	var cur *ciStep
	flush := func() {
		if cur != nil {
			steps = append(steps, *cur)
			cur = nil
		}
	}
	for i, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		ind := ciIndent(l)
		if ind == 0 {
			flush()
			inJobs = strings.TrimSpace(l) == "jobs:"
			job, stepsIndent = "", -1
			continue
		}
		if !inJobs {
			continue
		}
		if ind == 2 && strings.HasSuffix(strings.TrimSpace(l), ":") {
			flush()
			job, stepsIndent = strings.TrimSuffix(strings.TrimSpace(l), ":"), -1
			jobKeys[job] = map[string]bool{}
			continue
		}
		if job == "" {
			continue
		}
		if ind == 4 {
			flush()
			stepsIndent = -1
			if m := ciKeyLine.FindStringSubmatch(l); m != nil {
				jobKeys[job][m[2]] = true
				if m[2] == "steps" {
					stepsIndent = ind
				}
			}
			continue
		}
		if stepsIndent < 0 || ind <= stepsIndent {
			continue
		}
		trim := strings.TrimSpace(l)
		if strings.HasPrefix(trim, "- ") && (stepItemIndent < 0 || ind <= stepItemIndent || cur == nil) {
			flush()
			stepItemIndent = ind
			cur = &ciStep{line: i + 1, job: job, keys: map[string]string{}}
		}
		if cur != nil && ind <= stepItemIndent+2 {
			if m := ciKeyLine.FindStringSubmatch(l); m != nil {
				cur.keys[m[2]] = strings.Trim(strings.TrimSpace(m[3]), `"'`)
			}
		}
	}
	flush()
	return steps, jobKeys
}

// CheckCIWiring returns one message per problem in the workflow text, or nil.
func CheckCIWiring(content string) []string {
	var problems []string
	lines := ciSplit(content)

	// Top-level permissions block: contents read, nothing writable.
	havePerm, readOK := false, false
	for i, l := range lines {
		if l != "permissions:" {
			continue
		}
		havePerm = true
		for _, r := range lines[i+1:] {
			if strings.TrimSpace(r) == "" {
				continue
			}
			if ciIndent(r) == 0 {
				break
			}
			switch strings.TrimSpace(r) {
			case "contents: read":
				readOK = true
			}
			if strings.HasSuffix(strings.TrimSpace(r), ": write") {
				problems = append(problems, CIWorkflowPath+": the top-level permissions block grants write: "+strings.TrimSpace(r))
			}
		}
	}
	if !havePerm {
		problems = append(problems, CIWorkflowPath+": no top-level permissions: block (the default token scope applies)")
	} else if !readOK {
		problems = append(problems, CIWorkflowPath+": the top-level permissions block does not set contents: read")
	}

	// Action pins and continue-on-error, over every line.
	nUses := 0
	for i, l := range lines {
		if m := ciUsesLine.FindStringSubmatch(l); m != nil {
			nUses++
			if !strings.HasPrefix(m[1], "./") && !ciPinnedUses.MatchString(m[1]) {
				problems = append(problems, fmt.Sprintf("%s:%d: %s is not pinned to a 40-character commit id", CIWorkflowPath, i+1, m[1]))
			}
		}
		if km := ciKeyLine.FindStringSubmatch(l); km != nil && km[2] == "continue-on-error" {
			problems = append(problems, fmt.Sprintf("%s:%d: continue-on-error is set; a failing step must fail the job", CIWorkflowPath, i+1))
		}
	}
	if nUses == 0 {
		problems = append(problems, CIWorkflowPath+": no uses: line was read; the workflow shape is not the one this gate understands")
	}

	// Required bare steps.
	steps, jobKeys := ciSteps(lines)
	if len(steps) == 0 {
		problems = append(problems, CIWorkflowPath+": no steps were read; the workflow shape is not the one this gate understands")
	}
	for _, want := range ciRequiredRuns {
		found := false
		for _, s := range steps {
			if s.keys["run"] != want {
				continue
			}
			found = true
			for k := range s.keys {
				if k != "name" && k != "run" {
					problems = append(problems, fmt.Sprintf("%s:%d: the %q step carries a %s key; it must be a bare name and run step", CIWorkflowPath, s.line, want, k))
				}
			}
			for _, k := range []string{"if", "continue-on-error"} {
				if jobKeys[s.job][k] {
					problems = append(problems, fmt.Sprintf("%s:%d: job %s carrying %q has a job-level %s", CIWorkflowPath, s.line, s.job, want, k))
				}
			}
		}
		if !found {
			problems = append(problems, fmt.Sprintf("%s: no step runs exactly %q (a replaced or suffixed command does not count)", CIWorkflowPath, want))
		}
	}
	problems = append(problems, ciOuterWiring(lines)...)
	return problems
}

// ciBlock returns the non-blank lines under line i: everything after it that is
// indented deeper than line i, up to the next line that is not.
func ciBlock(lines []string, i int) []string {
	var out []string
	base := ciIndent(lines[i])
	for _, l := range lines[i+1:] {
		if strings.TrimSpace(l) == "" {
			continue
		}
		if ciIndent(l) <= base {
			break
		}
		out = append(out, l)
	}
	return out
}

var (
	ciTopKey = regexp.MustCompile(`^(?:"([^"]+)"|'([^']+)'|([A-Za-z_-]+))\s*:\s*(.*)$`)
	ciMapKey = regexp.MustCompile(`^\s*(?:-\s+)?["']?([A-Za-z0-9_.-]+)["']?\s*:\s*(.*)$`)
)

// ciKeyOf splits a mapping line into its key and inline value, or ok false.
func ciKeyOf(l string) (key, val string, ok bool) {
	m := ciMapKey.FindStringSubmatch(l)
	if m == nil {
		return "", "", false
	}
	return m[1], strings.Trim(strings.TrimSpace(m[2]), `"'`), true
}

// ciEvents returns the event names `on:` lists, from an inline word, an inline
// list or map, a block list or a block map. ok is false when none can be read.
func ciEvents(lines []string, i int, inline string) (events map[string]bool, ok bool) {
	events = map[string]bool{}
	switch {
	case strings.HasPrefix(inline, "["):
		for _, e := range strings.Split(strings.Trim(inline, "[]"), ",") {
			if e = strings.Trim(strings.TrimSpace(e), `"'`); e != "" {
				events[e] = true
			}
		}
	case strings.HasPrefix(inline, "{"):
		for _, m := range regexp.MustCompile(`([A-Za-z0-9_]+)\s*:`).FindAllStringSubmatch(inline, -1) {
			events[m[1]] = true
		}
	case inline != "":
		events[strings.Trim(inline, `"'`)] = true
	default:
		block := ciBlock(lines, i)
		if len(block) == 0 {
			return events, false
		}
		first := ciIndent(block[0])
		for _, l := range block {
			if ciIndent(l) != first {
				continue
			}
			if strings.HasPrefix(strings.TrimSpace(l), "- ") {
				events[strings.Trim(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "- ")), `"':`)] = true
			} else if k, _, ok := ciKeyOf(l); ok {
				events[k] = true
			}
		}
	}
	return events, len(events) > 0
}

// ciEnvProblems reports an env mapping (the lines at i) that names a make
// neutraliser, or that cannot be read.
func ciEnvProblems(lines []string, i int, inline, where string) []string {
	var problems []string
	switch {
	case strings.HasPrefix(inline, "{"):
		if ciNeutralisingEnv.MatchString(inline) {
			problems = append(problems, fmt.Sprintf("%s:%d: %s env names MAKEFLAGS, MAKE, SHELL or BASH_ENV", CIWorkflowPath, i+1, where))
		}
	case inline != "":
		problems = append(problems, fmt.Sprintf("%s:%d: %s env value cannot be read as a mapping", CIWorkflowPath, i+1, where))
	default:
		for _, l := range ciBlock(lines, i) {
			if k, _, ok := ciKeyOf(l); ok && ciNeutralisingEnv.MatchString(k) && ciNeutralisingEnv.FindString(k) == k {
				problems = append(problems, fmt.Sprintf("%s: %s env sets %s", CIWorkflowPath, where, k))
			}
		}
	}
	return problems
}

// ciPermProblems reports a job-level permissions value that is not read-only.
func ciPermProblems(lines []string, i int, inline, where string) []string {
	var problems []string
	bad := func(what string) {
		problems = append(problems, fmt.Sprintf("%s:%d: %s permissions is not read-only: %s", CIWorkflowPath, i+1, where, what))
	}
	switch {
	case inline == "read-all" || inline == "{}":
	case strings.HasPrefix(inline, "{"):
		for _, m := range regexp.MustCompile(`([A-Za-z-]+)\s*:\s*([A-Za-z-]+)`).FindAllStringSubmatch(inline, -1) {
			if m[2] != "read" && m[2] != "none" {
				bad(m[1] + ": " + m[2])
			}
		}
	case inline != "":
		bad(inline)
	default:
		block := ciBlock(lines, i)
		if len(block) == 0 {
			bad("an empty block")
		}
		for _, l := range block {
			k, v, ok := ciKeyOf(l)
			if !ok || (v != "read" && v != "none") {
				bad(strings.TrimSpace(l))
				_ = k
			}
		}
	}
	return problems
}

// ciOuterWiring is the part of the gate that reads the workflow's trigger, its
// defaults and environment, and each job's permissions and timeout.
func ciOuterWiring(lines []string) []string {
	var problems []string
	haveOn := false
	jobsAt := -1
	for i, l := range lines {
		if strings.TrimSpace(l) == "" || ciIndent(l) != 0 {
			continue
		}
		m := ciTopKey.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		key := m[1] + m[2] + m[3]
		inline := strings.Trim(strings.TrimSpace(m[4]), `"'`)
		switch key {
		case "on":
			haveOn = true
			ev, ok := ciEvents(lines, i, inline)
			if !ok {
				problems = append(problems, fmt.Sprintf("%s:%d: the on: trigger cannot be read", CIWorkflowPath, i+1))
			}
			for _, want := range ciEventsRequired {
				if ok && !ev[want] {
					problems = append(problems, fmt.Sprintf("%s:%d: on: does not list %s", CIWorkflowPath, i+1, want))
				}
			}
		case "defaults":
			problems = append(problems, fmt.Sprintf("%s:%d: a workflow-level defaults: key changes the shell or directory of every step", CIWorkflowPath, i+1))
		case "env":
			problems = append(problems, ciEnvProblems(lines, i, inline, "workflow-level")...)
		case "jobs":
			jobsAt = i
		}
	}
	if !haveOn {
		problems = append(problems, CIWorkflowPath+": no on: trigger was read")
	}
	if jobsAt < 0 {
		return append(problems, CIWorkflowPath+": no jobs: block was read")
	}
	for i := jobsAt + 1; i < len(lines); i++ {
		l := lines[i]
		if strings.TrimSpace(l) == "" {
			continue
		}
		if ciIndent(l) == 0 {
			break
		}
		if ciIndent(l) != 2 {
			continue
		}
		job, _, ok := ciKeyOf(l)
		if !ok {
			continue
		}
		where := "job " + job
		for _, kl := range ciBlockIdx(lines, i) {
			k, v, ok := ciKeyOf(lines[kl])
			if !ok || ciIndent(lines[kl]) != 4 {
				continue
			}
			switch k {
			case "defaults":
				problems = append(problems, fmt.Sprintf("%s:%d: %s has a defaults: key that changes the shell or directory of its steps", CIWorkflowPath, kl+1, where))
			case "env":
				problems = append(problems, ciEnvProblems(lines, kl, v, where)...)
			case "permissions":
				problems = append(problems, ciPermProblems(lines, kl, v, where)...)
			case "timeout-minutes":
				n, err := strconv.Atoi(v)
				switch {
				case err != nil:
					problems = append(problems, fmt.Sprintf("%s:%d: %s timeout-minutes %q is not a plain number", CIWorkflowPath, kl+1, where, v))
				case n < ciTimeoutFloor:
					problems = append(problems, fmt.Sprintf("%s:%d: %s timeout-minutes %d is below the floor of %d", CIWorkflowPath, kl+1, where, n, ciTimeoutFloor))
				}
			}
		}
	}
	return problems
}

// ciBlockIdx is ciBlock returning line indexes.
func ciBlockIdx(lines []string, i int) []int {
	var out []int
	base := ciIndent(lines[i])
	for j := i + 1; j < len(lines); j++ {
		if strings.TrimSpace(lines[j]) == "" {
			continue
		}
		if ciIndent(lines[j]) <= base {
			break
		}
		out = append(out, j)
	}
	return out
}

// RunCIWiring reads root/.github/workflows/ci.yml and applies CheckCIWiring.
func RunCIWiring(root string) ([]string, error) {
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(CIWorkflowPath)))
	if err != nil {
		return nil, err
	}
	return CheckCIWiring(string(b)), nil
}
