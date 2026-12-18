package http

import (
	"slices"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/token"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/telemetry"
	"go.uber.org/zap"
)

// sudo drops KEPLOY_INTERNAL on the way to a native agent: nativeAgentArgs
// forwards --keploy-internal ONLY when KEPLOY_INTERNAL is explicitly set on
// the client, and NEVER relays a client-side CI or build verdict as
// --keploy-internal.
func TestNativeAgentArgs_ForwardsExplicitKeployInternalOnly(t *testing.T) {
	t.Cleanup(func() { _ = token.Cleanup() })
	t.Setenv("DOCKER_HOST", "unix:///run/test-docker.sock")
	opts := models.SetupOptions{AgentPort: 26798, ProxyPort: 26799, DnsPort: 26800, AgentURI: "http://localhost:26798/agent", Mode: models.MODE_RECORD}
	for _, tc := range []struct {
		name string
		env  map[string]string
		want bool
	}{
		{name: "clean environment"},
		{name: "KEPLOY_INTERNAL=1", env: map[string]string{telemetry.InternalEnv: "1"}, want: true},
		{name: "KEPLOY_INTERNAL=true", env: map[string]string{telemetry.InternalEnv: "true"}, want: true},
		{name: "KEPLOY_INTERNAL=yes is not truthy", env: map[string]string{telemetry.InternalEnv: "yes"}},
		{name: "GitHub Actions keploy org does not relay --keploy-internal", env: map[string]string{"GITHUB_ACTIONS": "true", "GITHUB_REPOSITORY": "keploy/keploy", "GITHUB_REPOSITORY_OWNER": "keploy"}},
		{name: "Woodpecker ci.keploy.com does not relay --keploy-internal", env: map[string]string{"CI": "woodpecker", "CI_SYSTEM_HOST": "ci.keploy.com", "CI_REPO": "keploy/keploy"}},
		{name: "customer CI", env: map[string]string{"GITHUB_ACTIONS": "true", "GITHUB_REPOSITORY": "acme/shop"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, k := range telemetry.CIVariables() {
				t.Setenv(k, "")
			}
			for _, k := range telemetry.InternalVariables() {
				t.Setenv(k, "")
			}
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			args, err := New(zap.NewNop(), nil, &config.Config{}).nativeAgentArgs(opts)
			if err != nil {
				t.Fatalf("nativeAgentArgs: %v", err)
			}
			if got := slices.Contains(args, "--"+telemetry.AgentFlag); got != tc.want {
				t.Fatalf("native agent argv has --%s: %v, want %v: %q", telemetry.AgentFlag, got, tc.want, args)
			}
		})
	}
}
