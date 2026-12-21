package provider

import (
	"context"
	"os"
	"testing"

	"github.com/spf13/viper"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/platform/telemetry"
)

func runAgentFlags(t *testing.T, args ...string) {
	t.Helper()
	viper.Reset()
	t.Cleanup(viper.Reset)
	cfg := config.New()
	cmd, logger := newAgentCmdForTest(t, cfg)
	if err := cmd.ParseFlags(args); err != nil {
		t.Fatalf("the agent refused %q: %v", args, err)
	}
	c := NewCmdConfigurator(logger, cfg)
	if err := c.PreProcessFlags(cmd); err != nil {
		t.Fatalf("PreProcessFlags: %v", err)
	}
	if err := c.ValidateFlags(context.Background(), cmd); err != nil {
		t.Fatalf("ValidateFlags: %v", err)
	}
}

// A native agent gets explicit KEPLOY_INTERNAL as its --keploy-internal flag
// (sudo drops the variable): the agent restores KEPLOY_INTERNAL=1 from it,
// and without the flag it sets nothing.
func TestAgentInternalFlagMarksTheAgentsRun(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{name: "with the flag", args: []string{"--" + telemetry.AgentFlag}, want: "1"},
		{name: "without it", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(telemetry.InternalEnv, "")
			runAgentFlags(t, tc.args...)
			if got := os.Getenv(telemetry.InternalEnv); got != tc.want {
				t.Fatalf("`keploy agent %v`: %s=%q, want %q", tc.args, telemetry.InternalEnv, got, tc.want)
			}
		})
	}
}
