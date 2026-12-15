// Package seal is the reasoning seal of the ChatGPT route: a lossless,
// reversible encoding of one reasoning item the upstream returned, carried to the
// client as the opaque value of a thinking signature or a redacted-thinking
// payload, and decoded again only when the same upstream kind and the same
// upstream model receive it back.
//
// The package is pure: it imports no transport and no login store, so its test
// binaries never reach the network layer. It is one of the two decoder packages
// that may build a stream.ReasoningMaterial (the construction rule): the
// value comes from Seal, from an encoded string computed here, never from a
// literal.
//
// Contract:
//
//   - Content: the item's raw JSON bytes exactly as returned, plus the upstream
//     kind, the upstream model string and a format version.
//   - Encoding: the fixed ASCII prefix "pgw1.chatgpt." followed by base64url
//     (no padding) of one version byte and a small JSON envelope. The version
//     byte comes first so the encoded body can never begin with the base64 of
//     an opening brace (the base64 of a brace followed by a quote starts with
//     the JWT-prefix shape, which the log redaction would match every time).
//   - Strict outer decode: unknown envelope fields, trailing data, a size over
//     MaxEncoded, a kind other than chatgpt, a model that fails the model
//     check, an unknown version: all rejected.
//   - The inner item is opaque but shape-checked: a JSON object whose type is
//     reasoning and whose id has a fixed charset and length. Every other field
//     passes through untouched.
//   - Model tag: a seal replays only into the exact model string that produced
//     it; any inequality is ErrModelMismatch (the caller drops the item).
//   - No gateway secret: there is no MAC or key. Integrity is the upstream's.
package seal

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/prompted-labs/prompted-gateway/internal/stream"
)

const (
	// Prefix starts every seal: the format version and the upstream kind.
	Prefix = "pgw1.chatgpt."
	// MaxEncoded is the largest accepted encoded seal, prefix included (256 KiB).
	MaxEncoded = 256 << 10
	// Kind is the one upstream kind a seal can name.
	Kind = "chatgpt"
	// maxModelBytes bounds the model tag (the alias table's upstream-model bound).
	maxModelBytes = 128
	// version is the one known envelope version, the first decoded byte.
	version byte = 1
)

// Errors. Each has a fixed text; none carries a seal byte.
var (
	// ErrInvalid is any malformed, oversize, unknown-version or wrong-kind seal.
	ErrInvalid = errors.New("seal: not a valid ChatGPT reasoning seal")
	// ErrModelMismatch is a well-formed seal produced by a different model.
	ErrModelMismatch = errors.New("seal: sealed by a different model")
	// ErrBadItem is an item that is not a shape-valid reasoning item (Seal side).
	ErrBadItem = errors.New("seal: not a reasoning item")
)

// envelope is the JSON inside the base64. Its fields are fixed; decoding
// rejects any other. I carries the raw item bytes as base64 so no JSON
// re-encoding can change them.
type envelope struct {
	K string `json:"k"`
	M string `json:"m"`
	I []byte `json:"i"`
}

var itemIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// modelOK is the model-tag check: non-empty, bounded, printable ASCII (no
// control byte, no space), no placeholder bracket, not URL-shaped.
func modelOK(m string) bool {
	if m == "" || len(m) > maxModelBytes || strings.Contains(m, "://") {
		return false
	}
	for i := 0; i < len(m); i++ {
		c := m[i]
		if c <= 0x20 || c >= 0x7f || c == '<' || c == '>' {
			return false
		}
	}
	return true
}

// checkItem verifies the inner item's shape: a JSON object, type reasoning, id
// within its charset and length. It does not look at any other field.
func checkItem(item []byte) bool {
	var probe struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	}
	trim := bytes.TrimSpace(item)
	if len(trim) == 0 || trim[0] != '{' {
		return false
	}
	if json.Unmarshal(trim, &probe) != nil {
		return false
	}
	return probe.Type == "reasoning" && itemIDRe.MatchString(probe.ID)
}

// Encode returns the encoded seal of item for model. item is the reasoning item
// exactly as the upstream returned it on its output_item.done event.
func Encode(item []byte, model string) (string, error) {
	if !checkItem(item) {
		return "", ErrBadItem
	}
	if !modelOK(model) {
		return "", ErrInvalid
	}
	env, err := json.Marshal(envelope{K: Kind, M: model, I: item})
	if err != nil {
		return "", ErrInvalid
	}
	raw := make([]byte, 0, len(env)+1)
	raw = append(raw, version)
	raw = append(raw, env...)
	enc := Prefix + base64.RawURLEncoding.EncodeToString(raw)
	if len(enc) > MaxEncoded {
		return "", ErrInvalid
	}
	return enc, nil
}

// Seal encodes item for model and wraps it as the neutral stream's opaque value.
func Seal(item []byte, model string) (stream.ReasoningMaterial, error) {
	encoded, err := Encode(item, model)
	if err != nil {
		return stream.ReasoningMaterial{}, err
	}
	return stream.SealedMaterial(encoded), nil
}

// Decode returns the item bytes of an encoded seal, byte for byte as they were
// sealed. It returns ErrModelMismatch for a well-formed seal of another model
// and ErrInvalid for anything else.
func Decode(encoded, model string) ([]byte, error) {
	if len(encoded) > MaxEncoded || !strings.HasPrefix(encoded, Prefix) {
		return nil, ErrInvalid
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(encoded[len(Prefix):])
	if err != nil || len(raw) < 2 || raw[0] != version {
		return nil, ErrInvalid
	}
	body := raw[1:]
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var env envelope
	if dec.Decode(&env) != nil || int(dec.InputOffset()) != len(body) {
		return nil, ErrInvalid // malformed, unknown field, or anything after the object
	}
	if env.K != Kind || !modelOK(env.M) || !checkItem(env.I) {
		return nil, ErrInvalid
	}
	if env.M != model {
		return nil, ErrModelMismatch
	}
	return env.I, nil
}
