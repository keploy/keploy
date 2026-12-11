package agent

import (
	"context"
	"net/netip"

	coreAgent "go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/models"
)

// ReplayCallerNamer is what names a replayed test case's recorded caller to
// the application (coreAgent.ReplayCallerNamer), for the agent's API server
// to forward replayed calls with (routes.WithReplayCallers): this agent's
// hooks, when it runs in test mode and they can, else nil and the server
// forwards none, as before.
//
// Not with KEPLOY_INGRESS_CLIENT_ADDR off on the agent (its hooks'
// NamesReplayedCallers): it would forward and name no one.
//
// Only in test mode, where keploy test sends the application the test cases a
// recording kept: a recording takes its calls from the application's real
// clients, and keploy mock (MockMode) replays no test case. Never where the
// record-mode ingress hold may be loaded (record, and keploy mock with
// requests recorded): its lookup reads the same maps the naming writes.
func (a *Agent) ReplayCallerNamer() coreAgent.ReplayCallerNamer {
	if a.config == nil || a.config.Agent.Mode != models.MODE_TEST || a.config.Agent.MockMode {
		return nil
	}
	n, ok := a.Hooks.(coreAgent.ReplayCallerNamer)
	if !ok {
		return nil
	}
	// KEPLOY_INGRESS_CLIENT_ADDR off on the agent: it offers no route, so a
	// replayer whose own switch is on still sends straight to the app, and
	// the app sees whom it saw before, not the agent's loopback.
	if s, ok := a.Hooks.(interface{ NamesReplayedCallers() bool }); ok && !s.NamesReplayedCallers() {
		return nil
	}
	return replayNamer{ReplayCallerNamer: n, listen: a}
}

// replayNamer is the hooks' namer, which also says where the application
// listens (coreAgent.ReplayAppListenAddrs, from the agent's socket tables):
// the replay handler dials there when the loopback refuses.
type replayNamer struct {
	coreAgent.ReplayCallerNamer
	listen *Agent
}

func (n replayNamer) AppListenAddrs(ctx context.Context, port uint16) ([]netip.Addr, error) {
	return n.listen.AppListenAddrs(ctx, port)
}
