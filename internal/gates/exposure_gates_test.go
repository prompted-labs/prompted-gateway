package gates

import (
	"strings"
	"testing"
)

// TestExposureSourceGates runs the three exposure source gates over the real
// tree, and shows each trips on a planted violation and passes its control.
func TestExposureSourceGates(t *testing.T) {
	t.Run("repo tree is clean", func(t *testing.T) {
		hits, err := RunExposureSourceGates(repoRoot(t))
		if err != nil {
			t.Fatal(err)
		}
		for name, hs := range map[string][]Hit{"CORS": hits.CORS, "cleartext HTTP/2": hits.CleartextH2, "Host header map": hits.HostHeaderMap} {
			for _, h := range hs {
				t.Errorf("%s gate: %s", name, h)
			}
		}
	})

	file := func(body string) string {
		return "package p\n\nimport \"net/http\"\n\nvar _ http.Header\n\nfunc f(r *http.Request) {\n" + body + "}\n"
	}
	plant := func(t *testing.T, body string) SourceHits {
		t.Helper()
		tree := writeTree(t, map[string]string{"go.mod": "module planted\n", "internal/p/p.go": file(body)})
		hits, err := RunExposureSourceGates(tree)
		if err != nil {
			t.Fatal(err)
		}
		return hits
	}

	t.Run("CORS names and the options method", func(t *testing.T) {
		for _, body := range []string{
			"\t_ = \"" + Join("Access", "-Control", "-Allow-Origin") + "\"\n",
			"\t_ = \"" + Join("access", "-control", "-max-age") + "\"\n",
			"\t_ = http." + Join("Method", "Opt", "ions") + "\n",
			"\t_ = \"" + Join("OPT", "IONS") + "\"\n",
		} {
			if h := plant(t, body); len(h.CORS) != 1 {
				t.Errorf("want one CORS hit for %q, got %v", strings.TrimSpace(body), h.CORS)
			}
		}
		if h := plant(t, "\t_ = \"POST\"\n"); !h.OK() {
			t.Errorf("control must be clean, got %+v", h)
		}
	})

	t.Run("cleartext HTTP/2", func(t *testing.T) {
		for _, body := range []string{
			"\t_ = \"" + Join("golang.org/x/net/http2/", "h2c") + "\"\n",
			"\tvar p http." + Join("Proto", "cols") + "\n\t_ = p\n",
			"\t_ = " + Join("Unencrypted", "HTTP2") + "\n",
		} {
			if h := plant(t, body); len(h.CleartextH2) != 1 {
				t.Errorf("want one HTTP/2 hit for %q, got %v", strings.TrimSpace(body), h.CleartextH2)
			}
		}
	})

	t.Run("the Host header read through the header map", func(t *testing.T) {
		for _, body := range []string{
			"\t_ = r.Header.Get(\"Host\")\n",
			"\t_ = r.Header.Get(\"host\")\n",
			"\t_ = r.Header.Values(\"HOST\")\n",
			"\t_ = r.Header[\"Host\"]\n",
		} {
			if h := plant(t, body); len(h.HostHeaderMap) != 1 {
				t.Errorf("want one header-map hit for %q, got %v", strings.TrimSpace(body), h.HostHeaderMap)
			}
		}
		for _, ctl := range []string{
			"\t_ = r.Host\n",
			"\t_ = r.Header.Get(\"Origin\")\n",
			"\t_ = r.Header[\"Origin\"]\n",
		} {
			if h := plant(t, ctl); !h.OK() {
				t.Errorf("control %q must be clean, got %+v", strings.TrimSpace(ctl), h)
			}
		}
	})

	t.Run("test files are exempt", func(t *testing.T) {
		tree := writeTree(t, map[string]string{
			"go.mod":               "module planted\n",
			"internal/p/p_test.go": file("\t_ = r.Header.Get(\"Host\")\n\t_ = \"" + Join("OPT", "IONS") + "\"\n"),
		})
		hits, err := RunExposureSourceGates(tree)
		if err != nil || !hits.OK() {
			t.Errorf("want clean, got %+v %v", hits, err)
		}
	})
}
