package codexstore_test

import (
	"reflect"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/internal/codexstore"
)

// At the type level: no exported method of the package's types returns a
// string-like or byte-like value except the fixed-text methods. The AST gate in
// internal/gates covers functions and the whole package source; this covers what
// reflection can see, with the exact allowlist.
func TestNoCredentialAccessor(t *testing.T) {
	allowed := map[string]bool{
		"Error": true, "String": true, "GoString": true, "ErrorClass": true,
		"Path": true, "MarshalJSON": true, "MarshalText": true, "Reason": true,
	}
	types := []reflect.Type{
		reflect.TypeOf(codexstore.Secret{}),
		reflect.TypeOf(&codexstore.Secret{}),
		reflect.TypeOf(&codexstore.Store{}),
		reflect.TypeOf(&codexstore.StoreError{}),
		reflect.TypeOf(codexstore.RealClock{}),
	}
	for _, typ := range types {
		for i := 0; i < typ.NumMethod(); i++ {
			m := typ.Method(i)
			for j := 0; j < m.Type.NumOut(); j++ {
				out := m.Type.Out(j)
				if stringLike(out) && !allowed[m.Name] {
					t.Errorf("%s.%s returns %s", typ, m.Name, out)
				}
			}
		}
	}
	if reflect.TypeOf(codexstore.Secret{}).Comparable() {
		t.Error("Secret must not be comparable: an accidental == would be a defect")
	}
}

func stringLike(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.String, reflect.Interface:
		return t != reflect.TypeOf((*error)(nil)).Elem()
	case reflect.Slice, reflect.Array:
		return t.Elem().Kind() == reflect.Uint8
	}
	return false
}
