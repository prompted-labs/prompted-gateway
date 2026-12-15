package upstream

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/envelope"
	"github.com/prompted-labs/prompted-gateway/internal/stream"
)

func TestKindClosedEnum(t *testing.T) {
	for _, k := range Kinds() {
		got, ok := ParseKind(k.String())
		if !ok || got != k {
			t.Fatalf("round trip of %v failed", k)
		}
	}
	if len(Kinds()) != 2 {
		t.Fatalf("Kind must stay a closed two-value enum, got %v", Kinds())
	}
	for _, bad := range []string{"", "Ollama", "chatgpt2", "ollama/", "openai"} {
		if _, ok := ParseKind(bad); ok {
			t.Errorf("ParseKind(%q) accepted", bad)
		}
	}
	if KindInvalid.String() != "" {
		t.Fatal("KindInvalid must have no spelling")
	}
}

// Every client message is a table entry, and constructing an
// error can only yield table text.
func TestMessageTableClosed(t *testing.T) {
	rows := MessageRows()
	if len(rows) == 0 {
		t.Fatal("empty table")
	}
	for _, r := range rows {
		args := make([]string, r.Args)
		for i := range args {
			args[i] = "ARG"
		}
		e := NewError(r.ID, args...)
		if e.Class == ClassInternal {
			t.Errorf("%s built an internal error", r.ID)
		}
		if e.Type != r.Type || e.Status != r.Status || e.Class != r.Class || e.NoRetry != r.NoRetry {
			t.Errorf("%s: error does not carry its row", r.ID)
		}
		if r.Args == 0 && e.Msg != r.Text {
			t.Errorf("%s: message differs from row text", r.ID)
		}
		if r.Text == "" || strings.Contains(e.Msg, "%!") {
			t.Errorf("%s: bad text %q", r.ID, e.Msg)
		}
	}
	// A wrong id or argument count never leaks a Go string.
	for _, e := range []*Error{NewError("nope"), NewError(MsgOllamaUnreachable), NewError(MsgOllama4xx, "x")} {
		if e.Msg != "internal error" || e.Class != ClassInternal {
			t.Errorf("misuse produced %+v", e)
		}
	}
}

// The 10 client-auth sentences: status, type, class, exact text shape and no-retry.
func TestAuthSentencesPinned(t *testing.T) {
	ids := []MessageID{MsgAuthMissing, MsgAuthUnrecognized, MsgAuthMode2Disabled, MsgAuthMode2Origin, MsgAuthMode2ProxyHdr, MsgAuthMode2Host,
		MsgForbidPeer, MsgForbidHostPort, MsgForbidBatchPeer, MsgForbidBatchHostPort}
	for _, id := range ids {
		e := NewError(id)
		wantStatus, wantType, wantClass := http.StatusUnauthorized, envelope.ErrorAuthentication, ClassClientAuth
		if strings.HasPrefix(string(id), "forbid") {
			wantStatus, wantType, wantClass = http.StatusForbidden, envelope.ErrorPermission, ClassRouteForbidden
		}
		if e.Status != wantStatus || e.Type != wantType || e.Class != wantClass || !e.NoRetry {
			t.Errorf("%s: %+v", id, e)
		}
		if len(e.Msg) > 300 || !strings.HasSuffix(e.Msg, ".") || strings.Contains(e.Msg, ". ") {
			t.Errorf("%s: not one sentence of at most 300 bytes: %q", id, e.Msg)
		}
		for i := 0; i < len(e.Msg); i++ {
			if e.Msg[i] > 0x7e || e.Msg[i] < 0x20 {
				t.Errorf("%s: non-ASCII byte in message", id)
				break
			}
		}
	}
}

// The relay's two fixed messages are copies of table rows.
func TestStreamFixedMessagesMatchTable(t *testing.T) {
	if NewError(MsgUpstreamProtocol).Msg != stream.ProtocolMessage {
		t.Fatal("stream.ProtocolMessage drifted from the closed table")
	}
	if NewError(MsgUpstreamTruncated).Msg != stream.TruncatedMessage {
		t.Fatal("stream.TruncatedMessage drifted from the closed table")
	}
}

func TestErrorRendersThroughSharedEnvelope(t *testing.T) {
	e := NewError(MsgOllamaUnreachable, "127.0.0.1:11434")
	var te stream.TypedError = e
	if te.ErrorClass() != "upstream_unreachable" {
		t.Fatal("class")
	}
	body := envelope.StreamErrorEnvelope(e)
	var obj envelope.ErrorObject
	if err := json.Unmarshal(body, &obj); err != nil {
		t.Fatal(err)
	}
	if obj.Error.Type != "api_error" || obj.Error.Message != e.Msg {
		t.Fatalf("envelope body = %s", body)
	}
	if !strings.Contains(e.Msg, "127.0.0.1:11434") || !strings.Contains(e.Msg, "GATEWAY_OLLAMA_BASE_URL") {
		t.Fatalf("message = %q", e.Msg)
	}
}

func TestWriteHTTPStatusAndHeaders(t *testing.T) {
	rec := httptest.NewRecorder()
	rec.Header().Set("Request-Id", "req_1")
	WriteHTTP(rec, NewError(MsgOllamaTimeout, "h:1"))
	if rec.Code != 504 || rec.Header().Get("x-should-retry") != "" {
		t.Fatalf("code=%d headers=%v", rec.Code, rec.Header())
	}
	var obj envelope.ErrorObject
	if err := json.Unmarshal(rec.Body.Bytes(), &obj); err != nil || obj.RequestID != "req_1" {
		t.Fatalf("body=%s err=%v", rec.Body.String(), err)
	}
	rec = httptest.NewRecorder()
	WriteHTTP(rec, NewError(MsgAuthMissing).WithRetryAfter(12))
	if rec.Code != 401 || rec.Header().Get("x-should-retry") != "false" || rec.Header().Get("retry-after") != "12" {
		t.Fatalf("code=%d headers=%v", rec.Code, rec.Header())
	}
}

func TestSafeCode(t *testing.T) {
	good := []string{"max_output_tokens", "a", "x.y-z_9"}
	bad := []string{"", "Upper", "has space", strings.Repeat("a", 65), "semi;colon", "msg: text"}
	for _, g := range good {
		if SafeCode(g) != g {
			t.Errorf("SafeCode(%q) rejected", g)
		}
	}
	for _, b := range bad {
		if SafeCode(b) != "" {
			t.Errorf("SafeCode(%q) accepted", b)
		}
	}
	if NewError(MsgOllamaProtocol).WithCode("pause turn!").Code != "" {
		t.Fatal("unsafe code stored")
	}
}

func TestCapabilitySetMissing(t *testing.T) {
	var c CapabilitySet
	if len(c.Missing()) != len(Items()) {
		t.Fatal("an empty set must report every item missing")
	}
	c.Items = map[Item]Disposition{ItemCountTokens: {Status: StatusDegrade}}
	if len(c.Missing()) != len(Items())-1 {
		t.Fatal("Missing did not drop the stated item")
	}
}
