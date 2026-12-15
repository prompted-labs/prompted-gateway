package fp

import (
	"bytes"
	"strings"
	"unicode/utf8"
)

// Config configures a Projector.
type Config struct {
	// ArgKeys are the argument names of the tracer's own synthetic tool schemas
	// (their keys are known). A field with one of these names is kept, and a
	// string equal to one inside a "required" list is kept; every other name inside
	// a tool argument object is replaced and reported.
	ArgKeys []string
}

// Projector projects captures. It holds only configuration: every Project call is
// one run with its own mapping, so two projectors over the same input, or one
// projector twice, give the same bytes.
type Projector struct {
	known   map[string]bool
	argKeys map[string]bool
}

// New returns a Projector for cfg.
func New(cfg Config) *Projector {
	p := &Projector{known: map[string]bool{}, argKeys: map[string]bool{}}
	for w := range knownFields {
		p.known[w] = true
	}
	for _, k := range cfg.ArgKeys {
		p.known[k] = true
		p.argKeys[k] = true
	}
	return p
}

// Result is one projection.
type Result struct {
	// Fixture is the projected event stream. It is safe to keep once a person
	// has reviewed it.
	Fixture []byte
	// Report is the names-only record of what was replaced or dropped.
	Report *Report
	// Events is the number of events in the fixture.
	Events int
}

// sseEvent is one parsed event of the capture.
type sseEvent struct {
	hasName bool
	name    string
	data    []string
	dropped []string // names of dropped fields; "" stands for a comment line
}

// parseSSE splits a capture into events. A field other than event and data, and a
// comment line, is recorded as dropped. A final event with no blank line after it
// is still read.
func parseSSE(raw []byte) []sseEvent {
	var out []sseEvent
	var cur sseEvent
	flush := func() {
		if cur.hasName || len(cur.data) > 0 || len(cur.dropped) > 0 {
			out = append(out, cur)
		}
		cur = sseEvent{}
	}
	for _, line := range bytes.Split(raw, []byte("\n")) {
		line = bytes.TrimSuffix(line, []byte("\r"))
		if len(line) == 0 {
			flush()
			continue
		}
		if line[0] == ':' {
			cur.dropped = append(cur.dropped, "")
			continue
		}
		field, value := line, []byte(nil)
		if i := bytes.IndexByte(line, ':'); i >= 0 {
			field, value = line[:i], bytes.TrimPrefix(line[i+1:], []byte(" "))
		}
		switch string(field) {
		case "event":
			cur.hasName, cur.name = true, string(value)
		case "data":
			cur.data = append(cur.data, string(value))
		default:
			cur.dropped = append(cur.dropped, string(field))
		}
	}
	flush()
	return out
}

// run is one projection's working state.
type run struct {
	p        *Projector
	st       *state
	rep      *Report
	argsMemo map[string]argsResult
	skip     map[*node]bool
	groups   map[string]*argGroup
}

type argsResult struct {
	out string
	ok  bool
}

// argGroup is the fragments of one argument stream.
type argGroup struct {
	frags []string
	out   []string // projected fragments; nil when the group fell back
	done  bool
}

// Project projects one capture. It fails closed: a malformed capture, an
// exhausted alphabet or an unusable encrypted payload is an error and no output.
func (p *Projector) Project(raw []byte) (*Result, error) {
	if !utf8.Valid(raw) {
		return nil, ErrMalformed
	}
	r := &run{p: p, st: newState(), rep: newReport(), argsMemo: map[string]argsResult{}, skip: map[*node]bool{}, groups: map[string]*argGroup{}}
	events := parseSSE(raw)
	trees := make([]*node, len(events))
	groupOf := make([]string, len(events))
	fragIdx := make([]int, len(events))
	for i, ev := range events {
		if len(ev.data) == 0 {
			continue
		}
		joined := strings.Join(ev.data, "\n")
		if joined == "[DONE]" {
			continue
		}
		t, err := parseJSON([]byte(joined))
		if err != nil {
			continue // not JSON: handled as one opaque string below
		}
		trees[i] = t
		if g, frag, ok := argDelta(t, ev.name); ok {
			grp := r.groups[g]
			if grp == nil {
				grp = &argGroup{}
				r.groups[g] = grp
			}
			groupOf[i], fragIdx[i] = g, len(grp.frags)
			grp.frags = append(grp.frags, frag)
		}
	}

	var out bytes.Buffer
	count := 0
	for i, ev := range events {
		for _, d := range ev.dropped {
			r.rep.dropped("@sse."+dropName(d), "string")
		}
		if !ev.hasName && len(ev.data) == 0 {
			continue
		}
		if ev.hasName {
			name := ev.name
			if !knownEvents[name] {
				r.rep.event(name)
				var err error
				if name, err = r.st.synth(name); err != nil {
					return nil, err
				}
			}
			out.WriteString("event: " + name + "\n")
		}
		if len(ev.data) > 0 {
			data, err := r.projectData(strings.Join(ev.data, "\n"), trees[i], groupOf[i], fragIdx[i])
			if err != nil {
				return nil, err
			}
			for _, line := range strings.Split(data, "\n") {
				out.WriteString("data: " + line + "\n")
			}
		}
		out.WriteString("\n")
		count++
	}
	return &Result{Fixture: out.Bytes(), Report: r.rep, Events: count}, nil
}

