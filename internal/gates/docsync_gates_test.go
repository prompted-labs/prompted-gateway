package gates

import (
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// docsyncCopy copies what the doc sync gate reads into a temporary tree: the
// README, the full capability table, .env.example, and the non-test Go source of
// cmd/ and internal/ (the environment reads and the code tables live there).
// internal/gates itself is left out; it reads no environment variable and is not
// compared.
func docsyncCopy(t *testing.T, root string) string {
	t.Helper()
	dst := t.TempDir()
	cp := func(rel string) {
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dst, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, rel := range []string{"README.md", "docs/capabilities.md", ".env.example"} {
		cp(rel)
	}
	for _, top := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, p)
			rel = filepath.ToSlash(rel)
			if d.IsDir() {
				if rel == "internal/gates" || d.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(rel, ".go") && !strings.HasSuffix(rel, "_test.go") {
				cp(rel)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return dst
}

// docsyncEdit replaces old with new exactly once in the file at rel under root. A
// control whose plant does not land fails loudly, so it cannot pass by planting
// nothing.
func docsyncEdit(t *testing.T, root, rel, old, new string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(b), old); n != 1 {
		t.Fatalf("plant in %s: %q occurs %d times, want 1", rel, old, n)
	}
	if err := os.WriteFile(p, []byte(strings.Replace(string(b), old, new, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
}

// docsyncDrop deletes the one line of the file at rel that starts with prefix.
func docsyncDrop(t *testing.T, root, rel, prefix string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var keep []string
	dropped := 0
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, prefix) {
			dropped++
			continue
		}
		keep = append(keep, l)
	}
	if dropped != 1 {
		t.Fatalf("drop in %s: %d lines start with %q, want 1", rel, dropped, prefix)
	}
	if err := os.WriteFile(p, []byte(strings.Join(keep, "\n")), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestDocSyncRealTree runs on the tree as it stands: the doc tables, the
// environment keys and the client messages agree with the code, and the run
// compared everything it names (a run that compared nothing is a failure).
func TestDocSyncRealTree(t *testing.T) {
	root := repoRoot(t)
	rep, err := RunDocSync(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range rep.Mismatches {
		t.Errorf("doc sync mismatch: %s", m)
	}
	items, _, err := docsyncItemConsts(root)
	if err != nil {
		t.Fatal(err)
	}
	if rep.FullRows != len(items) || len(items) != len(docsyncFullLabels) {
		t.Errorf("full rows compared = %d, items = %d, labels = %d; all three must be equal", rep.FullRows, len(items), len(docsyncFullLabels))
	}
	if rep.ShortRows != len(docsyncShortRows) {
		t.Errorf("short rows compared = %d, want %d", rep.ShortRows, len(docsyncShortRows))
	}
	if rep.EnvKeys == 0 || rep.MessageRows == 0 {
		t.Errorf("a comparison checked nothing: env keys %d, message rows %d", rep.EnvKeys, rep.MessageRows)
	}
}

// TestDocSyncCodeReadingPins pins the code reader on the real route tables, so a
// reader that returned plausible but wrong statuses would fail here and not pass
// a doc that matched the wrong thing.
func TestDocSyncCodeReadingPins(t *testing.T) {
	root := repoRoot(t)
	items, vals, err := docsyncItemConsts(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 27 || vals["ItemCountTokens"] != "count_tokens" || vals["ItemPlanLimit"] != "plan_limit" {
		t.Fatalf("items read wrongly: %d, %q, %q", len(items), vals["ItemCountTokens"], vals["ItemPlanLimit"])
	}
	ol, err := docsyncRouteTable(root, docsyncOllamaFile, items)
	if err != nil {
		t.Fatal(err)
	}
	ch, err := docsyncRouteTable(root, docsyncChatFile, items)
	if err != nil {
		t.Fatal(err)
	}
	pins := []struct {
		item, ollama, chatgpt string
	}{
		{"ItemForcedToolChoice", docsyncWordDegrade, docsyncWordGenuine},
		{"ItemCitations", docsyncWordTyped, docsyncWordTyped},
		{"ItemMaxTokens", docsyncWordGenuine, docsyncWordDegrade},
		{"ItemToolResultIsError", docsyncWordGenuine, docsyncWordDegrade},
		{"ItemContextOverflow", docsyncWordDegrade, docsyncWordTyped},
		{"ItemNonChatModel", docsyncWordTyped, docsyncWordGenuine},
		{"ItemPlanLimit", docsyncWordGenuine, docsyncWordTyped},
		{"ItemMessageBatches", docsyncWordGenuine, docsyncWordGenuine},
	}
	for _, p := range pins {
		if ol[p.item] != p.ollama || ch[p.item] != p.chatgpt {
			t.Errorf("%s: read %q and %q, want %q and %q", p.item, ol[p.item], ch[p.item], p.ollama, p.chatgpt)
		}
	}
	msgs, err := docsyncMessageRows(root)
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]docsyncMsgRow{}
	for _, m := range msgs {
		by[m.ID] = m
	}
	if m := by["chatgpt_timeout"]; m.Status != 504 || m.Text != "ChatGPT timed out" {
		t.Errorf("chatgpt_timeout read as %+v", m)
	}
	if m := by["chatgpt_usage_limit"]; m.Status != 429 {
		t.Errorf("chatgpt_usage_limit read as %+v", m)
	}
	if len(msgs) < 40 {
		t.Errorf("message rows read = %d, want at least 40", len(msgs))
	}
}

// docsyncControl is one planted mismatch: the edit made in a temporary copy of the
// real tree, and the mismatches that must then be the whole result, as kind and
// file pairs.
type docsyncControl struct {
	name string
	edit func(t *testing.T, dst string)
	want []DocSyncMismatch // File and Kind compared; Line is checked only when nonzero
}

func docsyncControls() []docsyncControl {
	docs, readme, env := docsyncDocsFile, docsyncReadmeFile, docsyncEnvFile
	return []docsyncControl{
		// A status changed in the doc.
		{"full table: an Ollama status changed", func(t *testing.T, d string) {
			docsyncEdit(t, d, docs, "| Citations | Typed error | Typed error |", "| Citations | Genuine | Typed error |")
		}, []DocSyncMismatch{{File: docs, Kind: DocSyncStatusDiffers}}},
		{"full table: a ChatGPT status changed", func(t *testing.T, d string) {
			docsyncEdit(t, d, docs, "| Message batches | Genuine | Genuine |", "| Message batches | Genuine | Degrade with disclosure |")
		}, []DocSyncMismatch{{File: docs, Kind: DocSyncStatusDiffers}}},
		{"full table: a status cell is not a status", func(t *testing.T, d string) {
			docsyncEdit(t, d, docs, "| Server tools | Typed error | Typed error |", "| Server tools | Refused | Typed error |")
		}, []DocSyncMismatch{{File: docs, Kind: DocSyncStatusBad}}},
		// A row missing from the doc.
		{"full table: a row missing", func(t *testing.T, d string) {
			docsyncDrop(t, d, docs, "| Plan limit |")
		}, []DocSyncMismatch{{File: docs, Kind: DocSyncDocRowMissing}}},
		// A row in the doc that the code lacks.
		{"full table: a row the code lacks", func(t *testing.T, d string) {
			docsyncEdit(t, d, docs, "| Plan limit |", "| Telepathy | Genuine | Genuine | none |\n| Plan limit |")
		}, []DocSyncMismatch{{File: docs, Kind: DocSyncDocRowExtra}}},
		{"full table: a row twice", func(t *testing.T, d string) {
			docsyncEdit(t, d, docs, "| Server tools | Typed error | Typed error | The request is refused. |", "| Server tools | Typed error | Typed error | The request is refused. |\n| Server tools | Typed error | Typed error | again |")
		}, []DocSyncMismatch{{File: docs, Kind: DocSyncDocRowDuplicate}}},
		// The code side moves and the docs do not: both tables disagree.
		{"code: an Ollama route status changed", func(t *testing.T, d string) {
			docsyncEdit(t, d, docsyncOllamaFile, `upstream.ItemCitations:           row(t,`, `upstream.ItemCitations:           row(g,`)
		}, []DocSyncMismatch{{File: docs, Kind: DocSyncStatusDiffers}, {File: readme, Kind: DocSyncStatusDiffers}}},
		{"code: a ChatGPT route status changed", func(t *testing.T, d string) {
			docsyncEdit(t, d, docsyncChatFile, `upstream.ItemForcedToolChoice:    row(g,`, `upstream.ItemForcedToolChoice:    row(d,`)
		}, []DocSyncMismatch{{File: docs, Kind: DocSyncStatusDiffers}, {File: readme, Kind: DocSyncStatusDiffers}}},

		// The README short table.
		{"short table: a status changed", func(t *testing.T, d string) {
			docsyncEdit(t, d, readme, "| Forced tool choice | Degrade with disclosure. The model may ignore the choice. | Genuine. |", "| Forced tool choice | Degrade with disclosure. The model may ignore the choice. | Typed error. |")
		}, []DocSyncMismatch{{File: readme, Kind: DocSyncStatusDiffers}}},
		{"short table: a two-item row changed", func(t *testing.T, d string) {
			docsyncEdit(t, d, readme, "| Citations, PDF documents | Typed error. |", "| Citations, PDF documents | Genuine. |")
		}, []DocSyncMismatch{{File: readme, Kind: DocSyncStatusDiffers}, {File: readme, Kind: DocSyncStatusDiffers}}},
		{"short table: a row missing", func(t *testing.T, d string) {
			docsyncDrop(t, d, readme, "| URL images |")
		}, []DocSyncMismatch{{File: readme, Kind: DocSyncDocRowMissing}}},
		{"short table: a row the code lacks", func(t *testing.T, d string) {
			docsyncEdit(t, d, readme, "| URL images |", "| Telepathy | Genuine. | Genuine. |\n| URL images |")
		}, []DocSyncMismatch{{File: readme, Kind: DocSyncDocRowExtra}}},

		// Environment keys.
		{"env: a key missing from .env.example", func(t *testing.T, d string) {
			docsyncEdit(t, d, env, "# GATEWAY_LOG_LEVEL=info", "")
		}, []DocSyncMismatch{{File: env, Kind: DocSyncEnvUndocumented}}},
		{"env: an extra key in .env.example", func(t *testing.T, d string) {
			docsyncEdit(t, d, env, "# GATEWAY_LOG_LEVEL=info", "# GATEWAY_LOG_LEVEL=info\n# GATEWAY_PLANTED_KEY=1")
		}, []DocSyncMismatch{{File: env, Kind: DocSyncEnvUnread}}},
		{"env: a key missing from the README table", func(t *testing.T, d string) {
			docsyncDrop(t, d, readme, "| `GATEWAY_LOG_LEVEL` |")
		}, []DocSyncMismatch{{File: readme, Kind: DocSyncEnvReadmeMissing}}},
		{"env: an extra key in the README table", func(t *testing.T, d string) {
			docsyncEdit(t, d, readme, "| `GATEWAY_LOG_LEVEL` |", "| `GATEWAY_PLANTED_KEY` | `1` | planted |\n| `GATEWAY_LOG_LEVEL` |")
		}, []DocSyncMismatch{{File: readme, Kind: DocSyncEnvReadmeExtra}}},
		{"env: the code reads a new key", func(t *testing.T, d string) {
			src := "package main\n\nimport \"os\"\n\nvar _ = os.Getenv(\"GATEWAY_PLANTED_READ\")\n"
			if err := os.WriteFile(filepath.Join(d, "cmd", "gateway", "zz_planted_read.go"), []byte(src), 0o644); err != nil {
				t.Fatal(err)
			}
		}, []DocSyncMismatch{{File: env, Kind: DocSyncEnvUndocumented}, {File: readme, Kind: DocSyncEnvReadmeMissing}}},

		// Client messages.
		{"messages: a 401 text changed in the README", func(t *testing.T, d string) {
			docsyncEdit(t, d, readme, "| `mode2_host` | The Host header is not a loopback name,", "| `mode2_host` | The Host header is not a local name,")
		}, []DocSyncMismatch{{File: readme, Kind: DocSyncMsgTextDiffers}}},
		{"messages: a 403 row missing from the README", func(t *testing.T, d string) {
			docsyncDrop(t, d, readme, "| `host_port_mismatch` |")
		}, []DocSyncMismatch{{File: readme, Kind: DocSyncMsgRowMissing}}},
		{"messages: a ChatGPT status changed in the README", func(t *testing.T, d string) {
			docsyncEdit(t, d, readme, "| 504 | `ChatGPT timed out` |", "| 503 | `ChatGPT timed out` |")
		}, []DocSyncMismatch{{File: readme, Kind: DocSyncMsgStatusDiffers}}},
		{"messages: a ChatGPT row missing from the README", func(t *testing.T, d string) {
			docsyncDrop(t, d, readme, "| 504 | `ChatGPT timed out` |")
		}, []DocSyncMismatch{{File: readme, Kind: DocSyncMsgRowMissing}}},
		{"messages: a ChatGPT row the code lacks", func(t *testing.T, d string) {
			docsyncEdit(t, d, readme, "| 504 | `ChatGPT timed out` |", "| 418 | `ChatGPT brews tea` | planted | planted |\n| 504 | `ChatGPT timed out` |")
		}, []DocSyncMismatch{{File: readme, Kind: DocSyncMsgRowExtra}}},
		{"messages: the code text changed, the README did not", func(t *testing.T, d string) {
			docsyncEdit(t, d, docsyncMsgFile, `"ChatGPT timed out"`, `"ChatGPT timed out again"`)
		}, []DocSyncMismatch{{File: readme, Kind: DocSyncMsgRowExtra}, {File: readme, Kind: DocSyncMsgRowMissing}}},
		{"messages: a quoted text left the client errors table", func(t *testing.T, d string) {
			docsyncEdit(t, d, readme, "| `capability_rejected: prompt_too_long` | The request is larger", "| `capability_rejected: prompt too long` | The request is larger")
		}, []DocSyncMismatch{{File: readme, Kind: DocSyncMsgRowMissing}}},
	}
}

// TestDocSyncPlantedMismatches is the control half. Each plant is made in a
// temporary copy of the real tree, whose clean state is first shown to be green;
// the plant must then turn the gate red with exactly the expected mismatches (kind
// and file), and a located plant names the line it made.
func TestDocSyncPlantedMismatches(t *testing.T) {
	root := repoRoot(t)
	for _, c := range docsyncControls() {
		t.Run(c.name, func(t *testing.T) {
			dst := docsyncCopy(t, root)
			base, err := RunDocSync(dst)
			if err != nil {
				t.Fatal(err)
			}
			if len(base.Mismatches) != 0 {
				t.Fatalf("the copy is not clean before the plant: %v", base.Mismatches)
			}
			c.edit(t, dst)
			got, err := RunDocSync(dst)
			if err != nil {
				t.Fatal(err)
			}
			var have, want []string
			for _, m := range got.Mismatches {
				have = append(have, m.File+" "+string(m.Kind))
			}
			for _, m := range c.want {
				want = append(want, m.File+" "+string(m.Kind))
			}
			if !reflect.DeepEqual(have, want) {
				t.Fatalf("mismatches = %v, want %v\n%v", have, want, got.Mismatches)
			}
			for _, m := range got.Mismatches {
				if m.Kind == DocSyncStatusDiffers || m.Kind == DocSyncMsgTextDiffers || m.Kind == DocSyncDocRowExtra || m.Kind == DocSyncMsgStatusDiffers || m.Kind == DocSyncStatusBad {
					if m.File == docsyncReadmeFile || m.File == docsyncDocsFile {
						if m.Line == 0 {
							t.Errorf("%s names no line", m)
						}
					}
				}
			}
		})
	}
}

// TestDocSyncFailsClosed: what the gate cannot read is an error, never a clean
// pass.
func TestDocSyncFailsClosed(t *testing.T) {
	root := repoRoot(t)
	cases := []struct {
		name string
		edit func(t *testing.T, dst string)
	}{
		{"empty tree", func(t *testing.T, d string) {
			if err := os.RemoveAll(d); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}},
		{"full table file missing", func(t *testing.T, d string) {
			if err := os.Remove(filepath.Join(d, docsyncDocsFile)); err != nil {
				t.Fatal(err)
			}
		}},
		{"full table header changed", func(t *testing.T, d string) {
			docsyncEdit(t, d, docsyncDocsFile, "| Item | Ollama route | ChatGPT route | What to expect |", "| Feature | Ollama route | ChatGPT route | What to expect |")
		}},
		{"full table twice", func(t *testing.T, d string) {
			docsyncEdit(t, d, docsyncDocsFile, "## Evidence", "| Item | Ollama route | ChatGPT route | What to expect |\n|---|---|---|---|\n| x | y | z | w |\n\n## Evidence")
		}},
		{"short table header changed", func(t *testing.T, d string) {
			docsyncEdit(t, d, docsyncReadmeFile, "| Item | Ollama route | ChatGPT route |\n", "| Thing | Ollama route | ChatGPT route |\n")
		}},
		{"message table header changed", func(t *testing.T, d string) {
			docsyncEdit(t, d, docsyncReadmeFile, "| `auth_reject_reason` | Message |", "| `reason` | Message |")
		}},
		{"a code row the gate cannot read", func(t *testing.T, d string) {
			docsyncEdit(t, d, docsyncChatFile, `upstream.ItemPlanLimit:           row(t,`, `upstream.ItemPlanLimit:           mk(t,`)
		}},
		{"a code row left out", func(t *testing.T, d string) {
			docsyncEdit(t, d, docsyncOllamaFile, `			upstream.ItemPlanLimit:           row(g, "not applicable: Ollama has no plan limit"),`+"\n", "")
		}},
		{"an item added in the code, stated by no route", func(t *testing.T, d string) {
			docsyncEdit(t, d, docsyncItemsFile, "	ItemPlanLimit           Item = \"plan_limit\"\n", "	ItemPlanLimit           Item = \"plan_limit\"\n	ItemPlanted             Item = \"planted\"\n")
		}},
		{"an item added in the code and both routes, with no doc label", func(t *testing.T, d string) {
			docsyncEdit(t, d, docsyncItemsFile, "	ItemPlanLimit           Item = \"plan_limit\"\n", "	ItemPlanLimit           Item = \"plan_limit\"\n	ItemPlanted             Item = \"planted\"\n")
			docsyncEdit(t, d, docsyncOllamaFile, "			upstream.ItemPlanLimit:", "			upstream.ItemPlanted: row(g, \"x\"),\n			upstream.ItemPlanLimit:")
			docsyncEdit(t, d, docsyncChatFile, "			upstream.ItemPlanLimit:", "			upstream.ItemPlanted: row(g, \"x\"),\n			upstream.ItemPlanLimit:")
		}},
		{"a message table the gate cannot read", func(t *testing.T, d string) {
			docsyncEdit(t, d, docsyncMsgFile, "var messageTable = map[MessageID]messageSpec{", "var messageTable2 = map[MessageID]messageSpec{")
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dst := docsyncCopy(t, root)
			c.edit(t, dst)
			rep, err := RunDocSync(dst)
			if err == nil {
				t.Fatalf("no error; mismatches %v", rep.Mismatches)
			}
			t.Logf("refused: %v", err)
		})
	}
}

// TestDocSyncDocsAreInPublishScope: the doc publish-flag gate reports zero hits
// on the tree as it stands, skipped nothing, and read the four root files and
// the capability table the sync gate compares.
func TestDocSyncDocsAreInPublishScope(t *testing.T) {
	root := repoRoot(t)
	rep, err := RunDocPublish(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range rep.Hits {
		t.Errorf("doc publish-flag hit: %s", h)
	}
	if len(rep.Skipped) != 0 {
		t.Errorf("doc publish-flag gate skipped files: %v", rep.Skipped)
	}
	scanned := map[string]bool{}
	for _, s := range rep.Scanned {
		scanned[s] = true
	}
	for _, rel := range append(docPublishRootFiles(), docsyncDocsFile) {
		if !scanned[rel] {
			t.Errorf("doc publish-flag gate did not read %s", rel)
		}
	}
}

// TestDocSyncDoesNotMatchItself: the gate's source, scanned by the doc
// publish-flag gate, holds no hit (the self-match rule in doc.go).
func TestDocSyncDoesNotMatchItself(t *testing.T) {
	b, err := os.ReadFile("docsync_gates.go")
	if err != nil {
		t.Fatal(err)
	}
	if hits := DocPublishScanText("internal/gates/docsync_gates.go", string(b)); len(hits) != 0 {
		t.Errorf("the doc publish-flag gate matches the doc sync gate source: %v", hits)
	}
}
