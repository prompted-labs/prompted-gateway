package gates

import (
	"bytes"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestDockerignoreLint: the repository's .dockerignore passes the lint, and the
// lint rejects a root-only credential line and a missing required line.
func TestDockerignoreLint(t *testing.T) {
	root := repoRoot(t)

	t.Run("the repository's .dockerignore passes", func(t *testing.T) {
		problems, err := RunDockerignoreLint(root)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range problems {
			t.Errorf("dockerignore lint: %s", p)
		}
	})

	block := strings.Join(DockerignoreCredentialBlock(), "\n") + "\n"
	good := "# head\n" + credentialBlockHeader + " ---\n" + block + "\n# --- Docs\nbin/\nroot-only-after-block\n"

	t.Run("a well-formed file passes, and lines after the block are not linted", func(t *testing.T) {
		if p := LintDockerignore(good); len(p) != 0 {
			t.Errorf("want no problem, got %v", p)
		}
	})

	t.Run("a root-only credential line is rejected", func(t *testing.T) {
		bad := strings.Replace(good, "**/*.pem\n", "*.pem\n", 1)
		p := LintDockerignore(bad)
		if len(p) < 2 {
			t.Fatalf("want a root-only problem and a missing-line problem, got %v", p)
		}
		if !strings.Contains(p[0], "root-only") || !strings.Contains(p[0], "*.pem") {
			t.Errorf("first problem should name the root-only line, got %q", p[0])
		}
	})

	t.Run("every required line is required", func(t *testing.T) {
		for _, want := range DockerignoreCredentialBlock() {
			bad := strings.Replace(good, want+"\n", "", 1)
			p := LintDockerignore(bad)
			if len(p) != 1 || !strings.Contains(p[0], "missing") || !strings.Contains(p[0], want) {
				t.Errorf("dropping %q: want one missing-line problem, got %v", want, p)
			}
		}
	})

	t.Run("auth.json and the codex directory are named explicitly", func(t *testing.T) {
		have := map[string]bool{}
		for _, l := range DockerignoreCredentialBlock() {
			have[l] = true
		}
		if !have["**/auth.json"] || !have["**/.codex/"] {
			t.Error("the block must carry **/auth.json and **/.codex/")
		}
	})

	t.Run("a file with no credential block is rejected", func(t *testing.T) {
		if p := LintDockerignore("bin/\n"); len(p) != 1 || !strings.Contains(p[0], "no credential block") {
			t.Errorf("want a no-block problem, got %v", p)
		}
	})
}

// dockerPlants are the credential plants: one root and one nested (depth two or more)
// per credential line. The plant files hold the text "synthetic-plant" only.
func dockerPlants() []string {
	return []string{
		".env", "a/b/.env",
		".env.local", "a/b/.env.local",
		"a/b/.env.example", // excluded by **/.env.*: the documented consequence of the re-include
		"credentials.txt", "credentialsdir/x", "a/b/credentials.txt", "a/b/credentialsdir/x",
		"x_credential_y.json", "a/b/x_credential_y.json",
		"x.db", "a/b/x.db",
		"x.pem", "a/b/x.pem",
		"x.key", "a/b/x.key",
		"x.p12", "a/b/x.p12",
		"x.pfx", "a/b/x.pfx",
		"secrets/x", "a/b/secrets/x",
		"auth.json", "a/b/auth.json", "deep/er/still/auth.json",
		".codex/x", "a/b/.codex/x",
	}
}

// dockerControls must be present in the build context.
func dockerControls() []string { return []string{"ok.go", "a/b/ok.go", ".env.example"} }

// TestDockerBuildContext copies the tracked tree to a temporary directory
// outside the repository, plants the credential files, builds a context-listing
// image (FROM scratch, COPY . /ctx) exported to a local directory with --output
// type=local, and asserts every plant is absent and every control present. It
// uses the repository's real .dockerignore. A negative control swaps in a
// root-only form of two lines and shows the nested plants then enter the
// context, so the method is known to see a leak. It needs a Docker daemon;
// without one it skips, unless GATEWAY_REQUIRE_DOCKER=1 (CI), where a missing
// daemon fails.
func TestDockerBuildContext(t *testing.T) {
	require := os.Getenv("GATEWAY_REQUIRE_DOCKER") == "1"
	skip := func(why string) {
		t.Helper()
		if require {
			t.Fatalf("GATEWAY_REQUIRE_DOCKER=1 but %s", why)
		}
		t.Skip(why)
	}
	if _, err := exec.LookPath("docker"); err != nil {
		skip("docker is not installed")
	}
	if out, err := exec.Command("docker", "info", "--format", "{{.ServerVersion}}").CombinedOutput(); err != nil {
		skip("no Docker daemon: " + strings.TrimSpace(string(out)))
	}

	root := repoRoot(t)
	files, err := Population(root)
	if err != nil {
		t.Fatal(err)
	}
	realIgnore, err := os.ReadFile(filepath.Join(root, ".dockerignore"))
	if err != nil {
		t.Fatalf("the tree has no .dockerignore: %v", err)
	}

	// contextFiles builds the context with the given .dockerignore and returns the
	// set of paths that reached the exported /ctx.
	contextFiles := func(t *testing.T, dockerignore string) map[string]bool {
		t.Helper()
		ctx := t.TempDir()
		for _, rel := range files {
			b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
			if err != nil {
				t.Fatal(err)
			}
			putFile(t, ctx, rel, string(b))
		}
		putFile(t, ctx, ".dockerignore", dockerignore)
		for _, rel := range dockerPlants() {
			putFile(t, ctx, rel, "synthetic-plant\n")
		}
		putFile(t, ctx, "ok.go", "package ok\n")
		putFile(t, ctx, "a/b/ok.go", "package ok\n")
		putFile(t, ctx, ".env.example", "# control\n")

		work := t.TempDir() // Dockerfile and export live outside the context
		dockerfile := filepath.Join(work, "Dockerfile.ctx")
		if err := os.WriteFile(dockerfile, []byte("FROM scratch\nCOPY . /ctx\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		out := filepath.Join(work, "export")
		cmd := exec.Command("docker", "build", "--no-cache", "-f", dockerfile, "--output", "type=local,dest="+out, ctx)
		cmd.Env = append(os.Environ(), "DOCKER_BUILDKIT=1")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			if require {
				t.Fatalf("docker build of the context-listing image failed: %v\n%s", err, stderr.String())
			}
			t.Skipf("docker build unavailable here: %v\n%s", err, stderr.String())
		}
		have := map[string]bool{}
		base := filepath.Join(out, "ctx")
		err := filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() {
				rel, _ := filepath.Rel(base, p)
				have[filepath.ToSlash(rel)] = true
			}
			return nil
		})
		if err != nil {
			t.Fatalf("listing the exported context: %v", err)
		}
		return have
	}

	t.Run("the real .dockerignore keeps every plant out and every control in", func(t *testing.T) {
		have := contextFiles(t, string(realIgnore))
		for _, rel := range dockerPlants() {
			if have[rel] {
				t.Errorf("planted credential path %q entered the build context", rel)
			}
		}
		for _, rel := range dockerControls() {
			if !have[rel] {
				t.Errorf("control path %q is missing from the build context", rel)
			}
		}
		t.Logf("exported context holds %d files", len(have))
	})

	t.Run("negative control: root-only lines let nested plants in", func(t *testing.T) {
		rootOnly := strings.NewReplacer("**/auth.json", "auth.json", "**/.codex/", ".codex/").Replace(string(realIgnore))
		have := contextFiles(t, rootOnly)
		for _, rel := range []string{"a/b/auth.json", "deep/er/still/auth.json", "a/b/.codex/x"} {
			if !have[rel] {
				t.Errorf("negative control: %q should have entered the context under a root-only ignore, the check cannot see a leak", rel)
			}
		}
		for _, rel := range []string{"auth.json", ".codex/x"} {
			if have[rel] {
				t.Errorf("negative control: root plant %q should still be excluded", rel)
			}
		}
	})
}
