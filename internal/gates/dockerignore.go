package gates

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// DockerignoreCredentialBlock is the credential block of .dockerignore, in the
// order the file carries it. Every line but the re-include matches at any depth.
// The lint and the build-context check both read this one list.
func DockerignoreCredentialBlock() []string {
	return []string{
		"**/.env",
		"**/.env.*",
		"!.env.example",
		"**/credentials*",
		"**/*credential*.json",
		"**/*.db",
		"**/*.pem",
		"**/*.key",
		"**/*.p12",
		"**/*.pfx",
		"**/secrets/",
		"**/auth.json",
		"**/.codex/",
	}
}

// credentialBlockHeader opens the credential block in .dockerignore; the block
// runs to the next section header (a line starting "# ---") or the end of file.
const credentialBlockHeader = "# --- Credential-shaped"

// reinclude is the one block line that is not an any-depth pattern: it
// re-includes the root .env.example template (the nested copies stay excluded,
// a documented consequence).
const reinclude = "!.env.example"

// LintDockerignore checks that every non-blank, non-comment line of the
// credential block starts with "**/" except the re-include; and every line of
// DockerignoreCredentialBlock, including "**/auth.json" and "**/.codex/", is
// present. It returns one message per problem, or nil.
func LintDockerignore(content string) []string {
	var problems []string
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	in, found := false, false
	have := map[string]bool{}
	for i, raw := range lines {
		l := strings.TrimSpace(raw)
		switch {
		case strings.HasPrefix(l, credentialBlockHeader):
			in, found = true, true
			continue
		case in && strings.HasPrefix(l, "# ---"):
			in = false
		}
		if !in || l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		have[l] = true
		if l != reinclude && !strings.HasPrefix(l, "**/") {
			problems = append(problems, fmt.Sprintf(".dockerignore:%d: credential line %q is root-only: it must start with \"**/\"", i+1, l))
		}
	}
	if !found {
		return []string{".dockerignore: no credential block (a line starting " + credentialBlockHeader + ")"}
	}
	for _, want := range DockerignoreCredentialBlock() {
		if !have[want] {
			problems = append(problems, fmt.Sprintf(".dockerignore: credential block is missing %q", want))
		}
	}
	return problems
}

// RunDockerignoreLint lints root/.dockerignore.
func RunDockerignoreLint(root string) ([]string, error) {
	b, err := os.ReadFile(filepath.Join(root, ".dockerignore"))
	if err != nil {
		return nil, err
	}
	return LintDockerignore(string(b)), nil
}
