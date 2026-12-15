package auth

import (
	"reflect"
	"strings"
	"testing"
)

func key(n int) string { return strings.Repeat("k", n) }

func TestListenHostIsLoopback(t *testing.T) {
	loop := []string{"127.0.0.1:8080", "127.9.9.9:1", "[::1]:8080", "[::ffff:127.0.0.1]:80"}
	for _, a := range loop {
		if !ListenHostIsLoopback(a) {
			t.Errorf("%q must be loopback", a)
		}
	}
	non := []string{":8080", "0.0.0.0:8080", "[::]:8080", "localhost:8080", "example.test:80",
		"192.168.1.5:80", "8080", "", "[::1%lo]:8080"}
	for _, a := range non {
		if ListenHostIsLoopback(a) {
			t.Errorf("%q must not count as loopback", a)
		}
	}
}

// TestEvaluateExposureCases covers the opt-in, short-key and keyless rules plus
// the loopback cases (mode and inventory values).
func TestEvaluateExposureCases(t *testing.T) {
	good := key(32)
	cases := []struct {
		name   string
		in     ExposureInput
		refuse ExposureRule
		mode2  bool
		off    Mode2OffReason
		warn   bool
		modes  []string
		keyEnv string
	}{
		{name: "loopback no keys", in: ExposureInput{ListenAddr: "127.0.0.1:8080"}, mode2: true, off: Mode2OffNone, modes: []string{"mode2"}},
		{name: "loopback with a short key (rule 5c does not apply)", in: ExposureInput{ListenAddr: "127.0.0.1:8080", Keys: []string{"short"}}, mode2: true, off: Mode2OffNone, modes: []string{"api_key", "mode2"}},
		{name: "opt-in without key, loopback", in: ExposureInput{ListenAddr: "127.0.0.1:8080", OptIn: true}, refuse: RuleOptInWithoutKey, keyEnv: "GATEWAY_ALLOW_NONLOOPBACK"},
		{name: "opt-in without key, all interfaces", in: ExposureInput{ListenAddr: ":8080", OptIn: true}, refuse: RuleOptInWithoutKey, keyEnv: "GATEWAY_ALLOW_NONLOOPBACK"},
		{name: "one short key among good ones", in: ExposureInput{ListenAddr: "0.0.0.0:8080", Keys: []string{good, key(31), good}}, refuse: RuleShortKey, keyEnv: "GATEWAY_API_KEYS"},
		{name: "short key of exactly 31", in: ExposureInput{ListenAddr: ":8080", Keys: []string{key(31)}}, refuse: RuleShortKey, keyEnv: "GATEWAY_API_KEYS"},
		{name: "short key with opt-in", in: ExposureInput{ListenAddr: ":8080", Keys: []string{key(31)}, OptIn: true}, refuse: RuleShortKey, keyEnv: "GATEWAY_API_KEYS"},
		{name: "keyless non-loopback", in: ExposureInput{ListenAddr: "0.0.0.0:8080"}, mode2: true, off: Mode2OffNone, warn: true, modes: []string{"mode2"}},
		{name: "keys non-loopback, no opt-in", in: ExposureInput{ListenAddr: ":8080", Keys: []string{good}}, off: Mode2OffNonLoopbackWithKeys, modes: []string{"api_key"}},
		{name: "opt-in with keys, non-loopback", in: ExposureInput{ListenAddr: ":8080", Keys: []string{good}, OptIn: true}, off: Mode2OffOptIn, modes: []string{"api_key"}},
		{name: "opt-in with keys, loopback", in: ExposureInput{ListenAddr: "127.0.0.1:8080", Keys: []string{good}, OptIn: true}, off: Mode2OffOptIn, modes: []string{"api_key"}},
		{name: "loopback with keys keeps both modes", in: ExposureInput{ListenAddr: "[::1]:8080", Keys: []string{good}}, mode2: true, off: Mode2OffNone, modes: []string{"api_key", "mode2"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ex, ref := EvaluateExposure(c.in)
			if c.refuse != "" {
				if ref == nil || ref.Rule != c.refuse || ref.EnvVar != c.keyEnv || ref.Fix == "" {
					t.Fatalf("refusal = %+v, want rule %q env %q", ref, c.refuse, c.keyEnv)
				}
				for _, k := range c.in.Keys {
					if strings.Contains(ref.Error(), k) {
						t.Error("a refusal must never carry a key value")
					}
				}
				return
			}
			if ref != nil {
				t.Fatalf("unexpected refusal %+v", ref)
			}
			if ex.Mode2Enabled != c.mode2 || ex.Mode2OffReason != c.off || ex.Warn != c.warn {
				t.Errorf("exposure = %+v, want mode2=%v off=%s warn=%v", ex, c.mode2, c.off, c.warn)
			}
			if got := ex.AuthModesAccepted(); !reflect.DeepEqual(got, c.modes) {
				t.Errorf("auth_modes_accepted = %v, want %v", got, c.modes)
			}
			if len(ex.AuthModesAccepted()) == 0 {
				t.Error("auth_modes_accepted must never be empty on a start")
			}
		})
	}
}

