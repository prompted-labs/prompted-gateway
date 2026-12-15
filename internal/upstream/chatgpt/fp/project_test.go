package fp

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/prompted-labs/prompted-gateway/internal/gates"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/extract"
)

// fpForms returns every planted form of every credential coverage matrix row
// (internal/gates, rows C-1 to C-13) whose fixture-projector cell is covered.
func fpForms(t *testing.T) []gates.Form {
	t.Helper()
	var out []gates.Form
	for _, row := range gates.CoverageMatrix {
		cell := row.Cells[gates.ColFP]
		if !cell.Covered {
			continue
		}
		for _, name := range cell.Forms {
			f, ok := row.Form(name)
			if !ok {
				t.Fatalf("%s: fixture-projector cell names a form the row does not have: %s", row.ID, name)
			}
			out = append(out, f)
		}
	}
	if len(out) < 20 {
		t.Fatalf("only %d fixture-projector forms found: the matrix changed shape", len(out))
	}
	return out
}

func containsAny(hay []byte, needle string) bool {
	if needle == "" {
		return false
	}
	return bytes.Contains(hay, []byte(needle)) || bytes.Contains(hay, []byte(strings.Trim(jstr(needle), `"`)))
}

// TestFixtureProjectionPlants: a capture with an unknown event, an unknown field
// holding a sentinel, sentinels inside a text delta, a reasoning summary and tool
// arguments, and one planted form per coverage matrix row. After projection:
// nothing planted survives a byte search, the neutral event sequence is
// unchanged (the independent extractor reads both), and projection is
// deterministic.
func TestFixtureProjectionPlants(t *testing.T) {
	c := defaultCapture()
	forms := fpForms(t)
	var planted []string // every string that must not survive
	for _, f := range forms {
		c.extra = append(c.extra, f.Text())
		planted = append(planted, f.Value(), f.Text())
	}
	// The same values also sit under their own key as an unknown field, in a
	// second event, and as keys.
	raw := c.build()
	var extraFields []string
	for i, f := range forms {
		if f.Key == "" {
			continue
		}
		extraFields = append(extraFields, jstr(f.Key)+":"+jstr(f.Value()))
		if !knownFields[f.Key] { // a known field name is kept by design
			planted = append(planted, f.Key)
		}
		_ = i
	}
	planted = append(planted, "zz_sentinel_key", "SENTINEL-TEXT", "SENTINEL-REASON", "SENTINEL-ARG", "SENTINEL-FIELD", "SENTINEL-ARG-2", "zz_arg_sentinel", "zz_unknown_event", c.enc, c.model, c.callID, c.itemID[3:], "hello world")
	raw = append(raw, []byte(evt("response.output_text.done", `{"type":"response.output_text.done","output_index":2,`+strings.Join(extraFields, ",")+`}`))...)

	res := mustProject(t, c, raw)
	for _, s := range planted {
		if containsAny(res.Fixture, s) {
			t.Errorf("a planted string survived projection (length %d, begins %q)", len(s), s[:min(len(s), 6)])
		}
		if containsAny(res.Report.Bytes(), s) && s != "zz_sentinel_key" && s != "zz_arg_sentinel" && s != "zz_unknown_event" && !isFieldName(s, forms) {
			t.Errorf("the report holds a planted string (length %d)", len(s))
		}
	}

	// Same event sequence, through the independent extractor.
	in, err := extract.Extract(raw)
	if err != nil {
		t.Fatal(err)
	}
	out, err := extract.Extract(res.Fixture)
	if err != nil {
		t.Fatalf("the projection does not extract: %v", err)
	}
	if d := extract.Parity(in.Events, out.Events); len(d) != 0 {
		t.Errorf("the projection changed the event sequence: %v", d)
	}
	if len(in.Events) < 25 || !in.Terminated || !out.Terminated {
		t.Errorf("the capture is too thin to mean anything: %d events, terminated %v/%v", len(in.Events), in.Terminated, out.Terminated)
	}

	// Deterministic: two projector instances, and one instance twice.
	again := mustProject(t, c, raw)
	p := New(Config{ArgKeys: c.argKeys()})
	r1, _ := p.Project(raw)
	r2, _ := p.Project(raw)
	for name, other := range map[string]*Result{"second instance": again, "first run": r1, "second run": r2} {
		if !bytes.Equal(res.Fixture, other.Fixture) || !bytes.Equal(res.Report.Bytes(), other.Report.Bytes()) {
			t.Errorf("projection is not deterministic (%s differs)", name)
		}
	}
}

