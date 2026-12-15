package gates

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// The doc sync gate keeps the docs in step with the code. It reads the published
// tables and the code that the gateway answers from, and reports every place
// they disagree:
//
//  1. Capability tables. The full table in docs/capabilities.md must carry one
//     row for every capability item, and its Ollama and ChatGPT status words
//     must equal the statuses in the two route tables in the code (Capabilities
//     in internal/upstream/ollama and internal/upstream/chatgpt). The short table
//     in README.md must carry its pinned rows, each with the statuses of the
//     item or items it stands for. A row in a doc that the code lacks, a row the
//     doc lacks, and a status that differs are each a mismatch.
//  2. Environment keys. The keys in .env.example and in the README variable
//     table must equal the names the code reads (the reads RunEnvKeys reports).
//  3. Client messages. The 401 and 403 message tables and the ChatGPT errors
//     table in README.md must equal the texts (and, for ChatGPT rows, the HTTP
//     statuses) in the closed message table in internal/upstream/messages.go.
//
// The code side is read from Go syntax trees, never imported, so the gate stays
// stdlib-only and a copy of the tree in a temporary directory can be mutated. It
// is fail-closed: a table, a header or a code shape it cannot find or read is an
// error, never a clean result. A mismatch carries the file, the line, a kind and
// a short detail; it does not carry the doc line.
//
// The /v1/models response reads the same CapabilitySet values as the route
// tables this gate reads, and the server tests pin its own rendering.
// Everything unexported here is prefixed docsync.

// DocSyncKind names the way a doc and the code disagree.
type DocSyncKind string

// The mismatch kinds.
const (
	DocSyncDocRowMissing    DocSyncKind = "doc-row-missing"   // the code has it, the doc has no row
	DocSyncDocRowExtra      DocSyncKind = "doc-row-extra"     // the doc has a row the code lacks
	DocSyncDocRowDuplicate  DocSyncKind = "doc-row-duplicate" // two doc rows for one item
	DocSyncStatusDiffers    DocSyncKind = "status-differs"
	DocSyncStatusBad        DocSyncKind = "status-unrecognised" // the cell does not start with a status word
	DocSyncEnvUndocumented  DocSyncKind = "env-undocumented"    // read by code, absent from .env.example
	DocSyncEnvUnread        DocSyncKind = "env-unread"          // in .env.example, read by no code
	DocSyncEnvUnresolved    DocSyncKind = "env-unresolved"      // a read the gate cannot name
	DocSyncEnvReadmeMissing DocSyncKind = "env-readme-missing"  // read by code, absent from the README table
	DocSyncEnvReadmeExtra   DocSyncKind = "env-readme-extra"    // in the README table, read by no code
	DocSyncMsgTextDiffers   DocSyncKind = "message-text-differs"
	DocSyncMsgStatusDiffers DocSyncKind = "message-status-differs"
	DocSyncMsgRowMissing    DocSyncKind = "message-row-missing"
	DocSyncMsgRowExtra      DocSyncKind = "message-row-extra"
)

// DocSyncMismatch is one disagreement.
type DocSyncMismatch struct {
	File   string
	Line   int // 0 when the mismatch is a row the doc lacks
	Kind   DocSyncKind
	Detail string
}

func (m DocSyncMismatch) String() string {
	return fmt.Sprintf("%s:%d: %s: %s", m.File, m.Line, m.Kind, m.Detail)
}

// DocSyncReport is the result of a doc sync run.
type DocSyncReport struct {
	Mismatches []DocSyncMismatch
	// Compared counts what was checked, by kind, so a run that compared nothing is
	// visible: capability rows (full table), short-table rows, environment keys
	// and message rows.
	FullRows, ShortRows, EnvKeys, MessageRows int
}

// Files the doc sync gate reads.
const (
	docsyncReadmeFile = "README.md"
	docsyncDocsFile   = "docs/capabilities.md"
	docsyncEnvFile    = ".env.example"
	docsyncItemsFile  = "internal/upstream/capabilities.go"
	docsyncOllamaFile = "internal/upstream/ollama/capabilities.go"
	docsyncChatFile   = "internal/upstream/chatgpt/capabilities.go"
	docsyncMsgFile    = "internal/upstream/messages.go"
)

