package gates

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"testing"
)

// This file generalises "every cited pattern fires on one of its cell's forms",
// which TestContentScanCellsTripOnPlants pins for the content column, to the
// other two scanning columns. Without it a pattern could be dead and the cell
// still pass, because a second pattern of the same cell (PAT-SK next to
// PAT-OAT) matches the same planted form.

// redactorValuePatterns reads the value-layer patterns the redactor compiles, by
// name, from the source of internal/observability/redact.go. The gates package
// does not import the redactor; it reads the same regular-expression literals
// the redactor compiles, so a pattern edited to match nothing is seen here.
func redactorValuePatterns(t *testing.T, root string) map[string]*regexp.Regexp {
	t.Helper()
	path := filepath.Join(root, "internal", "observability", "redact.go")
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]*regexp.Regexp{}
	ast.Inspect(file, func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok || len(vs.Names) != 1 || vs.Names[0].Name != "valuePatterns" || len(vs.Values) != 1 {
			return true
		}
		lit, ok := vs.Values[0].(*ast.CompositeLit)
		if !ok {
			return false
		}
		for _, el := range lit.Elts {
			item, ok := el.(*ast.CompositeLit)
			if !ok || len(item.Elts) < 2 {
				t.Fatalf("redact.go: a valuePatterns element is not a name, expression pair")
			}
			nameLit, ok := item.Elts[0].(*ast.BasicLit)
			call, ok2 := item.Elts[1].(*ast.CallExpr)
			if !ok || !ok2 || len(call.Args) != 1 {
				t.Fatalf("redact.go: a valuePatterns element has an unreadable shape")
			}
			exprLit, ok := call.Args[0].(*ast.BasicLit)
			if !ok {
				t.Fatalf("redact.go: a valuePatterns expression is not a literal")
			}
			name, err1 := strconv.Unquote(nameLit.Value)
			expr, err2 := strconv.Unquote(exprLit.Value)
			if err1 != nil || err2 != nil {
				t.Fatalf("redact.go: unquoting a valuePatterns element: %v %v", err1, err2)
			}
			re, err := regexp.Compile(expr)
			if err != nil {
				t.Fatalf("redact.go: %s does not compile: %v", name, err)
			}
			out[name] = re
		}
		return false
	})
	if len(out) == 0 {
		t.Fatal("redact.go: no valuePatterns were read; the reader fails closed")
	}
	return out
}

func TestCoverageSecretScanCitedPatternsFire(t *testing.T) {
	byName := map[string]*Pattern{}
	for _, p := range SecretScanPatterns() {
		byName[p.Name] = p
	}
	cells := 0
	for _, r := range CoverageMatrix {
		c := r.Cells[ColSecretScan]
		if !c.Covered {
			continue
		}
		for _, pn := range c.Patterns {
			cells++
			p := byName[pn]
			if p == nil {
				t.Errorf("%s: cited secret-scan pattern %s does not exist", r.ID, pn)
				continue
			}
			fired := false
			for _, fn := range c.Forms {
				form, _ := r.Form(fn)
				if len(p.Find(form.Text(), ConsumerSecretScan)) > 0 {
					fired = true
				}
			}
			if !fired {
				t.Errorf("%s: pattern %s is cited but matches none of the cell's forms", r.ID, pn)
			}
		}
	}
	if cells == 0 {
		t.Fatal("no cited secret-scan pattern was checked")
	}
}

func TestCoverageRedactorValueCitedPatternsFire(t *testing.T) {
	root := repoRoot(t)
	have := redactorValuePatterns(t, root)

	cited := map[string]bool{}
	for _, r := range CoverageMatrix {
		c := r.Cells[ColRedactorValue]
		if !c.Covered {
			continue
		}
		for _, pn := range c.Patterns {
			cited[pn] = true
			re := have[pn]
			if re == nil {
				t.Errorf("%s: cited redactor pattern %s is not in redact.go", r.ID, pn)
				continue
			}
			fired := false
			for _, fn := range c.Forms {
				form, _ := r.Form(fn)
				if re.MatchString(form.Text()) {
					fired = true
				}
			}
			if !fired {
				t.Errorf("%s: pattern %s is cited but matches none of the cell's forms", r.ID, pn)
			}
		}
	}
	// the converse: no redactor value pattern is dead weight to the matrix
	var unused []string
	for n := range have {
		if !cited[n] {
			unused = append(unused, n)
		}
	}
	sort.Strings(unused)
	if len(unused) > 0 {
		t.Errorf("redactor value patterns no matrix cell cites: %v", unused)
	}
}