// isFieldName reports whether s is the key of a form: a field name appears in the
// report (names only), which is the point of the report.
func isFieldName(s string, forms []gates.Form) bool {
	for _, f := range forms {
		if f.Key == s {
			return true
		}
	}
	return false
}

// TestFPColumnFixtureCellsAreEveryFormOfTheMatrix is the projector column of the
// coverage matrix: every form of every covered projector cell, planted alone as
// a text delta, a field value under its own key and a JSON key, is gone from the
// output, and the output passes the content scan (so a surviving shape would
// also be caught by the same scan that guards archived evidence).
func TestFPColumnFixtureCellsAreEveryFormOfTheMatrix(t *testing.T) {
	for _, row := range gates.CoverageMatrix {
		cell := row.Cells[gates.ColFP]
		if !cell.Covered {
			if strings.TrimSpace(cell.Reason) == "" {
				t.Errorf("%s: an n/a fixture-projector cell carries no reason", row.ID)
			}
			continue
		}
		if !strings.Contains(cell.Proof, "chatgpt/fp") {
			t.Errorf("%s: the fixture-projector cell's proof does not name the projector's tests: %q", row.ID, cell.Proof)
		}
		for _, name := range cell.Forms {
			f, _ := row.Form(name)
			t.Run(row.ID+"/"+name, func(t *testing.T) {
				key := f.Key
				if key == "" {
					key = "zz_planted_form"
				}
				raw := evt("response.output_text.delta", `{"type":"response.output_text.delta","output_index":0,"delta":`+jstr(f.Text())+`,`+jstr(key)+`:`+jstr(f.Value())+`}`) +
					evt("response.completed", `{"type":"response.completed","response":{}}`)
				res, err := New(Config{}).Project([]byte(raw))
				if err != nil {
					t.Fatalf("Project: %v", err)
				}
				must := []string{f.Value(), f.Text()}
				if !knownFields[key] { // a known field name is kept by design
					must = append(must, key)
				}
				for _, s := range must {
					if containsAny(res.Fixture, s) {
						t.Errorf("planted form survived (length %d)", len(s))
					}
				}
				if hits := gates.ContentScanBytes("fixture", res.Fixture); len(hits) != 0 {
					t.Errorf("the projected fixture trips the content scan: %d hits, first %s", len(hits), hits[0].Pattern)
				}
				if hits := gates.ContentScanBytes("report", res.Report.Bytes()); len(hits) != 0 {
					t.Errorf("the report trips the content scan: %d hits, first %s", len(hits), hits[0].Pattern)
				}
			})
		}
	}
}

func TestSyntheticMarkerMatchesTheMatrix(t *testing.T) {
	if SyntheticMarker != gates.SyntheticMarker {
		t.Fatalf("the projector's marker %q differs from the matrix's %q", SyntheticMarker, gates.SyntheticMarker)
	}
}

