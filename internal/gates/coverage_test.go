package gates

import (
	"strings"
	"testing"
)

// TestCoverageCompleteness: the matrix has the pinned rows, and every (row,
// column) pair carries a disposition (covered, or n/a with a reason). It also
// proves the checker itself bites, by breaking copies of the matrix one way at a
// time.
func TestCoverageCompleteness(t *testing.T) {
	if bad := CoverageCompleteness(CoverageMatrix); len(bad) > 0 {
		t.Fatalf("CoverageMatrix is incomplete:\n  %s", strings.Join(bad, "\n  "))
	}
	for i, id := range CoverageRowIDs {
		if CoverageMatrix[i].ID != id {
			t.Errorf("row %d is %s, want %s (the row set is pinned)", i, CoverageMatrix[i].ID, id)
		}
	}
	if len(Columns) != 5 {
		t.Errorf("want the five consumers, got %v", Columns)
	}
	covered := 0
	for _, r := range CoverageMatrix {
		for _, c := range Columns {
			if r.Cells[c].Covered {
				covered++
			}
		}
	}
	t.Logf("CoverageMatrix: %d rows, %d columns, %d covered cells", len(CoverageMatrix), len(Columns), covered)

	t.Run("checker bites", func(t *testing.T) {
		mut := map[string]func(rows []Row){
			"dropped cell": func(rows []Row) { delete(rows[0].Cells, ColContentScan) },
			"n/a without a reason": func(rows []Row) {
				rows[6].Cells[ColSecretScan] = Cell{}
			},
			"covered without a pattern": func(rows []Row) {
				c := rows[1].Cells[ColSecretScan]
				c.Patterns = nil
				rows[1].Cells[ColSecretScan] = c
			},
			"covered without a form": func(rows []Row) {
				c := rows[1].Cells[ColSecretScan]
				c.Forms = nil
				rows[1].Cells[ColSecretScan] = c
			},
			"unknown form": func(rows []Row) {
				c := rows[1].Cells[ColSecretScan]
				c.Forms = []string{"no-such-form"}
				rows[1].Cells[ColSecretScan] = c
			},
			"unknown scan pattern": func(rows []Row) {
				c := rows[1].Cells[ColSecretScan]
				c.Patterns = []string{"PAT-NO-SUCH"}
				rows[1].Cells[ColSecretScan] = c
			},
			"key cell fragment no form exercises": func(rows []Row) {
				c := rows[1].Cells[ColRedactorKey]
				c.Patterns = []string{"token", "email"}
				rows[1].Cells[ColRedactorKey] = c
			},
			"FP cell without proof": func(rows []Row) {
				c := rows[1].Cells[ColFP]
				c.Proof = ""
				rows[1].Cells[ColFP] = c
			},
			"missing row": func(rows []Row) { rows[12] = Row{ID: "C-99", Cells: rows[12].Cells} },
		}
		for name, mutate := range mut {
			rows := cloneRows(CoverageMatrix)
			mutate(rows)
			if len(CoverageCompleteness(rows)) == 0 {
				t.Errorf("%s: the completeness check did not fail", name)
			}
		}
	})
}

func cloneRows(rows []Row) []Row {
	out := make([]Row, len(rows))
	for i, r := range rows {
		cells := make(map[Column]Cell, len(r.Cells))
		for k, v := range r.Cells {
			cells[k] = v
		}
		r.Cells = cells
		out[i] = r
	}
	return out
}

// TestCoverageFormsAreDistinctAndShapeFree checks the planted values are unique per
// form (an absence assertion on one cannot be satisfied by another) and that
// none of them is a placeholder.
func TestCoverageFormsAreDistinctAndShapeFree(t *testing.T) {
	seen := map[string]string{}
	for _, r := range CoverageMatrix {
		for _, f := range r.Forms {
			v := f.Value()
			if v == "" || !strings.Contains(f.Text(), v) {
				t.Errorf("%s/%s: text %q does not carry its value", r.ID, f.Name, f.Text())
			}
			if isPlaceholder(v) {
				t.Errorf("%s/%s: value is a placeholder", r.ID, f.Name)
			}
			if prev, dup := seen[v]; dup {
				t.Errorf("%s/%s: value duplicates %s", r.ID, f.Name, prev)
			}
			seen[v] = r.ID + "/" + f.Name
		}
	}
}

