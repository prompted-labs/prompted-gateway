package gates

import (
	"strings"
	"testing"
)

// Pins for two controls: each test fails when the control is widened or its
// branch is removed.

// TestReplayOffGateRangeTargetAndIncDec: the replay-OFF gate reports the replay
// switch as a range target (key and value positions) and as an increment; a
// range that only reads it is fine.
func TestReplayOffGateRangeTargetAndIncDec(t *testing.T) {
	const decl = "type A struct{ replay bool }\n"
	cases := []struct {
		name string
		body string
		want string
	}{
		{"range key target", decl + "func f(a *A) { for a.replay = range []bool{true} { _ = a } }\n", "range target"},
		{"range value target", decl + "func f(a *A) { for _, a.replay = range []bool{true} { _ = a } }\n", "range target"},
		{"increment", decl + "func f(a *A) { a.replay++ }\n", "incremented"},
		{"a range over the switch's owner only reads it", decl + "func f(a []A) { for _, x := range a { _ = x.replay } }\n", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cwireWant(t, cwireRun(t, cwireRoot(tc.body), RunChatGPTReplayOffGate), tc.want)
		})
	}
}

// TestMarkerExemptionIsPATENCOnly: only PAT-ENC excludes a value that starts
// with the synthetic marker, in both pattern tables; a marker-prefixed value
// under every other value pattern is still reported.
func TestMarkerExemptionIsPATENCOnly(t *testing.T) {
	var exempt []string
	tables := map[string][]*Pattern{"secret-scan": SecretScanPatterns(), "content-scan": ContentScanPatterns()}
	for _, ps := range tables {
		for _, p := range ps {
			if p.markerExempt {
				exempt = append(exempt, p.Name)
			}
		}
	}
	for _, n := range exempt {
		if n != "PAT-ENC" {
			t.Errorf("pattern %s excludes marker-prefixed values; only PAT-ENC may", n)
		}
	}
	if len(exempt) == 0 {
		t.Error("PAT-ENC does not exclude marker-prefixed values; the synthetic fixtures would trip the scans")
	}

	planted := 0
	for tname, ps := range tables {
		cons := ConsumerSecretScan
		if tname == "content-scan" {
			cons = ConsumerContentScan
		}
		for _, p := range ps {
			if p.Value == 0 || p.Name == "PAT-ENC" {
				continue
			}
			for _, r := range CoverageMatrix {
				for _, form := range r.Forms {
					text, val := form.Text(), form.Value()
					if len(p.Find(text, cons)) == 0 {
						continue
					}
					marked := strings.Replace(text, val, SyntheticMarker+val, 1)
					if marked == text {
						continue
					}
					// only a plant whose captured value really starts with the
					// marker is a plant for this pattern (a pattern that needs a
					// fixed value shape, such as a UUID, does not take one)
					startsWithMarker := false
					for _, m := range p.re.FindAllStringSubmatch(marked, -1) {
						if p.Value < len(m) && strings.HasPrefix(m[p.Value], SyntheticMarker) {
							startsWithMarker = true
						}
					}
					if !startsWithMarker {
						continue
					}
					planted++
					if len(p.Find(marked, cons)) == 0 {
						t.Errorf("%s (%s): a marker-prefixed value of form %s/%s is not reported", p.Name, tname, r.ID, form.Name)
					}
				}
			}
		}
	}
	if planted == 0 {
		t.Fatal("no marker-prefixed plant was exercised")
	}
}
