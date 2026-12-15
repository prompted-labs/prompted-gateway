package codexstore

import (
	"crypto/subtle"
	"fmt"
	"io"
	"log/slog"
)

// redactedText is what every rendering of a Secret says. It starts with "<", so
// no scan reads it as a value, and it is the same text the redactor
// writes for a redacted attribute.
const redactedText = "<redacted>"

// Secret holds one credential string (the access token or the account id). It
// is the only way either leaves the file reader, and it has no accessor: the
// value is reachable only by code in this package, which hands it to the
// authorizer.
//
// Every rendering is the redacted text: String, GoString, Format (so every fmt
// verb, including %v, %+v, %#v, %s, %q, %x and %d), LogValue (slog), and
// MarshalJSON and MarshalText (encoding/json and anything built on it). A panic
// with a Secret as its value prints through String. The value sits behind a
// closure, so even a Secret copied into an unexported field of a struct that
// fmt prints field by field (where fmt cannot call methods, and where a bad verb
// such as %s on a struct prints the pointee) shows a function address, never the
// characters.
//
// A Secret is not comparable (it holds a function), so an accidental == or a use
// as a map key does not compile; the package compares through equal.
//
// No zeroization is claimed: Go strings are immutable.
type Secret struct{ get func() string }

func newSecret(v string) Secret { return Secret{get: func() string { return v }} }

// IsSet reports whether the Secret holds a non-empty value. It is the one
// question callers may ask of it.
func (s Secret) IsSet() bool { return s.value() != "" }

// String implements fmt.Stringer.
func (Secret) String() string { return redactedText }

// GoString implements fmt.GoStringer.
func (Secret) GoString() string { return redactedText }

// Format implements fmt.Formatter, so no verb can reach the value.
func (Secret) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, redactedText) }

// LogValue implements slog.LogValuer.
func (Secret) LogValue() slog.Value { return slog.StringValue(redactedText) }

// MarshalJSON implements json.Marshaler.
func (Secret) MarshalJSON() ([]byte, error) { return []byte(`"` + redactedText + `"`), nil }

// MarshalText implements encoding.TextMarshaler.
func (Secret) MarshalText() ([]byte, error) { return []byte(redactedText), nil }

// value is the package-private read of the held string.
func (s Secret) value() string {
	if s.get == nil {
		return ""
	}
	return s.get()
}

// equal compares two Secrets without branching on where they differ.
func (s Secret) equal(o Secret) bool {
	return subtle.ConstantTimeCompare([]byte(s.value()), []byte(o.value())) == 1
}
