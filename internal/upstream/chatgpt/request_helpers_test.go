package chatgpt_test

import "github.com/prompted-labs/prompted-gateway/internal/upstream"

// basicRequest is the smallest request the translator accepts: one user text
// turn for a stand-in upstream model.
func basicRequest() *upstream.Request {
	return &upstream.Request{
		Route:     upstream.Route{Model: "gpt-stub"},
		MaxTokens: 16,
		Messages: []upstream.Message{{
			Role:    upstream.RoleUser,
			Content: []upstream.Block{{Type: upstream.BlockText, Text: "hello"}},
		}},
	}
}
