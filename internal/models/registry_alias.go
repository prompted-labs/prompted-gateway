package models

import (
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// arrow is U+2192, the separator in display_name.
const arrow = string(rune(0x2192))

// AliasCapability is one capability item as rendered in /v1/models.
type AliasCapability struct {
	Status string `json:"status"`
	Note   string `json:"note"`
}

// AliasModelInfo is one /v1/models entry for an alias: the
// Anthropic list fields plus the disclosure extensions upstream,
// upstream_model, egress and capabilities. It never carries an account id,
// email, plan or any token-derived field.
type AliasModelInfo struct {
	ID            string `json:"id"`
	Type          string `json:"type"`
	DisplayName   string `json:"display_name"`
	CreatedAt     string `json:"created_at,omitempty"`
	Upstream      string `json:"upstream"`
	UpstreamModel string `json:"upstream_model"`
	Egress        string `json:"egress"`
	// Capabilities is a map[string]AliasCapability keyed by capability item, or
	// nil (omitted) when no capability source was supplied.
	Capabilities any `json:"capabilities,omitempty"`
}

// AliasListResponse is the /v1/models list body for the alias table. The
// envelope fields match ListResponse.
type AliasListResponse struct {
	Data    []AliasModelInfo `json:"data"`
	FirstID *string          `json:"first_id"`
	LastID  *string          `json:"last_id"`
	HasMore bool             `json:"has_more"`
}

// NewAliasList builds the /v1/models body from the table alone. It performs no
// I/O and no upstream call: caps and egress are injected
// functions over static or cached facts. A nil egress yields "unknown" for every
// alias; a nil caps omits capabilities. Native names are accepted by Resolve but
// are not enumerated here.
func NewAliasList(t *Table,
	caps func(upstream.Kind, string) upstream.CapabilitySet,
	egress func(upstream.Kind, string) upstream.Egress,
) AliasListResponse {
	data := make([]AliasModelInfo, 0)
	if t != nil {
		for _, a := range t.Aliases {
			eg := upstream.EgressUnknown
			if egress != nil {
				if v := egress(a.Kind, a.Model); v != "" {
					eg = v
				}
			}
			info := AliasModelInfo{
				ID:            a.Name,
				Type:          "model",
				DisplayName:   a.Name + " " + arrow + " " + a.Kind.String() + ":" + a.Model,
				Upstream:      a.Kind.String(),
				UpstreamModel: a.Model,
				Egress:        string(eg),
			}
			if caps != nil {
				info.Capabilities = capabilityMap(caps(a.Kind, a.Model))
			}
			data = append(data, info)
		}
	}
	resp := AliasListResponse{Data: data}
	if len(data) > 0 {
		first, last := data[0].ID, data[len(data)-1].ID
		resp.FirstID, resp.LastID = &first, &last
	}
	return resp
}

// capabilityMap renders every stated item of cs as item -> {status, note}.
func capabilityMap(cs upstream.CapabilitySet) map[string]AliasCapability {
	out := make(map[string]AliasCapability, len(cs.Items))
	for _, it := range upstream.Items() {
		d := cs.Items[it]
		if d.Status == upstream.StatusUnset {
			continue
		}
		out[string(it)] = AliasCapability{Status: d.Status.String(), Note: d.Note}
	}
	return out
}
