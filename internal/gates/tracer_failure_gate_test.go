package gates

import (
	"regexp"
	"testing"
)

// Tests of the tracer failure gate (an in-stream failure event). Unexported names
// here use the tracerFail prefix; the only helpers used are those shared in the
// package (tportExpect, tportMutate, tportAppend, tportRealSources,
// tportRequireScanned, credCopyOf).

func TestTracerFailureGateRealTree(t *testing.T) {
	tportRequireScanned(t, tracerFailDir)
	hits, err := RunTracerFailureGate(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	if v := CredentialViolations(hits); len(v) != 0 {
		t.Errorf("violations: %v", v)
	}
	// fail closed: a tree without the tracer is flagged, not passed
	tportExpect(t, map[string]string{"internal/x/x.go": "package x\n"}, RunTracerFailureGate, true, "tracer failure event")
	// and a tracer without failure.go is flagged
	files := tportRealSources(t, tracerFailDir)
	m := credCopyOf(files)
	delete(m, tracerFailFile)
	tportExpect(t, m, RunTracerFailureGate, true, "tracer failure event")
}

type tracerFailPlant struct {
	name, want     string
	plant, control func(*testing.T, map[string]string) map[string]string
}

// TestTracerFailureGateOnRealSource: each planted violation is an edit of a copy of the
// real tracer source and turns the gate red with its rule; each has a control (an edit
// of the same place that the rules allow) that stays green.
func TestTracerFailureGateOnRealSource(t *testing.T) {
	files := tportRealSources(t, tracerFailDir)
	tportExpect(t, credCopyOf(files), RunTracerFailureGate, false, "")
	rx := func(s string) *regexp.Regexp { return regexp.MustCompile(s) }
	mut := func(re, repl string) func(*testing.T, map[string]string) map[string]string {
		return func(t *testing.T, f map[string]string) map[string]string { return tportMutate(t, f, rx(re), repl) }
	}
	app := func(rel, text string) func(*testing.T, map[string]string) map[string]string {
		return func(_ *testing.T, f map[string]string) map[string]string { return tportAppend(f, rel, text) }
	}
	keep := func(re, text string) func(*testing.T, map[string]string) map[string]string {
		return mut(re, text)
	}
	const (
		nameList  = `var failureNames = \[\.\.\.\]string\{"error", "response.failed"\}`
		nameKeep  = `var failureNames = [...]string{"error", "response.failed"}`
		rateList  = `"rate_limit_exceeded", "slow_down",`
		eitherLst = `var failureRateEither = \[\.\.\.\]string\{"usage_limit_reached", "route_rate_limit_exceeded"\}`
		authList  = `var failureAuthCode = \[\.\.\.\]string\{"runtime_assertion_invalid", "runtime_instance_paused", "runtime_instance_revoked", "invalid_agent_instance_assertion"\}`
		classify  = `(?s)func ClassifyFailure\(code, typ string\) FailureKind \{.*?\n\}\n`
	)
	plants := []tracerFailPlant{
		{"a third name joins the set", "name set:", keep(nameList, `var failureNames = [...]string{"error", "response.failed", "response.incomplete"}`), keep(nameList, nameKeep+" // exactly two")},
		{"a name is dropped from the set", "name set:", keep(nameList, `var failureNames = [...]string{"error"}`), keep(nameList, nameKeep)},
		{"a name is misspelled", "name set:", keep(nameList, `var failureNames = [...]string{"errors", "response.failed"}`), keep(nameList, nameKeep)},
		{"the membership test becomes a prefix test", "name set:", mut(`if s == n \{`, `if strings.HasPrefix(s, n) {`), mut(`if s == n \{`, `if s == n { // exact`)},
		{"the data type is not counted", "name sources:", mut(`!\(isFailureName\(name\) \|\| isFailureName\(dataType\)\)`, `!isFailureName(name)`), mut(`!\(isFailureName\(name\) \|\| isFailureName\(dataType\)\)`, `!(isFailureName(name) || isFailureName(dataType))`)},
		{"the event-line name is not counted", "name sources:", mut(`!\(isFailureName\(name\) \|\| isFailureName\(dataType\)\)`, `!isFailureName(dataType)`), mut(`!\(isFailureName\(name\) \|\| isFailureName\(dataType\)\)`, `!(isFailureName(name) || isFailureName(dataType))`)},
		{"the data type is read from the code", "name sources:", mut(`dataType, _ = rawString\(env\.Type\)`, `dataType, _ = rawString(env.Code)`), mut(`dataType, _ = rawString\(env\.Type\)`, `dataType, _ = rawString(env.Type)`)},
		{"send inspects the event a second time", "name sources:", mut(`f := inspectEvent\(ev\.Name, ev\.Data\)`, "f := inspectEvent(ev.Name, ev.Data)\n\t\t_ = inspectEvent(ev.Name, ev.Data)"), mut(`f := inspectEvent\(ev\.Name, ev\.Data\)`, "f := inspectEvent(ev.Name, ev.Data)")},
		{"the envelope names a message field", "decoders:", mut("Response json.RawMessage `json:\"response\"`", "Response json.RawMessage `json:\"response\"`\n\tMessage json.RawMessage `json:\"message\"`"), mut("Response json.RawMessage `json:\"response\"`", "Response json.RawMessage `json:\"response\"`")},
		{"the error decoder names a param field", "decoders:", mut("Type json.RawMessage `json:\"type\"`\n}\n\n// failResp", "Type json.RawMessage `json:\"type\"`\n\tParam json.RawMessage `json:\"param\"`\n}\n\n// failResp"), mut("Type json.RawMessage `json:\"type\"`\n}\n\n// failResp", "Type json.RawMessage `json:\"type\"`\n}\n\n// failResp")},
		{"a field is decoded as a string, not raw", "decoders:", mut("Code json.RawMessage `json:\"code\"`\n\tType json.RawMessage `json:\"type\"`\n}", "Code string `json:\"code\"`\n\tType json.RawMessage `json:\"type\"`\n}"), mut("Code json.RawMessage `json:\"code\"`\n\tType json.RawMessage `json:\"type\"`\n}", "Code json.RawMessage `json:\"code\"`\n\tType json.RawMessage `json:\"type\"`\n}")},
		{"a tag is renamed to a free-text key", "decoders:", mut("Error    json.RawMessage `json:\"error\"`", "Error    json.RawMessage `json:\"error_message\"`"), mut("Error    json.RawMessage `json:\"error\"`", "Error    json.RawMessage `json:\"error\"`")},
		{"a generic map decode is added", "decoders:", app(tracerFailFile, "func rogueDecode(b []byte) { var m map[string]any; _ = json.Unmarshal(b, &m) }\n"), app(tracerFailFile, "func rogueDecode(b []byte) { _ = len(b) }\n")},
		{"failureObj decodes into a map", "decoders:", mut(`failureObj\(env\.Error, &er\)`, `failureObj(env.Error, &rogueMap)`), mut(`failureObj\(env\.Error, &er\)`, `failureObj(env.Error, &er)`)},
		{"the size bound is raised", "bounds:", mut(`failureDataMax = 64 << 10`, `failureDataMax = 1 << 20`), mut(`failureDataMax = 64 << 10`, `failureDataMax = 64 << 10 // 64 KiB`)},
		{"the size guard is removed", "bounds:", mut(`if len\(data\) <= failureDataMax \{`, `if true {`), mut(`if len\(data\) <= failureDataMax \{`, `if len(data) <= failureDataMax {`)},
		{"the charset admits capitals", "bounds:", mut(`\^\[a-z0-9_\.-\]\{1,64\}\$`, `^[A-Za-z0-9_.-]{1,64}$`), mut(`\^\[a-z0-9_\.-\]\{1,64\}\$`, `^[a-z0-9_.-]{1,64}$`)},
		{"the length bound is widened", "bounds:", mut(`\^\[a-z0-9_\.-\]\{1,64\}\$`, `^[a-z0-9_.-]{1,640}$`), mut(`\^\[a-z0-9_\.-\]\{1,64\}\$`, `^[a-z0-9_.-]{1,64}$`)},
		{"the code is kept unbounded", "bounds:", mut(`v\.code = failureWord\(s\)`, `v.code = s`), mut(`v\.code = failureWord\(s\)`, `v.code = failureWord(s)`)},
		{"the type is kept unbounded", "bounds:", mut(`return failureWord\(s\)\n`, "return s\n"), mut(`return failureWord\(s\)\n`, "return failureWord(s)\n")},
		{"the word test keeps everything", "bounds:", mut(`if failureWordRE\.MatchString\(s\) \{`, `if true {`), mut(`if failureWordRE\.MatchString\(s\) \{`, `if failureWordRE.MatchString(s) {`)},
		{"a word is added to the rate list", "word lists:", keep(rateList, `"rate_limit_exceeded", "slow_down", "server_is_overloaded",`), keep(rateList, rateList)},
		{"a word is removed from the rate list", "word lists:", keep(rateList, `"rate_limit_exceeded",`), keep(rateList, rateList)},
		{"a quota word is dropped", "word lists:", mut(`"insufficient_quota", `, ``), mut(`"insufficient_quota", `, `"insufficient_quota", `)},
		{"a word is added to the either list", "word lists:", keep(eitherLst, `var failureRateEither = [...]string{"usage_limit_reached", "route_rate_limit_exceeded", "slow_down"}`), keep(eitherLst, `var failureRateEither = [...]string{"usage_limit_reached", "route_rate_limit_exceeded"}`)},
		{"a word is added to the auth list", "word lists:", keep(authList, `var failureAuthCode = [...]string{"runtime_assertion_invalid", "runtime_instance_paused", "runtime_instance_revoked", "invalid_agent_instance_assertion", "server_error"}`), keep(authList, `var failureAuthCode = [...]string{"runtime_assertion_invalid", "runtime_instance_paused", "runtime_instance_revoked", "invalid_agent_instance_assertion"}`)},
		{"the auth list loses a word", "word lists:", mut(`"runtime_instance_paused", `, ``), mut(`"runtime_instance_paused", `, `"runtime_instance_paused", `)},
		{"the model refusal word changes", "word lists:", mut(`failureModelRefused = "model_not_found"`, `failureModelRefused = "model_missing"`), mut(`failureModelRefused = "model_not_found"`, `failureModelRefused = "model_not_found"`)},
		{"the rate list leads to the identity kind", "precedence and stops:", mut(`return FailureRate\n`, "return FailureIdentity\n"), mut(`return FailureRate\n`, "return FailureRate\n")},
		{"the auth list leads to the rate kind", "precedence and stops:", mut(`\|\| failureIn\(failureAuthCode\[:\], code\) \{`, `|| failureIn(failureRateCode[:], code) {`), mut(`\|\| failureIn\(failureAuthCode\[:\], code\) \{`, `|| failureIn(failureAuthCode[:], code) {`)},
		{"model_not_found is counted", "precedence and stops:", mut(`return FailureModelRefused\n`, "return FailureOther\n"), mut(`return FailureModelRefused\n`, "return FailureModelRefused\n")},
		{"the model refusal is tested before the rate words", "precedence and stops:", mut(classify, "func ClassifyFailure(code, typ string) FailureKind {\n\tif identityPoint(&transport.StatusError{Code: code, Type: typ}) || failureIn(failureAuthCode[:], code) {\n\t\treturn FailureIdentity\n\t}\n\tif code == failureModelRefused {\n\t\treturn FailureModelRefused\n\t}\n\tif failureIn(failureRateCode[:], code) || failureIn(failureRateEither[:], code) || failureIn(failureRateEither[:], typ) {\n\t\treturn FailureRate\n\t}\n\treturn FailureOther\n}\n"), mut(classify, "func ClassifyFailure(code, typ string) FailureKind {\n\tif identityPoint(&transport.StatusError{Code: code, Type: typ}) || failureIn(failureAuthCode[:], code) {\n\t\treturn FailureIdentity\n\t}\n\tif failureIn(failureRateCode[:], code) || failureIn(failureRateEither[:], code) || failureIn(failureRateEither[:], typ) {\n\t\treturn FailureRate\n\t}\n\tif code == failureModelRefused {\n\t\treturn FailureModelRefused\n\t}\n\treturn FailureOther\n}\n")},
		{"the identity check does not use identityPoint", "precedence and stops:", mut(`identityPoint\(&transport\.StatusError\{Code: code, Type: typ\}\) \|\| failureIn`, `failureIn`), mut(`identityPoint\(&transport\.StatusError\{Code: code, Type: typ\}\) \|\| failureIn`, `identityPoint(&transport.StatusError{Code: code, Type: typ}) || failureIn`)},
		{"the rate kind raises the identity stop", "precedence and stops:", mut(`Reason: StopRateLimited\}`, `Reason: StopIdentity}`), mut(`Reason: StopRateLimited\}`, `Reason: StopRateLimited}`)},
		{"the identity kind raises the rate stop", "precedence and stops:", mut(`case FailureIdentity:\n\t\treturn &StopError\{Case: sr.Case, Step: sr.Label, Reason: StopIdentity\}`, "case FailureIdentity:\n\t\treturn &StopError{Case: sr.Case, Step: sr.Label, Reason: StopRateLimited}"), mut(`case FailureIdentity:\n\t\treturn &StopError\{Case: sr.Case, Step: sr.Label, Reason: StopIdentity\}`, "case FailureIdentity:\n\t\treturn &StopError{Case: sr.Case, Step: sr.Label, Reason: StopIdentity}")},
		{"another kind raises a stop", "precedence and stops:", mut(`\tcase FailureRate:\n`, "\tcase FailureModelRefused:\n\t\treturn &StopError{Case: sr.Case, Step: sr.Label, Reason: StopIdentity}\n\tcase FailureRate:\n"), mut(`\tcase FailureRate:\n`, "\tcase FailureRate:\n")},
		{"a new stop word", "precedence and stops:", mut(`StopRateLimited = "rate_limited"`, "StopRateLimited = \"rate_limited\"\n\n// StopExtra is rogue.\nconst StopExtra = \"extra\""), mut(`StopRateLimited = "rate_limited"`, `StopRateLimited = "rate_limited"`)},
		{"the rate stop word changes", "precedence and stops:", mut(`StopRateLimited = "rate_limited"`, `StopRateLimited = "rate_stop"`), mut(`StopRateLimited = "rate_limited"`, `StopRateLimited = "rate_limited"`)},
		{"a stop error with a free reason", "precedence and stops:", app(tracerFailRun, "func rogueStop() error { return &StopError{Reason: \"x\"} }\n"), app(tracerFailRun, "func rogueStop() error { return &StopError{Reason: StopIdentity} }\n")},
		{"identityWords read by a second function", "identity function:", app(tracerFailFile, "func rogueIdentity() bool { return len(identityWords) > 0 }\n"), app(tracerFailFile, "func rogueIdentity() bool { return false }\n")},
		{"a new class word for a failure", "class list:", mut(`sr\.Class = "stream_error"\n`, "sr.Class = \"stream_failed\"\n"), mut(`sr\.Class = "stream_error"\n`, "sr.Class = \"stream_error\"\n")},
		{"the failure class word changes", "class list:", mut(`ClassFailureEvent = "stream_error_event"`, `ClassFailureEvent = "stream_failure"`), mut(`ClassFailureEvent = "stream_error_event"`, `ClassFailureEvent = "stream_error_event"`)},
		{"the no-object class word changes", "class list:", mut(`ClassNoObject     = "upstream_protocol"`, `ClassNoObject     = "no_object"`), mut(`ClassNoObject     = "upstream_protocol"`, `ClassNoObject     = "upstream_protocol"`)},
		{"a class is assigned from a variable", "class list:", app(tracerFailRun, "func rogueClass(sr *StepResult, w string) { sr.Class = w }\n"), app(tracerFailRun, "func rogueClass(sr *StepResult) { sr.Class = \"store\" }\n")},
		{"the branch also records the data", "branch contents:", mut(`stopErr = failureStop\(sr, f\.code, f\.typ\)\n`, "stopErr = failureStop(sr, f.code, f.typ)\n\t\t\tsr.Param = string(ev.Data)\n"), mut(`stopErr = failureStop\(sr, f\.code, f\.typ\)\n`, "stopErr = failureStop(sr, f.code, f.typ)\n")},
		{"the branch does not end the read", "branch contents:", mut(`stopErr = failureStop\(sr, f\.code, f\.typ\)\n\t\t\tbreak\n`, "stopErr = failureStop(sr, f.code, f.typ)\n"), mut(`stopErr = failureStop\(sr, f\.code, f\.typ\)\n\t\t\tbreak\n`, "stopErr = failureStop(sr, f.code, f.typ)\n\t\t\tbreak\n")},
		{"the branch takes the type from the data", "branch contents:", mut(`ClassFailureEvent, f\.code, f\.typ`, `ClassFailureEvent, f.code, string(ev.Data)`), mut(`ClassFailureEvent, f\.code, f\.typ`, `ClassFailureEvent, f.code, f.typ`)},
		{"a code is written elsewhere in send", "branch contents:", mut(`\t\tif f\.object \{`, "\t\tsr.Code = string(ev.Name)\n\t\tif f.object {"), mut(`\t\tif f\.object \{`, "\t\tif f.object {")},
		{"the collector is fed before the branch", "nothing kept:", mut(`f := inspectEvent\(ev\.Name, ev\.Data\)`, "col.add(ev.Name, ev.Data)\n\t\tf := inspectEvent(ev.Name, ev.Data)"), mut(`f := inspectEvent\(ev\.Name, ev\.Data\)`, "f := inspectEvent(ev.Name, ev.Data)")},
		{"the capture is written before the branch", "nothing kept:", mut(`f := inspectEvent\(ev\.Name, ev\.Data\)`, "writeEvent(&raw, ev.Name, ev.Data)\n\t\tf := inspectEvent(ev.Name, ev.Data)"), mut(`f := inspectEvent\(ev\.Name, ev\.Data\)`, "f := inspectEvent(ev.Name, ev.Data)")},
		{"send drops the stop error", "send return:", mut(`return sr, stopErr\n`, "return sr, nil\n"), mut(`return sr, stopErr\n`, "return sr, stopErr\n")},
		{"the function is removed", "ClassifyFailure is missing", mut(`func ClassifyFailure\(`, "func classifyFailure("), mut(`func ClassifyFailure\(`, "func ClassifyFailure(")},
	}
	for _, p := range plants {
		t.Run("planted: "+p.name, func(t *testing.T) { tportExpect(t, p.plant(t, files), RunTracerFailureGate, true, p.want) })
		t.Run("control: "+p.name, func(t *testing.T) { tportExpect(t, p.control(t, files), RunTracerFailureGate, false, "") })
	}
}
