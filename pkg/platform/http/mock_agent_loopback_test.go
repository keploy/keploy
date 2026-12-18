package http

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
)

func TestExportMockScopeEnv_NativeUsesIPv4LoopbackAndDockerKeepsLocalhost(t *testing.T) {
	t.Run("native mode exports 127.0.0.1 and never localhost", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			opts models.SetupOptions
		}{
			{
				name: "default empty command type",
				opts: models.SetupOptions{MockMode: true, Mode: models.MODE_RECORD},
			},
			{
				name: "explicit native command type",
				opts: models.SetupOptions{MockMode: true, Mode: models.MODE_TEST, CommandType: string(utils.Native)},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("KEPLOY_MOCK_AGENT", "")
				t.Setenv("KEPLOY_MOCK_SESSION", "")
				exportMockScopeEnv(zap.NewNop(), tc.opts, 16789)
				got := os.Getenv("KEPLOY_MOCK_AGENT")
				require.Equal(t, "http://127.0.0.1:16789", got)
				require.False(t, strings.Contains(got, "localhost"), "native KEPLOY_MOCK_AGENT must not use localhost: %q", got)
			})
		}
	})

	t.Run("docker and compose modes keep localhost", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			opts models.SetupOptions
		}{
			{
				name: "IsDocker flag set",
				opts: models.SetupOptions{MockMode: true, Mode: models.MODE_RECORD, IsDocker: true},
			},
			{
				name: "docker run",
				opts: models.SetupOptions{MockMode: true, Mode: models.MODE_RECORD, CommandType: string(utils.DockerRun)},
			},
			{
				name: "docker start",
				opts: models.SetupOptions{MockMode: true, Mode: models.MODE_RECORD, CommandType: string(utils.DockerStart)},
			},
			{
				name: "docker compose",
				opts: models.SetupOptions{MockMode: true, Mode: models.MODE_TEST, CommandType: string(utils.DockerCompose)},
			},
			{
				name: "from container",
				opts: models.SetupOptions{MockMode: true, Mode: models.MODE_TEST, CommandType: string(utils.FromContainer)},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("KEPLOY_MOCK_AGENT", "")
				t.Setenv("KEPLOY_MOCK_SESSION", "")
				exportMockScopeEnv(zap.NewNop(), tc.opts, 16789)
				require.Equal(t, "http://localhost:16789", os.Getenv("KEPLOY_MOCK_AGENT"))
			})
		}
	})
}

func TestSetup_NativeAgentURIUsesIPv4Loopback(t *testing.T) {
	wasHost := hostPort
	t.Cleanup(func() { hostPort = wasHost })
	hostPort = func(...uint32) (uint32, error) { return 41235, nil }

	conf := &config.Config{}
	a := &AgentClient{logger: zap.NewNop(), conf: conf}
	// Context without ErrGroupKey stops cleanly inside startAgent right after
	// Setup has selected and recorded AgentURI, without spawning a child.
	err := a.Setup(context.Background(), "pytest", models.SetupOptions{
		CommandType: string(utils.Native),
		MockMode:    true,
		Mode:        models.MODE_RECORD,
	})
	require.Error(t, err)
	require.Equal(t, "http://127.0.0.1:41235/agent", conf.AgentURI())
	require.Equal(t, "http://127.0.0.1:41235/agent", conf.Agent.AgentURI)
}
