package models

import (
	"fmt"
	"strings"

	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// This file, load.go, resolve.go and registry_alias.go are the alias-table
// routing surface.

// Limits of the alias file and its names.
const (
	// MaxFileBytes is the largest alias file the loader reads (1 MiB).
	MaxFileBytes = 1 << 20
	// MaxNameBytes is the longest model or alias name (printable ASCII).
	MaxNameBytes = 128
	// maxUpstreamModelBytes bounds an alias's upstream model value; the value
	// is interpolated into client messages and logs, so it is kept short.
	maxUpstreamModelBytes = 256
)

// Alias is one row of the alias table: a client-visible name served on one
// (upstream kind, upstream model) pair.
type Alias struct {
	Name  string
	Kind  upstream.Kind
	Model string
}

// Table is a parsed and validated alias table. It is immutable after
// construction: build one with Load, Parse or NewTable, never by hand.
type Table struct {
	// Path is the file the table was loaded from ("" for NewTable).
	Path string
	// Aliases are the alias rows in file order. Callers must not modify it.
	Aliases []Alias

	native map[upstream.Kind]bool
	index  map[string]int
}

// NewTable validates and builds a table from typed values (the same rules as
// the file loader). It is the constructor for tests and for callers that
// already hold parsed values.
func NewTable(path string, native []upstream.Kind, aliases []Alias) (*Table, error) {
	nat := make(map[upstream.Kind]bool, len(native))
	for i, k := range native {
		if k == upstream.KindInvalid || k.String() == "" {
			return nil, newRuleError(path, fmt.Sprintf("native[%d] is not a known upstream kind", i),
				"use only "+allowedKinds())
		}
		if nat[k] {
			return nil, newRuleError(path, fmt.Sprintf("native[%d] repeats %q", i, k.String()),
				"list each upstream kind once")
		}
		nat[k] = true
	}
	rows := make([]Alias, len(aliases))
	copy(rows, aliases)
	for i, a := range rows {
		if a.Kind == upstream.KindInvalid || a.Kind.String() == "" {
			return nil, newRuleError(path, fmt.Sprintf("aliases[%d].upstream is not a known upstream kind", i),
				"use only "+allowedKinds())
		}
	}
	if le := validateRows(path, rows); le != nil {
		return nil, le
	}
	if len(rows) == 0 && len(nat) == 0 {
		return nil, noRoutesError(path)
	}
	return buildTable(path, nat, rows), nil
}

func buildTable(path string, nat map[upstream.Kind]bool, rows []Alias) *Table {
	idx := make(map[string]int, len(rows))
	for i, a := range rows {
		idx[a.Name] = i
	}
	return &Table{Path: path, Aliases: rows, native: nat, index: idx}
}

// Lookup returns the alias whose name equals name byte for byte.
func (t *Table) Lookup(name string) (Alias, bool) {
	if t == nil {
		return Alias{}, false
	}
	i, ok := t.index[name]
	if !ok {
		return Alias{}, false
	}
	return t.Aliases[i], true
}

// NativeEnabled reports whether the explicit <kind>/<model> form is accepted
// for kind.
func (t *Table) NativeEnabled(kind upstream.Kind) bool {
	if t == nil {
		return false
	}
	return t.native[kind]
}

// NativeKinds lists the kinds whose native names are accepted, in the stable
// order of upstream.Kinds.
func (t *Table) NativeKinds() []upstream.Kind {
	var out []upstream.Kind
	if t == nil {
		return out
	}
	for _, k := range upstream.Kinds() {
		if t.native[k] {
			out = append(out, k)
		}
	}
	return out
}

// EnabledKinds lists the kinds the process must set up: a kind is enabled iff
// an alias targets it or it is in native. The order is the stable
// order of upstream.Kinds.
func (t *Table) EnabledKinds() []upstream.Kind {
	var out []upstream.Kind
	if t == nil {
		return out
	}
	for _, k := range upstream.Kinds() {
		on := t.native[k]
		if !on {
			for _, a := range t.Aliases {
				if a.Kind == k {
					on = true
					break
				}
			}
		}
		if on {
			out = append(out, k)
		}
	}
	return out
}

// allowedKinds renders the known kinds for messages: "ollama, chatgpt".
func allowedKinds() string {
	ks := upstream.Kinds()
	parts := make([]string, len(ks))
	for i, k := range ks {
		parts[i] = k.String()
	}
	return strings.Join(parts, ", ")
}

// splitNative splits a name of the native form <known kind>/<non-empty model>.
func splitNative(name string) (kind upstream.Kind, model string, ok bool) {
	k, m, found := strings.Cut(name, "/")
	if !found || m == "" {
		return upstream.KindInvalid, "", false
	}
	kind, known := upstream.ParseKind(k)
	if !known {
		return upstream.KindInvalid, "", false
	}
	return kind, m, true
}

// printableASCII reports whether every byte of s is in 0x21-0x7E.
func printableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7E {
			return false
		}
	}
	return true
}
