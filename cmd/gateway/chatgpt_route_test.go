package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/auth"
	"github.com/prompted-labs/prompted-gateway/internal/observability/obstest"
	"github.com/prompted-labs/prompted-gateway/internal/server"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// This file covers the loopback-peer and Host-port rules on the real handler
// chain, the stored batch decision, and the proof that a ChatGPT route makes no
// outbound call from this test binary. A request
// that passes the credential check is sent through the transport, so every route
// test here ends at the check (see nearExpiryStore).

// A Mode 2 shaped bearer: synthetic, never a credential.
const synthMode2 = "sk-ant-" + "oat01-SYNTHETIC-mode2-value-not-real-000000"

const listenerPort = 8123

// tripwire is an http.RoundTripper that fails the test when anything dials.
type tripwire struct{ t *testing.T }

func (w tripwire) RoundTrip(r *http.Request) (*http.Response, error) {
	w.t.Errorf("an outbound request was made to %q", r.URL.Host)
	return nil, context.Canceled
}

// chatChain is the real chain: the alias table (Ollama and ChatGPT aliases), the
// real adapters from the startup plan, the real gate. keys is GATEWAY_API_KEYS.
// The Ollama adapter is aimed at a recording stub daemon.
type chatChain struct {
	h      http.Handler
	logs   *safeBuf
	daemon *stubOllama
}

// nearExpiryStore points the store-location variable at a fresh directory whose
// token is inside the expiry skew: the store opens at startup, and the credential
// check at request time refuses it (the expired-login answer) before any request is built.
// A ChatGPT request that passes the credential check is sent through
// the transport, and nothing in this package may send, so every route test here
// ends at that check. What the adapter sends once the check passes, and what it
// does with the reply, is proved in the adapter's own package behind the
// transport's test seam.
func nearExpiryStore(t *testing.T) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "store")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeStore(t, dir, fixtureToken("route-"+t.Name(), time.Now().Add(30*time.Second)), "")
	t.Setenv(testCodexHomeVar, dir)
}

func newChatChain(t *testing.T, keys string) *chatChain {
	t.Helper()
	// Nothing in this process may dial the ChatGPT host. Two tripwires cover the
	// whole test: the default transport, for a request sent through the default
	// client; and the refusing resolver (TestMain), which no connection to the
	// pinned host name can get past. The ChatGPT transport builds its own
	// http.Transport and never uses the default one, so only the resolver count
	// can see a send from it: a lookup made while this chain exists fails the test.
	prev := http.DefaultTransport
	http.DefaultTransport = tripwire{t}
	t.Cleanup(func() { http.DefaultTransport = prev })
	lookups := nameLookups.Load()
	t.Cleanup(func() {
		if n := nameLookups.Load() - lookups; n != 0 {
			t.Errorf("the code under test tried to resolve a host name %d times: a send was attempted", n)
		}
	})

	daemon := newStubOllama(t)
	clearStartupEnv(t)
	t.Setenv(envAliasFile, writeAlias(t, aliasJSONChatGPT))
	t.Setenv(envOllamaBaseURL, daemon.srv.URL)
	t.Setenv(auth.EnvAPIKeys, keys)
	plan, ref := planStartup()
	if ref != nil {
		t.Fatalf("refused: %+v", ref)
	}
	logs := &safeBuf{}
	cfg, ref := buildServerConfig(redactingTestLogger(logs), plan)
	if ref != nil {
		t.Fatalf("refused: %+v", ref)
	}
	return &chatChain{h: server.New(cfg).Handler(), logs: logs, daemon: daemon}
}

// conn is the connection facts of one test request.
type conn struct {
	peer string // the TCP peer, host:port
	host string // the Host header
}

