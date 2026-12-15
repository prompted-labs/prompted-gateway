package codexstore

import (
	"errors"
	"io/fs"
)

// Reason says why a store was refused or is unusable. The set is closed and each
// value is a fixed token: no reason, and no error text built from one, carries a
// path, a value from the file, or any part of a credential.
type Reason string

// The reasons. All but ReasonExpired belong to the store_invalid class.
const (
	ReasonMissing        Reason = "missing"          // no file at the resolved location
	ReasonUnreadable     Reason = "unreadable"       // open or read failed for another reason
	ReasonNotRegular     Reason = "not_regular"      // the opened descriptor is not a regular file
	ReasonWrongOwner     Reason = "wrong_owner"      // not owned by the current user (or owner unknown)
	ReasonLooseMode      Reason = "loose_mode"       // a group or other permission bit is set
	ReasonTooLarge       Reason = "too_large"        // more than 1 MiB
	ReasonMalformed      Reason = "malformed"        // not the JSON shape, or a field unusable as a header value
	ReasonNotChatGPTMode Reason = "not_chatgpt_mode" // auth_mode absent or not "chatgpt"
	ReasonAPIKeyPresent  Reason = "api_key_present"  // the store carries a non-empty API key field
	ReasonNoToken        Reason = "no_token"         // the access token is empty
	ReasonBadExpiry      Reason = "bad_expiry"       // the token has no readable exp claim
	ReasonExpired        Reason = "expired"          // the expired case: expired, or rejected after the re-read rule
)

// ErrStoreInvalid is matched by errors.Is for every StoreError whose reason is
// not ReasonExpired (error_class store_invalid).
var ErrStoreInvalid = errors.New("codex login store is invalid")

// ErrStoreExpired is matched by errors.Is for the expired case (error_class
// store_expired): the login is expired, or the upstream rejected it and the
// re-read rule found nothing new.
var ErrStoreExpired = errors.New("codex login is expired")

// ErrHostNotPinned is returned by the authorizer when a request does not meet
// the pin. Its text names no URL and no value.
var ErrHostNotPinned = errors.New("request is not for the pinned upstream")

// StoreError is the typed refusal. Its text is fixed per reason.
type StoreError struct {
	reason Reason
	mode   fs.FileMode // set for ReasonLooseMode: the permission bits found
}

var reasonText = map[Reason]string{
	ReasonMissing:        "codex login store not found",
	ReasonUnreadable:     "codex login store could not be read",
	ReasonNotRegular:     "codex login store is not a regular file",
	ReasonWrongOwner:     "codex login store is not owned by the current user",
	ReasonLooseMode:      "codex login store permissions are too open",
	ReasonTooLarge:       "codex login store is larger than 1 MiB",
	ReasonMalformed:      "codex login store is not in the expected shape",
	ReasonNotChatGPTMode: "codex login store is not in ChatGPT login mode",
	ReasonAPIKeyPresent:  "codex login store holds an API key",
	ReasonNoToken:        "codex login store has no access token",
	ReasonBadExpiry:      "codex login store token has no readable expiry",
	ReasonExpired:        "codex login is expired",
}

func newStoreError(r Reason) *StoreError { return &StoreError{reason: r} }

// Error returns the fixed text for the reason.
func (e *StoreError) Error() string { return reasonText[e.reason] }

// Reason returns the refusal reason.
func (e *StoreError) Reason() Reason { return e.reason }

// Mode returns the permission bits found, for ReasonLooseMode (zero otherwise),
// so the caller's message can name them.
func (e *StoreError) Mode() fs.FileMode { return e.mode }

// ErrorClass returns the closed error_class value for the reason.
func (e *StoreError) ErrorClass() string {
	if e.reason == ReasonExpired {
		return "store_expired"
	}
	return "store_invalid"
}

// Is makes errors.Is match the two class sentinels, and fs.ErrNotExist for a
// missing store.
func (e *StoreError) Is(target error) bool {
	switch target {
	case ErrStoreExpired:
		return e.reason == ReasonExpired
	case ErrStoreInvalid:
		return e.reason != ReasonExpired
	case fs.ErrNotExist:
		return e.reason == ReasonMissing
	}
	return false
}

// errExpired is the one expired-store error value.
var errExpired error = newStoreError(ReasonExpired)
