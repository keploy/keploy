package provider

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func passthroughCmd(t *testing.T, args ...string) *cobra.Command {
	t.Helper()
	cmd := &cobra.Command{Use: "record"}
	cmd.Flags().Bool("global-passthrough", false, "")
	cmd.Flags().Bool("opportunistic-tls-intercept", false, "")
	cmd.Flags().Bool("mocking", true, "")
	cmd.Flags().UintSlice("pass-through-ports", nil, "")
	require.NoError(t, cmd.Flags().Parse(args))
	return cmd
}

// Case 26 / Case 37g: passthrough CLI flags remain accepted (never refused in
// ValidateFlags) so v3.8.9 / v3.13.23 command lines keep working.
func TestRefusePassthroughFlags(t *testing.T) {
	for _, arg := range []string{"--global-passthrough", "--opportunistic-tls-intercept", "--mocking=false", "--mocking=true", "--pass-through-ports=8126"} {
		require.NoError(t, refusePassthroughFlags(passthroughCmd(t, arg), passthroughFlags...), arg)
	}
	require.NoError(t, refusePassthroughFlags(passthroughCmd(t), passthroughFlags...))
}

// Case 26 / Case 37g: deprecated passthrough settings are preserved for
// backwards compatibility and emit one deprecation notice pointing at mock.real.
func TestDropPassthroughKeys(t *testing.T) {
	live := func() *config.Config {
		cfg := &config.Config{}
		cfg.Record.GlobalPassthrough = true
		cfg.Agent.OpportunisticTLSIntercept = true
		cfg.Test.Mocking = false
		cfg.Record.PassThroughPorts = []models.PassThroughRule{{Port: 8126}}
		cfg.Record.PassThroughHosts = []models.PassThroughRule{{Host: "telemetry.example.com"}}
		cfg.BypassRules = []models.BypassRule{{Port: 5432}}
		return cfg
	}
	core, logs := observer.New(zap.WarnLevel)
	cfg := live()
	dropPassthroughKeys(zap.New(core), cfg, "test")
	require.True(t, cfg.Record.GlobalPassthrough)
	require.True(t, cfg.Agent.OpportunisticTLSIntercept)
	require.False(t, cfg.Test.Mocking)
	require.Len(t, cfg.Record.PassThroughPorts, 1)
	require.Len(t, cfg.Record.PassThroughHosts, 1)
	require.Len(t, cfg.BypassRules, 1)
	require.Equal(t, 1, logs.Len())
	e := logs.All()[0]
	require.Contains(t, e.Message, "mock.real")
	require.Equal(t, []any{"globalPassthrough", "opportunisticTlsIntercept", "test.mocking: false", "record.passThroughPorts/passThroughHosts", "bypassRules"}, e.ContextMap()["deprecated"])
	require.NotContains(t, e.ContextMap(), "app_port")

	core, logs = observer.New(zap.WarnLevel)
	cfg = live()
	dropPassthroughKeys(zap.New(core), cfg, "mock")
	require.False(t, cfg.Test.Mocking, "keploy mock has no test.mocking to warn on")
	require.Contains(t, logs.All()[0].ContextMap()["app_port"], "--pass-through-ports")

	core, logs = observer.New(zap.WarnLevel)
	dropPassthroughKeys(zap.New(core), &config.Config{Test: config.Test{Mocking: true}}, "test")
	require.Zero(t, logs.Len(), "nothing deprecated set, nothing said")
}