func TestParseAPIKeys(t *testing.T) {
	if got := ParseAPIKeys(","); len(got) != 0 {
		t.Errorf("a value of a lone comma yields no key, got %v", got)
	}
	if got := ParseAPIKeys(" a , ,b "); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Errorf("got %v", got)
	}
}

func TestKeysFromEnvIsTheOnlyKeyRead(t *testing.T) {
	t.Setenv(EnvAPIKeys, "alpha, beta")
	if got := KeysFromEnv(); !reflect.DeepEqual(got, []string{"alpha", "beta"}) {
		t.Errorf("KeysFromEnv = %v", got)
	}
	g := NewGateFromEnv()
	if len(g.apiKeys) != 2 {
		t.Errorf("NewGateFromEnv parsed %d keys, want 2", len(g.apiKeys))
	}
}

// TestEvaluateExposureChatGPTRule: with ChatGPT enabled, a non-loopback bind is
// refused (chatgpt_nonloopback) unless there is at least one key and the opt-in;
// the opt-in and short-key rules are evaluated first; a loopback bind and an
// Ollama-only table are not affected.
func TestEvaluateExposureChatGPTRule(t *testing.T) {
	long := strings.Repeat("k", MinNonLoopbackKeyLen)
	cases := []struct {
		name string
		in   ExposureInput
		rule ExposureRule // "" = start
	}{
		{"loopback", ExposureInput{ListenAddr: "127.0.0.1:8080", ChatGPTEnabled: true}, ""},
		{"all interfaces, no key", ExposureInput{ListenAddr: "0.0.0.0:8080", ChatGPTEnabled: true}, RuleChatGPTNonLoopback},
		{"empty host", ExposureInput{ListenAddr: ":8080", ChatGPTEnabled: true}, RuleChatGPTNonLoopback},
		{"localhost name", ExposureInput{ListenAddr: "localhost:8080", ChatGPTEnabled: true}, RuleChatGPTNonLoopback},
		{"key, no opt-in", ExposureInput{ListenAddr: ":8080", Keys: []string{long}, ChatGPTEnabled: true}, RuleChatGPTNonLoopback},
		{"key and opt-in", ExposureInput{ListenAddr: ":8080", Keys: []string{long}, OptIn: true, ChatGPTEnabled: true}, ""},
		{"opt-in without key is refused first", ExposureInput{ListenAddr: ":8080", OptIn: true, ChatGPTEnabled: true}, RuleOptInWithoutKey},
		{"short key is refused before the ChatGPT rule", ExposureInput{ListenAddr: ":8080", Keys: []string{"short"}, OptIn: true, ChatGPTEnabled: true}, RuleShortKey},
		{"ollama only, all interfaces", ExposureInput{ListenAddr: ":8080"}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, ref := EvaluateExposure(c.in)
			switch {
			case c.rule == "" && ref != nil:
				t.Fatalf("refused: %+v", ref)
			case c.rule != "" && (ref == nil || ref.Rule != c.rule):
				t.Fatalf("refusal = %+v, want rule %s", ref, c.rule)
			}
		})
	}
}

// TestEvaluateExposureShortKeyBeforeChatGPTRule pins the documented order
// (opt-in, short key, then the ChatGPT rule). The input is one both rules would
// refuse: a non-loopback bind with a ChatGPT-backed alias, a key under the
// minimum length and no opt-in (short key; ChatGPT rule: a key without the
// opt-in). The reason reported must be the key-length one, so the operator is
// told to fix the key first. The older "short key is refused before the ChatGPT
// rule" case carries the opt-in, which the ChatGPT rule accepts, so it cannot
// tell the two orders apart.
func TestEvaluateExposureShortKeyBeforeChatGPTRule(t *testing.T) {
	in := ExposureInput{ListenAddr: ":8080", Keys: []string{"short"}, ChatGPTEnabled: true}

	// Control: the same input with a long key reaches the ChatGPT rule and is refused there,
	// so the case below really is one that both rules would refuse.
	long := in
	long.Keys = []string{strings.Repeat("k", MinNonLoopbackKeyLen)}
	if _, ref := EvaluateExposure(long); ref == nil || ref.Rule != RuleChatGPTNonLoopback {
		t.Fatalf("control: refusal = %+v, want rule %s", ref, RuleChatGPTNonLoopback)
	}

	_, ref := EvaluateExposure(in)
	if ref == nil {
		t.Fatal("an input that the short-key and ChatGPT rules both refuse was accepted")
	}
	if ref.Rule != RuleShortKey {
		t.Fatalf("refusal rule = %s, want %s (the short-key rule is evaluated before the ChatGPT rule)", ref.Rule, RuleShortKey)
	}
}
