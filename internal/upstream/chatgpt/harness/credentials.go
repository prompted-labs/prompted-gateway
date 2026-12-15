package harness

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/internal/codexstore"
)

// probeURL is an address inside the pinned target, so the store's authorizer
// accepts the request. The request is never sent: LoadCredentials hands
// the authorizer a send function that returns an empty response, and this
// package holds no HTTP client at all.
const probeURL = "https://chatgpt.com/backend-api/codex/harness-credential-probe"

// ErrNoCredential is returned when the store's authorizer stamped nothing.
var ErrNoCredential = errors.New("harness: the store gave no credential")

// LoadCredentials obtains the live token and account id in process and
// registers them for the verbatim scan. codexstore exports no accessor, by
// design, so the harness uses the one door that exists: it asks the
// store to run a request through its authorizer, with a send function that
// keeps the stamped header values and answers with an empty 200. Nothing leaves
// the process, nothing is printed, and no header is named here: every value on
// the stamped request is a credential value, and is registered whole. A value
// with a scheme prefix is registered a second time without it.
//
// The call counts as no upstream request. It can fail the way Do fails: an
// expired store yields the store's own error.
func (h *Harness) LoadCredentials(ctx context.Context, st *codexstore.Store) error {
	var values []string
	build := func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, probeURL, http.NoBody)
	}
	send := func(req *http.Request) (*http.Response, error) {
		for _, vs := range req.Header {
			values = append(values, vs...)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	resp, err := st.Do(ctx, build, send)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if len(values) == 0 {
		return ErrNoCredential
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, v := range values {
		if scheme, rest, ok := strings.Cut(v, " "); ok && scheme != "" && rest != "" {
			h.addLocked(kindToken, v)
			h.addLocked(kindToken, rest)
			continue
		}
		h.addLocked(kindAccount, v)
	}
	return nil
}
