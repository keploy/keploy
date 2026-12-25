package provider

import (
	"context"
	"testing"

	"github.com/spf13/cobra"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils/log"
	"go.uber.org/zap"
)

// The agent subprocess gets its mode from --mode. Enterprise registers --json
// only on UI commands, so on `record`/`agent` the flag is absent; reading it
// unconditionally used to return early from ValidateFlags, before the agent
// arm wired Agent.Mode, and the agent started with mode="" and port 0 until
// the parent timed out with "keploy-agent did not become ready in time". A
// command without --json must still be wired.
func TestAgentModeIsWiredWithoutAJSONFlag(t *testing.T) {
	t.Cleanup(log.TestOnlyResetSink)
	prev := pinProvenSwitch
	pinProvenSwitch = func(bool) {}
	t.Cleanup(func() { pinProvenSwitch = prev })

	cfg := config.New()
	c := NewCmdConfigurator(zap.NewNop(), cfg)
	agent := &cobra.Command{Use: "agent"}
	if err := c.AddFlags(agent); err != nil {
		t.Fatalf("AddFlags(agent): %v", err)
	}
	if agent.Flags().Lookup("json") != nil {
		t.Fatal("precondition: the agent command must not register --json (enterprise registers it on UI commands only)")
	}
	if err := agent.ParseFlags([]string{"--mode", string(models.MODE_RECORD), "--port", "16789"}); err != nil {
		t.Fatalf("ParseFlags: %v", err)
	}
	if err := c.ValidateFlags(context.Background(), agent); err != nil {
		t.Fatalf("ValidateFlags without --json: %v", err)
	}
	if cfg.Agent.Mode != models.MODE_RECORD {
		t.Fatalf("Agent.Mode = %q, want %q", cfg.Agent.Mode, models.MODE_RECORD)
	}
	if cfg.Agent.AgentPort != 16789 {
		t.Fatalf("Agent.AgentPort = %d, want 16789", cfg.Agent.AgentPort)
	}
}
