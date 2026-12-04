package http

import (
	"fmt"
	"net/http"
	"regexp"

	"go.keploy.io/server/v3/pkg/agent/token"
)

// bearerTransport attaches the session's control-plane token to every request
// made through a client built here.
//
// A RoundTripper rather than a header set at each call site: AgentClient builds
// requests in more than twenty places, including the long-lived gob streams,
// and a missed one is not a compile error — it is a request that fails at
// runtime, in whichever mode happens to exercise it.
//
// The transport only covers requests that actually go through one of these
// clients, which is why every client AgentClient uses is built by a
// constructor in this file. A call site that reaches for &http.Client{}
// directly gets no token and a 401, which is how the /hooks/* calls were
// missed the first time round.
type bearerTransport struct {
	token string
	base  http.RoundTripper
}

func (t *bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	if t.token == "" {
		return base.RoundTrip(req)
	}
	// Per the RoundTripper contract the request must not be mutated, so clone
	// before adding the header.
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+t.token)
	return base.RoundTrip(clone)
}

// ownConnections returns rt sending each request on a connection of its own,
// never one kept from an earlier request (http.Transport.DisableKeepAlives).
// That is for the requests on http and https, the ones a pool of keploy's
// carries (ownPool): a request in a scheme the embedder registered goes to
// the round tripper it registered, as it is, since that one and its
// connections are the embedder's. A RoundTripper it does not know is
// returned as it is.
func ownConnections(rt http.RoundTripper) http.RoundTripper {
	switch t := rt.(type) {
	case nil:
		return ownConnections(http.DefaultTransport)
	case *bearerTransport:
		c := *t
		c.base = ownConnections(t.base)
		return &c
	case *instanceTransport:
		c := *t
		c.base = ownConnections(t.base)
		return &c
	case *ownPool:
		return &ownPool{pool: noKeepAlives(t.pool), registered: t.registered}
	case *http.Transport:
		return &ownPool{pool: noKeepAlives(t), registered: t}
	default:
		return rt
	}
}

// noKeepAlives is a clone of t that keeps no connection past its request.
func noKeepAlives(t *http.Transport) *http.Transport {
	c := t.Clone()
	c.DisableKeepAlives = true
	return c
}

// ownPool sends a request on http or https on pool, a clone of registered,
// and a request in any other scheme to registered itself. Clone copies none
// of the protocols registered on a transport (http.Transport.
// RegisterProtocol), which is how a program that embeds keploy's client
// serves an agent URI of its own scheme: k8s-proxy registers keploy-agent://
// on http.DefaultTransport, whose round tripper puts a pod's token on the
// request and sends it on as http. On the clone alone every request to such
// a URI failed before it left the process: unsupported protocol scheme
// "keploy-agent". Sent to registered, a scheme nothing registered fails there
// with that same error, as it does on the clone.
type ownPool struct {
	pool *http.Transport
	// registered is the transport the embedder registered its schemes on.
	// Nothing here needs more of it than RoundTrip.
	registered http.RoundTripper
}

func (t *ownPool) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL == nil || req.URL.Scheme == "http" || req.URL.Scheme == "https" {
		return t.pool.RoundTrip(req)
	}
	return t.registered.RoundTrip(req)
}

// ownConnection is the agent's client with every request on a connection of
// its own (ownConnections), for a request that can be cancelled before it is
// answered, from outside the call that waits for it, when the agent answers
// with no body. The transport puts a kept connection back in its pool before it
// hands the request such an answer, so the cancel can find the request still
// waiting and close that connection under the next request, which took it from
// the pool: that one fails with this request's cancel, on a context nothing
// cancelled, and keploy's read of what a run did failed so ("failed to get
// scope windows ...: context canceled") after a run that passed. That is a
// net/http race (golang/go#82547): once it is fixed in the Go keploy builds
// with, these requests can go back on the client's pool (agentPool).
func (a *AgentClient) ownConnection() http.Client {
	client := a.client
	client.Transport = ownConnections(client.Transport)
	return client
}

