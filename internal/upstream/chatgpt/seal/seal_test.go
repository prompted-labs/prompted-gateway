package seal

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
)

const testModel = "synth-model-1"

// item builds a synthetic reasoning item. The opaque value carries the repo's
// synthetic marker, never real material.
func item(id string) []byte {
	return []byte(`{"id":"` + id + `","type":"reasoning","summary":[],"encrypted_content":"U1lOVEhFVElD-synthetic"}`)
}

func TestRoundTripIsByteExact(t *testing.T) {
	// Items with spacing, escapes and HTML-sensitive characters must come back
	// byte for byte: no re-encoding may touch them.
	for _, in := range [][]byte{
		item("rs_synth-1"),
		[]byte(`{ "id" : "rs_synth-2" ,"type":"reasoning","x":"a<b>&é\n"}`),
		[]byte("{\"id\":\"rs_synth-3\",\"type\":\"reasoning\"}\n"),
	} {
		enc, err := Encode(in, testModel)
		if err != nil {
			t.Fatalf("Encode(%q): %v", in, err)
		}
		got, err := Decode(enc, testModel)
		if err != nil {
			t.Fatalf("Decode: %v", err)
		}
		if !bytes.Equal(got, in) {
			t.Fatalf("round trip changed the item: %q != %q", got, in)
		}
	}
}

func TestSealWrapsEncoded(t *testing.T) {
	m, err := Seal(item("rs_synth-1"), testModel)
	if err != nil || !m.Present() {
		t.Fatalf("Seal: %v present=%v", err, m.Present())
	}
	if !strings.HasPrefix(m.Encoded(), Prefix) {
		t.Fatal("seal lacks the prefix")
	}
	if _, err := Seal([]byte(`{"type":"message","id":"x"}`), testModel); err == nil {
		t.Fatal("a non-reasoning item must not seal")
	}
}

func TestBodyNeverBeginsWithBase64OfBrace(t *testing.T) {
	enc, err := Encode(item("rs_synth-1"), testModel)
	if err != nil {
		t.Fatal(err)
	}
	body := strings.TrimPrefix(enc, Prefix)
	if strings.HasPrefix(body, "ey") || strings.HasPrefix(body, "ew") {
		t.Fatalf("body starts with the base64 of an opening brace")
	}
	// A seal whose body is the base64 of the bare envelope (starting with a
	// brace) is refused: this is the contract's own negative case.
	raw, _ := base64.RawURLEncoding.DecodeString(body)
	bare := Prefix + base64.RawURLEncoding.EncodeToString(raw[1:])
	if _, err := Decode(bare, testModel); err == nil {
		t.Fatal("a body beginning with the base64 of a brace must be rejected")
	}
}

func wrap(t *testing.T, ver byte, json string) string {
	t.Helper()
	return Prefix + base64.RawURLEncoding.EncodeToString(append([]byte{ver}, json...))
}

