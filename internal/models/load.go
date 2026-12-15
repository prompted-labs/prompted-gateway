package models

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// aliasExampleFile is the shipped template the missing-file message points at.
const aliasExampleFile = "aliases.example.json"

// LoadError is the one error type of the alias loader. Every failure names the
// file, the rule in plain words, the alias index or name where one applies, and
// the fix. The process exits 3 on any LoadError.
type LoadError struct {
	// Path is the alias file path ("" for NewTable).
	Path string
	// Rule is the rule that failed, in plain words, naming the alias index or
	// name where one applies. It never carries file content beyond that.
	Rule string
	// Fix says how to correct the problem.
	Fix string
	// Line and Col are 1-based and set only when the error has a position in
	// the file (JSON syntax and structure errors); 0 otherwise.
	Line, Col int
	// Missing is true when the file does not exist.
	Missing bool
}

// Error implements error.
func (e *LoadError) Error() string {
	var b strings.Builder
	if e.Path == "" {
		b.WriteString("alias table: ")
	} else {
		fmt.Fprintf(&b, "alias file %q: ", e.Path)
	}
	b.WriteString(e.Rule)
	if e.Line > 0 {
		fmt.Fprintf(&b, " (line %d, column %d)", e.Line, e.Col)
	}
	b.WriteString(". Fix: ")
	b.WriteString(e.Fix)
	b.WriteString(".")
	return b.String()
}

func newRuleError(path, rule, fix string) *LoadError {
	return &LoadError{Path: path, Rule: rule, Fix: fix}
}

func noRoutesError(path string) *LoadError {
	return newRuleError(path, "the table defines no routes: no aliases and no native kinds",
		"add at least one alias, or list a kind in native, as in "+aliasExampleFile)
}

// esc renders untrusted text for a message: ASCII-escaped and cut to n bytes.
func esc(s string, n int) string { return escapeTrunc(s, n) }

// escapeTrunc escapes s (strconv.QuoteToASCII rules per rune, invalid bytes as
// \xNN) without surrounding quotes and stops before the result would exceed
// limit bytes; a cut value ends with "...". The result is at most limit bytes.
func escapeTrunc(s string, limit int) string {
	if limit < 4 {
		limit = 4
	}
	var pieces []string
	total := 0
	truncated := false
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		var piece string
		if r == utf8.RuneError && size == 1 {
			piece = fmt.Sprintf(`\x%02x`, s[i])
		} else {
			q := strconv.QuoteToASCII(string(r))
			piece = q[1 : len(q)-1]
		}
		if total+len(piece) > limit {
			truncated = true
			break
		}
		pieces = append(pieces, piece)
		total += len(piece)
		i += size
	}
	if truncated {
		for total+3 > limit && len(pieces) > 0 {
			total -= len(pieces[len(pieces)-1])
			pieces = pieces[:len(pieces)-1]
		}
		pieces = append(pieces, "...")
	}
	return strings.Join(pieces, "")
}

// shQuote single-quotes a path for the shell commands in a fix message.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// DefaultAliasPath is <user config dir>/prompted-gateway/aliases.json. When the
// user config directory cannot be determined it fails (the caller exits 3);
// there is no working-directory fallback.
func DefaultAliasPath(userConfigDir func() (string, error)) (string, error) {
	fix := "set GATEWAY_ALIAS_FILE to the full path of the alias file"
	if userConfigDir == nil {
		return "", &LoadError{Rule: "the default alias file location cannot be determined (no user config directory source)", Fix: fix}
	}
	dir, err := userConfigDir()
	if err != nil {
		return "", &LoadError{Rule: "the default alias file location cannot be determined: " + esc(err.Error(), 200), Fix: fix}
	}
	if dir == "" {
		return "", &LoadError{Rule: "the default alias file location cannot be determined (the user config directory is empty)", Fix: fix}
	}
	return filepath.Join(dir, "prompted-gateway", "aliases.json"), nil
}

// File is the slice of *os.File the loader uses, so a test can inject an open
// descriptor with any mode, owner and size.
type File interface {
	Stat() (fs.FileInfo, error)
	Read(p []byte) (int, error)
	Close() error
}

type loadConfig struct {
	open func(path string) (File, error)
}

// LoadOption configures Load.
type LoadOption func(*loadConfig)