// TestEncryptedContentTakesTheMarkerForm: an encrypted payload takes the
// synthetic marker form, and the encrypted-content pattern finds nothing in it.
func TestEncryptedContentTakesTheMarkerForm(t *testing.T) {
	c := defaultCapture()
	res := mustProject(t, c, c.build())
	_, objs := dataOf(t, res.Fixture)
	found := 0
	for _, o := range objs {
		item, _ := o["item"].(map[string]any)
		if item == nil || item["encrypted_content"] == nil {
			continue
		}
		found++
		got := item["encrypted_content"].(string)
		if !strings.HasPrefix(got, SyntheticMarker) || len(got) != len(c.enc) || !strings.HasSuffix(got, "==") {
			t.Errorf("encrypted_content is %d bytes, begins marker=%v, padded=%v; want %d bytes in the marker form", len(got), strings.HasPrefix(got, SyntheticMarker), strings.HasSuffix(got, "=="), len(c.enc))
		}
		if strings.Trim(got[len(SyntheticMarker):len(got)-2], "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/") != "" {
			t.Error("the filler left the payload's alphabet")
		}
	}
	if found != 1 {
		t.Fatalf("found %d encrypted payloads, want 1", found)
	}
	// URL-safe payloads keep their alphabet; short and non-base64 ones fail closed.
	url := strings.Repeat("ab-_cd", 6)
	r, err := New(Config{}).Project([]byte(evt("response.output_item.done", `{"type":"response.output_item.done","item":{"type":"reasoning","encrypted_content":`+jstr(url)+`}}`)))
	if err != nil {
		t.Fatal(err)
	}
	_, objs = dataOf(t, r.Fixture)
	if got := objs[0]["item"].(map[string]any)["encrypted_content"].(string); len(got) != len(url) || !strings.HasPrefix(got, SyntheticMarker) {
		t.Errorf("url-safe payload: %q", got)
	}
	for name, v := range map[string]string{"short": "abc", "not base64": strings.Repeat("a b!", 8)} {
		_, err := New(Config{}).Project([]byte(evt("response.output_item.done", `{"type":"response.output_item.done","item":{"type":"reasoning","encrypted_content":`+jstr(v)+`}}`)))
		if !errors.Is(err, ErrEncrypted) {
			t.Errorf("%s payload: err=%v, want ErrEncrypted", name, err)
		}
	}
	// An empty payload stays empty.
	r, err = New(Config{}).Project([]byte(evt("response.output_item.done", `{"type":"response.output_item.done","item":{"type":"reasoning","encrypted_content":""}}`)))
	if err != nil || !bytes.Contains(r.Fixture, []byte(`"encrypted_content":""`)) {
		t.Errorf("empty payload: err=%v fixture=%s", err, r.Fixture)
	}
}

// classes renders the class of each rune of s.
func classes(s string) string {
	var sb strings.Builder
	for _, r := range s {
		sb.WriteByte('a' + byte(classOf(r)))
	}
	return sb.String()
}

// TestReplacedStringsKeepLengthAndClasses: a replaced string keeps its byte
// length and character classes.
func TestReplacedStringsKeepLengthAndClasses(t *testing.T) {
	c := defaultCapture()
	c.text1 = "Tag-42_x.y:z/w mix, é中😀 end\\"
	c.text2 = "tab\there \"q\" and\nnl"
	c.extra = []string{"call_AbCd12", "msg_xY9", "plain words only", "12345", "UPPER", "résumé"}
	res := mustProject(t, c, c.build())
	_, in := dataOf(t, c.build())
	_, out := dataOf(t, res.Fixture)
	if len(in) != len(out) {
		t.Fatalf("event count %d -> %d", len(in), len(out))
	}
	checked := 0
	for i := range in {
		a, _ := in[i]["delta"].(string)
		b, _ := out[i]["delta"].(string)
		if in[i]["type"] != "response.output_text.delta" {
			continue
		}
		checked++
		if len(a) != len(b) || classes(a) != classes(b) || !utf8.ValidString(b) {
			t.Errorf("delta %d: %d bytes %q -> %d bytes %q", i, len(a), classes(a), len(b), classes(b))
		}
		if a == b {
			t.Errorf("delta %d was not replaced", i)
		}
		for _, p := range knownIDPrefixes {
			if strings.HasPrefix(a, p) && !strings.HasPrefix(b, p) {
				t.Errorf("delta %d lost its %s prefix", i, p)
			}
		}
	}
	if checked != 8 {
		t.Errorf("checked %d text deltas, want 8", checked)
	}
	// Escape characters are kept as themselves.
	for _, ch := range []string{"\\", "\"", "\t", "\n"} {
		if strings.Count(c.text1+c.text2, ch) != strings.Count(out[findDelta(out, 0)]["delta"].(string)+out[findDelta(out, 1)]["delta"].(string), ch) {
			t.Errorf("escape character %q was not preserved in place", ch)
		}
	}
}

