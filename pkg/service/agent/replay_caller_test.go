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
