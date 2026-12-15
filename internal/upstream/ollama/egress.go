package ollama

import (
	"strings"

	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// EgressFacts are the overlay facts that classify one model.
type EgressFacts struct {
	// Listed: the daemon's /api/tags lists the model (after name normalization).
	Listed bool
	// Remote: the listing carries remote_host or remote_model.
	Remote bool
}

// ClassifyEgress is the egress classification table as a pure function. base is the
// daemon's validated base URL; model is the alias's upstream model; facts come
// from the overlay cache (the zero value is "overlay unknown").
//
// The least local applicable class wins, in the order ollama_cloud,
// ollama_remote_host, unknown, local:
//
//   - a model listed with remote_host or remote_model, or a name ending ":cloud"
//     or "-cloud", is ollama_cloud (a cloud suffix needs no overlay);
//   - a base URL that is not a loopback literal is at least ollama_remote_host;
//   - a model that is not listed, or an overlay that is unknown, is unknown
//     ("may leave this machine");
//   - otherwise local.
func ClassifyEgress(base BaseURL, model string, facts EgressFacts) upstream.Egress {
	if facts.Remote || hasCloudSuffix(model) {
		return upstream.EgressOllamaCloud
	}
	if !base.IsLoopback() {
		return upstream.EgressOllamaRemoteHost
	}
	if !facts.Listed {
		return upstream.EgressUnknown
	}
	return upstream.EgressLocal
}

// hasCloudSuffix reports a ":cloud" or "-cloud" name suffix, compared without
// case folding on the lowered name so "Model:CLOUD" is caught too.
func hasCloudSuffix(model string) bool {
	m := strings.ToLower(model)
	return strings.HasSuffix(m, ":cloud") || strings.HasSuffix(m, "-cloud")
}
