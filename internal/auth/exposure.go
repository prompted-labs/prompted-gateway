package auth

import (
	"net"
	"net/netip"
	"os"
	"strings"
)

// This file is the startup exposure policy. It is pure: it takes the listen address, the parsed keys
// and the opt-in, and returns what the process must do. The command package
// calls it before any credential work or bind, so a refusal binds nothing.

// MinNonLoopbackKeyLen is the shortest key accepted on a non-loopback bind
// (the short-key rule). It applies to every parsed key, not to at least one.
const MinNonLoopbackKeyLen = 32

// Mode2OffReason says why Mode 2 is disabled; it is the `mode2_off_reason`
// inventory value.
type Mode2OffReason string

// The three `mode2_off_reason` values.
const (
	Mode2OffNone                Mode2OffReason = "none"
	Mode2OffOptIn               Mode2OffReason = "opt_in"
	Mode2OffNonLoopbackWithKeys Mode2OffReason = "nonloopback_with_keys"
)

// ExposureRule is the `exposure_rule` field of a `startup_refused` record with
// reason=exposure.
type ExposureRule string

// The exposure rules a start can be refused with. The first three
// are decided by EvaluateExposure; RuleBindMismatch is decided after the bind by
// the command package and is named here so the enum lives in one place.
const (
	RuleOptInWithoutKey    ExposureRule = "optin_without_key"
	RuleShortKey           ExposureRule = "short_key"
	RuleChatGPTNonLoopback ExposureRule = "chatgpt_nonloopback"
	RuleBindMismatch       ExposureRule = "bind_mismatch"
)

// ExposureInput is what the policy needs.
type ExposureInput struct {
	// ListenAddr is GATEWAY_ADDR after defaulting, in host:port form.
	ListenAddr string
	// Keys are the parsed Mode 1 keys (trimmed, blanks dropped).
	Keys []string
	// OptIn is true when GATEWAY_ALLOW_NONLOOPBACK is exactly "1".
	OptIn bool
	// ChatGPTEnabled is true when the alias table enables the ChatGPT upstream
	// (an alias row or a native entry). The ChatGPT rule then requires a loopback bind or
	// both a key and the opt-in.
	ChatGPTEnabled bool
}

// Exposure is the result of a successful evaluation.
type Exposure struct {
	// Loopback reports whether the listen host is a loopback IP literal.
	Loopback bool
	// Mode2Enabled is false when Mode 2 is disabled (keys on a non-loopback bind, or the opt-in).
	Mode2Enabled bool
	// Mode2OffReason is Mode2OffNone while Mode 2 is enabled.
	Mode2OffReason Mode2OffReason
	// Warn is true for a keyless non-loopback start that must log the
	// fixed exposure warning.
	Warn bool
	// KeyCount is the number of parsed keys.
	KeyCount int
}

// ExposureRefusal is the error returned for a refused start. Its text names the
// rule and the fix and never a value.
type ExposureRefusal struct {
	Rule ExposureRule
	// EnvVar is the environment variable concerned.
	EnvVar string
	// Fix is the fixed fix text.
	Fix string
}

func (e *ExposureRefusal) Error() string {
	return "exposure refused (" + string(e.Rule) + "): " + e.Fix
}

// envAllowNonLoopback names the opt-in variable in refusal text. The variable
// itself is parsed (strictly) and read by the command package.
const envAllowNonLoopback = "GATEWAY_ALLOW_NONLOOPBACK"

// ListenHostIsLoopback reports whether the host part of addr is a loopback IP
// literal. An empty host, "0.0.0.0", "localhost", any other name, a zoned
// address and an unparsable address all count as non-loopback (fail closed).
func ListenHostIsLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	a, err := netip.ParseAddr(host)
	if err != nil || a.Zone() != "" {
		return false
	}
	return a.Unmap().IsLoopback()
}

// AuthModesAccepted returns the `auth_modes_accepted` inventory value: "api_key"
// when at least one key is parsed, and "mode2" when Mode 2 is enabled. It is
// never empty for an Exposure that EvaluateExposure returned: the opt-in without
// a key is refused.
func (e Exposure) AuthModesAccepted() []string {
	var out []string
	if e.KeyCount > 0 {
		out = append(out, "api_key")
	}
	if e.Mode2Enabled {
		out = append(out, "mode2")
	}
	return out
}

