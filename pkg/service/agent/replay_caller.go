package agent

import (
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/models"
)

// ReplayCallerNamer is what names a replayed test case's recorded caller to
// the application (coreAgent.ReplayCallerNamer), for the agent's API server
// to forward replayed calls with (routes.WithReplayCallers): this agent's
// hooks, when it runs in test mode and they can, else nil and the server
// forwards none, as before.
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
	return n
}
