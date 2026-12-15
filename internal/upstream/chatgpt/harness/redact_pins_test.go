package harness

import (
	"encoding/base64"
	"strings"
	"testing"
)

// pemBlock assembles a private-key block at run time, so no whole block is ever
// spelled in this file. It returns the block, its body lines and its end line.
func pemBlock() (block string, body []string, end string) {
	dashes := strings.Repeat("-", 5)
	begin := dashes + "BEGIN " + "PRIVATE" + " KEY" + dashes
	end = dashes + "END " + "PRIVATE" + " KEY" + dashes
	raw := []byte(opaqueVal("pm", 96))
	b64 := base64.StdEncoding.EncodeToString(raw)
	for len(b64) > 64 {
		body, b64 = append(body, b64[:64]), b64[64:]
	}
	body = append(body, b64)
	return begin + "\n" + strings.Join(body, "\n") + "\n" + end, body, end
}

// TestRedactWholePEMBlock: a whole key block is replaced as one unit.
// The marker-only rule that follows it would leave the body and the end line
// behind, so a plant with a body and an end line shows the whole-block rule is
// live.
func TestRedactWholePEMBlock(t *testing.T) {
	pinStore(t, "pem")
	h := newHarness(t)
	block, body, end := pemBlock()
	out := string(h.Redact([]byte("before\n" + block + "\nafter")))
	for _, l := range body {
		if contains(out, l) {
			t.Errorf("a body line survived: %.8s...", l)
		}
	}
	if contains(out, end) || contains(out, "END ") {
		t.Errorf("the end line survived: %q", out)
	}
	if !contains(out, "<redacted-pem>") {
		t.Errorf("no placeholder in %q", out)
	}
	if !contains(out, "before\n") || !contains(out, "\nafter") {
		t.Errorf("the text around the block was not kept: %q", out)
	}
}

// TestRedactSignatureAndEncryptedContentKeys: the key layer redacts an
// opaque value of eight or more characters under the keys signature and
// encryptedcontent (the spelling without an underscore reaches only the key
// layer; the encrypted_content spelling has its own rules).
func TestRedactSignatureAndEncryptedContentKeys(t *testing.T) {
	pinStore(t, "kfr")
	h := newHarness(t)
	for _, key := range []string{"signature", "encryptedcontent"} {
		sep := map[string]string{
			"json": `"` + key + `": "`,
			"env":  key + "=",
			"hdr":  key + ": ",
		}
		for form, prefix := range sep {
			v := opaqueVal("k"+key[:2], 24)
			tail := ""
			if form == "json" {
				tail = `"`
			}
			out := string(h.Redact([]byte("x " + prefix + v + tail + " y")))
			if contains(out, v) {
				t.Errorf("%s/%s: the value survived: %q", key, form, out)
			}
			if !contains(out, redactedText) {
				t.Errorf("%s/%s: no placeholder in %q", key, form, out)
			}
		}
	}
	// the floor still holds: a value under eight characters is kept
	if out := string(h.Redact([]byte(`"signature": "abc"`))); out != `"signature": "abc"` {
		t.Errorf("a short value was altered: %q", out)
	}
}
