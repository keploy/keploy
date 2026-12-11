package agent

import (
	"net/netip"
	"syscall"
	"testing"

	"go.keploy.io/server/v3/config"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/models"
)

// namingHooks are hooks that can name a replayed call's caller.
type namingHooks struct{ coreAgent.Hooks }

func (namingHooks) NameReplayedCaller(syscall.RawConn, string, netip.AddrPort) bool { return true }

// switchedOffHooks could, but KEPLOY_INGRESS_CLIENT_ADDR is off on the agent.
type switchedOffHooks struct{ namingHooks }

func (switchedOffHooks) NamesReplayedCallers() bool { return false }

// plainHooks cannot (macOS's, Windows').
type plainHooks struct{ coreAgent.Hooks }

// The agent forwards replayed calls only in test mode, not keploy mock's
// (which may hold the record-mode ingress, and replays no test case), and
// only with hooks that can name the caller.
func TestTheAgentNamesReplayedCallersOnlyInTestModeWithHooksThatCan(t *testing.T) {
	for _, r := range []struct {
		name  string
		mode  models.Mode
		mock  bool
		hooks coreAgent.Hooks
		names bool
	}{
		{"test mode", models.MODE_TEST, false, namingHooks{}, true},
		{"record mode", models.MODE_RECORD, false, namingHooks{}, false},
		{"keploy mock", models.MODE_TEST, true, namingHooks{}, false},
		{"hooks that cannot", models.MODE_TEST, false, plainHooks{}, false},
		// The switch off on the agent alone: no route is offered, so the
		// replayer sends straight to the app rather than through an agent
		// that names no one.
		{"the switch off on the agent", models.MODE_TEST, false, switchedOffHooks{}, false},
	} {
		t.Run(r.name, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Agent.Mode, cfg.Agent.MockMode = r.mode, r.mock
			a := &Agent{config: cfg, Hooks: r.hooks}
			if got := a.ReplayCallerNamer() != nil; got != r.names {
				t.Fatalf("names replayed callers: %v, want %v", got, r.names)
			}
		})
	}
	if (&Agent{Hooks: namingHooks{}}).ReplayCallerNamer() != nil {
		t.Fatal("an agent with no config names replayed callers")
	}
}

// The namer the agent's server forwards replayed calls with also says where
// the application listens (the agent's own AppListenAddrs), so its replay
// handler reaches an application that listens only on one of its own
// non-loopback addresses; it still names through the hooks.
func TestTheReplayNamerSaysWhereTheAppListens(t *testing.T) {
	cfg := &config.Config{}
	cfg.Agent.Mode = models.MODE_TEST
	a := &Agent{config: cfg, Hooks: namingHooks{}}
	n := a.ReplayCallerNamer()
	if _, ok := n.(coreAgent.ReplayAppListenAddrs); !ok {
		t.Fatalf("the replay namer %T cannot say where the app listens", n)
	}
	if !n.NameReplayedCaller(nil, "tcp4", netip.MustParseAddrPort("10.0.0.1:1")) {
		t.Fatal("the replay namer does not name through the hooks")
	}
}