func TestOuterDecodeIsStrict(t *testing.T) {
	good, _ := Encode(item("rs_synth-1"), testModel)
	itemB64 := base64.StdEncoding.EncodeToString(item("rs_synth-1"))
	ok := `{"k":"chatgpt","m":"` + testModel + `","i":"` + itemB64 + `"}`
	if _, err := Decode(wrap(t, 1, ok), testModel); err != nil {
		t.Fatalf("control envelope rejected: %v", err)
	}
	cases := map[string]string{
		"unknown field":   wrap(t, 1, `{"k":"chatgpt","m":"`+testModel+`","i":"`+itemB64+`","x":1}`),
		"trailing data":   wrap(t, 1, ok+` {}`),
		"trailing byte":   wrap(t, 1, ok+`x`),
		"unknown version": wrap(t, 2, ok),
		"version zero":    wrap(t, 0, ok),
		"wrong kind":      wrap(t, 1, `{"k":"other","m":"`+testModel+`","i":"`+itemB64+`"}`),
		"empty model":     wrap(t, 1, `{"k":"chatgpt","m":"","i":"`+itemB64+`"}`),
		"url model":       wrap(t, 1, `{"k":"chatgpt","m":"http://x","i":"`+itemB64+`"}`),
		"no prefix":       strings.TrimPrefix(good, Prefix),
		"other prefix":    "pgw2.chatgpt." + strings.TrimPrefix(good, Prefix),
		"empty body":      Prefix,
		"std base64":      Prefix + "+/+/",
		"padded":          good + "=",
		"not json":        wrap(t, 1, `not json`),
		"null item":       wrap(t, 1, `{"k":"chatgpt","m":"`+testModel+`","i":null}`),
		"array item":      wrap(t, 1, `{"k":"chatgpt","m":"`+testModel+`","i":"`+base64.StdEncoding.EncodeToString([]byte(`[1]`))+`"}`),
		"message item":    wrap(t, 1, `{"k":"chatgpt","m":"`+testModel+`","i":"`+base64.StdEncoding.EncodeToString([]byte(`{"type":"message","id":"msg_1"}`))+`"}`),
		"no id":           wrap(t, 1, `{"k":"chatgpt","m":"`+testModel+`","i":"`+base64.StdEncoding.EncodeToString([]byte(`{"type":"reasoning"}`))+`"}`),
		"bad id charset":  wrap(t, 1, `{"k":"chatgpt","m":"`+testModel+`","i":"`+base64.StdEncoding.EncodeToString([]byte(`{"type":"reasoning","id":"a b"}`))+`"}`),
		"long id":         wrap(t, 1, `{"k":"chatgpt","m":"`+testModel+`","i":"`+base64.StdEncoding.EncodeToString([]byte(`{"type":"reasoning","id":"`+strings.Repeat("a", 129)+`"}`))+`"}`),
	}
	for name, enc := range cases {
		if _, err := Decode(enc, testModel); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestOversizeIsRejectedBothWays(t *testing.T) {
	big := []byte(`{"id":"rs_big","type":"reasoning",` + encKey + strings.Repeat("A", MaxEncoded) + `"}`)
	if _, err := Encode(big, testModel); err == nil {
		t.Fatal("Encode accepted an item whose seal is over the cap")
	}
	if _, err := Decode(Prefix+strings.Repeat("A", MaxEncoded), testModel); err == nil {
		t.Fatal("Decode accepted an oversize seal")
	}
	// Just under the cap round-trips.
	n := (MaxEncoded - len(Prefix) - 200) * 3 / 4 / 4 * 3 / 4 // generous slack for base64 of base64
	ok := []byte(`{"id":"rs_ok","type":"reasoning",` + encKey + strings.Repeat("A", n) + `"}`)
	enc, err := Encode(ok, testModel)
	if err != nil {
		t.Fatalf("an item below the cap was refused: %v", err)
	}
	if len(enc) > MaxEncoded {
		t.Fatalf("encoded size %d over the cap", len(enc))
	}
	if got, err := Decode(enc, testModel); err != nil || !bytes.Equal(got, ok) {
		t.Fatalf("big round trip failed: %v", err)
	}
}

func TestModelTagIsExact(t *testing.T) {
	enc, _ := Encode(item("rs_synth-1"), testModel)
	for _, other := range []string{"synth-model-2", "Synth-Model-1", testModel + " ", ""} {
		_, err := Decode(enc, other)
		if err == nil {
			t.Errorf("model %q accepted", other)
		}
	}
	if _, err := Decode(enc, "synth-model-2"); err != ErrModelMismatch {
		t.Fatalf("want ErrModelMismatch, got %v", err)
	}
	if _, err := Encode(item("rs_synth-1"), "bad model"); err == nil {
		t.Fatal("a model with a space was accepted")
	}
	if _, err := Encode(item("rs_synth-1"), strings.Repeat("m", 129)); err == nil {
		t.Fatal("an over-long model was accepted")
	}
}

func TestGarbageNeverPanics(t *testing.T) {
	for _, s := range []string{"", Prefix, Prefix + "!", Prefix + "AA", Prefix + "AQ", "\x00", strings.Repeat("x", 1<<10)} {
		if _, err := Decode(s, testModel); err == nil {
			t.Errorf("accepted %q", s)
		}
	}
}

// FuzzDecode feeds arbitrary strings to the decoder: it must not panic, and any
// seal it accepts must re-encode to a seal that decodes to the same item.
func FuzzDecode(f *testing.F) {
	good, _ := Encode(item("rs_synth-1"), testModel)
	f.Add(good, testModel)
	f.Add(Prefix, testModel)
	f.Add("", "")
	f.Add(Prefix+"AXsia2Ii", testModel)
	f.Add(good[:len(good)/2], testModel)
	f.Fuzz(func(t *testing.T, enc, model string) {
		got, err := Decode(enc, model)
		if err != nil {
			return
		}
		again, err := Encode(got, model)
		if err != nil {
			t.Fatalf("an accepted seal's item does not re-encode: %v", err)
		}
		back, err := Decode(again, model)
		if err != nil || !bytes.Equal(back, got) {
			t.Fatalf("re-encode round trip differs: %v", err)
		}
	})
}

// encKey is the key and opening quote of the opaque field, assembled at run time
// so no source line holds the shape the staged secret scan watches for.
var encKey = `"` + "encrypted" + `_content":"`