// WithOpener replaces the file opener. It is the open/stat seam: the loader
// performs its mode, regular-file and size checks on the descriptor the opener
// returns.
func WithOpener(open func(path string) (File, error)) LoadOption {
	return func(c *loadConfig) {
		if open != nil {
			c.open = open
		}
	}
}

func osOpen(path string) (File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// Load reads, checks and parses the alias file at path. The checks run on the
// opened descriptor: a regular file, not group- or world-writable
// (mode&0o022 == 0), at most MaxFileBytes. There is NO owner check.
func Load(path string, opts ...LoadOption) (*Table, error) {
	cfg := loadConfig{open: osOpen}
	for _, o := range opts {
		o(&cfg)
	}
	f, err := cfg.open(path)
	if err != nil {
		return nil, openError(path, err)
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return nil, newRuleError(path, "the file cannot be inspected: "+esc(unwrapOSError(err), 200),
			"check the file with ls -l "+shQuote(path))
	}
	if !fi.Mode().IsRegular() {
		return nil, newRuleError(path, "the path is not a regular file",
			"point GATEWAY_ALIAS_FILE at a regular file, not a directory, device or link target that is not a file")
	}
	if perm := fi.Mode().Perm(); perm&0o022 != 0 {
		return nil, newRuleError(path,
			fmt.Sprintf("the file is group- or world-writable (permissions %04o)", perm),
			"run chmod 600 "+shQuote(path)+" so only you can write it")
	}
	if fi.Size() > MaxFileBytes {
		return nil, tooLargeError(path)
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxFileBytes+1))
	if err != nil {
		return nil, newRuleError(path, "the file cannot be read: "+esc(unwrapOSError(err), 200),
			"check the file with ls -l "+shQuote(path))
	}
	return Parse(data, path)
}

func tooLargeError(path string) *LoadError {
	return newRuleError(path, fmt.Sprintf("the file is larger than the %d byte limit (1 MiB)", MaxFileBytes),
		"replace it with a small alias file; see "+aliasExampleFile)
}

func unwrapOSError(err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return err.Error()
}

func openError(path string, err error) *LoadError {
	if errors.Is(err, fs.ErrNotExist) {
		dir := filepath.Dir(path)
		return &LoadError{
			Path:    path,
			Missing: true,
			Rule:    "the file does not exist",
			Fix: "create the directory with mkdir -p " + shQuote(dir) +
				", copy " + aliasExampleFile + " from the repository with cp " + aliasExampleFile + " " + shQuote(path) +
				", edit the model names in it, and run chmod 600 " + shQuote(path) +
				" (or set GATEWAY_ALIAS_FILE to another path)",
		}
	}
	return newRuleError(path, "the file cannot be opened: "+esc(unwrapOSError(err), 200),
		"check the path and its permissions with ls -l "+shQuote(path))
}

// fileDoc and fileAlias are the decoded shape of the alias file.
type fileDoc struct {
	Version *int        `json:"version"`
	Native  []string    `json:"native"`
	Aliases []fileAlias `json:"aliases"`
}

type fileAlias struct {
	Name     string `json:"name"`
	Upstream string `json:"upstream"`
	Model    string `json:"model"`
}

