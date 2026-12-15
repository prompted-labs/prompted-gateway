// Package upstream owns the upstream-neutral seam of the gateway: the Upstream
// interface, the closed set of kinds (Ollama, ChatGPT), the canonical Request
// every adapter projects from, the capability set, the typed error and the closed
// message table. It is the single seam through which all upstream inference
// traffic flows. It imports no adapter; adapters live in subpackages
// (upstream/ollama, upstream/chatgpt) and the front door sees them only through
// this package's types.
package upstream