// findDelta returns the index of the nth text delta in out.
func findDelta(out []map[string]any, n int) int {
	for i, o := range out {
		if o["type"] == "response.output_text.delta" {
			if n == 0 {
				return i
			}
			n--
		}
	}
	return -1
}

// TestRepeatedValuesStayEqualAndDistinctOnesDiffer: equal inputs map to equal
// outputs and distinct inputs to distinct ones.
func TestRepeatedValuesStayEqualAndDistinctOnesDiffer(t *testing.T) {
	c := defaultCapture()
	c.extra = []string{"same value", "same value", "same valuf", "Same value"}
	res := mustProject(t, c, c.build())
	_, out := dataOf(t, res.Fixture)
	var d []string
	for _, o := range out {
		if o["type"] == "response.output_text.delta" {
			d = append(d, o["delta"].(string))
		}
	}
	extra := d[2:]
	if extra[0] != extra[1] {
		t.Error("two equal inputs gave different synthetic values")
	}
	seen := map[string]bool{}
	for i, s := range d {
		if i == 3 { // the repeat of "same value"
			continue
		}
		if seen[s] {
			t.Errorf("two distinct inputs share a synthetic value")
		}
		seen[s] = true
	}
	// A tool call id keeps its correlation across events.
	_, in := dataOf(t, c.build())
	ids := func(objs []map[string]any) (items []string) {
		for _, o := range objs {
			if it, ok := o["item"].(map[string]any); ok && it["type"] == "function_call" {
				items = append(items, it["call_id"].(string))
			}
		}
		return
	}
	a, b := ids(in), ids(out)
	if len(a) != 2 || len(b) != 2 || b[0] != b[1] || !strings.HasPrefix(b[0], "call_") || b[0] == a[0] {
		t.Errorf("call id before %v after %v", a, b)
	}
}

// shiftString maps every character of s to a different character of the same
// class, consistently: a bijection of same-shape strings that leaves escape
// characters and known id prefixes alone.
func shiftString(s string) string {
	prefix := idPrefix(s)
	var sb strings.Builder
	sb.WriteString(prefix)
	for _, r := range s[len(prefix):] {
		switch classOf(r) {
		case cDigit:
			r = '0' + (r-'0'+3)%10
		case cLower:
			r = 'a' + (r-'a'+5)%26
		case cUpper:
			r = 'A' + (r-'A'+7)%26
		case cSep:
			r = rune(sepChars[(strings.IndexRune(sepChars, r)+2)%len(sepChars)])
		case cPunct:
			r = rune(punctChars[(strings.IndexRune(punctChars, r)+1)%len(punctChars)])
		case cMB2:
			r = 0xC0 + (r-0xC0+9)%64
		case cMB3:
			r = 0x4E00 + (r-0x4E00+9)%128
		case cMB4:
			r = 0x1F300 + (r-0x1F300+9)%128
		}
		sb.WriteRune(r)
	}
	return sb.String()
}

