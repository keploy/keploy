package docker

import (
	"context"
	"maps"
	"runtime"
	"strings"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/telemetry"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// GenerateDockerEnvs must emit -e flags in deterministic sorted key order so
// repeated docker alias builds (e.g. when both INSTALLATION_ID and
// KEPLOY_INTERNAL are present) do not permute argv order.
func TestGenerateDockerEnvs_DeterministicSortedOrder(t *testing.T) {
	if got := GenerateDockerEnvs(DockerConfigStruct{}); got != "" {
		t.Fatalf("empty Envs = %q, want empty string", got)
	}

	cfg := DockerConfigStruct{
		Envs: map[string]string{
			"Z_KEY":           "z",
			"A_KEY":           "a",
			"KEPLOY_INTERNAL": "1",
			"INSTALLATION_ID": "id-1",
		},
	}
	want := "-e A_KEY='a' -e INSTALLATION_ID='id-1' -e KEPLOY_INTERNAL='1' -e Z_KEY='z'"
	if runtime.GOOS == "windows" {
		want = "-e A_KEY=a -e INSTALLATION_ID=id-1 -e KEPLOY_INTERNAL=1 -e Z_KEY=z"
	}
	for i := 0; i < 20; i++ {
		if got := GenerateDockerEnvs(cfg); got != want {
			t.Fatalf("iter %d: GenerateDockerEnvs = %q, want %q", i, got, want)
		}
	}
}

// Reproduces the CI failure in TestGetAlias_LinuxCarriesTheProvenSwitch when
// KEPLOY_INTERNAL=1 is set alongside INSTALLATION_ID in DockerConfig.Envs.
func TestGetAlias_DeterministicWithMultipleAgentEnvs(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("getAlias linux arm only runs on linux")
	}
	prevEnvs := maps.Clone(DockerConfig.Envs)
	t.Cleanup(func() { DockerConfig.Envs = prevEnvs })

	t.Setenv(telemetry.InternalEnv, "1")
	setAgentEnvs(&config.Config{InstallationID: "inst-1"})

	opts := models.SetupOptions{
		KeployContainer: "keploy-test",
		AgentPort:       16789,
		ProxyPort:       16790,
		DnsPort:         16791,
		ClientNSPID:     4242,
		Mode:            models.MODE_TEST,
	}
	flag := " --" + provenswitch.AgentFlag

	t.Setenv(provenswitch.Env, "")
	off, err := getAlias(context.Background(), zap.NewNop(), opts, &config.Config{})
	if err != nil {
		t.Fatalf("getAlias (off): %v", err)
	}
	t.Setenv(provenswitch.Env, "1")
	on, err := getAlias(context.Background(), zap.NewNop(), opts, &config.Config{})
	if err != nil {
		t.Fatalf("getAlias (on): %v", err)
	}
	if strings.Replace(on, flag, "", 1) != off {
		t.Fatalf("getAlias varied across calls beyond %q:\noff: %s\non:  %s", flag, off, on)
	}
}
