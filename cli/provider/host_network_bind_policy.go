package provider

import (
	"os"
	"strings"

	"github.com/spf13/cobra"
	"go.keploy.io/server/v3/config"
)

// applyHostNetworkFlags reconciles the --host-network flag with
// KEPLOY_HOST_NETWORK and KEPLOY_POD_IP so hooks and StartAgentServer always
// agree on the bind policy. When --host-network=true is explicitly passed, it
// takes precedence over a stale KEPLOY_HOST_NETWORK=0/false in the environment
// and propagates KEPLOY_HOST_NETWORK=true so downstream hooks see the same mode.
func applyHostNetworkFlags(cmd *cobra.Command, cfg *config.Config) {
	if cmd != nil && cmd.Flags().Lookup("host-network") != nil {
		if hn, err := cmd.Flags().GetBool("host-network"); err == nil && hn {
			cfg.Agent.HostNetwork = true
			_ = os.Setenv("KEPLOY_HOST_NETWORK", "true")
		}
	}
	if v := strings.TrimSpace(os.Getenv("KEPLOY_HOST_NETWORK")); v == "1" || strings.EqualFold(v, "true") {
		cfg.Agent.HostNetwork = true
	}
	if podIP := strings.TrimSpace(os.Getenv("KEPLOY_POD_IP")); podIP != "" {
		cfg.Agent.PodIP = podIP
	}
}