// Parse parses and validates alias-file bytes. path is used only in messages
// and as Table.Path. The JSON is strict: exactly one top-level object, no
// unknown, duplicate or mis-cased fields at any level, a required version of 1.
func Parse(data []byte, path string) (*Table, error) {
	if len(data) > MaxFileBytes {
		return nil, tooLargeError(path)
	}
	posErr := func(off int, rule, fix string) *LoadError {
		line, col := lineCol(data, off)
		return &LoadError{Path: path, Rule: rule, Fix: fix, Line: line, Col: col}
	}
	if !utf8.Valid(data) {
		off := 0
		for off < len(data) {
			r, size := utf8.DecodeRune(data[off:])
			if r == utf8.RuneError && size == 1 {
				break
			}
			off += size
		}
		return nil, posErr(off+1, "the file is not valid UTF-8", "save the file as UTF-8 text")
	}

	if len(bytes.TrimSpace(data)) == 0 {
		return nil, posErr(len(data), "the file is empty", "copy "+aliasExampleFile+" and edit it")
	}
	// Syntax first: json.Unmarshal's offset is absolute, unlike the token
	// decoder's, so the reported line and column are exact.
	var syntaxProbe json.RawMessage
	if err := json.Unmarshal(data, &syntaxProbe); err != nil {
		var se *json.SyntaxError
		if errors.As(err, &se) {
			if strings.HasSuffix(se.Error(), "after top-level value") {
				return nil, posErr(int(se.Offset), "extra data follows the top-level object; the file must hold exactly one JSON object",
					"delete everything after the closing }")
			}
			if strings.HasPrefix(se.Error(), "unexpected end") {
				return nil, posErr(len(data), "the JSON ends unexpectedly", "complete the JSON; check for a missing } or ]")
			}
			return nil, posErr(int(se.Offset), "JSON syntax error: "+esc(se.Error(), 120), "correct the JSON syntax at that position")
		}
		return nil, posErr(0, "the JSON cannot be read", "correct the JSON syntax")
	}

	if f := scanDocument(data); f != nil {
		return nil, posErr(f.off, f.rule, f.fix)
	}

	var doc fileDoc
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) {
			return nil, posErr(int(te.Offset), fmt.Sprintf("%s must be %s", esc(te.Field, 64), jsonWant(te)),
				"fix the field type; see "+aliasExampleFile)
		}
		return nil, posErr(int(dec.InputOffset()), "the JSON does not match the alias file shape",
			"fix the file; see "+aliasExampleFile)
	}

	if doc.Version == nil {
		return nil, newRuleError(path, `the required "version" field is missing`,
			`add "version": 1 as the first field`)
	}
	if *doc.Version != 1 {
		return nil, newRuleError(path, fmt.Sprintf(`"version" is %d; the only supported version is 1`, *doc.Version),
			`set "version": 1`)
	}

	nat := make(map[upstream.Kind]bool, len(doc.Native))
	seenAt := map[upstream.Kind]int{}
	for i, s := range doc.Native {
		k, ok := upstream.ParseKind(s)
		if !ok {
			return nil, newRuleError(path, fmt.Sprintf("native[%d] is %q; allowed: %s", i, esc(s, 32), allowedKinds()),
				"use only the allowed kinds in native")
		}
		if j, dup := seenAt[k]; dup {
			return nil, newRuleError(path, fmt.Sprintf("native[%d] repeats native[%d] (%q)", i, j, k.String()),
				"list each kind once in native")
		}
		seenAt[k] = i
		nat[k] = true
	}

	rows := make([]Alias, 0, len(doc.Aliases))
	seen := make(map[string]int, len(doc.Aliases))
	for i, fa := range doc.Aliases {
		if le := checkName(path, i, fa.Name); le != nil {
			return nil, le
		}
		if le := checkDuplicate(path, i, fa.Name, seen); le != nil {
			return nil, le
		}
		k, ok := upstream.ParseKind(fa.Upstream)
		if !ok {
			return nil, newRuleError(path,
				fmt.Sprintf("aliases[%d].upstream is %q; allowed: %s", i, esc(fa.Upstream, 32), allowedKinds()),
				fmt.Sprintf("set aliases[%d].upstream to one of the allowed kinds (alias %s)", i, quoteName(fa.Name)))
		}
		if le := checkModel(path, i, fa.Name, fa.Model); le != nil {
			return nil, le
		}
		rows = append(rows, Alias{Name: fa.Name, Kind: k, Model: fa.Model})
	}
	if len(rows) == 0 && len(nat) == 0 {
		return nil, noRoutesError(path)
	}
	return buildTable(path, nat, rows), nil
}

func jsonWant(te *json.UnmarshalTypeError) string {
	if te.Type == nil {
		return "a different JSON type"
	}
	switch te.Type.Kind().String() {
	case "slice":
		return "an array"
	case "string":
		return "a string"
	case "int", "ptr":
		return "a whole number"
	}
	return "a different JSON type"
}

func quoteName(name string) string { return `"` + esc(name, 64) + `"` }

