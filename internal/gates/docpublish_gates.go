package gates

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// The doc publish-flag gate.
//
// Rule: in the scope below, every published-port flag carries an explicit
// loopback address on the same line as the flag. The docs quote the safe form
// only. The gate is line-based text matching: it does not parse shell or YAML,
// and it does not read images or scripts outside the scope.
//
// Excluded on purpose: the host-network switch in all its spellings. The README
// states that this mode is exposed, so a gate on the phrase would trip the
// warning that explains it.
//
// The watched flag tokens are matched through comparisons, not through a single
// pattern that names them, and the one pattern that names the container tools
// is built with Fold and Join, so this file does not match itself; a test
// scans this very file with the gate to keep that true.

// Scope: four named root files and docs/. Directory entries end in "/".
const docPublishDocsDir = "docs/"

// docPublishRootFiles are the root files the gate must find. A missing one is an
// error, not a clean scan (fail closed).
func docPublishRootFiles() []string {
	return []string{"README.md", "Dockerfile", "Makefile", ".env.example"}
}

// DocPublishRule names the reason a line is a hit.
type DocPublishRule string

// The rules, one per way a publish flag can fail the loopback requirement.
const (
	DocPublishRulePublishAll    DocPublishRule = "publish-all"
	DocPublishRuleCapitalP      DocPublishRule = "capital-p-in-container-context"
	DocPublishRuleUnsafeValue   DocPublishRule = "publish-value-not-loopback"
	DocPublishRuleDangling      DocPublishRule = "publish-flag-without-value"
	DocPublishRuleComposeItem   DocPublishRule = "compose-port-item-not-loopback"
	DocPublishRuleComposeLong   DocPublishRule = "compose-long-form"
	DocPublishRuleComposeInline DocPublishRule = "compose-flow-item-not-loopback"
)

// DocPublishHit is one violation. The matched line text is deliberately not
// carried: a doc line can hold anything, and the file, line and rule are enough
// to find it.
type DocPublishHit struct {
	File string
	Line int
	Rule DocPublishRule
}

func (h DocPublishHit) String() string { return fmt.Sprintf("%s:%d: %s", h.File, h.Line, h.Rule) }

// DocPublishReport is the result of a doc publish-flag gate run over a tree.
type DocPublishReport struct {
	Hits    []DocPublishHit
	Scanned []string // slash-separated, repository-relative, sorted
	Skipped []string // in-scope files that hold a NUL byte (binary), sorted
}

// The watched flag tokens, assembled at run time (the self-match rule in doc.go)
// so this file never carries one whole.
var (
	docPublishFlagPublishAll = Join("--publish", "-all")
	docPublishFlagPublish    = Join("--pub", "lish")
	docPublishFlagP          = Join("-", "p")
	docPublishFlagCapitalP   = Join("-", "P")
)

// docPublishContainerContext matches a line that names a container tool, built
// with Join or Bracket (the self-match rule in doc.go).
var docPublishContainerContext = Fold(`\b(`, Join("dock", "er"), `|`, Join("pod", "man"), `)\b|\$\(`, Join("DOC", "KER"), `\)|\$\{`, Join("DOC", "KER"), `\}`)

// docPublishSafeValue is a loopback-bound publish value: 127.0.0.1 or [::1], then the
// optional host port (or a <word> placeholder), then the container port.
var docPublishSafeValue = regexp.MustCompile(`^(?:127\.0\.0\.1|\[::1\]):(?:[0-9]{1,5}(?:-[0-9]{1,5})?|<[a-z]+>)?:(?:[0-9]{1,5}(?:-[0-9]{1,5})?|<[a-z]+>)(?:/(?:tcp|udp|sctp))?$`)

// docPublishColonPort is the host:container shape, with an optional leading host name.
var docPublishColonPort = regexp.MustCompile(`^(?:[^\s:]+:)?[0-9]{1,5}(?:-[0-9]{1,5})?:[0-9]{1,5}`)

var docPublishComposeFlow = regexp.MustCompile(`^\s*ports:\s*\[(.*)\]\s*(?:#.*)?$`)

var docPublishComposeOpen = regexp.MustCompile(`^\s*ports:\s*(?:#.*)?$`)

var docPublishQuotes = strings.NewReplacer(`"`, " ", `'`, " ", "`", " ")

