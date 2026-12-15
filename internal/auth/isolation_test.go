package auth

import (
	"reflect"
	"strings"
	"testing"
)

// The client-token isolation proof against the real handler chain and the real
// adapters lives in cmd/gateway, where the chain is assembled:
// TestOllamaClientTokenIsolation. This file keeps the
// type-level half: the auth Result cannot carry the credential downstream.

// TestResultCarriesNoCredential guards, at the type level, that the auth Result
// exposes no field carrying a credential value. If someone later adds a token
// field to Result, this fails — the isolation guarantee is enforced by the
// Result type not being able to carry the client secret downstream.
func TestResultCarriesNoCredential(t *testing.T) {
	g := NewGate(nil)
	res, _ := g.Authenticate(reqWith(map[string]string{"Authorization": "Bearer " + synthOAuthTok}))
	if !res.Authenticated {
		t.Fatal("precondition: Mode-2 token should authenticate")
	}
	v := reflect.ValueOf(res)
	for i := 0; i < v.NumField(); i++ {
		f := v.Field(i)
		if f.Kind() == reflect.String && strings.Contains(f.String(), synthOAuthTok) {
			t.Fatalf("Result.%s carries the client credential value", v.Type().Field(i).Name)
		}
	}
}
