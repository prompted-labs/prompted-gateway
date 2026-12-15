package tools

import (
	"errors"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/envelope"
)

// asAPIError extracts an *envelope.APIError from err or fails the test: the
// shared assertion that a tool-pipeline failure is a typed, envelope-renderable
// error rather than an opaque Go error.
func asAPIError(t *testing.T, err error) *envelope.APIError {
	t.Helper()
	if err == nil {
		t.Fatal("expected a typed *envelope.APIError, got nil")
	}
	var apiErr *envelope.APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *envelope.APIError, got %T: %v", err, err)
	}
	return apiErr
}
