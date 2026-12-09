//go:build linux

package docker

import (
	"strings"
	"testing"

	"go.keploy.io/server/v3/config"
	hookslinux "go.keploy.io/server/v3/pkg/agent/hooks/linux"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// KEPLOY_INGRESS_CLIENT_ADDR, which turns off naming each recorded call's
// real caller to the app, is read by the agent. In docker mode the agent runs
// in its own container, which gets only what keploy hands it, so both the
// docker run alias and the compose service carry it when the user set it, as
// the user set it, and not otherwise. A value that is not a plain word is not
// handed on: the agent would not know it and would leave naming on anyway.
func TestTheAgentsContainerIsHandedTheIngressClientAddrSwitch(t *testing.T) {
	if agentIngressClientAddrEnv != hookslinux.IngressClientAddrEnv {
		t.Fatalf("the agent container is given %q, but the agent reads %q", agentIngressClientAddrEnv, hookslinux.IngressClientAddrEnv)
	}
	runEnv := func(t *testing.T) string {
		t.Helper()
		prev := DockerConfig.Envs
		t.Cleanup(func() { DockerConfig.Envs = prev })
		DockerConfig.Envs = map[string]string{}
		setAgentEnvs(&config.Config{InstallationID: "install-1"})
		return GenerateDockerEnvs(DockerConfig)
	}
	composeEnv := func(t *testing.T) []string {
		t.Helper()
		node, err := (&Impl{logger: zap.NewNop(), conf: &config.Config{}}).GenerateKeployAgentService(models.SetupOptions{
			KeployContainer: "keploy-agent",
			AgentPort:       16789,
			ProxyPort:       16790,
			DnsPort:         16791,
			Mode:            models.MODE_RECORD,
		})
		if err != nil {
			t.Fatalf("GenerateKeployAgentService: %v", err)
		}
		env := mappingValue(node, "environment")
		if env == nil {
			t.Fatal("expected an environment block")
		}
		var out []string
		for _, n := range env.Content {
			out = append(out, n.Value)
		}
		return out
	}
	for _, r := range []struct {
		name, set, want string
	}{
		{"off", "off", "off"},
		{"false, any case", "FALSE", "FALSE"},
		{"on", "on", "on"},
		{"spaces around", " no ", "no"},
		{"not set", "", ""},
		{"not a plain word", "off'; id; '", ""},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Setenv(agentIngressClientAddrEnv, r.set)

			run := runEnv(t)
			wantRun := "-e " + agentIngressClientAddrEnv + "='" + r.want + "'"
			if r.want != "" && !strings.Contains(run, wantRun) {
				t.Errorf("docker run is given %q, want it to carry %s", run, wantRun)
			}
			if r.want == "" && strings.Contains(run, agentIngressClientAddrEnv) {
				t.Errorf("docker run is given %q, but it should not carry %s", run, agentIngressClientAddrEnv)
			}

			var got []string
			for _, e := range composeEnv(t) {
				if strings.HasPrefix(e, agentIngressClientAddrEnv+"=") {
					got = append(got, e)
				}
			}
			if r.want != "" && (len(got) != 1 || got[0] != agentIngressClientAddrEnv+"="+r.want) {
				t.Errorf("the compose service carries %q, want exactly %s=%s", got, agentIngressClientAddrEnv, r.want)
			}
			if r.want == "" && len(got) != 0 {
				t.Errorf("the compose service carries %q, but it should not carry %s", got, agentIngressClientAddrEnv)
			}
		})
	}
}