// GateOptions returns the gate options that realize the exposure result:
// WithMode2Disabled when Mode 2 is off, nothing otherwise. The command package
// passes them to NewGate, so the gate and the startup inventory read one value.
func (e Exposure) GateOptions() []GateOption {
	if e.Mode2Enabled {
		return nil
	}
	return []GateOption{WithMode2Disabled(e.Mode2OffReason)}
}

// EvaluateExposure applies the exposure rules in a fixed order: opt-in without a
// key, then short key, then the ChatGPT rule. On a refusal it returns a non-nil
// *ExposureRefusal.
//
//	opt-in with no parsed key                           refuse (optin_without_key)
//	non-loopback bind, any parsed key under 32 chars    refuse (short_key)
//	ChatGPT enabled, non-loopback, not (key and opt-in) refuse (chatgpt_nonloopback)
//	non-loopback bind, no keys, no opt-in               start, Warn
//	non-loopback bind, keys, no opt-in                  start, Mode 2 off (nonloopback_with_keys)
//	opt-in and keys                                     start, Mode 2 off (opt_in)
//
// On a loopback bind with keys and no opt-in both modes stay on, and the key
// length rule does not apply (it preserves today's behaviour).
func EvaluateExposure(in ExposureInput) (Exposure, *ExposureRefusal) {
	loop := ListenHostIsLoopback(in.ListenAddr)
	ex := Exposure{
		Loopback:       loop,
		Mode2Enabled:   true,
		Mode2OffReason: Mode2OffNone,
		KeyCount:       len(in.Keys),
	}
	if in.OptIn && len(in.Keys) == 0 {
		return ex, &ExposureRefusal{
			Rule:   RuleOptInWithoutKey,
			EnvVar: envAllowNonLoopback,
			Fix:    envAllowNonLoopback + "=1 needs at least one key in " + EnvAPIKeys + "; set a key or unset the opt-in",
		}
	}
	if !loop {
		for _, k := range in.Keys {
			if len(k) < MinNonLoopbackKeyLen {
				return ex, &ExposureRefusal{
					Rule:   RuleShortKey,
					EnvVar: EnvAPIKeys,
					Fix:    "every key in " + EnvAPIKeys + " must be at least 32 characters when the listen address is not loopback",
				}
			}
		}
	}
	// The ChatGPT login is served only to callers who can be told apart
	// from the network, so a non-loopback bind needs a key AND the opt-in.
	// This is decided before any store access (the store is the caller's next
	// step), so a refusal here has touched no credential file.
	if in.ChatGPTEnabled && !loop && !(len(in.Keys) > 0 && in.OptIn) {
		return ex, &ExposureRefusal{
			Rule:   RuleChatGPTNonLoopback,
			EnvVar: "GATEWAY_ADDR",
			Fix:    "a ChatGPT-backed alias needs a loopback GATEWAY_ADDR, or at least one key in " + EnvAPIKeys + " together with " + envAllowNonLoopback + "=1",
		}
	}
	switch {
	case in.OptIn:
		ex.Mode2Enabled, ex.Mode2OffReason = false, Mode2OffOptIn
	case !loop && len(in.Keys) > 0:
		ex.Mode2Enabled, ex.Mode2OffReason = false, Mode2OffNonLoopbackWithKeys
	case !loop:
		ex.Warn = true
	}
	return ex, nil
}

// ParseAPIKeys splits a comma-separated key list: each entry is trimmed and
// blanks are dropped, so a value of "," yields no key.
func ParseAPIKeys(v string) []string {
	var out []string
	for _, k := range strings.Split(v, ",") {
		if k = strings.TrimSpace(k); k != "" {
			out = append(out, k)
		}
	}
	return out
}

// KeysFromEnv returns the keys configured in GATEWAY_API_KEYS. It is the single
// read of that variable.
func KeysFromEnv() []string { return ParseAPIKeys(os.Getenv(EnvAPIKeys)) }