// TestOutputDependsOnlyOnTheEqualityPattern tests the keying rule: capture B
// replaces every distinct free string of capture A by a different string of the
// same length and character classes, consistently. The two projections must be
// byte-identical, because the synthetic value depends on first-seen order,
// length and class mask only. A projector that leaked any content-derived bit
// would differ.
func TestOutputDependsOnlyOnTheEqualityPattern(t *testing.T) {
	a := defaultCapture()
	a.extra = []string{"alpha beta", "alpha beta", "gamma-7", "é中😀x", "call_Zz99", "Tag_42"}
	b := a
	b.model, b.text1, b.text2, b.reasoning = shiftString(a.model), shiftString(a.text1), shiftString(a.text2), shiftString(a.reasoning)
	b.toolName, b.callID, b.itemID = shiftString(a.toolName), shiftString(a.callID), shiftString(a.itemID)
	b.unknownKey, b.unknownVal, b.unknownEvt = shiftString(a.unknownKey), shiftString(a.unknownVal), shiftString(a.unknownEvt)
	b.enc = a.enc // base64 payloads are one class; the marker form fixes their shape
	b.extra = nil
	for _, s := range a.extra {
		b.extra = append(b.extra, shiftString(s))
	}
	// Tool names are fields' values; the argument object is re-rendered with the
	// same known keys and shifted values.
	b.argVal = `{"unit":"` + shiftString("SENTINEL-ARG-value") + `","precision":3,"` + shiftString("zz_arg_sentinel") + `":"` + shiftString("SENTINEL-ARG-2") + `"}`
	b.fragments = cut(b.argVal, 9, 20, 31, 47)
	rawA, rawB := a.build(), b.build()
	if bytes.Equal(rawA, rawB) {
		t.Fatal("the two captures are identical: the test is vacuous")
	}
	ra, rb := mustProject(t, a, rawA), mustProject(t, b, rawB)
	if !bytes.Equal(ra.Fixture, rb.Fixture) {
		t.Errorf("the two projections differ: the output depends on more than first-seen order, length and class")
		na, oa := dataOf(t, ra.Fixture)
		_, ob := dataOf(t, rb.Fixture)
		for i := range oa {
			ja, _ := json.Marshal(oa[i])
			jb, _ := json.Marshal(ob[i])
			if !bytes.Equal(ja, jb) {
				t.Logf("first differing event %d (%s):\n A %s\n B %s", i, na[i], ja, jb)
				break
			}
		}
	}
	if !bytes.Equal(ra.Report.Bytes(), rb.Report.Bytes()) {
		// Names of unknown fields appear in the report as written, so the reports
		// may differ in those names only; the counts must agree.
		if ra.Report.Count(kindReplaced) != rb.Report.Count(kindReplaced) || ra.Report.Count(kindEvent) != rb.Report.Count(kindEvent) {
			t.Error("the reports disagree on counts")
		}
	}
}

// TestShortStringsAreInjectiveOrFailClosed: 300 distinct two-letter strings
// project injectively; ten single digits fit and the eleventh distinct one fails
// closed instead of reusing a value.
func TestShortStringsAreInjectiveOrFailClosed(t *testing.T) {
	var sb strings.Builder
	var in []string
	for i := 0; i < 300; i++ {
		s := string(rune('a'+i%26)) + string(rune('a'+(i/26)%26))
		in = append(in, s)
		sb.WriteString(evt("response.output_text.delta", `{"type":"response.output_text.delta","delta":`+jstr(s)+`}`))
	}
	res, err := New(Config{}).Project([]byte(sb.String()))
	if err != nil {
		t.Fatalf("300 distinct two-letter strings: %v", err)
	}
	_, out := dataOf(t, res.Fixture)
	seen := map[string]bool{}
	for i, o := range out {
		d := o["delta"].(string)
		if len(d) != 2 || seen[d] {
			t.Fatalf("string %d (%q) -> %q: wrong length or a collision", i, in[i], d)
		}
		seen[d] = true
	}

	delta := func(v string) string {
		return evt("response.output_text.delta", `{"type":"response.output_text.delta","delta":`+jstr(v)+`}`)
	}
	// Ten distinct single digits fill the one-digit shape exactly.
	var digits strings.Builder
	for i := 0; i < 10; i++ {
		digits.WriteString(delta(string(rune('0' + i))))
	}
	if _, err := New(Config{}).Project([]byte(digits.String())); err != nil {
		t.Errorf("ten distinct digits fit the alphabet: %v", err)
	}
	// An eleventh value of that shape (a known id prefix and one digit) has no
	// unused synthetic value: the projector fails closed and emits nothing.
	res, err = New(Config{}).Project([]byte(digits.String() + delta("call_7")))
	if !errors.Is(err, ErrExhausted) || res != nil {
		t.Errorf("an eleventh one-digit value: res=%v err=%v, want nil and ErrExhausted", res != nil, err)
	}
	// The six separator characters fill their shape; a seventh cannot exist, and
	// other shapes are unaffected.
	var seps strings.Builder
	for _, ch := range sepChars {
		seps.WriteString(delta(string(ch)))
	}
	if _, err := New(Config{}).Project([]byte(seps.String() + delta("_ ") + delta("x"))); err != nil {
		t.Errorf("six separators and other shapes: %v", err)
	}
	if _, err := New(Config{}).Project([]byte(seps.String() + delta("call_."))); !errors.Is(err, ErrExhausted) {
		t.Errorf("a seventh separator value: err=%v, want ErrExhausted", err)
	}
	// Twenty-six distinct letters fill the one-letter shape.
	var lower strings.Builder
	for i := 0; i < 26; i++ {
		lower.WriteString(delta(string(rune('a' + i))))
	}
	if _, err := New(Config{}).Project([]byte(lower.String())); err != nil {
		t.Errorf("26 distinct letters: %v", err)
	}
	if _, err := New(Config{}).Project([]byte(lower.String() + delta("msg_q"))); !errors.Is(err, ErrExhausted) {
		t.Errorf("a 27th one-letter value: err=%v, want ErrExhausted", err)
	}
}