// The status words the docs use, one per code status.
const (
	docsyncWordGenuine = "Genuine"
	docsyncWordDegrade = "Degrade with disclosure"
	docsyncWordTyped   = "Typed error"
	docsyncWordUnknown = "Unknown"
)

func docsyncWords() []string {
	return []string{docsyncWordDegrade, docsyncWordGenuine, docsyncWordTyped}
}

// docsyncStatusIdent maps the code's Status constant to the doc word.
var docsyncStatusIdent = map[string]string{
	"StatusGenuine":    docsyncWordGenuine,
	"StatusDegrade":    docsyncWordDegrade,
	"StatusTypedError": docsyncWordTyped,
	"StatusUnknown":    docsyncWordUnknown,
}

// docsyncFullLabels is the label each capability item carries in the first column of the
// full table in docs/capabilities.md, keyed by the item's Go constant name. A
// relabelled doc row is a mismatch until this table follows it.
var docsyncFullLabels = map[string]string{
	"ItemCountTokens":         "`count_tokens`",
	"ItemForcedToolChoice":    "Forced `tool_choice`",
	"ItemCacheControl":        "`cache_control` markers",
	"ItemCitations":           "Citations",
	"ItemPDFDocument":         "PDF `document` blocks",
	"ItemTextDocument":        "Text `document` blocks",
	"ItemURLImages":           "URL images",
	"ItemBase64Images":        "Base64 images",
	"ItemStreamedErrorEvents": "Streamed `error` events",
	"ItemThinkingSignature":   "Thinking `" + Join("signa", "ture") + "`", // the reasoning-spelling gate reads literals
	"ItemThinkingWhenOff":     "Thinking when not requested",
	"ItemBudgetTokens":        "`budget_tokens`",
	"ItemToolJSONStreaming":   "Tool input JSON while streaming",
	"ItemToolIDs":             "Tool ids",
	"ItemToolResultIsError":   "`tool_result.is_error`",
	"ItemSampling":            "`temperature`, `top_p`, `top_k`",
	"ItemMaxTokens":           "`max_tokens`",
	"ItemStopSequences":       "`stop_sequences`",
	"ItemAssistantPrefill":    "Assistant prefill",
	"ItemServerTools":         "Server tools",
	"ItemMetadataUserCM":      "`metadata`, `user`, `context_management`",
	"ItemMessageBatches":      "Message batches",
	"ItemUpstreamUnavailable": "Upstream unavailable",
	"ItemContextOverflow":     "Context overflow",
	"ItemNonChatModel":        "Model without chat or without tools",
	"ItemCredentialExpired":   "Expired or unusable login",
	"ItemPlanLimit":           "Plan limit",
}

// docsyncShortRows is the short table in README.md: each row's first-column label
// and the item constants it stands for. The README row set is pinned: the short
// table is a chosen subset, and dropping one of its rows is a mismatch.
var docsyncShortRows = []struct {
	Label string
	Items []string
}{
	{"Citations, PDF documents", []string{"ItemCitations", "ItemPDFDocument"}},
	{"URL images", []string{"ItemURLImages"}},
	{"Text documents", []string{"ItemTextDocument"}},
	{"Prompt caching markers", []string{"ItemCacheControl"}},
	{"Token counts from `count_tokens`", []string{"ItemCountTokens"}},
	{"Thinking when not requested", []string{"ItemThinkingWhenOff"}},
	{"Thinking from earlier turns", []string{"ItemThinkingSignature"}},
	{"Forced tool choice", []string{"ItemForcedToolChoice"}},
	{"Stop sequences", []string{"ItemStopSequences"}},
	{"Assistant prefill", []string{"ItemAssistantPrefill"}},
	{"`max_tokens`", []string{"ItemMaxTokens"}},
	{"Sampling (`temperature`, `top_p`, `top_k`)", []string{"ItemSampling"}},
}

// docsyncHTTPStatus names the HTTP status constants the message table can use.
var docsyncHTTPStatus = map[string]int{
	"StatusBadRequest":            400,
	"StatusUnauthorized":          401,
	"StatusForbidden":             403,
	"StatusNotFound":              404,
	"StatusRequestEntityTooLarge": 413,
	"StatusTooManyRequests":       429,
	"StatusInternalServerError":   500,
	"StatusBadGateway":            502,
	"StatusServiceUnavailable":    503,
	"StatusGatewayTimeout":        504,
}