func dropName(field string) string {
	if field == "" {
		return "comment"
	}
	return maskName(field)
}

// argDelta recognises an argument-stream fragment event and returns its group key
// and fragment.
func argDelta(t *node, evName string) (group, frag string, ok bool) {
	if t.kind != kObj {
		return "", "", false
	}
	var typ, delta, item, idx string
	isDelta := false
	for _, m := range t.members {
		switch m.key {
		case "type":
			if m.val.kind == kStr {
				typ = m.val.str
			}
		case "delta":
			if m.val.kind == kStr {
				delta, isDelta = m.val.str, true
			}
		case "item_id":
			if m.val.kind == kStr {
				item = m.val.str
			}
		case "output_index":
			if m.val.kind == kNum {
				idx = m.val.lit
			}
		}
	}
	if typ == "" {
		typ = evName
	}
	if typ != "response.function_call_arguments.delta" || !isDelta {
		return "", "", false
	}
	if item != "" {
		return "i:" + item, delta, true
	}
	return "o:" + idx, delta, true
}

// projectData projects one event's data text.
func (r *run) projectData(data string, t *node, group string, frag int) (string, error) {
	if data == "[DONE]" {
		return data, nil
	}
	if t == nil {
		return r.st.synth(data) // not JSON: one opaque string
	}
	if group != "" {
		if err := r.prepareGroup(group); err != nil {
			return "", err
		}
		if g := r.groups[group]; g.out != nil {
			for _, m := range t.members {
				if m.key == "delta" {
					m.val.str = g.out[frag]
					r.skip[m.val] = true
				}
			}
		}
	}
	if err := r.walk(t, "", "", r.rep); err != nil {
		return "", err
	}
	return string(t.appendTo(nil)), nil
}

// prepareGroup projects an argument stream once, on its first fragment: the
// fragments are joined, projected as the JSON they spell, and cut again at their
// original byte boundaries. A stream that is not complete JSON, or whose
// projection would change its length, falls back to fragment-by-fragment
// replacement.
func (r *run) prepareGroup(key string) error {
	g := r.groups[key]
	if g.done {
		return nil
	}
	g.done = true
	joined := strings.Join(g.frags, "")
	out, ok, err := r.projectArgs(joined, "arguments")
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	pieces := make([]string, len(g.frags))
	pos := 0
	for i, f := range g.frags {
		piece := out[pos : pos+len(f)]
		if !utf8.ValidString(piece) {
			return nil
		}
		pieces[i] = piece
		pos += len(f)
	}
	g.out = pieces
	return nil
}

// projectArgs parses s as a JSON object, projects it as tool arguments and
// serialises it again. ok is false when s is not an object, or when the result is
// not exactly as long as s (the projection would move a fragment boundary).
func (r *run) projectArgs(s, path string) (string, bool, error) {
	if m, hit := r.argsMemo[s]; hit {
		return m.out, m.ok, nil
	}
	res := argsResult{}
	if t, err := parseJSON([]byte(s)); err == nil && t.kind == kObj {
		sub := newReport()
		if err := r.walk(t, "", path, sub); err != nil {
			return "", false, err
		}
		if o := string(t.appendTo(nil)); len(o) == len(s) {
			res = argsResult{o, true}
			r.rep.merge(sub)
		}
	}
	r.argsMemo[s] = res
	return res.out, res.ok, nil
}

// walk projects n in place. key is the field name that governs the closed-set
// lookup of a string (an array element takes its array's name); path is the
// report path of n.
func (r *run) walk(n *node, key, path string, rep *Report) error {
	switch n.kind {
	case kStr:
		if r.skip[n] {
			return nil
		}
		return r.str(n, key, path, rep)
	case kArr:
		for _, e := range n.elems {
			if err := r.walk(e, key, path+"[]", rep); err != nil {
				return err
			}
		}
	case kObj:
		for i := range n.members {
			m := &n.members[i]
			orig := m.key
			seg := orig
			if !r.p.known[orig] {
				seg = maskName(orig)
			}
			child := seg
			if path != "" {
				child = path + "." + seg
			}
			if !r.p.known[orig] {
				rep.replaced(child, m.val.typeName())
				k, err := r.st.synth(orig)
				if err != nil {
					return err
				}
				m.key = k
			}
			if err := r.walk(m.val, orig, child, rep); err != nil {
				return err
			}
		}
	}
	return nil
}

// str projects one string value under the field name key.
func (r *run) str(n *node, key, path string, rep *Report) error {
	s := n.str
	var out string
	var err error
	switch {
	case key == "encrypted_content":
		out, err = r.st.synthEncrypted(s)
	case key == "arguments":
		o, ok, e := r.projectArgs(s, path)
		if e != nil {
			return e
		}
		if ok {
			n.str = o
			return nil
		}
		out, err = r.st.synth(s)
	default:
		if set, closed := closedValues[key]; closed {
			if set[s] {
				return nil
			}
			rep.typeValue(path)
		} else if key == "required" && r.p.argKeys[s] {
			return nil
		}
		out, err = r.st.synth(s)
	}
	if err != nil {
		return err
	}
	n.str = out
	return nil
}
