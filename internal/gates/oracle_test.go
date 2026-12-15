package gates

import (
	"errors"
	"strings"
	"testing"
)

// sse builds an SSE stream from data payloads, one event per payload, so line
// numbers in a violation are predictable: payload i is on line 3*i+2 (event line
// first, data line second, then a blank), counting from one.
func oracleSSE(payloads ...string) []byte {
	var sb strings.Builder
	for _, p := range payloads {
		sb.WriteString("event: x\ndata: " + p + "\n\n")
	}
	return []byte(sb.String())
}

func oracleThinkStart(i int) string {
	return `{"type":"content_block_start","index":` + oracleItoa(i) + `,"content_block":{"type":"` + oThinking + `","` + oThinking + `":""}}`
}

func oracleThinkDelta(i int, text string) string {
	return `{"type":"content_block_delta","index":` + oracleItoa(i) + `,"delta":{"type":"` + oThinkingDelta + `","` + oThinking + `":` + oracleJSONString(text) + `}}`
}

func oracleTextDelta(i int, text string) string {
	return `{"type":"content_block_delta","index":` + oracleItoa(i) + `,"delta":{"type":"text_delta","text":` + oracleJSONString(text) + `}}`
}

func oracleJSONString(s string) string {
	var sb strings.Builder
	sb.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			sb.WriteString(`\"`)
		case '\\':
			sb.WriteString(`\\`)
		case '\n':
			sb.WriteString(`\n`)
		default:
			sb.WriteRune(r)
		}
	}
	sb.WriteByte('"')
	return sb.String()
}

func oracleItoa(i int) string { return string(rune('0' + i)) }

var oracleRaw = oracleSSE(
	`{"type":"message_start","message":{"id":"m","content":[]}}`,
	oracleThinkStart(0),
	oracleThinkDelta(0, "alpha beta"),
	oracleThinkDelta(0, ` "quoted" gamma`),
	`{"type":"content_block_stop","index":0}`,
	`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
	oracleTextDelta(1, "ANSWERTEXT"),
)

func oracleCase(name string, out []byte) OracleCase {
	return OracleCase{Name: name, Raw: oracleRaw, ReasoningKeys: []string{oThinking}, Out: out}
}

func TestOracle_GenuineThinkingPasses(t *testing.T) {
	out := oracleSSE(
		oracleThinkStart(0),
		oracleThinkDelta(0, "alpha beta"),
		oracleThinkDelta(0, ` "quoted" gamma`),
		`{"type":"content_block_stop","index":0}`,
	)
	if vs := CheckOracle(oracleCase("genuine", out)); len(vs) != 0 {
		t.Fatalf("unexpected violations: %v", vs)
	}
	// Nothing emitted (thinking hidden) is a pass: hiding is never fabrication.
	if vs := CheckOracle(oracleCase("hidden", oracleSSE(oracleTextDelta(1, "ANSWERTEXT")))); len(vs) != 0 {
		t.Fatalf("hidden thinking flagged: %v", vs)
	}
	// The JSON message form.
	msg := []byte(`{"content":[{"type":"` + oThinking + `","` + oThinking + `":"alpha beta"},{"type":"text","text":"ANSWERTEXT"}]}`)
	if vs := CheckOracle(oracleCase("json", msg)); len(vs) != 0 {
		t.Fatalf("json message flagged: %v", vs)
	}
}

// TestOracle_PlantedFailuresNameCaseAndLine is the oracle negative control: each
// planted fabrication fails, and the violation names the case and the output
// line.
func TestOracle_PlantedFailuresNameCaseAndLine(t *testing.T) {
	for _, tc := range []struct {
		name     string
		out      []byte
		wantLine int
		wantIn   string
	}{
		{"synthesized text", oracleSSE(oracleThinkStart(0), oracleThinkDelta(0, "SYNTH-NEVER-SENT")), 5, "not in any upstream reasoning field"},
		{"answer text placed in a thinking block", oracleSSE(oracleThinkStart(0), oracleThinkDelta(0, "ANSWERTEXT")), 5, "not in any upstream reasoning field"},
		{"each delta real but order forged", oracleSSE(oracleThinkStart(0), oracleThinkDelta(0, "gamma"), oracleThinkDelta(0, "alpha")), 5, "whole text is not one run"},
		{"json message with invented thinking", []byte(`{"content":[{"type":"` + oThinking + `","` + oThinking + `":"invented"}]}`), 1, "not in any upstream reasoning field"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vs := CheckOracle(oracleCase(tc.name, tc.out))
			if len(vs) == 0 {
				t.Fatal("a fabricated thinking path passed the oracle")
			}
			v := vs[0]
			if v.Case != tc.name || v.Line != tc.wantLine || !strings.Contains(v.Detail, tc.wantIn) {
				t.Errorf("violation = %v, want case %q line %d containing %q", v, tc.name, tc.wantLine, tc.wantIn)
			}
		})
	}
}

func TestOracle_Seals(t *testing.T) {
	sealOut := oracleSSE(
		`{"type":"content_block_start","index":0,"content_block":{"type":"`+oThinking+`","`+oThinking+`":"","`+oSignature+`":"SEAL-1"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"`+oSignatureDlt+`","`+oSignature+`":"SEAL-2"}}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"`+oRedacted+`","data":"SEAL-3"}}`,
	)
	// No SealCheck: an upstream with no seals; each of the three is a violation.
	vs := CheckOracle(oracleCase("no seals", sealOut))
	if len(vs) != 3 || vs[0].Line != 2 || vs[1].Line != 5 || vs[2].Line != 8 {
		t.Fatalf("violations = %v", vs)
	}
	// A SealCheck that accepts only SEAL-1 and SEAL-3.
	c := oracleCase("checked", sealOut)
	c.SealCheck = func(seal string, _ []byte) error {
		if seal == "SEAL-2" {
			return errors.New("decodes to bytes the upstream never sent")
		}
		return nil
	}
	vs = CheckOracle(c)
	if len(vs) != 1 || vs[0].Line != 5 || !strings.Contains(vs[0].Detail, "never sent") {
		t.Fatalf("violations = %v", vs)
	}
}

// TestOracle_RawEscapesAreUnescaped: the raw bytes carry unicode and quote
// escapes; the match is on the decoded value.
func TestOracle_RawEscapesAreUnescaped(t *testing.T) {
	raw := oracleSSE(`{"type":"content_block_delta","index":0,"delta":{"type":"` + oThinkingDelta + `","` + oThinking + `":"café \"x\"\n"}}`)
	out := oracleSSE(oracleThinkDelta(0, "café \"x\"\n"))
	c := OracleCase{Name: "esc", Raw: raw, ReasoningKeys: []string{oThinking}, Out: out}
	if vs := CheckOracle(c); len(vs) != 0 {
		t.Fatalf("escaped raw not matched: %v", vs)
	}
}

func TestOracle_GarbageOutputIsNotAVacuousPass(t *testing.T) {
	vs := CheckOracle(oracleCase("garbage", []byte("not a stream at all")))
	if len(vs) != 1 || !strings.Contains(vs[0].Detail, "neither an SSE stream nor a JSON message") {
		t.Fatalf("violations = %v", vs)
	}
}
