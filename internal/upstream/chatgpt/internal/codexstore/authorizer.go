package codexstore

import (
	"net/http"
	"strings"
)

const (
	pinnedScheme     = "https"
	pinnedHost       = "chatgpt.com"
	pinnedPathPrefix = "/backend-api/codex/"
)

// checkPinned is the host pin. It looks at nothing but the request's target and
// its header map, and it runs before any header is set. A request passes only if
// all of these hold:
//
//   - URL present, scheme https, host exactly the pinned host (no port, no
//     userinfo, no case change), no opaque form;
//   - the Host field is empty or the pinned host (a caller cannot override it);
//   - the path starts with the pinned prefix and has no ".." segment;
//   - the header map holds neither credential header already (the request is
//     built from scratch, so a pre-set value is a defect, not input).
//
// The error is the fixed ErrHostNotPinned: no URL, no value.
func checkPinned(req *http.Request) error {
	u := req.URL
	if u == nil || u.Scheme != pinnedScheme || u.Host != pinnedHost || u.User != nil || u.Opaque != "" {
		return ErrHostNotPinned
	}
	if req.Host != "" && req.Host != pinnedHost {
		return ErrHostNotPinned
	}
	if !strings.HasPrefix(u.Path, pinnedPathPrefix) {
		return ErrHostNotPinned
	}
	for _, el := range strings.Split(u.Path, "/") {
		if el == ".." {
			return ErrHostNotPinned
		}
	}
	if holdsCredentialHeader(req.Header) {
		return ErrHostNotPinned
	}
	return nil
}

// holdsCredentialHeader reports whether h already carries either header the
// authorizer sets, under any spelling of the key. The two names are taken from a
// scratch header the authorizer fills the same way it fills a request, so the
// names are written once, as the first argument of Set (nothing else in this
// package may name them).
func holdsCredentialHeader(h http.Header) bool {
	probe, value := http.Header{}, "-"
	probe.Set("Authorization", value)
	probe.Set("ChatGPT-Account-ID", value)
	for k := range h {
		if _, ok := probe[http.CanonicalHeaderKey(k)]; ok {
			return true
		}
	}
	return false
}
