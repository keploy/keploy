package provider

import (
	"context"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/platform/telemetry"
	"go.uber.org/zap"
)

func TestGetService_WiresResolvedProducer(t *testing.T) {
	cases := []struct {
		name      string
		cmd       string
		isDocker  bool
		daemonset string
		k8sHost   string
		want      string
	}{
		{"record command wires cli", "record", false, "true", "10.96.0.1", telemetry.ProducerCLI},
		{"native agent without k8s wires keploy_agent", "agent", false, "", "", telemetry.ProducerKeployAgent},
		{"native agent with KSH wires keploy_agent", "agent", false, "", "10.96.0.1", telemetry.ProducerKeployAgent},
		{"docker agent without KSH wires keploy_agent", "agent", true, "", "", telemetry.ProducerKeployAgent},
		{"docker agent with KSH wires k8s_agent", "agent", true, "", "10.96.0.1", telemetry.ProducerK8sAgent},
		{"daemonset agent with exact true wires k8s_agent", "agent", false, "true", "", telemetry.ProducerK8sAgent},
		{"daemonset agent with uppercase TRUE wires keploy_agent", "agent", false, "TRUE", "", telemetry.ProducerKeployAgent},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KEPLOY_DAEMONSET_ENABLED", tc.daemonset)
			t.Setenv("KUBERNETES_SERVICE_HOST", tc.k8sHost)
			t.Setenv("KEPLOY_PRODUCER", telemetry.ProducerK8sAgent)

			orig := newOSSTelemetry
			var (
				called bool
				gotOpt telemetry.Options
			)
			newOSSTelemetry = func(logger *zap.Logger, opt telemetry.Options) *telemetry.Telemetry {
				called = true
				gotOpt = opt
				return orig(logger, opt)
			}
			t.Cleanup(func() { newOSSTelemetry = orig })

			cfg := config.New()
			cfg.DisableTele = true
			cfg.Path = t.TempDir()
			cfg.InDocker = false
			cfg.Agent.IsDocker = tc.isDocker

			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			_, _ = NewServiceProvider(zap.NewNop(), cfg).GetService(ctx, tc.cmd)

			if !called {
				t.Fatal("GetService did not call newOSSTelemetry")
			}
			if gotOpt.Producer != tc.want {
				t.Fatalf("Options.Producer = %q, want %q", gotOpt.Producer, tc.want)
			}
		})
	}
}