// TestCoverageShortClientTokenIsOnlyPATOAT pins the discriminating form itself: the
// short client-token form is below PAT-SK's floor in both the scan and the
// redactor, so the pattern that matches it is PAT-OAT and nothing else.
func TestCoverageShortClientTokenIsOnlyPATOAT(t *testing.T) {
	root := repoRoot(t)
	var form Form
	found := false
	for _, r := range CoverageMatrix {
		if r.ID == "C-6" {
			form, found = r.Form("sk-oat-short")
		}
	}
	if !found {
		t.Fatal("C-6 has no sk-oat-short form")
	}
	text := form.Text()
	for _, p := range SecretScanPatterns() {
		got := len(p.Find(text, ConsumerSecretScan)) > 0
		if got != (p.Name == "PAT-OAT") {
			t.Errorf("secret-scan %s matches the short form: %v", p.Name, got)
		}
	}
	for name, re := range redactorValuePatterns(t, root) {
		got := re.MatchString(text)
		if got != (name == "PAT-OAT") {
			t.Errorf("redactor %s matches the short form: %v", name, got)
		}
	}
}

// coverageShortFormMissing returns the cells of row C-6 that do not list the short
// client-token form, or a note that the row or the form is absent.
func coverageShortFormMissing(rows []Row) []string {
	var bad []string
	for _, r := range rows {
		if r.ID != "C-6" {
			continue
		}
		if _, ok := r.Form("sk-oat-short"); !ok {
			return []string{"C-6 has no sk-oat-short form"}
		}
		for _, col := range []Column{ColRedactorValue, ColSecretScan, ColContentScan} {
			c := r.Cells[col]
			listed := false
			for _, fn := range c.Forms {
				if fn == "sk-oat-short" {
					listed = true
				}
			}
			if !c.Covered || !listed {
				bad = append(bad, string(col))
			}
		}
		return bad
	}
	return []string{"no C-6 row"}
}

// TestShortFormInThreeCells: the short client-token form is a member of the
// redactor-value, secret-scan and content-scan cells of C-6, so dropping it from
// one cell (which would leave the rest of the suite green with PAT-OAT skipped
// in the redactor) is a failure here.
func TestShortFormInThreeCells(t *testing.T) {
	if bad := coverageShortFormMissing(CoverageMatrix); len(bad) != 0 {
		t.Errorf("the short client-token form is missing from: %v", bad)
	}
	for _, col := range []Column{ColRedactorValue, ColSecretScan, ColContentScan} {
		t.Run("dropping it from "+string(col)+" is reported", func(t *testing.T) {
			planted := make([]Row, len(CoverageMatrix))
			copy(planted, CoverageMatrix)
			for i, r := range planted {
				if r.ID != "C-6" {
					continue
				}
				cells := map[Column]Cell{}
				for k, v := range r.Cells {
					cells[k] = v
				}
				c := cells[col]
				var kept []string
				for _, fn := range c.Forms {
					if fn != "sk-oat-short" {
						kept = append(kept, fn)
					}
				}
				if len(kept) == len(c.Forms) {
					t.Fatalf("the plant removed nothing: %s does not list the form", col)
				}
				c.Forms = kept
				cells[col] = c
				planted[i].Cells = cells
			}
			got := coverageShortFormMissing(planted)
			if len(got) != 1 || got[0] != string(col) {
				t.Errorf("want exactly [%s] reported, got %v", col, got)
			}
		})
	}
	t.Run("removing the form itself is reported", func(t *testing.T) {
		planted := make([]Row, len(CoverageMatrix))
		copy(planted, CoverageMatrix)
		for i, r := range planted {
			if r.ID == "C-6" {
				var fs []Form
				for _, f := range r.Forms {
					if f.Name != "sk-oat-short" {
						fs = append(fs, f)
					}
				}
				planted[i].Forms = fs
			}
		}
		if got := coverageShortFormMissing(planted); len(got) == 0 {
			t.Error("a C-6 without the short form passed")
		}
	})
}