// TestKnownWordsNumbersAndClosedValuesAreKept: the kept side of the projection.
func TestKnownWordsNumbersAndClosedValuesAreKept(t *testing.T) {
	c := defaultCapture()
	res := mustProject(t, c, c.build())
	names, objs := dataOf(t, res.Fixture)
	_, in := dataOf(t, c.build())
	inNames, _ := dataOf(t, c.build())
	for i := range names {
		known := knownEvents[inNames[i]]
		if known && names[i] != inNames[i] {
			t.Errorf("known event %q was renamed to %q", inNames[i], names[i])
		}
		if !known && names[i] == inNames[i] {
			t.Errorf("unknown event %q kept its name", inNames[i])
		}
		if known && objs[i]["type"] != in[i]["type"] {
			t.Errorf("event %q: type %v -> %v", inNames[i], in[i]["type"], objs[i]["type"])
		}
	}
	// Numbers, booleans and null survive; role and status stay.
	var unknown map[string]any
	for i, n := range inNames {
		if n == "zz_unknown_event" {
			unknown = objs[i]
		}
	}
	if len(unknown) != 5 { // type, the renamed field, and three more
		t.Errorf("unknown event has %d fields: %v", len(unknown), unknown)
	}
	// The three non-string values keep their value; their unknown names do not.
	var num, boolean, null int
	for k, v := range unknown {
		switch v {
		case float64(7):
			num++
		case true:
			boolean++
		case nil:
			null++
		}
		if k == "zz_sentinel_key" || k == "n" || k == "ok" || k == "nothing" {
			t.Errorf("the unknown field name %q survived", k)
		}
	}
	if num != 1 || boolean != 1 || null != 1 {
		t.Errorf("number, boolean or null changed: %v", unknown)
	}
	usage := objs[len(objs)-1]["response"].(map[string]any)["usage"].(map[string]any)
	if usage["input_tokens"] != float64(120) || usage["output_tokens_details"].(map[string]any)["reasoning_tokens"] != float64(30) {
		t.Errorf("usage changed: %v", usage)
	}
	for _, o := range objs {
		if it, ok := o["item"].(map[string]any); ok && it["type"] == "message" {
			if it["role"] != "assistant" || it["status"] == nil {
				t.Errorf("closed values changed: %v", it)
			}
		}
	}
	// A value outside a closed set is replaced and counted, by path only.
	r, err := New(Config{}).Project([]byte(evt("response.output_item.done", `{"type":"response.output_item.done","item":{"type":"zz_new_item","role":"wizard","status":"completed"}}`)))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(r.Fixture, []byte("zz_new_item")) || bytes.Contains(r.Fixture, []byte("wizard")) {
		t.Error("an out-of-set value survived")
	}
	if !bytes.Contains(r.Fixture, []byte(`"status":"completed"`)) {
		t.Error("an in-set value was replaced")
	}
	if r.Report.Count(kindTypeVal) != 2 {
		t.Errorf("unknown_type_value count %d, want 2", r.Report.Count(kindTypeVal))
	}
	if !bytes.Contains(r.Report.Bytes(), []byte("unknown_type_value\titem.type\tcount=1")) || !bytes.Contains(r.Report.Bytes(), []byte("unknown_type_value\titem.role\tcount=1")) {
		t.Errorf("report:\n%s", r.Report.Bytes())
	}
}

