package chatgpt

import (
	"errors"
	"io/fs"
	"strconv"
	"strings"

	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/internal/codexstore"
)

// StartupKind says which startup row a StartupError belongs to.
type StartupKind uint8

const (
	// StartupEnv is a malformed store-location variable: exit 3,
	// reason env_invalid.
	StartupEnv StartupKind = iota + 1
	// StartupStore is a store that fails a check: exit 2,
	// reason chatgpt_store.
	StartupStore
)

// StartupReason is the closed, fixed-text cause of a refused start.
type StartupReason string

// The startup reasons. None carries a value, a path or any part of a credential.
const (
	ReasonEnvNotAbsolute  StartupReason = "env_not_absolute"
	ReasonEnvCharacters   StartupReason = "env_characters"
	ReasonEnvDotDot       StartupReason = "env_dot_dot"
	ReasonEnvWhitespace   StartupReason = "env_whitespace"
	ReasonHomeNotAbsolute StartupReason = "home_not_absolute"
	ReasonMissing         StartupReason = "missing"
	ReasonUnreadable      StartupReason = "unreadable"
	ReasonNotRegular      StartupReason = "not_regular"
	ReasonWrongOwner      StartupReason = "wrong_owner"
	ReasonLooseMode       StartupReason = "loose_mode"
	ReasonTooLarge        StartupReason = "too_large"
	ReasonMalformed       StartupReason = "malformed"
	ReasonNotChatGPTMode  StartupReason = "not_chatgpt_mode"
	ReasonAPIKeyPresent   StartupReason = "api_key_present"
	ReasonNoToken         StartupReason = "no_token"
	ReasonBadExpiry       StartupReason = "bad_expiry"
	ReasonInternal        StartupReason = "internal"
)

// StartupError is the typed refusal of New and ValidateEnv. Its text and its Fix
// are fixed per reason (plus an octal permission mode for ReasonLooseMode), so a
// refusal record built from it can never carry a store value, a path or a token.
type StartupError struct {
	Kind   StartupKind
	Reason StartupReason
	// Mode is the permission bits found, for ReasonLooseMode (zero otherwise).
	Mode fs.FileMode
	// env is the fixed text of the location-variable rule, for StartupEnv.
	env error
}

// Error returns the Fix text.
func (e *StartupError) Error() string { return e.Fix() }

// Unwrap exposes the store package's sentinel for a location-variable refusal.
func (e *StartupError) Unwrap() error { return e.env }

// EnvVar is the variable a StartupEnv refusal is about: the first word of the
// store package's fixed refusal text, which always begins with the variable's
// name. It is "" for any other refusal.
func (e *StartupError) EnvVar() string {
	if e.Kind != StartupEnv || e.env == nil {
		return ""
	}
	if f := strings.Fields(e.env.Error()); len(f) > 0 {
		return f[0]
	}
	return ""
}

// Fix is the fixed fix text for the refusal.
func (e *StartupError) Fix() string {
	switch e.Reason {
	case ReasonEnvNotAbsolute, ReasonEnvCharacters, ReasonEnvDotDot, ReasonEnvWhitespace:
		if e.env != nil {
			return e.env.Error()
		}
	case ReasonHomeNotAbsolute:
		return "the home directory (HOME) must be an absolute path for the ChatGPT login store to be located; set it, or name the store directory explicitly"
	case ReasonMissing:
		return "no ChatGPT login file was found where the Codex CLI keeps it; run codex login with ChatGPT, or check cli_auth_credentials_store"
	case ReasonUnreadable:
		return "the ChatGPT login file could not be read; check that this user owns it and can read it"
	case ReasonNotRegular:
		return "the ChatGPT login file is not a regular file; run codex login with ChatGPT to recreate it"
	case ReasonWrongOwner:
		return "the ChatGPT login file is not owned by the user running the gateway; run the gateway as the user who ran codex login"
	case ReasonLooseMode:
		return "the ChatGPT login file permission mode is " + strconv.FormatUint(uint64(e.Mode.Perm()), 8) + "; run chmod 600 on it"
	case ReasonTooLarge:
		return "the ChatGPT login file is larger than 1 MiB; run codex login with ChatGPT to recreate it"
	case ReasonMalformed:
		return "the ChatGPT login file is not in the expected shape; run codex login with ChatGPT to recreate it"
	case ReasonNotChatGPTMode:
		return "the Codex CLI is in API-key mode, or the login file has no auth_mode; run codex login with ChatGPT"
	case ReasonAPIKeyPresent:
		return "the ChatGPT login file holds an API key; run codex login with ChatGPT so the file is in ChatGPT mode"
	case ReasonNoToken:
		return "the ChatGPT login file has no access token; run codex login with ChatGPT"
	case ReasonBadExpiry:
		return "the ChatGPT login file's token has no readable expiry; run codex login with ChatGPT to recreate it"
	}
	return "the ChatGPT login store could not be used; see the gateway documentation"
}

// ValidateEnv applies the store-location variable rules to the process
// environment. A failure is a *StartupError of kind StartupEnv. The error never
// carries the value.
func ValidateEnv() error {
	err := codexstore.ValidateEnv()
	if err == nil {
		return nil
	}
	return startupError(err)
}

// startupError maps a store package error to a StartupError.
func startupError(err error) *StartupError {
	envReasons := []struct {
		target error
		reason StartupReason
	}{
		{codexstore.ErrEnvNotAbsolute, ReasonEnvNotAbsolute},
		{codexstore.ErrEnvCharacters, ReasonEnvCharacters},
		{codexstore.ErrEnvDotDot, ReasonEnvDotDot},
		{codexstore.ErrEnvWhitespace, ReasonEnvWhitespace},
	}
	for _, e := range envReasons {
		if errors.Is(err, e.target) {
			return &StartupError{Kind: StartupEnv, Reason: e.reason, env: e.target}
		}
	}
	var se *codexstore.StoreError
	if errors.As(err, &se) {
		out := &StartupError{Kind: StartupStore, Reason: storeReason(se.Reason())}
		if se.Reason() == codexstore.ReasonLooseMode {
			out.Mode = se.Mode()
		}
		return out
	}
	return &StartupError{Kind: StartupStore, Reason: ReasonInternal}
}

func storeReason(r codexstore.Reason) StartupReason {
	switch r {
	case codexstore.ReasonMissing:
		return ReasonMissing
	case codexstore.ReasonUnreadable:
		return ReasonUnreadable
	case codexstore.ReasonNotRegular:
		return ReasonNotRegular
	case codexstore.ReasonWrongOwner:
		return ReasonWrongOwner
	case codexstore.ReasonLooseMode:
		return ReasonLooseMode
	case codexstore.ReasonTooLarge:
		return ReasonTooLarge
	case codexstore.ReasonMalformed:
		return ReasonMalformed
	case codexstore.ReasonNotChatGPTMode:
		return ReasonNotChatGPTMode
	case codexstore.ReasonAPIKeyPresent:
		return ReasonAPIKeyPresent
	case codexstore.ReasonNoToken:
		return ReasonNoToken
	case codexstore.ReasonBadExpiry:
		return ReasonBadExpiry
	}
	return ReasonInternal
}