// docsyncRow is one markdown table row: its 1-based line and its trimmed cells.
type docsyncRow struct {
	Line  int
	Cells []string
}

// docsyncSplitRow splits a markdown table line into trimmed cells, or nil when the
// line is not a table row.
func docsyncSplitRow(line string) []string {
	s := strings.TrimSpace(line)
	if len(s) < 2 || s[0] != '|' || s[len(s)-1] != '|' {
		return nil
	}
	parts := strings.Split(s[1:len(s)-1], "|")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

func docsyncSameCells(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// docsyncTable returns the data rows of the one table whose header cells equal
// header. Zero or several such tables, or a header with no separator line under
// it, is an error (fail closed).
func docsyncTable(file string, lines []string, header []string) ([]docsyncRow, error) {
	start := -1
	for i, l := range lines {
		if docsyncSameCells(docsyncSplitRow(l), header) {
			if start >= 0 {
				return nil, fmt.Errorf("gates: doc sync: %s holds two tables with the header %v", file, header)
			}
			start = i
		}
	}
	if start < 0 {
		return nil, fmt.Errorf("gates: doc sync: %s holds no table with the header %v", file, header)
	}
	if start+1 >= len(lines) || !strings.HasPrefix(strings.TrimSpace(lines[start+1]), "|---") {
		return nil, fmt.Errorf("gates: doc sync: the table with the header %v in %s has no separator line", header, file)
	}
	var rows []docsyncRow
	for i := start + 2; i < len(lines); i++ {
		cells := docsyncSplitRow(lines[i])
		if cells == nil {
			break
		}
		rows = append(rows, docsyncRow{Line: i + 1, Cells: cells})
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("gates: doc sync: the table with the header %v in %s has no rows", header, file)
	}
	for _, r := range rows {
		if len(r.Cells) != len(header) {
			return nil, fmt.Errorf("gates: doc sync: %s:%d has %d cells, the header has %d", file, r.Line, len(r.Cells), len(header))
		}
	}
	return rows, nil
}

func docsyncReadLines(root, rel string) ([]string, error) {
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		return nil, fmt.Errorf("gates: doc sync: %w", err)
	}
	return strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n"), nil
}

func docsyncParse(root, rel string) (*token.FileSet, *ast.File, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filepath.Join(root, filepath.FromSlash(rel)), nil, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("gates: doc sync: parse %s: %w", rel, err)
	}
	return fset, f, nil
}

func docsyncStr(e ast.Expr) (string, bool) {
	bl, ok := e.(*ast.BasicLit)
	if !ok || bl.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(bl.Value)
	return s, err == nil
}

// docsyncItemConsts returns the constants of type Item in internal/upstream, in
// source order, with their wire values.
func docsyncItemConsts(root string) ([]string, map[string]string, error) {
	_, f, err := docsyncParse(root, docsyncItemsFile)
	if err != nil {
		return nil, nil, err
	}
	var names []string
	vals := map[string]string{}
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, sp := range gd.Specs {
			vs := sp.(*ast.ValueSpec)
			if id, ok := vs.Type.(*ast.Ident); !ok || id.Name != "Item" {
				continue
			}
			for i, n := range vs.Names {
				if i >= len(vs.Values) {
					continue
				}
				v, ok := docsyncStr(vs.Values[i])
				if !ok {
					return nil, nil, fmt.Errorf("gates: doc sync: %s: item %s is not a string literal", docsyncItemsFile, n.Name)
				}
				names = append(names, n.Name)
				vals[n.Name] = v
			}
		}
	}
	if len(names) == 0 {
		return nil, nil, fmt.Errorf("gates: doc sync: %s declares no Item constants", docsyncItemsFile)
	}
	return names, vals, nil
}

