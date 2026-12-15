package docker

import (
	"context"
	"runtime"
	"strings"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// pinAgentImageForTest sets DockerConfig.AgentImage for one test and puts the
// package's config back afterwards. Not parallel: DockerConfig is global.
func pinAgentImageForTest(t *testing.T, img string) {
	t.Helper()
	saved := DockerConfig
	t.Cleanup(func() { DockerConfig = saved })
	DockerConfig.AgentImage = img
}

func TestAgentImage(t *testing.T) {
	savedVersion := utils.Version
	t.Cleanup(func() { utils.Version = savedVersion })
	utils.Version = "3.4.5"

	for _, tc := range []struct {
		name, pin, want, wantErr string
	}{
		{name: "unpinned derives the build's tag", pin: "", want: "ghcr.io/keploy/keploy:v3.4.5"},
		{name: "blank pin is unpinned", pin: "  ", want: "ghcr.io/keploy/keploy:v3.4.5"},
		{name: "pin to a private registry", pin: "registry.internal:5000/mirror/keploy:v3.4.5", want: "registry.internal:5000/mirror/keploy:v3.4.5"},
		{name: "pin is trimmed", pin: " localhost/keploy-agent:ci\n", want: "localhost/keploy-agent:ci"},
		{name: "pin to an IPv6 registry", pin: "[::1]:5000/keploy:ci", want: "[::1]:5000/keploy:ci"},
		{name: "pin by digest", pin: "registry.internal/keploy@sha256:" + strings.Repeat("a", 64), want: "registry.internal/keploy@sha256:" + strings.Repeat("a", 64)},
		{name: "a bare image ID is refused", pin: strings.Repeat("a", 64), wantErr: "not an image reference"},
		{name: "shell metacharacters are refused", pin: "localhost/keploy;touch /tmp/x", wantErr: "not an image reference"},
		{name: "a second word is refused", pin: "localhost/keploy:ci --privileged", wantErr: "not an image reference"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pinAgentImageForTest(t, tc.pin)
			DockerConfig.DockerImage = "ghcr.io/keploy/keploy"
			got, err := AgentImage()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("AgentImage() = %q, %v; want an error containing %q", got, err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("AgentImage() = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

// The compose agent service runs the pinned image: a local cloud replay or
// `keploy test` of a compose app with a mirrored agent image must not pull
// DockerImage's tag for this build instead.
func TestGenerateKeployAgentService_RunsThePinnedAgentImage(t *testing.T) {
	gen := func(t *testing.T) (string, error) {
		t.Helper()
		node, err := (&Impl{logger: zap.NewNop(), conf: &config.Config{}}).GenerateKeployAgentService(models.SetupOptions{
			KeployContainer: "keploy-agent",
			AgentPort:       16789,
			ProxyPort:       16790,
			DnsPort:         16791,
			Mode:            models.MODE_TEST,
		})
		if err != nil {
			return "", err
		}
		img := mappingValue(node, "image")
		if img == nil {
			t.Fatal("the agent service has no image")
		}
		return img.Value, nil
	}

	pinAgentImageForTest(t, "localhost/keploy-agent-pin:ci")
	got, err := gen(t)
	if err != nil {
		t.Fatalf("GenerateKeployAgentService: %v", err)
	}
	if got != "localhost/keploy-agent-pin:ci" {
		t.Fatalf("the agent service runs %q, not the pinned localhost/keploy-agent-pin:ci", got)
	}

	DockerConfig.AgentImage = ""
	got, err = gen(t)
	if err != nil {
		t.Fatalf("GenerateKeployAgentService: %v", err)
	}
	if want := DockerConfig.DockerImage + ":v" + utils.Version; got != want {
		t.Fatalf("unpinned, the agent service runs %q, want %q", got, want)
	}

	DockerConfig.AgentImage = "localhost/keploy-agent-pin:ci;id"
	if _, err := gen(t); err == nil || !strings.Contains(err.Error(), "not an image reference") {
		t.Fatalf("an invalid pin gave %v, want an error naming it", err)
	}
}

// The docker-run agent (the linux case, the one that executes here) runs
// the pinned image as one quoted word of the shell command, and a pin that
// is not a reference never reaches it.
func TestGetAlias_RunsThePinnedAgentImage(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("getAlias switches on runtime.GOOS; only the linux case executes here")
	}
	opts := models.SetupOptions{
		KeployContainer: "keploy-test",
		AgentPort:       16789,
		ProxyPort:       16790,
		DnsPort:         16791,
		ClientNSPID:     4242,
		Mode:            models.MODE_TEST,
	}

	for _, pin := range []string{"localhost/keploy-agent-pin:ci", "[::1]:5000/keploy-agent-pin:ci"} {
		pinAgentImageForTest(t, pin)
		alias, err := getAlias(context.Background(), zap.NewNop(), opts, &config.Config{})
		if err != nil {
			t.Fatalf("getAlias: %v", err)
		}
		if want := " --rm '" + pin + "' --client-pid "; !strings.Contains(alias, want) {
			t.Fatalf("the docker-run agent does not run the pinned image as one quoted word (want %q).\ngot: %s", want, alias)
		}
		if def := DockerConfig.DockerImage + ":v" + utils.Version; strings.Contains(alias, def) {
			t.Fatalf("the docker-run agent still names the derived image %q.\ngot: %s", def, alias)
		}
	}

	DockerConfig.AgentImage = "localhost/keploy-agent-pin:ci;touch /tmp/pwned"
	alias, err := getAlias(context.Background(), zap.NewNop(), opts, &config.Config{})
	if err == nil || !strings.Contains(err.Error(), "not an image reference") {
		t.Fatalf("an invalid pin gave %v, want an error naming it; alias: %s", err, alias)
	}
}
