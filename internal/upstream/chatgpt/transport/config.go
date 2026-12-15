package transport

import (
	"errors"
	"net/http"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/stream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream/chatgpt/internal/codexstore"
)

// The pinned target. Both are constants: no environment variable,
// configuration field or alias entry can change them at run time. The
// authorizer (codexstore) pins the same host independently, so a slip here is
// refused there.
const (
	baseURL      = "https://chatgpt.com/backend-api/codex"
	responsesURL = baseURL + "/responses"
)

// Default timers and size caps. The connect timeout is real time (the
// dialer's); the other three timers run on the injected stream.Clock.
const (
	defaultConnectTimeout    = 10 * time.Second
	defaultFirstEventTimeout = 120 * time.Second
	defaultIdleTimeout       = 300 * time.Second
	defaultTotalTimeout      = 30 * time.Minute

	defaultMaxLineBytes   = 1 << 20   // SSE line: 1 MiB
	defaultMaxEventBytes  = 4 << 20   // SSE event: 4 MiB
	defaultMaxStreamBytes = 256 << 20 // total upstream stream bytes: 256 MiB

	// errorBodyLimit bounds how much of a non-success body is read. Only three
	// structured fields come out of it.
	errorBodyLimit = 64 << 10
)

// Config configures a Transport. Every zero field takes its default.
type Config struct {
	// Store is the Codex login store reader and authorizer. Required.
	Store *codexstore.Store
	// Version is the gateway version for User-Agent: prompted-gateway/<version>.
	// Empty means "dev".
	Version string
	// Clock drives the first-event, idle and total timers. Nil means
	// stream.RealClock. The connect timeout is real time (the dialer's).
	Clock stream.Clock

	ConnectTimeout    time.Duration // default 10 s, real time
	FirstEventTimeout time.Duration // default 120 s
	IdleTimeout       time.Duration // default 300 s, on raw body bytes
	TotalTimeout      time.Duration // default 30 min

	MaxLineBytes   int   // default 1 MiB
	MaxEventBytes  int   // default 4 MiB
	MaxStreamBytes int64 // default 256 MiB

	// TestRoundTripper is the test seam. When non-nil it replaces the
	// connection layer: requests still carry the pinned URL and still pass the
	// authorizer on every attempt, but are delivered to this round tripper,
	// which is how a handler-chain test points the pinned authorizer at a local
	// stub. Production leaves it nil. Non-test code may set it only in the one
	// form RunTransportSeamGate accepts; the gate fails any other assignment or
	// reference.
	TestRoundTripper http.RoundTripper
}

// withDefaults returns cfg with every unset field filled in, or an error for a
// value that cannot be used.
func (cfg Config) withDefaults() (Config, error) {
	if cfg.Store == nil {
		return cfg, errors.New("chatgpt transport: a login store is required")
	}
	if cfg.Version == "" {
		cfg.Version = "dev"
	}
	for _, r := range cfg.Version {
		if r < 0x21 || r > 0x7e {
			return cfg, errors.New("chatgpt transport: version must be printable ASCII without spaces")
		}
	}
	if cfg.Clock == nil {
		cfg.Clock = stream.RealClock
	}
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = defaultConnectTimeout
	}
	if cfg.FirstEventTimeout <= 0 {
		cfg.FirstEventTimeout = defaultFirstEventTimeout
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = defaultIdleTimeout
	}
	if cfg.TotalTimeout <= 0 {
		cfg.TotalTimeout = defaultTotalTimeout
	}
	if cfg.MaxLineBytes <= 0 {
		cfg.MaxLineBytes = defaultMaxLineBytes
	}
	if cfg.MaxEventBytes <= 0 {
		cfg.MaxEventBytes = defaultMaxEventBytes
	}
	if cfg.MaxStreamBytes <= 0 {
		cfg.MaxStreamBytes = defaultMaxStreamBytes
	}
	return cfg, nil
}