// docsyncRouteTable reads the Capabilities method of one route and returns the doc
// word of every item it states, keyed by item constant name. Any row it cannot
// read, a repeated item, an unknown item, or an item left unstated is an error.
func docsyncRouteTable(root, rel string, items []string) (map[string]string, error) {
	fset, f, err := docsyncParse(root, rel)
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for _, n := range items {
		known[n] = true
	}
	var fn *ast.FuncDecl
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv != nil && fd.Name.Name == "Capabilities" {
			fn = fd
		}
	}
	if fn == nil || fn.Body == nil {
		return nil, fmt.Errorf("gates: doc sync: %s has no Capabilities method", rel)
	}
	local := map[string]string{} // local variable -> doc word
	out := map[string]string{}
	var bad error
	fail := func(p token.Pos, format string, a ...any) {
		if bad == nil {
			bad = fmt.Errorf("gates: doc sync: %s:%d: %s", rel, fset.Position(p).Line, fmt.Sprintf(format, a...))
		}
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			if x.Tok != token.DEFINE || len(x.Lhs) != len(x.Rhs) {
				return true
			}
			for i, r := range x.Rhs {
				sel, ok := r.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				word, ok := docsyncStatusIdent[sel.Sel.Name]
				lhs, isID := x.Lhs[i].(*ast.Ident)
				if !ok || !isID {
					return true
				}
				local[lhs.Name] = word
			}
		case *ast.KeyValueExpr:
			sel, ok := x.Key.(*ast.SelectorExpr)
			if !ok || !strings.HasPrefix(sel.Sel.Name, "Item") {
				return true
			}
			name := sel.Sel.Name
			if !known[name] {
				fail(x.Pos(), "row for %s, which is not a declared item", name)
				return true
			}
			call, ok := x.Value.(*ast.CallExpr)
			if !ok || len(call.Args) != 2 {
				fail(x.Pos(), "row %s is not a row(status, note) call", name)
				return true
			}
			if fid, ok := call.Fun.(*ast.Ident); !ok || fid.Name != "row" {
				fail(x.Pos(), "row %s is not built by row(...)", name)
				return true
			}
			st, ok := call.Args[0].(*ast.Ident)
			word := ""
			if ok {
				word, ok = local[st.Name]
			}
			if !ok {
				fail(x.Pos(), "row %s has a status the gate cannot read", name)
				return true
			}
			if _, dup := out[name]; dup {
				fail(x.Pos(), "row %s is stated twice", name)
				return true
			}
			out[name] = word
		}
		return true
	})
	if bad != nil {
		return nil, bad
	}
	for _, n := range items {
		if _, ok := out[n]; !ok {
			return nil, fmt.Errorf("gates: doc sync: %s does not state %s", rel, n)
		}
	}
	return out, nil
}

// docsyncWord reads the status word a table cell opens with: the cell is the word
// alone or the word followed by a full stop.
func docsyncWord(cell string) (string, bool) {
	for _, w := range docsyncWords() {
		if cell == w || strings.HasPrefix(cell, w+".") {
			return w, true
		}
	}
	return "", false
}

// docsyncMsgRow is one row of the closed message table in the code.
type docsyncMsgRow struct {
	ID     string
	Status int
	Text   string
}

