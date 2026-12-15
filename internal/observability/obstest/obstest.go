// Package obstest parses the gateway's slog text records and holds the golden key
// sets of the logging contract, so the tests of every package that emits a record
// check the same contract. It is test support: nothing outside _test.go files
// imports it.
package obstest

import (
	"bytes"
	"context"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/observability"
)

// Pair is one key=value of a record.
type Pair struct{ Key, Value string }

// Record is one parsed log line, keys in emitted order, duplicates kept.
type Record struct{ Pairs []Pair }

// Get returns the first value for key.
func (r Record) Get(key string) (string, bool) {
	for _, p := range r.Pairs {
		if p.Key == key {
			return p.Value, true
		}
	}
	return "", false
}

// Val returns the first value for key, or "" when absent.
func (r Record) Val(key string) string { v, _ := r.Get(key); return v }

// Count returns how many times key occurs.
func (r Record) Count(key string) int {
	n := 0
	for _, p := range r.Pairs {
		if p.Key == key {
			n++
		}
	}
	return n
}

// Keys returns the distinct keys, sorted, without the handler's own time, level and
// msg keys.
func (r Record) Keys() []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range r.Pairs {
		if p.Key == "time" || p.Key == "level" || p.Key == "msg" || seen[p.Key] {
			continue
		}
		seen[p.Key] = true
		out = append(out, p.Key)
	}
	sort.Strings(out)
	return out
}

// Parse splits slog text output into records, one per non-empty line.
func Parse(out string) []Record {
	var recs []Record
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		recs = append(recs, parseLine(line))
	}
	return recs
}

// Events returns the records whose `event` is name.
func Events(out, name string) []Record {
	var got []Record
	for _, r := range Parse(out) {
		if r.Val("event") == name {
			got = append(got, r)
		}
	}
	return got
}

func parseLine(line string) Record {
	var rec Record
	i := 0
	for i < len(line) {
		for i < len(line) && line[i] == ' ' {
			i++
		}
		eq := strings.IndexByte(line[i:], '=')
		if eq < 0 {
			break
		}
		key := line[i : i+eq]
		i += eq + 1
		var val string
		if i < len(line) && line[i] == '"' {
			j := i + 1
			for j < len(line) && (line[j] != '"' || line[j-1] == '\\') {
				j++
			}
			if j < len(line) {
				j++
			}
			if u, err := strconv.Unquote(line[i:j]); err == nil {
				val = u
			} else {
				val = line[i:j]
			}
			i = j
		} else {
			j := i
			for j < len(line) && line[j] != ' ' {
				j++
			}
			val = line[i:j]
			i = j
		}
		rec.Pairs = append(rec.Pairs, Pair{key, val})
	}
	return rec
}

// StampKey reports the key the redacting handler stamps the context's request id
// under. It is `request_id`. Tests that count the stamp ask for the key here rather
// than hard-coding it, so they follow the redactor if the key ever changes.
func StampKey() string {
	var buf bytes.Buffer
	l := slog.New(observability.NewRedactingHandler(slog.NewTextHandler(&buf, nil)))
	l.InfoContext(observability.WithCorrelationID(context.Background(), "req_probe"), "probe")
	for _, r := range Parse(buf.String()) {
		for _, p := range r.Pairs {
			if p.Value == "req_probe" {
				return p.Key
			}
		}
	}
	return ""
}

// The golden key sets of the log records.
// They are written out here, independent of the code that emits the records.
var (
	// RequestKeys is the key set of every `request` record, identical on every
	// request including 401, 429 and bad JSON.
	RequestKeys = []string{
		"event", "log_schema", "method", "path", "status", "stream", "requested_model",
		"route_upstream", "route_model", "route_via", "route_egress", "upstream_protocol",
		"auth_mode", "auth_reject_reason", "peer_loopback", "forbid_reason",
		"error_type", "error_class", "stream_outcome",
		"duration_ms", "first_byte_ms", "first_substantive_ms",
		"upstream_attempts", "upstream_status", "upstream_ttfb_ms", "upstream_duration_ms",
		"input_tokens", "output_tokens", "cache_read_input_tokens", "reasoning_tokens",
		"usage_source", "usage_reported_fields",
		"thinking_blocks", "sealed_blocks", "seals_dropped", "tool_calls",
		"upstream_response_id", "upstream_reasoning_context", "batch_id",
		"ollama_truncation_suspected", "unknown_names_untracked",
	}
	// UpstreamCallKeys is the key set of every `upstream_call` record.
	UpstreamCallKeys = []string{
		"event", "log_schema", "call_kind", "route_upstream", "route_model", "upstream_protocol",
		"attempt", "upstream_status", "upstream_ttfb_ms", "upstream_duration_ms",
		"upstream_response_id", "upstream_error_code", "error_class", "batch_id", "batch_item_index",
	}
	// BatchItemKeys is the key set of every `batch_item` record.
	BatchItemKeys = []string{
		"event", "log_schema", "batch_id", "batch_item_index",
		"requested_model", "route_upstream", "route_model", "route_via", "route_egress", "upstream_protocol",
		"result_type", "error_type", "error_class", "forbid_reason",
		"upstream_attempts", "upstream_status", "upstream_ttfb_ms", "upstream_duration_ms", "duration_ms",
		"input_tokens", "output_tokens", "cache_read_input_tokens", "reasoning_tokens",
		"usage_source", "usage_reported_fields",
		"thinking_blocks", "sealed_blocks", "seals_dropped", "tool_calls",
		"ollama_truncation_suspected",
	}
	// StartupInventoryKeys is the key set of the `startup_inventory` record. The
	// egress_counts group renders as one dotted key per member.
	StartupInventoryKeys = []string{
		"event", "log_schema", "version", "bind_addr", "bind_loopback", "exposure_warning",
		"upstreams_enabled", "alias_file", "alias_count", "native_kinds",
		"auth_modes_accepted", "mode2_off_reason", "commit_deadline_s", "ping_interval_s",
		"codex_store", "ollama_base",
		"egress_counts.local", "egress_counts.ollama_remote_host", "egress_counts.ollama_cloud",
		"egress_counts.openai", "egress_counts.unknown",
	}
)

// AssertKeys fails the test unless rec carries exactly the golden keys plus at most
// the one stamp key, with no key twice. The stamp key is required when wantStamp.
func AssertKeys(t testing.TB, rec Record, golden []string, wantStamp bool) {
	t.Helper()
	stamp := StampKey()
	want := map[string]bool{}
	for _, k := range golden {
		want[k] = true
	}
	got := map[string]int{}
	for _, p := range rec.Pairs {
		if p.Key == "time" || p.Key == "level" || p.Key == "msg" {
			continue
		}
		got[p.Key]++
	}
	for k := range want {
		if got[k] == 0 {
			t.Errorf("record %q is missing key %q", rec.Val("event"), k)
		}
	}
	for k, n := range got {
		if n > 1 {
			t.Errorf("record %q carries key %q %d times", rec.Val("event"), k, n)
		}
		if !want[k] && k != stamp {
			t.Errorf("record %q carries unexpected key %q", rec.Val("event"), k)
		}
	}
	if wantStamp && got[stamp] != 1 {
		t.Errorf("record %q carries the stamp key %q %d times, want 1", rec.Val("event"), stamp, got[stamp])
	}
	if rec.Val("msg") != rec.Val("event") {
		t.Errorf("record message %q != event %q", rec.Val("msg"), rec.Val("event"))
	}
	if rec.Val("log_schema") != "1" {
		t.Errorf("record %q log_schema = %q, want 1", rec.Val("event"), rec.Val("log_schema"))
	}
}
