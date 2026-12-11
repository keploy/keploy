package http

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"go.keploy.io/server/v3/pkg/models"
)

// replayCallersHeard is whether the agent at the address it was last asked
// at (an AgentURI) said it forwards replayed calls
// (models.CapabilityReplayCaller). Under mu.
type replayCallersHeard struct {
	mu       sync.Mutex
	asked    string
	forwards bool
	// failed is when an ask of the agent at failedAt (an AgentURI) last
	// failed: it is not asked again until replayCallersRetryAfter has
	// passed, so an agent whose health check does not answer delays one
	// test in that time, not each.
	failed   time.Time
	failedAt string
}

// replayCallersAskWait bounds the /agent/health call that asks the agent.
const replayCallersAskWait = 5 * time.Second

// replayCallersRetryAfter is how long a failed ask is not repeated for the
// same agent address. A variable for the tests.
var replayCallersRetryAfter = 30 * time.Second

// ReplayCallerVia is the agent's API address (host:port) when the agent says
// it forwards replayed calls (models.CapabilityReplayCaller, on its
// /agent/health answer), else "": pkg.ReplayCallerRouter, for the replay's
// pkg.SimulationConfig.ReplayCallerVia. The agent is asked once per address
// it runs at (AgentURI): once a run, and again only for an agent the run
// started at another address. A failed ask is not repeated for that address
// for replayCallersRetryAfter. An agent older than the capability, one not in
// test mode, or one whose hooks cannot name a caller (macOS, Windows) does
// not say it, and every test is sent to the app as before: sent to such an
// agent, a PROXY line would be answered 400. An ask that fails (the agent not
// up yet) is asked again at the next test; only an answer is kept.
func (a *AgentClient) ReplayCallerVia(ctx context.Context) string {
	if a.conf == nil {
		return ""
	}
	uri := a.conf.AgentURI()
	host := agentHostPort(uri)
	if host == "" {
		return ""
	}
	h := &a.replayCallers
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.asked != uri {
		if h.failedAt == uri && time.Since(h.failed) < replayCallersRetryAfter {
			return ""
		}
		forwards, err := a.askForwardsReplayedCallers(ctx, uri)
		if err != nil {
			a.logger.Debug("could not ask keploy's agent whether it shows the app each test case's recorded caller; tests are sent to the app directly until it is asked again",
				zap.Duration("asked_again_after", replayCallersRetryAfter), zap.Error(err))
			h.failed, h.failedAt = time.Now(), uri
			return ""
		}
		h.asked, h.forwards = uri, forwards
		if forwards {
			a.logger.Debug("keploy's agent shows the app the caller each test case recorded: such test cases are sent through it", zap.String("agent", host))
		}
	}
	if !h.forwards {
		return ""
	}
	return host
}

// agentHostPort is the host:port of the agent's API URI, its scheme's port
// when it names none, or "" for a URI with no host.
func agentHostPort(uri string) string {
	u, err := url.Parse(uri)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	}
	return net.JoinHostPort(u.Hostname(), port)
}

// askForwardsReplayedCallers asks the agent at uri, on /health, whether it
// says models.CapabilityReplayCaller. An error for no answer, or one other
// than 200: such an answer says nothing about the agent.
func (a *AgentClient) askForwardsReplayedCallers(ctx context.Context, uri string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, replayCallersAskWait)
	defer cancel()
	req, err := newAgentRequest(ctx, http.MethodGet, strings.TrimRight(uri, "/")+"/health", nil)
	if err != nil {
		return false, err
	}
	res, err := doAgent(&a.client, req)
	if err != nil {
		return false, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16))
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return false, fmt.Errorf("the agent's health check answered %d", res.StatusCode)
	}
	for _, c := range strings.Split(res.Header.Get(models.AgentCapabilitiesHeader), ",") {
		if strings.TrimSpace(c) == models.CapabilityReplayCaller {
			return true, nil
		}
	}
	return false, nil
}

// ReplayCallerAuth is the agent's control-plane credential as its API takes
// it ("Bearer <token>"), the token this client sends on every request
// (bearerTransport), or "" for an agent started with no token:
// pkg.ReplayCallerRouter. A replayed call carries it after its PROXY line,
// and the agent serves none without it.
func (a *AgentClient) ReplayCallerAuth() string {
	if tok := bearerTokenOf(a.client.Transport); tok != "" {
		return "Bearer " + tok
	}
	return ""
}

// bearerTokenOf is the token of the bearerTransport rt sends through, if any:
// rt itself, or one an instanceTransport wraps.
func bearerTokenOf(rt http.RoundTripper) string {
	for rt != nil {
		switch t := rt.(type) {
		case *bearerTransport:
			return t.token
		case *instanceTransport:
			rt = t.base
		default:
			return ""
		}
	}
	return ""
}