// docPublishTokens normalises one physical line: quote characters become spaces, the
// line is split on white space, and tokens that are only backslashes are dropped.
func docPublishTokens(line string) []string {
	var out []string
	for _, t := range strings.Fields(docPublishQuotes.Replace(line)) {
		if strings.Trim(t, `\`) == "" {
			continue
		}
		out = append(out, t)
	}
	return out
}

func docPublishStartsRisky(v string) bool {
	if v == "" {
		return false
	}
	switch c := v[0]; {
	case c >= '0' && c <= '9', c == '[', c == '$', c == ':':
		return true
	}
	return false
}

// docPublishClassifyValue returns the rule a publish value breaks, or "" when it is
// safe or not a port mapping at all.
func docPublishClassifyValue(v string, container bool) DocPublishRule {
	if docPublishSafeValue.MatchString(v) {
		return ""
	}
	if container && docPublishStartsRisky(v) {
		return DocPublishRuleUnsafeValue
	}
	if docPublishColonPort.MatchString(v) {
		return DocPublishRuleUnsafeValue
	}
	return ""
}

// docPublishFlagHits applies the flag rules to one line. container is true when the
// line or the previous physical line names a container tool.
func docPublishFlagHits(line string, container bool) []DocPublishRule {
	var rules []DocPublishRule
	toks := docPublishTokens(line)
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		switch {
		case t == docPublishFlagPublishAll || strings.HasPrefix(t, docPublishFlagPublishAll+"="):
			rules = append(rules, DocPublishRulePublishAll)
		case t == docPublishFlagCapitalP:
			if container {
				rules = append(rules, DocPublishRuleCapitalP)
			}
		case t == docPublishFlagPublish || strings.HasPrefix(t, docPublishFlagPublish+"="):
			rules = append(rules, docPublishValueRule(toks, &i, docPublishFlagPublish, true)...)
		case t == docPublishFlagP || strings.HasPrefix(t, docPublishFlagP+"="):
			rules = append(rules, docPublishValueRule(toks, &i, docPublishFlagP, container)...)
		case strings.HasPrefix(t, docPublishFlagP) && len(t) > 2 && docPublishStartsRisky(t[2:]):
			if r := docPublishClassifyValue(t[2:], container); r != "" {
				rules = append(rules, r)
			}
		}
	}
	return rules
}

// docPublishValueRule reads the value of the flag at toks[*i] (after "=" or the next
// token), advancing *i past a consumed next token.
func docPublishValueRule(toks []string, i *int, flag string, container bool) []DocPublishRule {
	t := toks[*i]
	var v string
	switch {
	case strings.HasPrefix(t, flag+"="):
		v = t[len(flag)+1:]
	case *i+1 < len(toks):
		*i++
		v = toks[*i]
	default:
		if container {
			return []DocPublishRule{DocPublishRuleDangling}
		}
		return nil
	}
	if v == "" {
		if container {
			return []DocPublishRule{DocPublishRuleDangling}
		}
		return nil
	}
	if r := docPublishClassifyValue(v, container); r != "" {
		return []DocPublishRule{r}
	}
	return nil
}

func docPublishUnquote(s string) string {
	return strings.TrimSpace(strings.Trim(strings.TrimSpace(s), `"'`))
}

func docPublishIndent(line string) int {
	return len(line) - len(strings.TrimLeft(line, " \t"))
}

// DocPublishScanText applies the gate to the text of one file and returns its
// hits with the given file name. Lines split on "\n"; a trailing "\r" is white
// space.
func DocPublishScanText(file, text string) []DocPublishHit {
	var hits []DocPublishHit
	lines := strings.Split(text, "\n")
	add := func(n int, r DocPublishRule) { hits = append(hits, DocPublishHit{File: file, Line: n, Rule: r}) }

	composeIndent := -1 // indent of an open "ports:" block, or -1
	for idx, raw := range lines {
		n := idx + 1
		line := strings.TrimRight(raw, "\r")
		container := docPublishContainerContext.MatchString(line)
		if !container && idx > 0 {
			container = docPublishContainerContext.MatchString(lines[idx-1])
		}
		for _, r := range docPublishFlagHits(line, container) {
			add(n, r)
		}

		trim := strings.TrimSpace(line)
		if composeIndent >= 0 {
			ind := docPublishIndent(line)
			switch {
			case trim == "" || strings.HasPrefix(trim, "#"):
				// blank and comment lines neither open nor close the block
			case ind < composeIndent, ind == composeIndent && !strings.HasPrefix(trim, "-"):
				composeIndent = -1
			case strings.HasPrefix(trim, "-"):
				item := docPublishUnquote(strings.TrimPrefix(trim, "-"))
				if i := strings.Index(item, " #"); i >= 0 {
					item = docPublishUnquote(item[:i])
				}
				switch {
				case strings.HasPrefix(item, "target:") || strings.HasPrefix(item, "published:"):
					add(n, DocPublishRuleComposeLong)
				case !docPublishSafeValue.MatchString(item):
					add(n, DocPublishRuleComposeItem)
				}
			case strings.HasPrefix(trim, "target:") || strings.HasPrefix(trim, "published:"):
				add(n, DocPublishRuleComposeLong)
			}
			if composeIndent >= 0 {
				continue
			}
		}
		if m := docPublishComposeFlow.FindStringSubmatch(line); m != nil {
			for _, item := range strings.Split(m[1], ",") {
				item = docPublishUnquote(item)
				if item != "" && !docPublishSafeValue.MatchString(item) {
					add(n, DocPublishRuleComposeInline)
				}
			}
			continue
		}
		if docPublishComposeOpen.MatchString(line) {
			composeIndent = docPublishIndent(line)
		}
	}
	return hits
}

// docPublishInScope reports whether the slash-separated repository-relative path is in
// the gate's scope.
func docPublishInScope(rel string) bool {
	for _, f := range docPublishRootFiles() {
		if rel == f {
			return true
		}
	}
	return strings.HasPrefix(rel, docPublishDocsDir)
}

// docPublishFiles lists the in-scope files of root: when root is a git checkout, those
// git tracks or would track (not ignored); otherwise a walk of the scope.
func docPublishFiles(root string) ([]string, error) {
	var all []string
	if HasGit(root) {
		g, err := gitFiles(root)
		if err != nil {
			return nil, err
		}
		all = g
	} else {
		for _, f := range docPublishRootFiles() {
			all = append(all, f)
		}
		for _, dir := range []string{docPublishDocsDir} {
			base := filepath.Join(root, filepath.FromSlash(dir))
			if _, err := os.Stat(base); err != nil {
				continue
			}
			err := filepath.WalkDir(base, func(p string, d os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if d.Type().IsRegular() {
					rel, rerr := filepath.Rel(root, p)
					if rerr != nil {
						return rerr
					}
					all = append(all, filepath.ToSlash(rel))
				}
				return nil
			})
			if err != nil {
				return nil, err
			}
		}
	}
	seen := map[string]bool{}
	var out []string
	for _, rel := range all {
		if seen[rel] || !docPublishInScope(rel) {
			continue
		}
		seen[rel] = true
		fi, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		out = append(out, rel)
	}
	sort.Strings(out)
	return out, nil
}

// RunDocPublish applies the gate to root. It fails closed: an error is returned when a
// named root file is missing or unreadable, or when fewer files than the named
// root files were scanned.
func RunDocPublish(root string) (DocPublishReport, error) {
	var rep DocPublishReport
	files, err := docPublishFiles(root)
	if err != nil {
		return rep, err
	}
	have := map[string]bool{}
	for _, f := range files {
		have[f] = true
	}
	for _, f := range docPublishRootFiles() {
		if !have[f] {
			return rep, fmt.Errorf("gates: doc publish-flag gate: required file %s is missing from the scope; refusing a clean result", f)
		}
	}
	for _, rel := range files {
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			return rep, fmt.Errorf("gates: doc publish-flag gate: read %s: %w", rel, err)
		}
		if bytes.IndexByte(b, 0) >= 0 {
			rep.Skipped = append(rep.Skipped, rel)
			continue
		}
		rep.Scanned = append(rep.Scanned, rel)
		rep.Hits = append(rep.Hits, DocPublishScanText(rel, string(b))...)
	}
	if len(rep.Scanned) < len(docPublishRootFiles()) {
		return rep, fmt.Errorf("gates: doc publish-flag gate: scanned %d files, fewer than the %d named root files; refusing a clean result", len(rep.Scanned), len(docPublishRootFiles()))
	}
	return rep, nil
}
