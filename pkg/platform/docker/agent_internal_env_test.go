package docker

import (
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/telemetry"
	"go.uber.org/zap"
)

// clearInternalEnv clears what telemetry.AgentEnv and CI raw-fact helpers
// read, so a test reads only what it sets, also in CI.
func clearInternalEnv(t *testing.T) {
	t.Helper()
	for _, k := range telemetry.CIVariables() {
		t.Setenv(k, "")
	}
	for _, k := range telemetry.InternalVariables() {
		t.Setenv(k, "")
	}
}

// The agent's container does not inherit host environment variables: both the
// docker run alias and the compose service forward KEPLOY_INTERNAL=1 ONLY when
// KEPLOY_INTERNAL is explicitly set on the client, and NEVER relay a CI or
// build verdict as KEPLOY_INTERNAL=1.
func TestTheAgentContainerForwardsExplicitKeployInternalOnly(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		want bool
	}{
		{name: "clean environment"},
		{name: "KEPLOY_INTERNAL=1", env: map[string]string{telemetry.InternalEnv: "1"}, want: true},
		{name: "KEPLOY_INTERNAL=true", env: map[string]string{telemetry.InternalEnv: "true"}, want: true},
		{name: "KEPLOY_INTERNAL=yes is not truthy", env: map[string]string{telemetry.InternalEnv: "yes"}},
		{name: "Woodpecker keploy CI does not relay KEPLOY_INTERNAL=1", env: map[string]string{"CI": "woodpecker", "CI_REPO": "keploy/enterprise", "CI_SYSTEM_HOST": "ci.keploy.com"}},
		{name: "GitHub Actions keploy org does not relay KEPLOY_INTERNAL=1", env: map[string]string{"GITHUB_ACTIONS": "true", "GITHUB_REPOSITORY": "keploy/keploy", "GITHUB_REPOSITORY_OWNER": "keploy"}},
		{name: "customer CI", env: map[string]string{"CI": "woodpecker", "CI_REPO": "acme/shop"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearInternalEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			prev := DockerConfig.Envs
			t.Cleanup(func() { DockerConfig.Envs = prev })
			// A mark an earlier run in this process left is not this run's.
			DockerConfig.Envs = map[string]string{telemetry.InternalEnv: "1"}
			setAgentEnvs(&config.Config{InstallationID: "install-1"})
			v, ok := DockerConfig.Envs[telemetry.InternalEnv]
			if tc.want != ok || (ok && v != "1") {
				t.Errorf("docker run alias: %s=%q (set %v), want set %v", telemetry.InternalEnv, v, ok, tc.want)
			}
			if DockerConfig.Envs["INSTALLATION_ID"] != "install-1" {
				t.Errorf("docker run alias lost the installation id: %v", DockerConfig.Envs)
			}

			svc, err := (&Impl{logger: zap.NewNop(), conf: &config.Config{}}).GenerateKeployAgentService(models.SetupOptions{
				AgentPort: 16789, ProxyPort: 16790, DnsPort: 16791, Mode: models.MODE_TEST,
			})
			if err != nil {
				t.Fatalf("GenerateKeployAgentService: %v", err)
			}
			env := mappingValue(svc, "environment")
			got := env != nil && sequenceContainsPrefix(env, telemetry.InternalEnv+"=1")
			if got != tc.want {
				t.Errorf("compose agent service environment %s: has %s=1 %v, want %v", formatSequence(env), telemetry.InternalEnv, got, tc.want)
			}
		})
	}
}

func TestTheAgentContainerForwardsHTTPMaxHeaderBytes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		envVal  string
		wantVal string
	}{
		{name: "unset clears stale value"},
		{name: "whitespace-only clears stale value", envVal: "   "},
		{name: "explicit 4 MiB forwarded", envVal: "4194304", wantVal: "4194304"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(httpMaxHeaderBytesEnv, tc.envVal)
			prev := DockerConfig.Envs
			t.Cleanup(func() { DockerConfig.Envs = prev })
			DockerConfig.Envs = map[string]string{httpMaxHeaderBytesEnv: "999999"}

			setAgentEnvs(&config.Config{InstallationID: "install-1"})
			gotAliasVal, ok := DockerConfig.Envs[httpMaxHeaderBytesEnv]
			if tc.wantVal == "" {
				if ok {
					t.Errorf("docker run alias: %s=%q still set, want absent", httpMaxHeaderBytesEnv, gotAliasVal)
				}
			} else if !ok || gotAliasVal != tc.wantVal {
				t.Errorf("docker run alias: %s=%q (set %v), want %q", httpMaxHeaderBytesEnv, gotAliasVal, ok, tc.wantVal)
			}

			svc, err := (&Impl{logger: zap.NewNop(), conf: &config.Config{}}).GenerateKeployAgentService(models.SetupOptions{
				AgentPort: 16789, ProxyPort: 16790, DnsPort: 16791, Mode: models.MODE_TEST,
			})
			if err != nil {
				t.Fatalf("GenerateKeployAgentService: %v", err)
			}
			env := mappingValue(svc, "environment")
			wantEntry := httpMaxHeaderBytesEnv + "=" + tc.wantVal
			hasAny := env != nil && sequenceContainsPrefix(env, httpMaxHeaderBytesEnv+"=")
			if tc.wantVal == "" {
				if hasAny {
					t.Errorf("compose agent service environment %s unexpectedly has %s", formatSequence(env), httpMaxHeaderBytesEnv)
				}
			} else if env == nil || !sequenceContainsPrefix(env, wantEntry) {
				t.Errorf("compose agent service environment %s missing %s", formatSequence(env), wantEntry)
			}
		})
	}
}
