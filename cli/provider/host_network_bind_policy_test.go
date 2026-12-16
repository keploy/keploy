package provider

import (
	"context"
	"os"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

func TestValidateFlagsHostNetworkOverridesStaleEnv(t *testing.T) {
	t.Cleanup(viper.Reset)
	t.Setenv(provenswitch.Env, "")
	t.Setenv("KEPLOY_HOST_NETWORK", "0")
	t.Setenv("KEPLOY_POD_IP", "10.244.1.9")

	viper.Reset()
	cfg := config.New()
	cmd, logger := newAgentCmdForTest(t, cfg)
	if err := cmd.ParseFlags([]string{"--host-network"}); err != nil {
		t.Fatalf("ParseFlags(--host-network): %v", err)
	}
	c := NewCmdConfigurator(logger, cfg)
	if err := c.PreProcessFlags(cmd); err != nil {
		t.Fatalf("PreProcessFlags: %v", err)
	}
	if err := c.ValidateFlags(context.Background(), cmd); err != nil {
		t.Fatalf("ValidateFlags: %v", err)
	}
	if !cfg.Agent.HostNetwork {
		t.Fatalf("cfg.Agent.HostNetwork = false, want true via ValidateFlags")
	}
	if got := os.Getenv("KEPLOY_HOST_NETWORK"); got != "true" {
		t.Fatalf("KEPLOY_HOST_NETWORK = %q, want %q via ValidateFlags", got, "true")
	}
	if cfg.Agent.PodIP != "10.244.1.9" {
		t.Fatalf("cfg.Agent.PodIP = %q, want 10.244.1.9 via ValidateFlags", cfg.Agent.PodIP)
	}
}

func TestApplyHostNetworkFlagsPropagatesFlagOverEnv(t *testing.T) {
	t.Run("flag true sets config and env when env unset", func(t *testing.T) {
		t.Setenv("KEPLOY_HOST_NETWORK", "")
		t.Setenv("KEPLOY_POD_IP", "")
		cmd := &cobra.Command{Use: "agent"}
		cmd.Flags().Bool("host-network", false, "")
		if err := cmd.Flags().Set("host-network", "true"); err != nil {
			t.Fatal(err)
		}
		cfg := &config.Config{}
		applyHostNetworkFlags(cmd, cfg)
		if !cfg.Agent.HostNetwork {
			t.Fatalf("cfg.Agent.HostNetwork = false, want true")
		}
		if got := os.Getenv("KEPLOY_HOST_NETWORK"); got != "true" {
			t.Fatalf("KEPLOY_HOST_NETWORK = %q, want %q", got, "true")
		}
	})

	t.Run("flag true overrides stale KEPLOY_HOST_NETWORK=0 so hooks and agent server agree", func(t *testing.T) {
		t.Setenv("KEPLOY_HOST_NETWORK", "0")
		t.Setenv("KEPLOY_POD_IP", "10.244.1.9")
		cmd := &cobra.Command{Use: "agent"}
		cmd.Flags().Bool("host-network", false, "")
		if err := cmd.Flags().Set("host-network", "true"); err != nil {
			t.Fatal(err)
		}
		cfg := &config.Config{}
		applyHostNetworkFlags(cmd, cfg)
		if !cfg.Agent.HostNetwork {
			t.Fatalf("cfg.Agent.HostNetwork = false, want true")
		}
		if got := os.Getenv("KEPLOY_HOST_NETWORK"); got != "true" {
			t.Fatalf("KEPLOY_HOST_NETWORK = %q, want %q (must override stale 0)", got, "true")
		}
		if cfg.Agent.PodIP != "10.244.1.9" {
			t.Fatalf("cfg.Agent.PodIP = %q, want 10.244.1.9", cfg.Agent.PodIP)
		}
	})

	t.Run("env 1 enables HostNetwork when flag is false", func(t *testing.T) {
		t.Setenv("KEPLOY_HOST_NETWORK", "1")
		t.Setenv("KEPLOY_POD_IP", "")
		cmd := &cobra.Command{Use: "agent"}
		cmd.Flags().Bool("host-network", false, "")
		cfg := &config.Config{}
		applyHostNetworkFlags(cmd, cfg)
		if !cfg.Agent.HostNetwork {
			t.Fatalf("cfg.Agent.HostNetwork = false, want true from KEPLOY_HOST_NETWORK=1")
		}
	})
}
