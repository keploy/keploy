package provider

import (
	"context"
	"testing"

	"github.com/spf13/viper"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

func TestAgentCommandHasNoHostNetworkFlag(t *testing.T) {
	t.Cleanup(viper.Reset)
	t.Setenv(provenswitch.Env, "")
	t.Setenv("KEPLOY_HOST_NETWORK", "1")
	t.Setenv("KEPLOY_POD_IP", "10.244.1.9")

	viper.Reset()
	cfg := config.New()
	cmd, logger := newAgentCmdForTest(t, cfg)
	if cmd.Flags().Lookup("host-network") != nil {
		t.Fatal("agent command must not expose a separate --host-network flag; KEPLOY_HOST_NETWORK env is the single mechanism")
	}
	c := NewCmdConfigurator(logger, cfg)
	if err := c.PreProcessFlags(cmd); err != nil {
		t.Fatalf("PreProcessFlags: %v", err)
	}
	if err := c.ValidateFlags(context.Background(), cmd); err != nil {
		t.Fatalf("ValidateFlags: %v", err)
	}
}