var (
	localConn   = conn{"127.0.0.1:50000", "127.0.0.1:" + strconv.Itoa(listenerPort)}
	remoteConn  = conn{"203.0.113.9:50000", "127.0.0.1:" + strconv.Itoa(listenerPort)}
	portsDiffer = conn{"127.0.0.1:50000", "127.0.0.1:" + strconv.Itoa(listenerPort+1)}
	portless    = conn{"127.0.0.1:50000", "127.0.0.1"}
	mappedLocal = conn{"[::ffff:127.0.0.1]:50000", "127.0.0.1:" + strconv.Itoa(listenerPort)}
	remoteAndBP = conn{"203.0.113.9:50000", "127.0.0.1:" + strconv.Itoa(listenerPort+1)}
)

// request builds a request carrying the connection facts the net/http server
// would set: the peer address and the listener's local address.
func (c conn) request(method, path, body string, cred func(*http.Request)) *http.Request {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.RemoteAddr = c.peer
	req.Host = c.host
	local := &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: listenerPort}
	req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, net.Addr(local)))
	cred(req)
	return req
}

func asKey(r *http.Request)   { r.Header.Set("x-api-key", key32) }
func asMode2(r *http.Request) { r.Header.Set("Authorization", "Bearer "+synthMode2) }

const (
	gptBody    = `{"model":"claude-gpt","max_tokens":16,"messages":[{"role":"user","content":"hello"}]}`
	ollamaBody = `{"model":"claude-sonnet-4-5","max_tokens":16,"messages":[{"role":"user","content":"hello"}]}`
)

func (c *chatChain) do(req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	c.h.ServeHTTP(rec, req)
	return rec
}

// forbidReasons returns the forbid_reason of every request record, in order.
func (c *chatChain) forbidReasons() []string {
	var out []string
	for _, r := range obstest.Events(c.logs.String(), "request") {
		out = append(out, r.Val("forbid_reason"))
	}
	return out
}

func wantMessage(id upstream.MessageID) string { return upstream.NewError(id).Msg }

// TestChatGPTRouteAccess checks, on the real chain, the loopback-peer rule (the
// TCP peer is loopback, IPv4-mapped included) and the Host-port rule (the Host
// port is the listener's port, a portless Host refused) for a Mode 2 caller, with a configured key bypassing
// both. A refusal is a 403 with the table text, the forbid_reason enum, and no
// call to either upstream.
func TestChatGPTRouteAccess(t *testing.T) {
	expired := "ChatGPT login expired; run the Codex CLI to refresh it, then retry"
	cases := []struct {
		name   string
		conn   conn
		cred   func(*http.Request)
		status int
		msg    string // substring of the body
		forbid string
	}{
		{"mode 2, local peer, own port: reaches the adapter", localConn, asMode2, 401, expired, ""},
		{"mode 2, IPv4-mapped loopback peer: reaches the adapter", mappedLocal, asMode2, 401, expired, ""},
		{"mode 2, remote peer: refused on the peer rule", remoteConn, asMode2, 403, wantMessage(upstream.MsgForbidPeer), "peer_not_loopback"},
		{"mode 2, local peer, another port: refused on the Host-port rule", portsDiffer, asMode2, 403, wantMessage(upstream.MsgForbidHostPort), "host_port_mismatch"},
		{"mode 2, portless Host: refused on the Host-port rule", portless, asMode2, 403, wantMessage(upstream.MsgForbidHostPort), "host_port_mismatch"},
		{"mode 2, remote peer and another port: the peer rule is reported first", remoteAndBP, asMode2, 403, wantMessage(upstream.MsgForbidPeer), "peer_not_loopback"},
		{"key, remote peer: bypasses the peer rule", remoteConn, asKey, 401, expired, ""},
		{"key, another port: bypasses the Host-port rule", portsDiffer, asKey, 401, expired, ""},
		{"key, portless Host: bypasses the Host-port rule", portless, asKey, 401, expired, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// A configured key is only present for the key cases; Mode 2 callers send
			// their bearer to a gate that also has a key (both modes are on).
			nearExpiryStore(t)
			ch := newChatChain(t, key32)
			rec := ch.do(tc.conn.request(http.MethodPost, "/v1/messages", gptBody, tc.cred))
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.msg) {
				t.Fatalf("status %d, body %s", rec.Code, rec.Body.String())
			}
			if got := ch.forbidReasons(); len(got) != 1 || got[0] != tc.forbid {
				t.Errorf("forbid_reason records = %q, want [%q]", got, tc.forbid)
			}
			if n := len(ch.daemon.requests()); n != 0 {
				t.Errorf("the Ollama daemon saw %d requests for a ChatGPT route", n)
			}
		})
	}

	t.Run("an Ollama route is not held to the peer or Host-port rule", func(t *testing.T) {
		ch := newChatChain(t, key32)
		rec := ch.do(remoteAndBP.request(http.MethodPost, "/v1/messages", ollamaBody, asMode2))
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		if got := ch.forbidReasons(); len(got) != 1 || got[0] != "" {
			t.Errorf("forbid_reason records = %q, want one empty", got)
		}
	})

	t.Run("count_tokens is held to the same rule", func(t *testing.T) {
		ch := newChatChain(t, key32)
		rec := ch.do(remoteConn.request(http.MethodPost, "/v1/messages/count_tokens", gptBody, asMode2))
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), wantMessage(upstream.MsgForbidPeer)) {
			t.Errorf("status %d, body %s", rec.Code, rec.Body.String())
		}
	})
}