// TestContentCellsPatternLevel runs every covered content-scan cell at
// pattern level: each planted form trips at least one of the cell's named
// patterns (or the key layer), and the negatives and placeholders trip none.
// The content scanner's own engine and its planted-fixture check are in
// contentscan_test.go; this proves the shared pattern table does what the
// matrix says.
func TestContentCellsPatternLevel(t *testing.T) {
	byName := map[string]*Pattern{}
	for _, p := range ContentScanPatterns() {
		byName[p.Name] = p
	}
	trips := func(text string, only []string) []string {
		var hit []string
		for _, n := range only {
			if n == KeyLayerName {
				if len(ContentKeyLayer(text)) > 0 {
					hit = append(hit, n)
				}
				continue
			}
			if len(byName[n].Find(text, ConsumerContentScan)) > 0 {
				hit = append(hit, n)
			}
		}
		return hit
	}
	all := []string{KeyLayerName}
	for n := range byName {
		all = append(all, n)
	}
	for _, r := range CoverageMatrix {
		c := r.Cells[ColContentScan]
		if c.Covered {
			for _, fn := range c.Forms {
				f, _ := r.Form(fn)
				if len(trips(f.Text(), c.Patterns)) == 0 {
					t.Errorf("%s/%s: no content pattern of the cell trips on %q", r.ID, fn, f.Name)
				}
			}
		}
		for _, n := range r.Negatives {
			for _, col := range n.Columns {
				if col == ColContentScan {
					if hit := trips(n.Form.Text(), all); len(hit) > 0 {
						t.Errorf("%s: negative %s tripped %v", r.ID, n.Form.Name, hit)
					}
				}
			}
		}
	}
	for _, line := range placeholderLines() {
		if hit := trips(line, all); len(hit) > 0 {
			t.Errorf("placeholder line %q tripped %v", line, hit)
		}
	}
}

// placeholderLines are lines that carry a key or scheme but only a placeholder
// value; no scanner may report them.
func placeholderLines() []string {
	return []string{
		Join(`"access_`, `token"`) + `: "<redacted>"`,
		Join(`"refresh_`, `token"`) + `: "<token>"`,
		Join(`"id_`, `token"`) + `: "$ID_TOKEN"`,
		Join(`"access_`, `token"`) + `: "..."`,
		"Authorization: <redacted>",
		"Authorization: " + Join("Bear", "er ") + "<redacted>",
		"x-api-key: <your key here>",
		`GATEWAY_API_KEYS="<operator-key>"`,
		`GATEWAY_API_KEYS=$KEYS`,
		`email: <redacted>`,
		Join(`"encrypted_`, `content"`) + `: "<redacted>"`,
		Join("ChatGPT-", "Account-ID") + `: <redacted>`,
		`"token_count": 123456789`,
		`"stream": true`,
	}
}

func TestArtifactKeyLayerRule(t *testing.T) {
	long := opaque("kl", 20)
	cases := []struct {
		line string
		hit  bool
	}{
		{"session_token=" + long, true},
		{`"email": "` + long + `@example.test"`, true},
		{"X-Api-Key: " + long, true},
		{"x_api_key=short", false},                               // under 8 characters
		{"token=12345678901", false},                             // numeric
		{"token=true", false},                                    // boolean
		{"token=<redacted>", false},                              // placeholder
		{"token=REDACTED-by-harness", false},                     // contains "redacted"
		{"token=$TOKEN_VALUE", false},                            // placeholder
		{"max_tokens=" + long, true},                             // fragment "token" is a substring: reported by design
		{"description=" + long, false},                           // no fragment
		{"encrypted_content=" + SyntheticMarker + "abcd", false}, // synthetic marker
	}
	for _, c := range cases {
		if got := len(ContentKeyLayer(c.line)) > 0; got != c.hit {
			t.Errorf("ContentKeyLayer(%q) hit=%v, want %v", c.line, got, c.hit)
		}
	}
}

func TestPatternSetsHaveNoDuplicatesAndCompile(t *testing.T) {
	for _, set := range [][]*Pattern{SecretScanPatterns(), ContentScanPatterns()} {
		seen := map[string]bool{}
		for _, p := range set {
			if seen[p.Name] {
				t.Errorf("duplicate pattern %s", p.Name)
			}
			seen[p.Name] = true
			if p.re == nil {
				t.Errorf("%s did not compile", p.Name)
			}
		}
	}
	// The ERE rendering is case-sensitive and flag-free.
	for _, p := range SecretScanPatterns() {
		if p.Fold {
			t.Errorf("secret-scan pattern %s is case-folded; the ERE rendering cannot carry that", p.Name)
		}
		if strings.Contains(p.Text, `\s`) || strings.Contains(p.Text, "(?") {
			t.Errorf("secret-scan pattern %s uses syntax outside the RE2/ERE common subset", p.Name)
		}
	}
}

// TestInvalidSentinelIsNotAHit checks that the "<invalid>" log value of a bounded
// field is not reported as a leak by the scans, and is not mistaken for a
// redaction placeholder either, because it is its own sentinel.
func TestInvalidSentinelIsNotAHit(t *testing.T) {
	line := "upstream_response_id=<invalid> upstream_reasoning_context=<invalid>"
	for _, p := range ContentScanPatterns() {
		if len(p.Find(line, ConsumerContentScan)) > 0 {
			t.Errorf("%s reports the <invalid> sentinel", p.Name)
		}
	}
	if len(ContentKeyLayer(line)) > 0 {
		t.Error("the key layer reports the <invalid> sentinel")
	}
	if strings.Contains(strings.ToLower("<invalid>"), "redacted") {
		t.Error("the sentinel must not look like a redaction placeholder")
	}
}