// TestArgumentStreamsKeepFragmentBoundaries: argument fragments keep their byte
// boundaries.
func TestArgumentStreamsKeepFragmentBoundaries(t *testing.T) {
	c := defaultCapture()
	// A multi-byte value inside the arguments, cut mid-structure, never mid-rune.
	c.argVal = `{"unit":"é中😀-secret-value-here","precision":3,"zz_arg_sentinel":"SENTINEL-ARG-2"}`
	c.fragments = cut(c.argVal, 9, 11, 14, 18, 40, 52)
	res := mustProject(t, c, c.build())
	_, in := dataOf(t, c.build())
	_, out := dataOf(t, res.Fixture)
	var fi, fo []string
	for i := range in {
		if in[i]["type"] == "response.function_call_arguments.delta" {
			fi = append(fi, in[i]["delta"].(string))
			fo = append(fo, out[i]["delta"].(string))
		}
	}
	if len(fi) != len(c.fragments) {
		t.Fatalf("found %d fragments", len(fi))
	}
	for i := range fi {
		if len(fi[i]) != len(fo[i]) || !utf8.ValidString(fo[i]) {
			t.Errorf("fragment %d: %d bytes -> %d bytes", i, len(fi[i]), len(fo[i]))
		}
	}
	joined := strings.Join(fo, "")
	var args map[string]any
	if err := json.Unmarshal([]byte(joined), &args); err != nil {
		t.Fatalf("the projected arguments are not JSON: %v (%d bytes)", err, len(joined))
	}
	if _, ok := args["unit"]; !ok || args["precision"] != float64(3) {
		t.Errorf("known argument names or the number changed: %v", args)
	}
	if len(args) != 3 {
		t.Errorf("arguments hold %d fields, want 3", len(args))
	}
	if args["unit"] == "é中😀-secret-value-here" || strings.Contains(joined, "SENTINEL") || strings.Contains(joined, "zz_arg_sentinel") || strings.Contains(joined, "secret") {
		t.Errorf("arguments were not projected: %s", joined)
	}
	// The done event and the finished item carry the same projected string.
	for i := range out {
		switch out[i]["type"] {
		case "response.function_call_arguments.done":
			if out[i]["arguments"] != joined {
				t.Error("the done event's arguments differ from the joined fragments")
			}
		case "response.output_item.done":
			if it := out[i]["item"].(map[string]any); it["type"] == "function_call" && it["arguments"] != joined {
				t.Error("the finished item's arguments differ from the joined fragments")
			}
		}
	}
	// The unknown name is reported with its path.
	if !bytes.Contains(res.Report.Bytes(), []byte("replaced_field\targuments.zz_arg_sentinel\tstring\tcount=1")) {
		t.Errorf("report:\n%s", res.Report.Bytes())
	}
}