// checkName applies the name rules to one alias (everything but uniqueness).
func checkName(path string, i int, name string) *LoadError {
	at := fmt.Sprintf("aliases[%d].name", i)
	switch {
	case name == "":
		return newRuleError(path, at+" is empty", fmt.Sprintf("give aliases[%d] a non-empty name", i))
	case !printableASCII(name):
		return newRuleError(path,
			fmt.Sprintf("%s (%s) has a character outside printable ASCII 0x21-0x7E", at, quoteName(name)),
			fmt.Sprintf("use only printable ASCII without spaces in aliases[%d].name", i))
	case len(name) > MaxNameBytes:
		return newRuleError(path,
			fmt.Sprintf("%s (%s) is %d bytes; the limit is %d", at, quoteName(name), len(name), MaxNameBytes),
			fmt.Sprintf("shorten aliases[%d].name", i))
	case strings.ContainsAny(name, "<>"):
		return newRuleError(path,
			fmt.Sprintf(`%s (%s) contains "<" or ">", which marks an unedited placeholder`, at, quoteName(name)),
			fmt.Sprintf("replace the placeholder in aliases[%d].name with a real alias name", i))
	}
	if k, _, ok := splitNative(name); ok {
		return newRuleError(path,
			fmt.Sprintf("%s (%s) has the native form %s/<model>, which is reserved for native names", at, quoteName(name), k.String()),
			fmt.Sprintf("rename aliases[%d] so it does not start with a kind and a slash", i))
	}
	return nil
}

// checkModel applies the upstream-model rules to one alias.
func checkModel(path string, i int, name, model string) *LoadError {
	at := fmt.Sprintf("aliases[%d].model", i)
	who := fmt.Sprintf("alias %s", quoteName(name))
	switch {
	case model == "":
		return newRuleError(path, fmt.Sprintf("%s is empty (%s)", at, who),
			fmt.Sprintf("set aliases[%d].model to the upstream model name", i))
	case len(model) > maxUpstreamModelBytes:
		return newRuleError(path, fmt.Sprintf("%s is %d bytes; the limit is %d (%s)", at, len(model), maxUpstreamModelBytes, who),
			fmt.Sprintf("shorten aliases[%d].model", i))
	case strings.ContainsAny(model, "<>"):
		return newRuleError(path,
			fmt.Sprintf(`%s contains "<" or ">", which marks an unedited placeholder (%s)`, at, who),
			fmt.Sprintf("replace the placeholder in aliases[%d].model with the real upstream model name", i))
	case hasControl(model):
		return newRuleError(path, fmt.Sprintf("%s contains a control character (%s)", at, who),
			fmt.Sprintf("remove control characters from aliases[%d].model", i))
	case strings.Contains(model, "://"):
		return newRuleError(path,
			fmt.Sprintf("%s has the shape of a URL or credential-bearing address (%s); alias files carry model names only", at, who),
			fmt.Sprintf("set aliases[%d].model to a bare model name; the base address is configured elsewhere", i))
	}
	return nil
}

func hasControl(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7F {
			return true
		}
	}
	return false
}

func checkDuplicate(path string, i int, name string, seen map[string]int) *LoadError {
	if j, dup := seen[name]; dup {
		return newRuleError(path,
			fmt.Sprintf("aliases[%d].name (%s) duplicates aliases[%d].name", i, quoteName(name), j),
			fmt.Sprintf("give aliases[%d] a unique name or remove it", i))
	}
	seen[name] = i
	return nil
}

// validateRows applies the per-alias rules and the uniqueness rule in file order
// to rows whose kinds are already typed (NewTable).
func validateRows(path string, rows []Alias) *LoadError {
	seen := make(map[string]int, len(rows))
	for i, a := range rows {
		if le := checkName(path, i, a.Name); le != nil {
			return le
		}
		if le := checkDuplicate(path, i, a.Name, seen); le != nil {
			return le
		}
		if le := checkModel(path, i, a.Name, a.Model); le != nil {
			return le
		}
	}
	return nil
}

// lineCol returns the 1-based line and column of the byte just before offset
// off (the byte the decoder had consumed last).
func lineCol(data []byte, off int) (line, col int) {
	idx := off - 1
	if idx < 0 {
		idx = 0
	}
	if idx > len(data) {
		idx = len(data)
	}
	line = 1 + bytes.Count(data[:idx], []byte{'\n'})
	last := bytes.LastIndexByte(data[:idx], '\n')
	col = idx - last // last == -1 yields idx+1
	return line, col
}

// scanFail is a structural problem found by the token scan.
type scanFail struct {
	off  int
	rule string
	fix  string
}

type ctxKind int

const (
	ctxOther ctxKind = iota
	ctxTop
	ctxAliasList
	ctxAlias
)