// batchOutcome is one batch item's final record.
type batchOutcome struct {
	resultType, errorClass, forbid, attempts string
}

// runBatch creates a batch of one ChatGPT item and one Ollama item from conn with
// cred, waits for both items to reach a terminal record, and returns the two
// item records keyed by route_upstream.
func runBatch(t *testing.T, ch *chatChain, c conn, cred func(*http.Request)) map[string]batchOutcome {
	t.Helper()
	body := `{"requests":[{"custom_id":"g","params":` + gptBody + `},{"custom_id":"o","params":` + ollamaBody + `}]}`
	rec := ch.do(c.request(http.MethodPost, "/v1/messages/batches", body, cred))
	if rec.Code != http.StatusOK {
		t.Fatalf("batch create status = %d: %s", rec.Code, rec.Body.String())
	}
	var b struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil || b.ID == "" {
		t.Fatalf("batch create body: %s", rec.Body.String())
	}
	// Wait on state: the batch ends once both items are terminal.
	deadline := time.Now().Add(10 * time.Second)
	for {
		get := localConn.request(http.MethodGet, "/v1/messages/batches/"+b.ID, "", asKey)
		var v struct {
			ProcessingStatus string `json:"processing_status"`
		}
		_ = json.Unmarshal(ch.do(get).Body.Bytes(), &v)
		if v.ProcessingStatus == "ended" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the batch did not end")
		}
		time.Sleep(2 * time.Millisecond)
	}
	out := map[string]batchOutcome{}
	for _, r := range obstest.Events(ch.logs.String(), "batch_item") {
		out[r.Val("requested_model")] = batchOutcome{r.Val("result_type"), r.Val("error_class"), r.Val("forbid_reason"), r.Val("upstream_attempts")}
	}
	return out
}

