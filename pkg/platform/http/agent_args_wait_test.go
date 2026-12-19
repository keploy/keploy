package http

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/containerkey"
	"go.keploy.io/server/v3/pkg/agent/token"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// sudo drops DOCKER_HOST, so the native agent is told the client's Docker
// endpoint, where it resolves container keys.
func TestNativeAgentArgs_CarryTheDockerEndpoint(t *testing.T) {
	t.Cleanup(func() { _ = token.Cleanup() })
	flag := "--" + containerkey.AgentFlag + "=unix:///run/user/1000/docker.sock"
	a := New(zap.NewNop(), nil, &config.Config{})
	opts := models.SetupOptions{AgentPort: 26795, ProxyPort: 26796, DnsPort: 26797, AgentURI: "http://localhost:26795/agent", Mode: models.MODE_TEST}
	t.Setenv("DOCKER_HOST", "unix:///run/user/1000/docker.sock")
	if args := mustNativeAgentArgs(t, a, opts); !slices.Contains(args, flag) {
		t.Fatalf("DOCKER_HOST set, yet the native agent argv lacks %s: %v", flag, args)
	}
}

// A run that learns noise starts its native agent settling reads
// (--settle-reads), which sudo would otherwise have no way to tell it; any
// other run's argv does not change.
func TestNativeAgentArgs_CarrySettleReads(t *testing.T) {
	t.Cleanup(func() { _ = token.Cleanup() })
	a := New(zap.NewNop(), nil, &config.Config{})
	opts := models.SetupOptions{AgentPort: 26795, ProxyPort: 26796, DnsPort: 26797, AgentURI: "http://localhost:26795/agent", Mode: models.MODE_TEST}
	if args := mustNativeAgentArgs(t, a, opts); slices.Contains(args, "--settle-reads") {
		t.Fatalf("a run that learns no noise, yet the native agent argv carries --settle-reads: %v", args)
	}
	opts.SettleReads = true
	if args := mustNativeAgentArgs(t, a, opts); !slices.Contains(args, "--settle-reads") {
		t.Fatalf("a run that learns noise, yet the native agent argv lacks --settle-reads: %v", args)
	}
}

// An agent that has answered the health check that found it ready is not
// asked again, so it is run against even if, a moment later, it has exited or
// stops answering: the bring-up does not wait on it a second time.
func TestWaitForAgentDoesNotAskAgainAfterTheAnswerThatFoundItReady(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	askedAgain := errors.New("the client asked the agent again after it was found ready")
	agent := newStandIn(t, healthSays("", http.StatusOK))
	a := clientFor(agent.url)
	gone := countClientRequests(a)
	gone.fail = func() error {
		cancel(askedAgain)
		return askedAgain
	}
	if err := a.waitForAgent(ctx, nil, false, models.SetupOptions{}); err != nil {
		t.Fatalf("waitForAgent = %v; the agent had answered the health check that found it ready", err)
	}
	if n := gone.n.Load(); n != 0 {
		t.Fatalf("the client asked the agent %d more time(s) after it was found ready, want 0", n)
	}
}

// A start that stops making progress is what ends the wait for an agent that
// never answers its health check: that is an agent that did not become ready
// (pkg.ErrAgentNotReady, which the caller retries with a fresh agent), and it
// is stopped rather than left running.
func TestWaitForAgentWhoseStartStopsIsNotReady(t *testing.T) {
	look, silence := bootLook, bootSilence
	bootLook, bootSilence = time.Millisecond, 0
	t.Cleanup(func() { bootLook, bootSilence = look, silence })
	a := clientFor(newStandIn(t, drops).url)
	stopped := false
	a.agentCancel = func() { stopped = true }
	err := a.waitForAgent(context.Background(), nil, false, models.SetupOptions{})
	if !errors.Is(err, pkg.ErrAgentNotReady) {
		t.Fatalf("waitForAgent = %v; want pkg.ErrAgentNotReady", err)
	}
	if !stopped {
		t.Fatal("the agent that never became ready was left running")
	}
}