// TestArgumentStreamsThatAreNotWholeJSONFallBack: a cut-off stream, an array, and
// arguments whose whitespace would change the length are replaced fragment by
// fragment, with the same lengths and nothing surviving.
func TestArgumentStreamsThatAreNotWholeJSONFallBack(t *testing.T) {
	for name, frags := range map[string][]string{
		"cut off":     {`{"unit":"SENTINEL-V`, `alue-and-more`},
		"an array":    {`["SENTINEL-A",`, `"SENTINEL-B"]`},
		"whitespace":  {`{ "unit" : "SENTINEL-W" `, `}`},
		"not JSON":    {`SENTINEL plain`, ` text`},
		"empty frags": {``, `{"unit":"SENTINEL-E"}`, ``},
	} {
		t.Run(name, func(t *testing.T) {
			c := defaultCapture()
			c.fragments = frags
			c.argVal = strings.Join(frags, "")
			res := mustProject(t, c, c.build())
			_, in := dataOf(t, c.build())
			_, out := dataOf(t, res.Fixture)
			n := 0
			for i := range in {
				if in[i]["type"] != "response.function_call_arguments.delta" {
					continue
				}
				a, b := in[i]["delta"].(string), out[i]["delta"].(string)
				if len(a) != len(b) {
					t.Errorf("fragment %d: %d bytes -> %d", n, len(a), len(b))
				}
				n++
			}
			if bytes.Contains(res.Fixture, []byte("SENTINEL")) {
				t.Error("a sentinel survived")
			}
			if n != len(frags) {
				t.Errorf("saw %d fragments, want %d", n, len(frags))
			}
		})
	}
}

// TestNonJSONAndDoneAndDroppedLines covers the stream-level forms.
func TestNonJSONAndDoneAndDroppedLines(t *testing.T) {
	raw := ": keep-alive comment SENTINEL-C\n\n" +
		"id: 17\nretry: 3000\nevent: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"x\"}\n\n" +
		"event: zz_plain\ndata: SENTINEL plain line\ndata: second line\n\n" +
		"data: [DONE]\n\n"
	res, err := New(Config{}).Project([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(res.Fixture, []byte("SENTINEL")) || bytes.Contains(res.Fixture, []byte("keep-alive")) {
		t.Errorf("a value survived:\n%s", res.Fixture)
	}
	if !bytes.Contains(res.Fixture, []byte("data: [DONE]\n")) {
		t.Error("[DONE] was not kept")
	}
	if bytes.Contains(res.Fixture, []byte("retry")) || bytes.Contains(res.Fixture, []byte("id: 17")) {
		t.Error("non-event, non-data fields were not dropped")
	}
	if res.Events != 3 {
		t.Errorf("events = %d, want 3 (the comment-only block is not an event)", res.Events)
	}
	rep := string(res.Report.Bytes())
	for _, want := range []string{"dropped_field\t@sse.comment\tstring\tcount=1", "dropped_field\t@sse.id\tstring\tcount=1", "dropped_field\t@sse.retry\tstring\tcount=1", "unknown_event\tzz_plain\tcount=1"} {
		if !strings.Contains(rep, want) {
			t.Errorf("report lacks %q:\n%s", want, rep)
		}
	}
	// The two data lines of the plain event keep their line structure and lengths.
	if !strings.Contains(string(res.Fixture), "data: ") || strings.Count(string(res.Fixture), "\ndata: ") < 3 {
		t.Errorf("lines of the plain event lost:\n%s", res.Fixture)
	}
	// Malformed UTF-8 is refused, not repaired.
	if _, err := New(Config{}).Project([]byte("event: response.created\ndata: {\"a\":\"\xff\"}\n\n")); !errors.Is(err, ErrMalformed) {
		t.Errorf("invalid UTF-8: err=%v, want ErrMalformed", err)
	}
}

// TestErrorTextsHoldNoInput keeps every error text free of input.
func TestErrorTextsHoldNoInput(t *testing.T) {
	for _, e := range []error{ErrExhausted, ErrEncrypted, ErrMalformed, ErrBadName, ErrDirMode, ErrDirOwner, ErrInsideRepo, ErrNotDir, ErrExists} {
		if !strings.HasPrefix(e.Error(), "fp: ") || strings.ContainsAny(e.Error(), "/\\") {
			t.Errorf("unexpected error text %q", e)
		}
	}
}
