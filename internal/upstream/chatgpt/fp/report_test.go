package fp

import (
	"bytes"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/gates"
)

// lineForms are the forms a report line may take.
var lineForms = []*regexp.Regexp{
	regexp.MustCompile(`^# projection_report v1$`),
	regexp.MustCompile(`^# names only; no values$`),
	regexp.MustCompile(`^replaced_field\t[^\t]+\t(string|number|boolean|null|object|array)\tcount=[0-9]+$`),
	regexp.MustCompile(`^dropped_field\t[^\t]+\t(string|number|boolean|null|object|array)\tcount=[0-9]+$`),
	regexp.MustCompile(`^unknown_event\t[^\t]+\tcount=[0-9]+$`),
	regexp.MustCompile(`^unknown_type_value\t[^\t]+\tcount=[0-9]+$`),
	regexp.MustCompile(`^# totals: replaced_field=[0-9]+ dropped_field=[0-9]+ unknown_event=[0-9]+ unknown_type_value=[0-9]+$`),
}

// TestReportFormatIsExact: header lines, sorted de-duplicated body lines with
// counts, a totals line, ASCII, "\n" line ends, no line of another form.
func TestReportFormatIsExact(t *testing.T) {
	uuid := "0f8fad5b-d9cb-469f-a165-70867728950e"
	hex40 := strings.Repeat("0123456789", 4)
	raw := evt("response.completed", `{"type":"response.completed","zz_b":1,"zz_a":[{"zz_a":true}],"zz_a2":{"x":null},`+jstr(uuid)+`:"v",`+jstr(hex40)+`:"w","response":{"zz_a":"s","zz_a2":"t"}}`) +
		evt("response.completed", `{"type":"response.completed","zz_a":1}`) +
		evt("zz_evt", `{"type":"zz_evt"}`) + evt("zz_evt", `{"type":"zz_evt"}`) + evt(uuid, `{"type":`+jstr(uuid)+`}`)
	res, err := New(Config{}).Project([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	b := res.Report.Bytes()
	for i, c := range b {
		if c > 0x7e || (c < 0x20 && c != '\n' && c != '\t') {
			t.Fatalf("byte %d of the report is %#x: not plain ASCII", i, c)
		}
	}
	if !bytes.HasSuffix(b, []byte("\n")) || bytes.Contains(b, []byte("\r")) {
		t.Fatal("the report must end with a newline and use \\n only")
	}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	if lines[0] != "# projection_report v1" || lines[1] != "# names only; no values" {
		t.Errorf("header: %q", lines[:2])
	}
	if !strings.HasPrefix(lines[len(lines)-1], "# totals: ") {
		t.Errorf("last line: %q", lines[len(lines)-1])
	}
	body := lines[2 : len(lines)-1]
	if !sort.StringsAreSorted(body) {
		t.Error("body lines are not sorted")
	}
	seen := map[string]bool{}
	for _, l := range lines {
		ok := false
		for _, re := range lineForms {
			ok = ok || re.MatchString(l)
		}
		if !ok {
			t.Errorf("a line is none of the allowed forms: %q", l)
		}
		if seen[l] {
			t.Errorf("duplicate line %q", l)
		}
		seen[l] = true
	}
	want := []string{
		"replaced_field\tresponse.zz_a\tstring\tcount=1",
		"replaced_field\tresponse.zz_a2\tstring\tcount=1",
		"replaced_field\tzz_a\tnumber\tcount=1",
		"replaced_field\tzz_a\tarray\tcount=1",
		"replaced_field\tzz_a[].zz_a\tboolean\tcount=1",
		"replaced_field\tzz_a2\tobject\tcount=1",
		"replaced_field\tzz_a2.x\tnull\tcount=1",
		"replaced_field\tzz_b\tnumber\tcount=1",
		"replaced_field\t<key len=36>\tstring\tcount=1",
		"replaced_field\t<key len=40>\tstring\tcount=1",
		"unknown_event\tzz_evt\tcount=2",
		"unknown_event\t<key len=36>\tcount=1",
	}
	// The path "zz_a" holds two fields of different types, so two lines.
	for _, w := range want {
		if !bytes.Contains(b, []byte(w+"\n")) {
			t.Errorf("report lacks %q:\n%s", w, b)
		}
	}
	if !bytes.Contains(b, []byte("# totals: replaced_field=10 dropped_field=0 unknown_event=3 unknown_type_value=3\n")) {
		t.Errorf("totals line:\n%s", b)
	}
	// The masked names never print: a UUID-shaped and a long digit-heavy name.
	if bytes.Contains(b, []byte(uuid)) || bytes.Contains(b, []byte(hex40)) {
		t.Error("an unmasked token-like name reached the report")
	}
}

func TestMaskNameRule(t *testing.T) {
	cases := map[string]string{
		"zz_sentinel_key":                      "zz_sentinel_key",
		"a1b2c3d4":                             "a1b2c3d4",
		"a1b2c3d45":                            "<key len=9>",
		"9starts_with_digit":                   "<key len=18>",
		"has space":                            "<key len=9>",
		strings.Repeat("a", 48):                strings.Repeat("a", 48),
		strings.Repeat("a", 49):                "<key len=49>",
		"0f8fad5b-d9cb-469f-a165-70867728950e": "<key len=36>",
		"":                                     "<key len=0>",
	}
	for in, want := range cases {
		if got := maskName(in); got != want {
			t.Errorf("maskName(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestReportHoldsNoValueAndPassesBothScans: the sentinel values and the planted
// forms appear in neither file; the fixture and the report go through the
// content scan with zero hits (the coverage-matrix forms and the projector
// plants included).
func TestReportHoldsNoValueAndPassesBothScans(t *testing.T) {
	c := defaultCapture()
	forms := fpForms(t)
	for _, f := range forms {
		c.extra = append(c.extra, f.Text())
	}
	res := mustProject(t, c, c.build())
	for _, s := range []string{"SENTINEL-TEXT", "SENTINEL-REASON", "SENTINEL-ARG", "SENTINEL-FIELD", "hello world", c.model, c.callID, c.enc} {
		if containsAny(res.Fixture, s) || containsAny(res.Report.Bytes(), s) {
			t.Errorf("a sentinel value survived into the fixture or the report")
		}
	}
	for _, f := range forms {
		if containsAny(res.Fixture, f.Value()) || containsAny(res.Report.Bytes(), f.Value()) {
			t.Errorf("planted value of form %s survived", f.Name)
		}
	}
	for name, data := range map[string][]byte{"fixture": res.Fixture, "report": res.Report.Bytes()} {
		if hits := gates.ContentScanBytes(name, data); len(hits) != 0 {
			t.Errorf("%s: %d content-scan hits, first %s", name, len(hits), hits[0].Pattern)
		}
	}
	// The sentinel field name is present as a replaced_field line and absent from
	// the fixture, which is what makes the report names-only.
	if !bytes.Contains(res.Report.Bytes(), []byte("replaced_field\tzz_sentinel_key\tstring\tcount=1")) || containsAny(res.Fixture, "zz_sentinel_key") {
		t.Error("the sentinel field name must be in the report and out of the fixture")
	}
	// Counts only: no line carries a length of a value.
	for _, l := range strings.Split(string(res.Report.Bytes()), "\n") {
		if strings.HasPrefix(l, "unknown_type_value") && strings.Count(l, "\t") != 2 {
			t.Errorf("an unknown_type_value line carries more than a path and a count: %q", l)
		}
	}
}
