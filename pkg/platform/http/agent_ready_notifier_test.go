package http

import (
	"context"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/service/agent"
)

type readyNotifierHook struct {
	agent.StartupHooks
	uris []string
}

func (h *readyNotifierHook) AgentReady(_ context.Context, uri string) {
	h.uris = append(h.uris, uri)
}

func TestNotifyAgentReadyDeliversURI(t *testing.T) {
	h := &readyNotifierHook{}
	useStartupHook(t, h)

	c := &AgentClient{conf: &config.Config{Agent: config.Agent{AgentURI: "http://127.0.0.1:36789/agent"}}}
	c.notifyAgentReady(context.Background())

	if len(h.uris) != 1 || h.uris[0] != "http://127.0.0.1:36789/agent" {
		t.Fatalf("got uris %v, want [http://127.0.0.1:36789/agent]", h.uris)
	}

	// Empty URI is a no-op.
	empty := &AgentClient{conf: &config.Config{}}
	empty.notifyAgentReady(context.Background())
	if len(h.uris) != 1 {
		t.Fatalf("empty URI should not notify, got %v", h.uris)
	}
}
