package gates

import (
	"strings"
	"testing"
)

// TestLiveRunnerGateFailureEvent plants violations of the seven in-stream failure
// rules (ping accounting, ping note call, opener count, final stop, stop words,
// failure words, failure lines) and of the extended no-decision rule (a recorded
// status feeds no decision), each with a control: the same place edited
// in a way the rules allow (an identity edit, or a harmless addition).
func TestLiveRunnerGateFailureEvent(t *testing.T) {
	const (
		live = liveGDir + "/live_test.go"
		opn  = liveGDir + "/opener_test.go"
		note = "\tcase sr.FailureEvent && tracer.ClassifyFailure(sr.Code, sr.Type) == tracer.FailureModelRefused:\n\t\top.noteModelRefused()\n"
		cnt  = "\tcase sr.FailureEvent:\n\t\top.noteCounted()\n"
		obj  = "\tcase sr.Accepted && len(sr.Events) > 0 && sr.ObjectEvents == 0:\n\t\top.noteCounted()\n"
		ifN  = "\t\tif runErr == nil {\n\t\t\tlivePingNote(op, sr)\n\t\t}\n"
		cn   = "\to.failures = o.prior + 1\n\tn := o.failures\n\to.mu.Unlock()\n\tif n >= maxConsecutiveNA {\n"
		fs   = "\t\tif stop.Reason == tracer.StopRateLimited {\n\t\t\treturn stopRateLimited\n\t\t}\n\t\treturn stopIdentity\n"
		fpl  = `liveWord(code), liveWord(typ), liveBody(p.Body))`
	)
	type pc struct {
		name           string
		plant, control []liveEdit
		want           string
	}
	same := func(file, old string) []liveEdit { return []liveEdit{{file, old, old}} }
	app := func(file, text string) []liveEdit { return []liveEdit{{file, ``, text}} }
	harmless := func(file string) []liveEdit { return app(file, "\nfunc liveHarmless() int { return 1 }\n") }
	cases := []pc{
		// ping accounting
		{"the model refusal arm is dropped (it would be counted by the next arm)", []liveEdit{{live, note, ``}}, same(live, note), "ping accounting:"},
		{"the model refusal is counted", []liveEdit{{live, "\t\top.noteModelRefused()\n\tcase sr.FailureEvent:", "\t\top.noteCounted()\n\tcase sr.FailureEvent:"}}, same(live, "\t\top.noteModelRefused()\n\tcase sr.FailureEvent:"), "ping accounting:"},
		{"a failure event is not counted", []liveEdit{{live, cnt, "\tcase sr.FailureEvent:\n\t\top.noteModelRefused()\n"}}, same(live, cnt), "ping accounting:"},
		{"an object-less ping is not counted", []liveEdit{{live, obj, ``}}, same(live, obj), "ping accounting:"},
		{"the object-less arm is widened to every ping", []liveEdit{{live, "sr.Accepted && len(sr.Events) > 0 && sr.ObjectEvents == 0:", "sr.Accepted && len(sr.Events) > 0 && sr.ObjectEvents >= 0:"}}, same(live, "sr.Accepted && len(sr.Events) > 0 && sr.ObjectEvents == 0:"), "ping accounting:"},
		// ping note call
		{"the ping note is made unconditional", []liveEdit{{live, ifN, "\t\tlivePingNote(op, sr)\n"}}, same(live, ifN), "ping note call:"},
		{"a second caller of the ping note", app(live, "\nfunc liveRogueNote(op *countingOpener, sr *tracer.StepResult) { livePingNote(op, sr) }\n"), harmless(live), "ping note call:"},
		{"the opener's accounting is called from elsewhere", app(live, "\nfunc liveRogueCount(op *countingOpener) { op.noteCounted() }\n"), harmless(live), "ping note call:"},
		// opener count
		{"the model refusal resets the count", []liveEdit{{opn, "\to.failures = o.prior\n", "\to.failures = 0\n"}}, same(opn, "\to.failures = o.prior\n"), "opener count:"},
		{"a counted failure adds nothing", []liveEdit{{opn, "\to.failures = o.prior + 1\n", "\to.failures = o.prior\n"}}, same(opn, "\to.failures = o.prior + 1\n"), "opener count:"},
		{"a counted failure needs a third in a row", []liveEdit{{opn, cn, strings.Replace(cn, ">=", ">", 1)}}, same(opn, cn), "opener count:"},
		{"the count before the open is not kept", []liveEdit{{opn, "\t\to.prior = o.failures\n", ``}}, same(opn, "\t\to.prior = o.failures\n"), "opener count:"},
		{"the count before the open is written elsewhere", app(opn, "\nfunc (o *countingOpener) rogue() { o.prior = 0 }\n"), app(opn, "\nfunc (o *countingOpener) quiet() int { return o.prior }\n"), "opener count:"},
		{"the failure count is written elsewhere", app(opn, "\nfunc (o *countingOpener) rogue() { o.failures = 0 }\n"), app(opn, "\nfunc (o *countingOpener) quiet() int { return o.failures }\n"), "opener count:"},
		// final stop
		{"the final stop loses the rate mapping", []liveEdit{{opn, fs, "\t\treturn stopIdentity\n"}}, same(opn, fs), "final stop:"},
		{"the final stop swaps its targets", []liveEdit{{opn, fs, "\t\tif stop.Reason == tracer.StopRateLimited {\n\t\t\treturn stopIdentity\n\t\t}\n\t\treturn stopRateLimited\n"}}, same(opn, fs), "final stop:"},
		// stop words
		{"a new stop word", []liveEdit{{opn, "\tstopStore        = \"store\"\n", "\tstopStore        = \"store\"\n\tstopFailure      = \"failure_event\"\n"}}, same(opn, "\tstopStore        = \"store\"\n"), "stop words:"},
		{"the rate stop word changes", []liveEdit{{opn, `stopRateLimited  = "rate_limited"`, `stopRateLimited  = "rate_stop"`}}, same(opn, `stopRateLimited  = "rate_limited"`), "stop words:"},
		{"the consecutive limit is raised", []liveEdit{{opn, `maxConsecutiveNA = 2 `, `maxConsecutiveNA = 3 `}}, same(opn, `maxConsecutiveNA = 2 `), "stop words:"},
		// failure words
		{"the class word is named in the runner", app(live, "\nvar liveRogueClass = \"stream_error_event\"\n"), harmless(live), "failure words:"},
		{"a rate word is named in the runner", app(live, "\nvar liveRogueRate = \"slow_down\"\n"), harmless(live), "failure words:"},
		{"a quota word is named in the runner", app(live, "\nvar liveRogueQuota = \"insufficient_quota\"\n"), harmless(live), "failure words:"},
		{"an auth-denial word is named in the runner", app(live, "\nvar liveRogueAuth = \"runtime_instance_revoked\"\n"), harmless(live), "failure words:"},
		{"the model refusal word is named elsewhere", app(live, "\nvar liveRogueModel = \"model_not_found\"\n"), harmless(live), "failure words:"},
		{"a second classifier call", app(live, "\nfunc liveRogueKind(sr *tracer.StepResult) bool { return tracer.ClassifyFailure(sr.Code, sr.Type) == tracer.FailureRate }\n"), harmless(live), "failure words:"},
		// failure lines
		{"the ping failure line is printed outside the class test", []liveEdit{{live, "if p.Class == tracer.ClassFailureEvent {", `if p.Class != "" {`}}, same(live, "if p.Class == tracer.ClassFailureEvent {"), "failure lines:"},
		{"the ping failure line leaves its code unbounded", []liveEdit{{live, fpl, `code, liveWord(typ), liveBody(p.Body))`}}, same(live, fpl), "failure lines:"},
		{"the step failure line leaves its type unbounded", []liveEdit{{live, `liveWord(code), liveWord(typ))`, `liveWord(code), typ)`}}, same(live, `liveWord(code), liveWord(typ))`), "failure lines:"},
		{"a third failure line", app(live, "\nfunc liveRogueEmit() { liveEmit(\"live: failure step code=%s type=%s\", liveWord(\"a\"), liveWord(\"b\")) }\n"), harmless(live), "failure lines:"},
		// the extended no-decision rule: a recorded status feeds no decision
		{"a stop keyed on a recorded status", []liveEdit{{opn, "\tcase errors.As(err, &se) && se.Status == 429:\n", "\tcase rec.Status == 200:\n\t\to.halt(stopCeiling)\n\t\treturn\n\tcase errors.As(err, &se) && se.Status == 429:\n"}}, same(opn, "\tcase errors.As(err, &se) && se.Status == 429:\n"), "reads a recorded status"},
		{"the model choice keyed on a recorded status", []liveEdit{{live, "if p.Accepted && out.Chosen == \"\" {", "if p.Accepted && p.Status == 200 && out.Chosen == \"\" {"}}, same(live, "if p.Accepted && out.Chosen == \"\" {"), "reads a"},
		{"the ping acceptance gains a status term", []liveEdit{{live, "return sr.Accepted && len(sr.Events) > 0 && sr.ObjectEvents > 0 && !sr.FailureEvent", "return sr.Accepted && sr.Status == 0 && len(sr.Events) > 0 && sr.ObjectEvents > 0 && !sr.FailureEvent"}}, same(live, "return sr.Accepted && len(sr.Events) > 0 && sr.ObjectEvents > 0 && !sr.FailureEvent"), "ping accepted rule:"},
		{"the ping note keyed on a recorded status", []liveEdit{{live, note, "\tcase sr.Status == 200 && sr.FailureEvent:\n\t\top.noteModelRefused()\n"}}, same(live, note), "reads a recorded status"},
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
