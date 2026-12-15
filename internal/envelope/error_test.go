package envelope

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/stream"
)

// decodeErr unmarshals a response body into an ErrorObject and fails on error.
func decodeErr(t *testing.T, body []byte) ErrorObject {
	t.Helper()
	var got ErrorObject
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("body is not a valid JSON error object: %v (body=%s)", err, body)
	}
	return got
}

// TestWriteError_TaxonomyStatusAndShape asserts every taxonomy type funnels to
// its correct HTTP status and a spec-valid Anthropic error object.
func TestWriteError_TaxonomyStatusAndShape(t *testing.T) {
	cases := []struct {
		typ    ErrorType
		status int
	}{
		{ErrorInvalidRequest, 400},
		{ErrorAuthentication, 401},
		{ErrorPermission, 403},
		{ErrorNotFound, 404},
		{ErrorRequestTooLarge, 413},
		{ErrorRateLimit, 429},
		{ErrorAPI, 500},
		{ErrorOverloaded, 529},
	}
	for _, c := range cases {
		t.Run(string(c.typ), func(t *testing.T) {
			rec := httptest.NewRecorder()
			WriteError(rec, c.typ, "boom")

			if rec.Code != c.status {
				t.Errorf("status = %d, want %d", rec.Code, c.status)
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", ct)
			}
			got := decodeErr(t, rec.Body.Bytes())
			if got.Type != "error" {
				t.Errorf("top-level type = %q, want error", got.Type)
			}
			if got.Error.Type != string(c.typ) {
				t.Errorf("error.type = %q, want %q", got.Error.Type, c.typ)
			}
			if got.Error.Message != "boom" {
				t.Errorf("error.message = %q, want boom", got.Error.Message)
			}
		})
	}
}

// TestWriteError_RequestIDEchoesHeader is the regression test for request-id echoing: when the
// ResponseWriter already carries a Request-Id header (as server.withCommon sets on
// every response before the handler chain runs), the error body must echo that id
// in its request_id field — and when no such header is present, request_id must
// stay omitted (omitempty), preserving the pre-fix shape exactly.
func TestWriteError_RequestIDEchoesHeader(t *testing.T) {
	t.Run("header present -> body request_id echoes it", func(t *testing.T) {
		const reqID = "req_0123456789abcdef0123456789abcdef"
		rec := httptest.NewRecorder()
		rec.Header().Set("Request-Id", reqID)

		WriteError(rec, ErrorAuthentication, "invalid x-api-key")

		got := decodeErr(t, rec.Body.Bytes())
		if got.RequestID != reqID {
			t.Errorf("body request_id = %q, want %q (must echo the Request-Id header)", got.RequestID, reqID)
		}
		// The header itself is untouched and still equals the body value.
		if h := rec.Header().Get("Request-Id"); h != got.RequestID {
			t.Errorf("header Request-Id = %q, body request_id = %q; want equal", h, got.RequestID)
		}
	})

	t.Run("canonicalization: lowercase header key still echoed", func(t *testing.T) {
		const reqID = "req_ffffffffffffffffffffffffffffffff"
		rec := httptest.NewRecorder()
		// http.Header.Set/Get canonicalize, so a lowercase set is read back the same.
		rec.Header().Set("request-id", reqID)

		WriteError(rec, ErrorAPI, "boom")

		if got := decodeErr(t, rec.Body.Bytes()); got.RequestID != reqID {
			t.Errorf("body request_id = %q, want %q", got.RequestID, reqID)
		}
	})

	t.Run("no header -> request_id omitted (omitempty, no regression)", func(t *testing.T) {
		rec := httptest.NewRecorder()
		WriteError(rec, ErrorInvalidRequest, "bad")

		// Struct-level: empty.
		if got := decodeErr(t, rec.Body.Bytes()); got.RequestID != "" {
			t.Errorf("body request_id = %q, want empty", got.RequestID)
		}
		// Wire-level: the field must be entirely absent (omitempty), not present-and-empty.
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatalf("body not JSON: %v", err)
		}
		if _, present := raw["request_id"]; present {
			t.Error(`request_id must be omitted when no Request-Id header is set (omitempty)`)
		}
	})
}

// TestValidationErrorIsAnthropicEnvelope is the regression test for validation
// failures: a request-validation failure MUST emit a valid Anthropic
// invalid_request_error envelope, never a framework or Go default
// JSON shape. It asserts the taxonomy type, the Anthropic-correct 400 status,
// and that the body is a real error object (type:"error" with a nested error object).
func TestValidationErrorIsAnthropicEnvelope(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteValidationError(rec, "max_tokens: field required")

	if rec.Code != 400 {
		t.Fatalf("status = %d, want 400 (invalid_request_error), not a naive 422", rec.Code)
	}

	// Guard against a Go/framework default shape leaking (e.g. {"error":"..."} or
	// {"message":"..."}): the body must be the Anthropic envelope exactly.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("body not JSON: %v", err)
	}
	if _, ok := raw["type"]; !ok {
		t.Error(`body missing top-level "type" — likely a framework default shape`)
	}
	if _, ok := raw["error"]; !ok {
		t.Error(`body missing nested "error" object — likely a framework default shape`)
	}

	got := decodeErr(t, rec.Body.Bytes())
	if got.Type != "error" {
		t.Errorf("top-level type = %q, want error", got.Type)
	}
	if got.Error.Type != string(ErrorInvalidRequest) {
		t.Errorf("error.type = %q, want invalid_request_error", got.Error.Type)
	}
	if got.Error.Message != "max_tokens: field required" {
		t.Errorf("validation message not preserved verbatim: %q", got.Error.Message)
	}
}

