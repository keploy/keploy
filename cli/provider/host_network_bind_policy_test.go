package provider

import (
	"os"
	"testing"

	"github.com/spf13/cobra"
	"go.keploy.io/server/v3/config"
)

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
