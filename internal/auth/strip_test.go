package auth

import (
	"net/http"
	"reflect"
	"testing"
)

// TestStripClientCredentials pins the single post-classification strip: it
// removes Authorization and x-api-key whatever their values, touches nothing
// else, tolerates a nil header, and keeps its delete-only signature.
func TestStripClientCredentials(t *testing.T) {
	// The signature is part of the contract: a change (a return value, a name
	// parameter) fails to compile here.
	var fn func(http.Header) = StripClientCredentials
	_ = fn

	t.Run("single values", func(t *testing.T) {
		h := http.Header{}
		h.Set("Authorization", "one")
		h.Set("x-api-key", "two")
		StripClientCredentials(h)
		if len(h) != 0 {
			t.Errorf("header after strip = %v, want empty", h)
		}
	})

	t.Run("multiple values", func(t *testing.T) {
		h := http.Header{}
		h.Add("Authorization", "one")
		h.Add("Authorization", "two")
		h.Add("x-api-key", "three")
		h.Add("x-api-key", "four")
		StripClientCredentials(h)
		if got := h.Values("Authorization"); len(got) != 0 {
			t.Errorf("Authorization values after strip = %v", got)
		}
		if got := h.Values("x-api-key"); len(got) != 0 {
			t.Errorf("x-api-key values after strip = %v", got)
		}
	})

	t.Run("only one of the two present", func(t *testing.T) {
		h := http.Header{}
		h.Set("x-api-key", "two")
		StripClientCredentials(h)
		if len(h) != 0 {
			t.Errorf("header after strip = %v, want empty", h)
		}
	})

	t.Run("other headers untouched", func(t *testing.T) {
		h := http.Header{}
		h.Set("Authorization", "one")
		h.Set("x-api-key", "two")
		h.Set("Content-Type", "application/json")
		h.Add("Cookie", "keep=me")
		h.Add("Cookie", "and=me")
		h.Set("X-Request-Id", "req-1")
		h.Set("Authorization-Extra", "longer-name")
		want := http.Header{}
		want.Set("Content-Type", "application/json")
		want.Add("Cookie", "keep=me")
		want.Add("Cookie", "and=me")
		want.Set("X-Request-Id", "req-1")
		want.Set("Authorization-Extra", "longer-name")
		StripClientCredentials(h)
		if !reflect.DeepEqual(h, want) {
			t.Errorf("header after strip = %v, want %v", h, want)
		}
	})

	t.Run("nil header does not panic", func(t *testing.T) {
		var h http.Header
		StripClientCredentials(h)
		if h != nil {
			t.Errorf("nil header became %v", h)
		}
	})
}