// TestMessagePreservedVerbatim asserts the underlying error wording is never
// re-worded or re-wrapped — Claude Code's retry logic matches on exact wording.
func TestMessagePreservedVerbatim(t *testing.T) {
	const msg = `Overloaded: please retry after 3s (code=529, "special" chars & unicode ✓)`
	rec := httptest.NewRecorder()
	WriteError(rec, ErrorOverloaded, msg)
	got := decodeErr(t, rec.Body.Bytes())
	if got.Error.Message != msg {
		t.Errorf("message altered:\n got  = %q\n want = %q", got.Error.Message, msg)
	}
}

// TestErrorType_HTTPStatus covers the status map directly, including the
// conservative default (unknown type must never map to a 2xx).
func TestErrorType_HTTPStatus(t *testing.T) {
	if got := ErrorType("totally_unknown").HTTPStatus(); got != 500 {
		t.Errorf("unknown type status = %d, want 500 (fail-safe)", got)
	}
}

// TestClassify covers the message-preserving classification funnel across the
// error kinds the streaming seam and HTTP paths encounter.
func TestClassify(t *testing.T) {
	t.Run("api_error typed", func(t *testing.T) {
		typ, msg := Classify(NewAPIError(ErrorRateLimit, "slow down"))
		if typ != ErrorRateLimit || msg != "slow down" {
			t.Errorf("got (%q,%q), want (rate_limit_error, slow down)", typ, msg)
		}
	})
	t.Run("upstream with valid taxonomy type preserved", func(t *testing.T) {
		typ, msg := Classify(&stream.UpstreamError{Type: "overloaded_error", Message: "upstream is busy"})
		if typ != ErrorOverloaded || msg != "upstream is busy" {
			t.Errorf("got (%q,%q), want (overloaded_error, upstream is busy)", typ, msg)
		}
	})
	t.Run("upstream with non-taxonomy type normalized to api_error, message verbatim", func(t *testing.T) {
		typ, msg := Classify(&stream.UpstreamError{Type: "ThrottlingException", Message: "rate exceeded"})
		if typ != ErrorAPI {
			t.Errorf("type = %q, want api_error (non-taxonomy upstream type normalized)", typ)
		}
		if msg != "rate exceeded" {
			t.Errorf("message = %q, want verbatim upstream message", msg)
		}
	})
	t.Run("plain error falls back to api_error with verbatim message", func(t *testing.T) {
		typ, msg := Classify(errors.New("disk on fire"))
		if typ != ErrorAPI || msg != "disk on fire" {
			t.Errorf("got (%q,%q), want (api_error, disk on fire)", typ, msg)
		}
	})
	t.Run("nil cause", func(t *testing.T) {
		typ, _ := Classify(nil)
		if typ != ErrorAPI {
			t.Errorf("nil cause type = %q, want api_error", typ)
		}
	})
}

// TestStreamErrorEnvelope_SeamSignature asserts the adapter satisfies the
// ErrorEnvelopeFunc seam signature exactly (compile-time), so composition can
// wire it via stream.WithRelayErrorEnvelope without an adapter shim.
func TestStreamErrorEnvelope_SeamSignature(t *testing.T) {
	var _ stream.ErrorEnvelopeFunc = StreamErrorEnvelope

	// And it must be accepted by the real option constructor.
	_ = stream.WithRelayErrorEnvelope(StreamErrorEnvelope)
}

// TestStreamErrorEnvelope_SameEnvelope asserts a mid-stream error renders the
// same shared envelope as the HTTP path: a valid Anthropic error object with the
// verbatim upstream message.
func TestStreamErrorEnvelope_SameEnvelope(t *testing.T) {
	ue := &stream.UpstreamError{Type: "overloaded_error", Message: "Overloaded"}
	body := StreamErrorEnvelope(ue)
	if len(body) == 0 {
		t.Fatal("StreamErrorEnvelope returned empty body")
	}
	got := decodeErr(t, body)
	if got.Type != "error" {
		t.Errorf("top-level type = %q, want error", got.Type)
	}
	if got.Error.Type != string(ErrorOverloaded) {
		t.Errorf("error.type = %q, want overloaded_error", got.Error.Type)
	}
	if got.Error.Message != "Overloaded" {
		t.Errorf("error.message = %q, want verbatim Overloaded", got.Error.Message)
	}

	// The stream body must be byte-identical to the HTTP object body for the same
	// cause — the whole point of a single shared envelope.
	httpBody, err := json.Marshal(NewError(Classify(ue)))
	if err != nil {
		t.Fatalf("marshal http body: %v", err)
	}
	if string(body) != string(httpBody) {
		t.Errorf("stream body != http body for same cause:\n stream = %s\n http   = %s", body, httpBody)
	}
}

// TestStreamErrorEnvelope_NeverNil guards the never-silent-close contract: even a
// nil cause yields a non-empty, spec-shaped body.
func TestStreamErrorEnvelope_NeverNil(t *testing.T) {
	body := StreamErrorEnvelope(nil)
	if len(body) == 0 {
		t.Fatal("body is empty for nil cause")
	}
	got := decodeErr(t, body)
	if got.Type != "error" || got.Error.Type != string(ErrorAPI) {
		t.Errorf("nil cause envelope = %+v, want error/api_error", got)
	}
}