// TestBatchStoresTheCreatingDecision: the route access decision is
// made once, for the request that created the batch, and every item of the batch
// is held to it. A batch created by a refused Mode 2 caller cannot use a ChatGPT
// alias even though its items run later with no connection of their own; its
// Ollama items run; and a batch from an allowed caller runs its ChatGPT item up to
// the adapter. Refused items make no upstream call.
func TestBatchStoresTheCreatingDecision(t *testing.T) {
	t.Run("created by a remote Mode 2 caller", func(t *testing.T) {
		ch := newChatChain(t, key32)
		got := runBatch(t, ch, remoteConn, asMode2)
		g, o := got["claude-gpt"], got["claude-sonnet-4-5"]
		if g.resultType != "errored" || g.errorClass != "route_forbidden" || g.forbid != "peer_not_loopback" || g.attempts != "0" {
			t.Errorf("chatgpt item: %+v", g)
		}
		if o.resultType != "succeeded" || o.forbid != "" {
			t.Errorf("ollama item: %+v", o)
		}
		if n := inferenceCount(ch.daemon.requests()); n != 1 {
			t.Errorf("the daemon saw %d inference requests, want exactly the Ollama item's", n)
		}
	})
	t.Run("created with the wrong Host port", func(t *testing.T) {
		ch := newChatChain(t, key32)
		g := runBatch(t, ch, portsDiffer, asMode2)["claude-gpt"]
		if g.errorClass != "route_forbidden" || g.forbid != "host_port_mismatch" {
			t.Errorf("chatgpt item: %+v", g)
		}
	})
	t.Run("created by an allowed Mode 2 caller", func(t *testing.T) {
		nearExpiryStore(t)
		ch := newChatChain(t, key32)
		g := runBatch(t, ch, localConn, asMode2)["claude-gpt"]
		if g.errorClass == "route_forbidden" || g.forbid != "" {
			t.Errorf("an allowed batch's chatgpt item was refused: %+v", g)
		}
		if g.resultType != "errored" || g.errorClass != "store_expired" || g.attempts != "0" {
			t.Errorf("the item ends at the credential check, never sent: %+v", g)
		}
	})
	t.Run("created with a key from a remote peer", func(t *testing.T) {
		nearExpiryStore(t)
		ch := newChatChain(t, key32)
		g := runBatch(t, ch, remoteConn, asKey)["claude-gpt"]
		if g.errorClass == "route_forbidden" || g.forbid != "" {
			t.Errorf("a key-created batch's chatgpt item was refused: %+v", g)
		}
	})
	t.Run("the stored decision outlives the creating request's connection", func(t *testing.T) {
		// The item's own context holds no peer at all; a batch created by a refused
		// caller is refused even though nothing about the item resembles a remote.
		ch := newChatChain(t, key32)
		g := runBatch(t, ch, remoteConn, asMode2)["claude-gpt"]
		if g.forbid != "peer_not_loopback" {
			t.Errorf("forbid_reason = %q", g.forbid)
		}
	})
}

// TestChatGPTRouteMakesNoOutboundCall: a request that passes authorization reaches
// the adapter, and in this test binary it ends at the credential check (the store
// token is inside the expiry skew): the expired-login answer, zero attempts, and nothing is
// sent. Both tripwires apply: the default transport (any request through the
// default client) and the name resolver, which a send from the ChatGPT transport
// cannot avoid, because it dials a host name. The resolver count is asserted here
// as well as by the chain's cleanup, so the failure names this test. A request
// that did pass the check would be sent, would resolve the host name, and would
// fail this test: nothing in this binary has a seam to aim the transport at.
func TestChatGPTRouteMakesNoOutboundCall(t *testing.T) {
	nearExpiryStore(t)
	ch := newChatChain(t, key32)
	before := nameLookups.Load()
	for i := 0; i < 3; i++ {
		rec := ch.do(localConn.request(http.MethodPost, "/v1/messages", gptBody, asKey))
		if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), `"type":"authentication_error"`) {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
	}
	if n := nameLookups.Load() - before; n != 0 {
		t.Fatalf("a ChatGPT route request made the process resolve a host name %d times: a send was attempted", n)
	}
	for _, r := range obstest.Events(ch.logs.String(), "request") {
		if r.Val("upstream_attempts") != "0" || r.Val("error_class") != "store_expired" {
			t.Errorf("request record: %v", r.Pairs)
		}
	}
	if n := len(obstest.Events(ch.logs.String(), "upstream_call")); n != 0 {
		t.Errorf("%d upstream_call records for requests never sent", n)
	}
}
