//go:build live

package livetracer

import (
	"regexp"
)

// The terminal. Everything the live run says goes through liveEmit with a
// literal format taken from the closed list below, and every argument goes
// through one of the six bounding functions, so a value that escaped from the
// response, the store or an error cannot reach the output:
//
//	live: skipped: <fixed reason>                       (literal, no arguments)
//	live: ping <model id from the constant list> accepted=<bool> status=<int> class=<fixed word> events=<int> body=<a|b>
//	live: protocol <ping|step> status=<int> media=<one of the seven words> names=<int> body=<a|b>
//	live: model <chosen model id from the constant list, or no_model>
//	live: step <case id> <step label> accepted=<bool> status=<int> class=<fixed word> events=<int>
//	live: opens=<int> ceiling=<int> allowed_lookups=<int> refused_lookups=<int>
//	live: store <unchanged|inconclusive>
//	live: archived <repo-relative path>
//	live: stopped <identity|rate_limited|consecutive_failures|ceiling|store|deadline|cancelled|no_model|lite_body>
//	                                                      (no_model: no id of the list was accepted;
//	                                                       lite_body: no body A was accepted but a body B was)
//	live: failed: <fixed word>                          (literal, no arguments)
//
// A protocol line follows the ping or step line of a transport protocol refusal:
// the status, the media word (one of seven constants) and a count of the header
// names. No header name, value or body byte is ever printed. body is the ping
// body of the open: a is the plain hello of case T-1, b the second arrangement;
// every step line of the tracer's own cases is body a.
//
// The last line covers a setup step that fails before the run: it needs some
// fixed text, and it is a fixed word. RunLiveRunnerGate pins the list: any other
// format literal is a hit.

// liveSink receives every terminal line. The live test sets it to its t.Logf; the
// offline proofs set it to a collector. It is nil outside a test that set it.
var liveSink func(format string, args ...any)

// liveEmit writes one line of the closed list.
func liveEmit(format string, args ...any) {
	if liveSink != nil {
		liveSink(format, args...)
	}
}

var (
	liveWordRE = regexp.MustCompile(`^[A-Za-z0-9_. -]{1,48}$`)
	livePathRE = regexp.MustCompile(`^test-output/[a-z0-9_-]{1,32}/[0-9]{4}-[0-9]{2}-[0-9]{2}/[0-9A-Za-z_.-]{1,96}$`)
)

// liveWord returns s when it is a short plain word or phrase, otherwise "other".
func liveWord(s string) string {
	if liveWordRE.MatchString(s) {
		return s
	}
	return "other"
}

// livePath returns a repository-relative archive path, otherwise "invalid".
func livePath(p string) string {
	if livePathRE.MatchString(p) {
		return p
	}
	return "invalid"
}

// liveInt clamps a count to a small non-negative range (or -1 for "unknown").
func liveInt(n int) int {
	switch {
	case n < 0:
		return -1
	case n > 1<<20:
		return 1 << 20
	}
	return n
}

// liveNone gives the word "none" for an empty word, so a failure line never
// prints an empty slot.
func liveNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// liveBool is the identity on a bool; it exists so every argument of a terminal
// line is a call to a bounding function and the gate can say so syntactically.
func liveBool(b bool) bool { return b }

// liveMediaWords are the seven media classes of the transport, as words.
var liveMediaWords = map[string]bool{
	"event_stream": true, "json": true, "html": true, "text": true, "other": true, "none": true, "malformed": true,
}

// liveMedia returns s when it is one of the seven media words, otherwise "other".
// It is a membership test, not a charset test: free text can never pass it.
func liveMedia(s string) string {
	if liveMediaWords[s] {
		return s
	}
	return "other"
}

// liveBody returns s when it is one of the two ping body words, a or b,
// otherwise "x" (which the closed-line regexes refuse, so a wrong value is visible
// rather than coerced). It is a membership test.
func liveBody(s string) string {
	if s == liveBodyA || s == liveBodyB {
		return s
	}
	return "x"
}

// liveStatus keeps an HTTP status in 100 to 599 and gives 0 for anything else.
func liveStatus(n int) int {
	if n < 100 || n > 599 {
		return 0
	}
	return n
}

var liveNameRE = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// liveNames keeps the header names that are plain names, folds every other one
// and any overflow past 64 into one trailing "(other)", and returns at most 64
// names. Names are archived only; none is printed.
func liveNames(in []string) []string {
	out := make([]string, 0, len(in))
	other := false
	for _, n := range in {
		switch {
		case n == "(other)":
			other = true
		case liveNameRE.MatchString(n) && len(out) < 63:
			out = append(out, n)
		default:
			other = true
		}
	}
	if other {
		out = append(out, "(other)")
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