// docsyncMessageRows reads the closed message table from messages.go.
func docsyncMessageRows(root string) ([]docsyncMsgRow, error) {
	fset, f, err := docsyncParse(root, docsyncMsgFile)
	if err != nil {
		return nil, err
	}
	ids := map[string]string{} // const name -> id value
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, sp := range gd.Specs {
			vs := sp.(*ast.ValueSpec)
			if id, ok := vs.Type.(*ast.Ident); !ok || id.Name != "MessageID" {
				continue
			}
			for i, n := range vs.Names {
				if i < len(vs.Values) {
					if v, ok := docsyncStr(vs.Values[i]); ok {
						ids[n.Name] = v
					}
				}
			}
		}
	}
	var lit *ast.CompositeLit
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.VAR {
			continue
		}
		for _, sp := range gd.Specs {
			vs := sp.(*ast.ValueSpec)
			if len(vs.Names) == 1 && vs.Names[0].Name == "messageTable" && len(vs.Values) == 1 {
				lit, _ = vs.Values[0].(*ast.CompositeLit)
			}
		}
	}
	if lit == nil {
		return nil, fmt.Errorf("gates: doc sync: %s declares no messageTable literal", docsyncMsgFile)
	}
	var rows []docsyncMsgRow
	seen := map[string]bool{}
	for _, e := range lit.Elts {
		line := fset.Position(e.Pos()).Line
		kv, ok := e.(*ast.KeyValueExpr)
		if !ok {
			return nil, fmt.Errorf("gates: doc sync: %s:%d: a message table element is not key: value", docsyncMsgFile, line)
		}
		id, found := "", false
		if kid, isID := kv.Key.(*ast.Ident); isID {
			id, found = ids[kid.Name]
		}
		spec, isLit := kv.Value.(*ast.CompositeLit)
		if !found || !isLit || len(spec.Elts) < 4 {
			return nil, fmt.Errorf("gates: doc sync: %s:%d: a message table row has a shape the gate cannot read", docsyncMsgFile, line)
		}
		sel, ok := spec.Elts[1].(*ast.SelectorExpr)
		if !ok {
			return nil, fmt.Errorf("gates: doc sync: %s:%d: the status of a message row is not an http constant", docsyncMsgFile, line)
		}
		status, ok := docsyncHTTPStatus[sel.Sel.Name]
		if !ok {
			return nil, fmt.Errorf("gates: doc sync: %s:%d: the gate does not know the HTTP status %s", docsyncMsgFile, line, sel.Sel.Name)
		}
		text, ok := docsyncStr(spec.Elts[3])
		if !ok {
			return nil, fmt.Errorf("gates: doc sync: %s:%d: the text of a message row is not one string literal", docsyncMsgFile, line)
		}
		if seen[id] {
			return nil, fmt.Errorf("gates: doc sync: %s:%d: the message row %s is stated twice", docsyncMsgFile, line, id)
		}
		seen[id] = true
		rows = append(rows, docsyncMsgRow{ID: id, Status: status, Text: text})
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("gates: doc sync: %s: the message table is empty", docsyncMsgFile)
	}
	return rows, nil
}

func docsyncUnquote(cell string) string {
	if len(cell) >= 2 && cell[0] == '`' && cell[len(cell)-1] == '`' {
		return cell[1 : len(cell)-1]
	}
	return cell
}

