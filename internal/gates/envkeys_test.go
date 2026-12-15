package gates

import (
	"reflect"
	"strings"
	"testing"
)

// TestEnvExampleKeysMatchEnvReads: the environment names read by non-test Go
// equal the keys of .env.example, in both directions, and every read resolves to
// a name. The planted subtests show the gate can fail each way.
func TestEnvExampleKeysMatchEnvReads(t *testing.T) {
	t.Run("repo tree", func(t *testing.T) {
		root := repoRoot(t)
		rep, err := RunEnvKeys(root)
		if err != nil {
			t.Fatal(err)
		}
		if !rep.OK() {
			t.Fatalf("read but undocumented: %v\ndocumented but never read: %v\nunresolved reads: %v",
				rep.Undocumented, rep.Unread, rep.Unresolved)
		}
		if len(rep.Reads) == 0 {
			t.Fatal("the gate found no environment read at all; it is not looking")
		}
	})

	src := "package main\n\nimport \"os\"\n\nconst named = \"PLANT_NAMED\"\n\ntype r struct{ lookupEnv func(string) (string, bool) }\n\n" +
		"func f(x r, v string) {\n\t_ = os.Getenv(\"PLANT_LITERAL\")\n\t_, _ = os.LookupEnv(named)\n\t_, _ = x.lookupEnv(\"PLANT_WRAPPER\")\n%s}\n"

	t.Run("equal sets pass", func(t *testing.T) {
		tree := writeTree(t, map[string]string{
			"go.mod":       "module planted\n",
			"cmd/x/m.go":   strings.Replace(src, "%s", "", 1),
			".env.example": "# PLANT_LITERAL=1\nPLANT_NAMED=\n# PLANT_WRAPPER=\n# prose: not a key\n",
		})
		rep, err := RunEnvKeys(tree)
		if err != nil {
			t.Fatal(err)
		}
		if !rep.OK() {
			t.Fatalf("want OK, got %+v", rep)
		}
		if want := []string{"PLANT_LITERAL", "PLANT_NAMED", "PLANT_WRAPPER"}; !reflect.DeepEqual(rep.Reads, want) {
			t.Errorf("reads = %v, want %v", rep.Reads, want)
		}
	})

	t.Run("a read with no key row is reported", func(t *testing.T) {
		tree := writeTree(t, map[string]string{
			"go.mod":       "module planted\n",
			"cmd/x/m.go":   strings.Replace(src, "%s", "", 1),
			".env.example": "# PLANT_LITERAL=1\n# PLANT_WRAPPER=\n",
		})
		rep, _ := RunEnvKeys(tree)
		if !reflect.DeepEqual(rep.Undocumented, []string{"PLANT_NAMED"}) || len(rep.Unread) != 0 {
			t.Errorf("got %+v", rep)
		}
	})

	t.Run("a key row with no read is reported", func(t *testing.T) {
		tree := writeTree(t, map[string]string{
			"go.mod":       "module planted\n",
			"cmd/x/m.go":   strings.Replace(src, "%s", "", 1),
			".env.example": "# PLANT_LITERAL=1\n# PLANT_NAMED=\n# PLANT_WRAPPER=\nPLANT_EXTRA=\n",
		})
		rep, _ := RunEnvKeys(tree)
		if !reflect.DeepEqual(rep.Unread, []string{"PLANT_EXTRA"}) || len(rep.Undocumented) != 0 {
			t.Errorf("got %+v", rep)
		}
	})

	t.Run("a read through a variable fails closed", func(t *testing.T) {
		tree := writeTree(t, map[string]string{
			"go.mod":       "module planted\n",
			"cmd/x/m.go":   strings.Replace(src, "%s", "\t_ = os.Getenv(v)\n", 1),
			".env.example": "# PLANT_LITERAL=1\n# PLANT_NAMED=\n# PLANT_WRAPPER=\n",
		})
		rep, _ := RunEnvKeys(tree)
		if rep.OK() || len(rep.Unresolved) != 1 {
			t.Errorf("want one unresolved read, got %+v", rep)
		}
	})

	t.Run("test files are not reads", func(t *testing.T) {
		tree := writeTree(t, map[string]string{
			"go.mod":          "module planted\n",
			"cmd/x/m.go":      "package main\n",
			"cmd/x/m_test.go": "package main\n\nimport \"os\"\n\nfunc g() { _ = os.Getenv(\"ONLY_IN_TESTS\") }\n",
			".env.example":    "# nothing\n",
		})
		rep, _ := RunEnvKeys(tree)
		if !rep.OK() || len(rep.Reads) != 0 {
			t.Errorf("a read in a test file must not count, got %+v", rep)
		}
	})
}
