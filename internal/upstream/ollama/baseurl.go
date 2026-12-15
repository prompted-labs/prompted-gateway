package ollama

import (
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"
)

// DefaultBaseURL is the base URL used when none is configured.
const DefaultBaseURL = "http://127.0.0.1:11434"

// messagesPath is the exact request path. There is never a trailing slash: the
// daemon answers /v1/messages/ with a 307 and redirects are refused.
const messagesPath = "/v1/messages"

// BaseURL is a validated Ollama base URL. The zero value is "unset"; New
// replaces it with the default. Construct one only through ParseBaseURL.
//
// What cmd needs from it: ParseBaseURL(os.Getenv("GATEWAY_OLLAMA_BASE_URL")) at
// startup (an error is a startup exit 3), HostPort for startup lines and logs
// (the only form of the address that is ever echoed), and String for the dial
// only.
type BaseURL struct {
	scheme string // "http" or "https"
	host   string // hostname without brackets
	port   string // always set
	path   string // "" or "/seg", never a trailing slash
}

// Errors from ParseBaseURL are plain Go errors for cmd's exit-3 path. Each names
// the violated rule and never echoes any part of the input (a base URL with
// userinfo carries a secret).
var (
	errBaseInvalid  = errors.New("ollama base URL is not a valid URL")
	errBaseScheme   = errors.New("ollama base URL scheme must be http or https")
	errBaseHost     = errors.New("ollama base URL must include a host")
	errBasePort     = errors.New("ollama base URL port must be a number from 1 to 65535")
	errBaseUserinfo = errors.New("ollama base URL must not contain userinfo")
	errBaseQuery    = errors.New("ollama base URL must not contain a query")
	errBaseFragment = errors.New("ollama base URL must not contain a fragment")
)

// ParseBaseURL validates raw. The empty string (after trimming spaces) yields
// DefaultBaseURL; the environment read is cmd's job, not this package's.
//
// Scheme must be http or https with a host. Userinfo, query and fragment are
// refused. A non-empty base path is kept without its trailing slash.
func ParseBaseURL(raw string) (BaseURL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = DefaultBaseURL
	}
	// A '?' or '#' anywhere is refused even when url.Parse would drop an empty
	// query or fragment ("http://h/?" has ForceQuery, "http://h/#" has none).
	if strings.ContainsRune(raw, '?') {
		return BaseURL{}, errBaseQuery
	}
	if strings.ContainsRune(raw, '#') {
		return BaseURL{}, errBaseFragment
	}
	u, err := url.Parse(raw)
	if err != nil {
		return BaseURL{}, errBaseInvalid
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return BaseURL{}, errBaseScheme
	}
	if u.Opaque != "" {
		return BaseURL{}, errBaseInvalid
	}
	if u.User != nil {
		return BaseURL{}, errBaseUserinfo
	}
	host := u.Hostname()
	if host == "" {
		return BaseURL{}, errBaseHost
	}
	port := u.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	} else if n, perr := strconv.Atoi(port); perr != nil || n < 1 || n > 65535 {
		return BaseURL{}, errBasePort
	}
	path := strings.TrimRight(u.EscapedPath(), "/")
	return BaseURL{scheme: scheme, host: host, port: port, path: path}, nil
}

// IsZero reports whether b is the unset zero value.
func (b BaseURL) IsZero() bool { return b.host == "" }

// Host returns the hostname without brackets or port.
func (b BaseURL) Host() string { return b.host }

// HostPort returns host:port, the only form of the address echoed in client
// messages and logs. A port the base URL omitted is filled with the scheme's
// default.
func (b BaseURL) HostPort() string {
	if b.IsZero() {
		return ""
	}
	return net.JoinHostPort(b.host, b.port)
}

// String returns the base URL with no trailing slash. It is for the dial only;
// it is never echoed in a message or log (use HostPort).
func (b BaseURL) String() string {
	if b.IsZero() {
		return ""
	}
	return b.scheme + "://" + b.HostPort() + b.path
}

// MessagesURL returns the request URL: the base plus /v1/messages exactly, with
// no trailing slash.
func (b BaseURL) MessagesURL() string { return b.String() + messagesPath }

// IsLoopback reports whether the daemon is on this host: the name localhost or a
// loopback IP literal. Any other host (including host.docker.internal) is a
// remote host for egress classification.
func (b BaseURL) IsLoopback() bool {
	if b.IsZero() {
		return false
	}
	if strings.EqualFold(b.host, "localhost") {
		return true
	}
	ip := net.ParseIP(b.host)
	return ip != nil && ip.IsLoopback()
}

// apiURL returns the base plus path (path starts with "/"), for the native
// /api/tags and /api/ps reads. It is for the dial only, like String.
func (b BaseURL) apiURL(path string) string { return b.String() + path }