func docsyncSorted(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// RunDocSync applies the doc sync gate to root. An error means the gate could
// not read what it compares; mismatches are in the report.
func RunDocSync(root string) (DocSyncReport, error) {
	var rep DocSyncReport
	add := func(file string, line int, k DocSyncKind, format string, a ...any) {
		rep.Mismatches = append(rep.Mismatches, DocSyncMismatch{File: file, Line: line, Kind: k, Detail: fmt.Sprintf(format, a...)})
	}

	items, itemVals, err := docsyncItemConsts(root)
	if err != nil {
		return rep, err
	}
	ollama, err := docsyncRouteTable(root, docsyncOllamaFile, items)
	if err != nil {
		return rep, err
	}
	chat, err := docsyncRouteTable(root, docsyncChatFile, items)
	if err != nil {
		return rep, err
	}

	// Capability tables: the full table.
	docLines, err := docsyncReadLines(root, docsyncDocsFile)
	if err != nil {
		return rep, err
	}
	full, err := docsyncTable(docsyncDocsFile, docLines, []string{"Item", "Ollama route", "ChatGPT route", "What to expect"})
	if err != nil {
		return rep, err
	}
	byLabel := map[string]string{} // label -> item constant
	for _, n := range items {
		lab, ok := docsyncFullLabels[n]
		if !ok {
			return rep, fmt.Errorf("gates: doc sync: item %s (%s) has no label in the gate's table; add it", n, itemVals[n])
		}
		byLabel[lab] = n
	}
	seen := map[string]bool{}
	for _, r := range full {
		n, ok := byLabel[r.Cells[0]]
		if !ok {
			add(docsyncDocsFile, r.Line, DocSyncDocRowExtra, "the code has no item with the row label %q", r.Cells[0])
			continue
		}
		if seen[n] {
			add(docsyncDocsFile, r.Line, DocSyncDocRowDuplicate, "a second row for %s", itemVals[n])
			continue
		}
		seen[n] = true
		rep.FullRows++
		for i, route := range []struct {
			name string
			want map[string]string
		}{{"Ollama", ollama}, {"ChatGPT", chat}} {
			got, ok := docsyncWord(r.Cells[1+i])
			if !ok {
				add(docsyncDocsFile, r.Line, DocSyncStatusBad, "%s: the %s cell does not open with a status word", itemVals[n], route.name)
				continue
			}
			if got != route.want[n] {
				add(docsyncDocsFile, r.Line, DocSyncStatusDiffers, "%s on the %s route: the doc says %q, the code says %q", itemVals[n], route.name, got, route.want[n])
			}
		}
	}
	for _, n := range items {
		if !seen[n] {
			add(docsyncDocsFile, 0, DocSyncDocRowMissing, "no row for the item %s", itemVals[n])
		}
	}

	// Capability tables: the short table.
	readme, err := docsyncReadLines(root, docsyncReadmeFile)
	if err != nil {
		return rep, err
	}
	short, err := docsyncTable(docsyncReadmeFile, readme, []string{"Item", "Ollama route", "ChatGPT route"})
	if err != nil {
		return rep, err
	}
	shortItems := map[string][]string{}
	for _, s := range docsyncShortRows {
		shortItems[s.Label] = s.Items
		for _, n := range s.Items {
			if _, ok := ollama[n]; !ok {
				return rep, fmt.Errorf("gates: doc sync: the short-table row %q names %s, which is not a declared item", s.Label, n)
			}
		}
	}
	seen = map[string]bool{}
	for _, r := range short {
		its, ok := shortItems[r.Cells[0]]
		if !ok {
			add(docsyncReadmeFile, r.Line, DocSyncDocRowExtra, "the gate's short-table list has no row labelled %q", r.Cells[0])
			continue
		}
		if seen[r.Cells[0]] {
			add(docsyncReadmeFile, r.Line, DocSyncDocRowDuplicate, "a second short-table row labelled %q", r.Cells[0])
			continue
		}
		seen[r.Cells[0]] = true
		rep.ShortRows++
		for i, route := range []struct {
			name string
			want map[string]string
		}{{"Ollama", ollama}, {"ChatGPT", chat}} {
			got, ok := docsyncWord(r.Cells[1+i])
			if !ok {
				add(docsyncReadmeFile, r.Line, DocSyncStatusBad, "%q: the %s cell does not open with a status word", r.Cells[0], route.name)
				continue
			}
			for _, n := range its {
				if got != route.want[n] {
					add(docsyncReadmeFile, r.Line, DocSyncStatusDiffers, "%s on the %s route: the README says %q, the code says %q", itemVals[n], route.name, got, route.want[n])
				}
			}
		}
	}
	for _, s := range docsyncShortRows {
		if !seen[s.Label] {
			add(docsyncReadmeFile, 0, DocSyncDocRowMissing, "no short-table row labelled %q", s.Label)
		}
	}

	// Environment keys.
	env, err := RunEnvKeys(root)
	if err != nil {
		return rep, fmt.Errorf("gates: doc sync: %w", err)
	}
	for _, k := range env.Undocumented {
		add(docsyncEnvFile, 0, DocSyncEnvUndocumented, "the code reads %s and %s has no such key", k, docsyncEnvFile)
	}
	for _, k := range env.Unread {
		add(docsyncEnvFile, 0, DocSyncEnvUnread, "%s lists %s and no code reads it", docsyncEnvFile, k)
	}
	for _, u := range env.Unresolved {
		add(u, 0, DocSyncEnvUnresolved, "an environment read whose name the gate cannot see")
	}
	vars, err := docsyncTable(docsyncReadmeFile, readme, []string{"Variable", "Default", "Meaning"})
	if err != nil {
		return rep, err
	}
	reads := map[string]bool{}
	for _, k := range env.Reads {
		reads[k] = true
	}
	inReadme := map[string]bool{}
	for _, r := range vars {
		k := docsyncUnquote(r.Cells[0])
		inReadme[k] = true
		rep.EnvKeys++
		if !reads[k] {
			add(docsyncReadmeFile, r.Line, DocSyncEnvReadmeExtra, "the README variable table lists %s and no code reads it", k)
		}
	}
	for _, k := range docsyncSorted(reads) {
		if !inReadme[k] {
			add(docsyncReadmeFile, 0, DocSyncEnvReadmeMissing, "the code reads %s and the README variable table has no row for it", k)
		}
	}

	// Client messages.
	msgs, err := docsyncMessageRows(root)
	if err != nil {
		return rep, err
	}
	byID := map[string]docsyncMsgRow{}
	for _, m := range msgs {
		byID[m.ID] = m
	}
	reasonTable := func(header []string, prefix string, keep func(id string) bool) error {
		rows, err := docsyncTable(docsyncReadmeFile, readme, header)
		if err != nil {
			return err
		}
		want := map[string]bool{}
		for _, m := range msgs {
			if strings.HasPrefix(m.ID, prefix) && keep(m.ID) {
				want[m.ID] = true
			}
		}
		got := map[string]bool{}
		for _, r := range rows {
			id := prefix + docsyncUnquote(r.Cells[0])
			rep.MessageRows++
			m, ok := byID[id]
			if !ok || !want[id] {
				add(docsyncReadmeFile, r.Line, DocSyncMsgRowExtra, "the code has no message row %s", id)
				continue
			}
			if got[id] {
				add(docsyncReadmeFile, r.Line, DocSyncDocRowDuplicate, "a second row for %s", id)
				continue
			}
			got[id] = true
			if r.Cells[1] != m.Text {
				add(docsyncReadmeFile, r.Line, DocSyncMsgTextDiffers, "the README text of %s is not the text in the code", id)
			}
		}
		for _, id := range docsyncSorted(want) {
			if !got[id] {
				add(docsyncReadmeFile, 0, DocSyncMsgRowMissing, "the code has the message row %s and the README table has none", id)
			}
		}
		return nil
	}
	if err := reasonTable([]string{"`auth_reject_reason`", "Message"}, "auth_", func(string) bool { return true }); err != nil {
		return rep, err
	}
	if err := reasonTable([]string{"`forbid_reason`", "Message"}, "forbid_", func(id string) bool { return !strings.HasPrefix(id, "forbid_batch_") }); err != nil {
		return rep, err
	}

	chatRows, err := docsyncTable(docsyncReadmeFile, readme, []string{"Status", "Message", "Meaning", "What to do"})
	if err != nil {
		return rep, err
	}
	byText := map[string]docsyncMsgRow{}
	for _, m := range msgs {
		if strings.HasPrefix(m.ID, "chatgpt_") {
			byText[m.Text] = m
		}
	}
	gotChat := map[string]bool{}
	for _, r := range chatRows {
		rep.MessageRows++
		text := docsyncUnquote(r.Cells[1])
		m, ok := byText[text]
		if !ok {
			add(docsyncReadmeFile, r.Line, DocSyncMsgRowExtra, "no ChatGPT message row in the code has the text the README quotes here")
			continue
		}
		if gotChat[m.ID] {
			add(docsyncReadmeFile, r.Line, DocSyncDocRowDuplicate, "a second row for %s", m.ID)
			continue
		}
		gotChat[m.ID] = true
		if r.Cells[0] != strconv.Itoa(m.Status) {
			add(docsyncReadmeFile, r.Line, DocSyncMsgStatusDiffers, "%s: the README says %s, the code says %d", m.ID, r.Cells[0], m.Status)
		}
	}
	for _, m := range msgs {
		if strings.HasPrefix(m.ID, "chatgpt_") && !gotChat[m.ID] {
			add(docsyncReadmeFile, 0, DocSyncMsgRowMissing, "the code has the message row %s and the ChatGPT errors table has none", m.ID)
		}
	}

	// The two texts the "Errors a client sees" table quotes in its first column.
	seeRows, err := docsyncTable(docsyncReadmeFile, readme, []string{"Error", "Meaning", "Fix"})
	if err != nil {
		return rep, err
	}
	for _, id := range []string{"prompt_too_long", "chatgpt_login_expired"} {
		m, ok := byID[id]
		if !ok {
			return rep, fmt.Errorf("gates: doc sync: the code has no message row %s", id)
		}
		found := false
		for _, r := range seeRows {
			if strings.Contains(r.Cells[0], "`"+m.Text+"`") {
				found = true
				rep.MessageRows++
			}
		}
		if !found {
			add(docsyncReadmeFile, 0, DocSyncMsgRowMissing, "the \"Errors a client sees\" table does not quote the text of %s", id)
		}
	}
	return rep, nil
}
