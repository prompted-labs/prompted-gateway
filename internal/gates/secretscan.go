package gates

import (
	"bufio"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// SecretScanHit is one secret-scan finding. It never carries the matched text
// whole: a hit is reported by place, pattern and a masked prefix, so a failing
// run does not copy a real credential into a CI log.
type SecretScanHit struct {
	File    string
	N       int
	Pattern string
	Masked  string
}

func (h SecretScanHit) String() string {
	return fmt.Sprintf("%s:%d: %s: %s", h.File, h.N, h.Pattern, h.Masked)
}

// mask shows at most the first four characters of a match and its length.
func mask(s string) string {
	n := len(s)
	if n > 4 {
		s = s[:4]
	}
	return fmt.Sprintf("%q... (%d chars)", s, n)
}

// scanSource says whether rel is in the `make secret-scan` scope and, if so,
// whether it is non-test Go source (for the patterns restricted to it).
//
// In scope:
//   - production Go source and build config: cmd/ and internal/ (.go, .yml,
//     .yaml and the named build files), the root Dockerfile, .dockerignore,
//     go.mod, go.sum, README.md, and .github/ workflow files;
//   - .env.example, aliases.example.json, docs/ (any file), and testdata/ (any
//     file, any extension, at any depth).
//
// _test.go files stay out: they plant synthetic shapes on purpose, assembled at
// run time (see Join and Bracket).
func scanSource(rel string) (inScope, goSource bool) {
	rel = filepath.ToSlash(rel)
	parts := strings.Split(rel, "/")
	for _, p := range parts[:len(parts)-1] {
		if p == "testdata" {
			return true, false
		}
	}
	base := parts[len(parts)-1]
	if strings.HasSuffix(base, "_test.go") {
		return false, false
	}
	ext := path.Ext(base)
	buildFile := base == "Dockerfile" || base == ".dockerignore" || base == "go.mod" || base == "go.sum" || base == "README.md"
	switch {
	case parts[0] == "docs":
		return true, false
	case rel == ".env.example" || rel == "aliases.example.json":
		return true, false
	case len(parts) == 1:
		return buildFile, false
	case parts[0] == "cmd" || parts[0] == "internal":
		switch {
		case ext == ".go":
			return true, true
		case ext == ".yml" || ext == ".yaml" || buildFile:
			return true, false
		}
	case parts[0] == ".github":
		return ext == ".yml" || ext == ".yaml", false
	}
	return false, false
}

func isGoComment(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), "//")
}

// scanLine applies the secret-scan patterns to one line. With scoped set, a
// pattern restricted to Go source applies only when goSource; without it (the
// staged-diff mode) every pattern applies and comment lines are not skipped.
func scanLine(line string, goSource, scoped bool) (names, matches []string) {
	for _, p := range SecretScanPatterns() {
		if scoped {
			if p.Scope == ScopeGoSource && !goSource {
				continue
			}
			if p.SkipGoComments && isGoComment(line) {
				continue
			}
		}
		for _, m := range p.Find(line, ConsumerSecretScan) {
			names = append(names, p.Name)
			matches = append(matches, m)
		}
	}
	return names, matches
}

// RunSecretScan walks the secret-scan scope under root and returns every hit.
// The population is the git file set (see Population), so an untracked,
// not-ignored file is scanned before it is committed.
func RunSecretScan(root string) ([]SecretScanHit, error) {
	files, err := Population(root)
	if err != nil {
		return nil, err
	}
	var hits []SecretScanHit
	for _, rel := range files {
		in, goSrc := scanSource(rel)
		if !in {
			continue
		}
		err := Walk(root, []string{rel}, func(l Line) error {
			names, matches := scanLine(l.Text, goSrc, true)
			for i := range names {
				hits = append(hits, SecretScanHit{File: l.File, N: l.N, Pattern: names[i], Masked: mask(matches[i])})
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sortHits(hits)
	return hits, nil
}

// ScanAddedLines reads a unified diff (`git diff --cached -U0`, for example)
// and applies every secret-scan pattern to each added line, whatever its file.
// This is the staged scan to run before a commit: the same patterns and the same
// match-level exclusion as `make secret-scan`, with no path scope, because every
// staged file is checked.
func ScanAddedLines(r io.Reader) ([]SecretScanHit, error) {
	var hits []SecretScanHit
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 1<<20), 16<<20)
	file, n := "", 0
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "+++ "):
			file = strings.TrimPrefix(strings.TrimPrefix(line, "+++ "), "b/")
		case strings.HasPrefix(line, "@@"):
			n = hunkStart(line)
		case strings.HasPrefix(line, "+"):
			names, matches := scanLine(line[1:], true, false)
			for i := range names {
				hits = append(hits, SecretScanHit{File: file, N: n, Pattern: names[i], Masked: mask(matches[i])})
			}
			n++
		case strings.HasPrefix(line, " "):
			n++
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	sortHits(hits)
	return hits, nil
}

// hunkStart parses the new-file start line out of "@@ -a,b +c,d @@".
func hunkStart(h string) int {
	i := strings.Index(h, "+")
	if i < 0 {
		return 0
	}
	rest := h[i+1:]
	end := strings.IndexAny(rest, ", ")
	if end < 0 {
		end = len(rest)
	}
	n, _ := strconv.Atoi(rest[:end])
	return n
}

func sortHits(h []SecretScanHit) {
	sort.SliceStable(h, func(i, j int) bool {
		if h[i].File != h[j].File {
			return h[i].File < h[j].File
		}
		return h[i].N < h[j].N
	})
}