var allowedKeys = map[ctxKind][]string{
	ctxTop:   {"version", "native", "aliases"},
	ctxAlias: {"name", "upstream", "model"},
}

type scanner struct {
	dec  *json.Decoder
	size int
}

// scanDocument walks the token stream once. It enforces what the typed decode
// cannot: syntax position, one top-level object, exact field spelling, no
// duplicate fields, no unknown fields at any level.
func scanDocument(data []byte) *scanFail {
	s := &scanner{dec: json.NewDecoder(bytes.NewReader(data)), size: len(data)}
	tok, err := s.dec.Token()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return &scanFail{off: len(data), rule: "the file is empty", fix: "copy " + aliasExampleFile + " and edit it"}
		}
		return s.tokenFail(err)
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return &scanFail{off: int(s.dec.InputOffset()), rule: "the top-level JSON value must be an object",
			fix: "start the file with { as in " + aliasExampleFile}
	}
	if f := s.object(ctxTop, ""); f != nil {
		return f
	}
	if _, err := s.dec.Token(); !errors.Is(err, io.EOF) {
		if err != nil {
			return s.tokenFail(err)
		}
		return &scanFail{off: int(s.dec.InputOffset()), rule: "extra data follows the top-level object; the file must hold exactly one JSON object",
			fix: "delete everything after the closing }"}
	}
	return nil
}

func (s *scanner) tokenFail(err error) *scanFail {
	var se *json.SyntaxError
	if errors.As(err, &se) {
		return &scanFail{off: int(se.Offset), rule: "JSON syntax error: " + esc(se.Error(), 120),
			fix: "correct the JSON syntax at that position"}
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return &scanFail{off: s.size, rule: "the JSON ends unexpectedly", fix: "complete the JSON; check for a missing } or ]"}
	}
	return &scanFail{off: int(s.dec.InputOffset()), rule: "the JSON cannot be read", fix: "correct the JSON syntax"}
}

func (s *scanner) value(ctx ctxKind, where string) *scanFail {
	tok, err := s.dec.Token()
	if err != nil {
		return s.tokenFail(err)
	}
	d, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch d {
	case '{':
		return s.object(ctx, where)
	case '[':
		return s.array(ctx, where)
	}
	return nil
}

func (s *scanner) object(ctx ctxKind, where string) *scanFail {
	seen := map[string]bool{}
	for s.dec.More() {
		tok, err := s.dec.Token()
		if err != nil {
			return s.tokenFail(err)
		}
		key, _ := tok.(string)
		child := ctxOther
		if allowed, checked := allowedKeys[ctx]; checked {
			exact := false
			for _, a := range allowed {
				if key == a {
					exact = true
				}
			}
			loc := "the top level"
			if where != "" {
				loc = where
			}
			if !exact {
				for _, a := range allowed {
					if strings.EqualFold(key, a) {
						return &scanFail{off: int(s.dec.InputOffset()),
							rule: fmt.Sprintf("field %q in %s must be spelled %q", esc(key, 64), loc, a),
							fix:  "use the exact lower-case field names of " + aliasExampleFile}
					}
				}
				return &scanFail{off: int(s.dec.InputOffset()),
					rule: fmt.Sprintf("unknown field %q in %s; allowed: %s", esc(key, 64), loc, strings.Join(allowed, ", ")),
					fix:  "remove the field; alias files carry only version, native and aliases (name, upstream, model), never URLs, headers or credentials"}
			}
			if seen[key] {
				return &scanFail{off: int(s.dec.InputOffset()),
					rule: fmt.Sprintf("field %q appears twice in %s", key, loc),
					fix:  "remove the duplicate field"}
			}
			seen[key] = true
			if ctx == ctxTop && key == "aliases" {
				child = ctxAliasList
			}
		}
		if f := s.value(child, ""); f != nil {
			return f
		}
	}
	if _, err := s.dec.Token(); err != nil {
		return s.tokenFail(err)
	}
	return nil
}

func (s *scanner) array(ctx ctxKind, where string) *scanFail {
	for i := 0; s.dec.More(); i++ {
		child, w := ctxOther, ""
		if ctx == ctxAliasList {
			child, w = ctxAlias, fmt.Sprintf("aliases[%d]", i)
		}
		if f := s.value(child, w); f != nil {
			return f
		}
	}
	if _, err := s.dec.Token(); err != nil {
		return s.tokenFail(err)
	}
	return nil
}