// agentHTTPClient returns the client the AgentClient uses to reach its agent,
// carrying the token when one is in play for this session. Its connections
// are a pool of its own (agentPool).
func agentHTTPClient(token string) http.Client {
	var c http.Client
	base := agentPool()
	if token != "" {
		base = &bearerTransport{token: token, base: base}
	}
	// Every answer is noted for which agent process gave it
	// (agent_instance.go), with or without a token.
	c.Transport = &instanceTransport{base: base}
	return c
}

// agentPool is a pool of connections for one AgentClient alone: a clone of
// http.DefaultTransport, with its proxy, dial and idle settings, but none of
// its connections. Any other client on the default pool (enterprise's own
// client to the same agent, a library in the same process) can cancel a
// request the agent answers with no body just as the transport puts its
// connection back in the pool, and the cancel then closes that connection
// under the request that took it next (golang/go#82547, see ownConnection):
// on the shared pool that was keploy's read of what a run did ("failed to
// get scope windows ...: context canceled"). On a pool of its own the next
// request on one of these connections is the AgentClient's own, and its own
// cancellable bodiless requests are on connections of their own. Its idle
// connections close as the default pool's do, at its IdleConnTimeout, so a
// client dropped holds none past it. A default transport that something
// replaced with a RoundTripper of its own is used as it is: there is no pool
// in it to copy. A request in a scheme registered on the default transport
// goes to it (ownPool).
func agentPool() http.RoundTripper {
	if t, ok := http.DefaultTransport.(*http.Transport); ok {
		return &ownPool{pool: t.Clone(), registered: t}
	}
	return http.DefaultTransport
}

// tokenInCommand matches the control-plane token wherever it appears as an
// environment assignment inside a command line.
var tokenInCommand = regexp.MustCompile(`(` + token.Env + `|` + token.MockAgentTokenEnv + `)=[^\s'"]+`)

// redactToken removes the control-plane token from a command line before it is
// logged.
//
// The docker alias names the token without a value (`-e KEPLOY_AGENT_TOKEN`)
// and carries it only in the environment, which a logged command line does not
// include. But the alias also carries whatever extra arguments the caller
// supplied, and debug logs are the first thing a user pastes into a bug report,
// so an assignment that did end up in one is still scrubbed.
func redactToken(cmd string) string {
	return tokenInCommand.ReplaceAllString(cmd, "${1}=<redacted>")
}

// appendTokenFileArg adds the --token-file argument a natively spawned agent
// needs in order to authenticate its control plane.
//
// By path, not by value. The agent is usually started through sudo, whose
// default env_reset drops the variable, so the token cannot ride the
// environment here; and it must not ride argv either, where /proc/<pid>/cmdline
// and `ps` would show it to every user on the box. So the token sits in a 0600
// file in a directory only this user can enter, and only its path is passed.
//
// A failure fails the agent's start: an agent started without a token
// refuses to start anyway, and the error here says why it has none.
func appendTokenFileArg(args []string) ([]string, error) {
	tokenFile, err := token.WriteFile()
	if err != nil {
		return nil, fmt.Errorf("could not hand the keploy agent its control-plane token, so it is not started: %w "+
			"(if keploy could not create its private directory or file, check the temp directory, TMPDIR)", err)
	}
	return append(args, "--token-file", tokenFile), nil
}

// sessionToken returns the bearer token configured on this client's transport,
// or "" when the client carries no token (for example in unit tests built with
// agentHTTPClient("") or under KEPLOY_AGENT_INSECURE_NO_AUTH=true).
func (a *AgentClient) sessionToken() string {
	return transportBearerToken(a.client.Transport)
}

func transportBearerToken(rt http.RoundTripper) string {
	switch t := rt.(type) {
	case *bearerTransport:
		return t.token
	case *instanceTransport:
		return transportBearerToken(t.base)
	default:
		return ""
	}
}
