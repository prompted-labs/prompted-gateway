package upstream

import (
	"os/exec"
	"strings"
	"testing"
)

// The Ollama adapter is not wired into the front door: no route may reach it,
// so the server package must not (transitively) import it.
func TestServerDoesNotImportOllama(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", "github.com/prompted-labs/prompted-gateway/internal/server").CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps failed: %v\n%s", err, out)
	}
	for _, dep := range strings.Fields(string(out)) {
		if strings.HasPrefix(dep, "github.com/prompted-labs/prompted-gateway/internal/upstream/ollama") {
			t.Fatalf("internal/server reaches %s; the Ollama adapter must stay unwired from the server package", dep)
		}
	}
}

// The seam package itself stays free of both adapters.
func TestSeamImportsNoAdapter(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", "github.com/prompted-labs/prompted-gateway/internal/upstream").CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps failed: %v\n%s", err, out)
	}
	for _, dep := range strings.Fields(string(out)) {
		if strings.HasSuffix(dep, "/internal/upstream/ollama") || strings.HasSuffix(dep, "/internal/upstream/chatgpt") {
			t.Fatalf("seam package depends on adapter %s", dep)
		}
	}
}
