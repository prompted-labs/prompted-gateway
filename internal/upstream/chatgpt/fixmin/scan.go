package fixmin

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// Violation is one finding of Scan. It names where and why; it never repeats the
// offending value, so a report of a bad capture does not become a copy of it.
type Violation struct {
	Where  string // event number and JSON path
	Reason string
}

func (v Violation) String() string { return v.Where + ": " + v.Reason }

// allowedKeys is every field name a committed fixture may carry: exactly the
// names the minimizer writes.
var allowedKeys = set(
	"sequence_number", "type", "response", "output_index", "item", "content_index", "item_id", "part", "text",
	"annotations", "logprobs", "delta", "obfuscation", "arguments", "summary_index", "code", "message",
	"metadata", "id", "call_id", "name", "status", "role", "content", "summary", "encrypted_content", "object",
	"model", "created_at", "completed_at", "store", "user", "error", "incomplete_details", "reason",
	"safety_identifier", "prompt_cache_key", "service_tier", "output", "usage", "input_tokens", "output_tokens",
	"total_tokens", "input_tokens_details", "output_tokens_details", "cached_tokens", "reasoning_tokens",
)

var (
	placeholderRe = regexp.MustCompile(`^synth[-_][a-z0-9_-]{0,40}$`)
	wordsRe       = regexp.MustCompile(`^(synth-word-[0-9]{1,4} ?)+$`)
	isoRe         = regexp.MustCompile(`[0-9]{4}-[0-9]{2}-[0-9]{2}[T ][0-9]{2}:[0-9]{2}`)
	reasons       = set("max_output_tokens", "content_filter")
)

// argsWhole is the one fixed argument object; argument fragments are slices of it.
const argsWhole = `{"synth_key":"synth-value-1"}`

// maxString bounds any string in a fixture; maxWords bounds a joined run of the
// fixed synthetic words (a text field holds every fragment of its item).
const (
	maxString = 64
	maxWords  = 400
)

// Scan checks one committed fixture. It returns every violation found; an empty
// result means the file holds only field names, closed-set protocol words and
// marked placeholders.
func Scan(raw []byte) []Violation {
	var out []Violation
	add := func(where, reason string) { out = append(out, Violation{where, reason}) }

	if isoRe.Match(raw) {
		add("file", "a date-time string")
	}
	blocks := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n\n")
	n := 0
	for i, blk := range blocks {
		if blk == "" && i == len(blocks)-1 {
			continue
		}
		n++
		where := fmt.Sprintf("event %d", n)
		lines := strings.Split(blk, "\n")
		if len(lines) != 2 || !strings.HasPrefix(lines[0], "event: ") || !strings.HasPrefix(lines[1], "data: ") {
			add(where, "an event is not exactly one event line and one data line (comment or extra line)")
			continue
		}
		name := strings.TrimPrefix(lines[0], "event: ")
		if !eventNames[name] {
			add(where, "event name outside the closed set")
		}
		dec := json.NewDecoder(strings.NewReader(strings.TrimPrefix(lines[1], "data: ")))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err != nil {
			add(where, "data is not JSON")
			continue
		}
		m, ok := v.(map[string]any)
		if !ok {
			add(where, "data is not an object")
			continue
		}
		if str(m, "type") != name {
			add(where, "event name differs from the data type")
		}
		walk(where, "", "", v, add)
	}
	if n == 0 {
		add("file", "no event")
	}
	return out
}

func walk(where, path, key string, v any, add func(where, reason string)) {
	at := where + " " + path
	switch x := v.(type) {
	case map[string]any:
		if key == "metadata" && len(x) > 0 {
			add(at, "a metadata object that is not empty")
			return
		}
		for _, k := range sortedKeys(x) {
			if !allowedKeys[k] {
				add(at+"."+k, "a field name outside the allowed set")
				continue
			}
			walk(where, path+"."+k, k, x[k], add)
		}
	case []any:
		for i, e := range x {
			walk(where, fmt.Sprintf("%s[%d]", path, i), key, e, add)
		}
	case json.Number:
		f, err := x.Float64()
		switch {
		case err != nil:
			add(at, "an unparsable number")
		case (key == "created_at" || key == "completed_at") && x.String() != fmt.Sprint(Timestamp):
			add(at, "a time field that is not the constant")
		case f >= 1e9 && key != "created_at" && key != "completed_at":
			add(at, "a number that looks like a timestamp or an identifier")
		}
	case string:
		if why := badString(key, x); why != "" {
			add(at, why)
		}
	case bool, nil:
	}
}

// badString returns why a string value is not allowed under key, or "".
func badString(key, s string) string {
	if len(s) > maxString && !(key == "text" && len(s) <= maxWords && wordsRe.MatchString(s)) {
		return "a string longer than the bound"
	}
	switch key {
	case "type":
		if eventNames[s] || itemTypes[s] || partTypes[s] {
			return ""
		}
		return "a type word outside the closed set"
	case "object":
		if s == "response" {
			return ""
		}
		return "an object word outside the closed set"
	case "status":
		if statusWords[s] {
			return ""
		}
		return "a status word outside the closed set"
	case "role":
		if roleWords[s] {
			return ""
		}
		return "a role word outside the closed set"
	case "reason":
		if reasons[s] || placeholderRe.MatchString(s) {
			return ""
		}
		return "a reason that is neither a closed-set word nor a placeholder"
	case "encrypted_content":
		if s == Marker {
			return ""
		}
		return "an opaque value that is not the fixed synthetic marker"
	case "delta", "text", "arguments":
		if placeholderRe.MatchString(s) || wordsRe.MatchString(s) || s == "" ||
			(strings.Contains(argsWhole, s)) {
			return ""
		}
		return "text or an argument fragment that is not a fixed synthetic word"
	}
	if placeholderRe.MatchString(s) {
		return ""
	}
	return "a string that is not a marked placeholder"
}
