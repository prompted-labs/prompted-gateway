package gates

import (
	"regexp"
	"testing"
)

func TestJoinAndBracket(t *testing.T) {
	if got := Join("ab", "cd", "ef"); got != "abcdef" {
		t.Errorf("Join = %q", got)
	}
	if got := Bracket("word"); got != "[w]ord" {
		t.Errorf("Bracket = %q", got)
	}
	if got := Bracket(""); got != "" {
		t.Errorf("Bracket empty = %q", got)
	}
	re := regexp.MustCompile(Bracket("word"))
	if !re.MatchString("a word here") {
		t.Error("bracketed pattern must still match the word")
	}
	if re.MatchString(Bracket("word")) {
		t.Error("the bracketed pattern text must not match itself")
	}
	if !Fold("W", "ORD").MatchString("a word") {
		t.Error("Fold must be case-insensitive")
	}
}

func TestPopulationWalkAndScan(t *testing.T) {
	tree := writeTree(t, map[string]string{
		"a.txt":     "one\ntwo needle\nthree",
		"dir/b.txt": "needle\r\n",
		"bin/blob":  "\x00needle",
		"docs/d.md": "needle\n",
	})
	pop, err := Population(tree)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := len(pop), 4; got != want { // a.txt dir/b.txt bin/blob docs/d.md
		t.Fatalf("population = %v, want %d files", pop, want)
	}
	hits, err := Scan(tree, regexp.MustCompile("needle"))
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 3 {
		t.Fatalf("hits = %v, want 3 (binary skipped)", hits)
	}
	if hits[0].File != "a.txt" || hits[0].N != 2 {
		t.Errorf("first hit = %v", hits[0])
	}
	for _, h := range hits {
		if h.Text != "two needle" && h.Text != "needle" {
			t.Errorf("line text not trimmed of newline: %q", h.Text)
		}
	}
}
