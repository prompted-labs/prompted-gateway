package fp

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// The projection report: names only. One report per fixture; the format is
// exact, ASCII, "\n" line ends, sorted and de-duplicated, with a count where a
// line stands for several fields.

const (
	reportHead1 = "# projection_report v1"
	reportHead2 = "# names only; no values"
)

// Report line kinds, in the order the totals line lists them.
const (
	kindReplaced = "replaced_field"
	kindDropped  = "dropped_field"
	kindEvent    = "unknown_event"
	kindTypeVal  = "unknown_type_value"
)

// nameRE is the report's name shape: a field or event name is printed only if it is
// this and holds at most four digits; otherwise only its length is shown, so a
// UUID-keyed or token-like map key never reaches a report.
var nameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,47}$`)

// maskName renders a name for a report line.
func maskName(s string) string {
	digits := 0
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			digits++
		}
	}
	if nameRE.MatchString(s) && digits <= 4 {
		return s
	}
	return fmt.Sprintf("<key len=%d>", len(s))
}

// Report is the names-only record of what a projection replaced or dropped.
type Report struct {
	lines map[string]int // rendered line without its count -> count
	total map[string]int
}

func newReport() *Report {
	return &Report{lines: map[string]int{}, total: map[string]int{}}
}

func (r *Report) add(kind string, fields ...string) {
	r.lines[kind+"\t"+strings.Join(fields, "\t")]++
	r.total[kind]++
}

// replaced records an unknown field name that was replaced.
func (r *Report) replaced(path, jsontype string) { r.add(kindReplaced, path, jsontype) }

// dropped records a field removed from the fixture.
func (r *Report) dropped(path, jsontype string) { r.add(kindDropped, path, jsontype) }

// event records an unknown event name.
func (r *Report) event(name string) { r.add(kindEvent, maskName(name)) }

// typeValue records a type-like field whose value was outside its closed set.
func (r *Report) typeValue(path string) { r.add(kindTypeVal, path) }

// merge adds o's counts into r.
func (r *Report) merge(o *Report) {
	for k, n := range o.lines {
		r.lines[k] += n
	}
	for k, n := range o.total {
		r.total[k] += n
	}
}

// Count returns the number of report entries of one kind: "replaced_field",
// "dropped_field", "unknown_event" or "unknown_type_value".
func (r *Report) Count(kind string) int { return r.total[kind] }

// Bytes renders the report in the pinned format.
func (r *Report) Bytes() []byte {
	body := make([]string, 0, len(r.lines))
	for k, n := range r.lines {
		body = append(body, fmt.Sprintf("%s\tcount=%d", k, n))
	}
	sort.Strings(body)
	var sb strings.Builder
	sb.WriteString(reportHead1 + "\n" + reportHead2 + "\n")
	for _, l := range body {
		sb.WriteString(l + "\n")
	}
	fmt.Fprintf(&sb, "# totals: %s=%d %s=%d %s=%d %s=%d\n",
		kindReplaced, r.total[kindReplaced], kindDropped, r.total[kindDropped], kindEvent, r.total[kindEvent], kindTypeVal, r.total[kindTypeVal])
	return []byte(sb.String())
}
