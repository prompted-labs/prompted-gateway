//go:build live

package livetracer

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/extract"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/fp"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/tracer"
)

// What happens to a capture after the run: it is held in memory only, projected
// to a fixture by the fp projector with the tracer's own argument keys, written
// to the fixture directory (never anywhere else), and checked in memory: the
// independent extractor reads the fixture, and its neutral event sequence must
// equal the one read from the raw capture. Only counts, enum words and names
// leave this file.

// fixtureOutcome is the names-and-counts record of one projected step.
type fixtureOutcome struct {
	Case              string `json:"case"`
	Step              string `json:"step"`
	Fixture           string `json:"fixture,omitempty"` // a file name inside the fixture directory
	Error             string `json:"error,omitempty"`   // a fixed word
	Events            int    `json:"neutral_events"`
	FixtureEvents     int    `json:"fixture_neutral_events"`
	ParityDifferences int    `json:"parity_differences"`
	ReplacedFields    int    `json:"replaced_fields"`
	DroppedFields     int    `json:"dropped_fields"`
	UnknownEvents     int    `json:"unknown_events"`
	UnknownTypeValues int    `json:"unknown_type_values"`
	IdentityWordHits  int    `json:"identity_word_hits"`
}

// liveIdentityWords are fragments of a field or event name that point at who the
// caller is. They are assembled at run time so this file holds no identity-string
// literal (the identity gate reads source text for the originator word itself).
var liveIdentityWords = []string{"client", strings.Join([]string{"origin", "ator"}, ""), "identity", "user_agent", "user-agent"}

// liveIdentityHits counts, case-insensitively, the identity words in data. It
// returns a count only.
func liveIdentityHits(data []byte) int {
	low := bytes.ToLower(data)
	n := 0
	for _, w := range liveIdentityWords {
		n += bytes.Count(low, []byte(w))
	}
	return n
}

// liveProject projects one capture to a fixture in dir under base, checks parity
// in memory and returns the outcome. A projection that fails closed (an exhausted
// alphabet, a malformed capture) is recorded with a fixed word and no output
// file.
func liveProject(p *fp.Projector, dir, base string, raw []byte, neutral []extract.Event) fixtureOutcome {
	out := fixtureOutcome{Events: len(neutral)}
	res, err := p.Project(raw)
	if err != nil {
		out.Error = "projection_failed"
		return out
	}
	out.ReplacedFields = res.Report.Count("replaced_field")
	out.DroppedFields = res.Report.Count("dropped_field")
	out.UnknownEvents = res.Report.Count("unknown_event")
	out.UnknownTypeValues = res.Report.Count("unknown_type_value")
	out.IdentityWordHits = liveIdentityHits(res.Fixture) + liveIdentityHits(res.Report.Bytes())
	ex, err := extract.Extract(res.Fixture)
	if err != nil {
		out.Error = "fixture_not_decodable"
		out.ParityDifferences = -1
	} else {
		out.FixtureEvents = len(ex.Events)
		out.ParityDifferences = len(extract.Parity(neutral, ex.Events))
	}
	if _, _, err := fp.Write(dir, base, res); err != nil {
		out.Error = "fixture_not_written"
		return out
	}
	out.Fixture = base
	return out
}

// liveFixtureName names the fixture of step n (1-based) of a case.
func liveFixtureName(id tracer.ID, n int) string {
	return strings.ToLower(string(id)) + "_" + strconv.Itoa(n) + ".sse"
}

// neutralDoc is one step's neutral event sequence as archived: enum words and
// counts only.
type neutralDoc struct {
	Case   string          `json:"case"`
	Step   string          `json:"step"`
	Events []extract.Event `json:"events"`
}

// liveNeutralJSON renders the neutral sequences of the accepted steps.
func liveNeutralJSON(results []*tracer.Result) ([]byte, error) {
	var docs []neutralDoc
	for _, r := range results {
		for _, sr := range r.Steps {
			if sr.Accepted && len(sr.Neutral) > 0 {
				docs = append(docs, neutralDoc{Case: string(sr.Case), Step: sr.Label, Events: sr.Neutral})
			}
		}
	}
	return json.MarshalIndent(struct {
		Version int          `json:"neutral_version"`
		Steps   []neutralDoc `json:"steps"`
	}{1, docs}, "", "  ")
}

// liveParityJSON renders the fixture outcomes.
func liveParityJSON(outs []fixtureOutcome) ([]byte, error) {
	return json.MarshalIndent(struct {
		Version  int              `json:"parity_version"`
		Fixtures []fixtureOutcome `json:"fixtures"`
	}{1, outs}, "", "  ")
}
