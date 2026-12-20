package provider

import (
	"reflect"
	"testing"

	"github.com/spf13/viper"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/containerkey"
	"go.keploy.io/server/v3/pkg/agent/proxy"
)

// A native agent is told its client's Docker endpoint (sudo drops
// DOCKER_HOST), through a hidden flag, and resolves container keys there.
func TestAgentDockerHostFlagSetsTheEndpoint(t *testing.T) {
	var got []string
	prev := setDockerHost
	setDockerHost = func(h string) { got = append(got, h) }
	t.Cleanup(func() { setDockerHost = prev })

	runAgentFlags(t, "--"+containerkey.AgentFlag+"=unix:///run/user/1000/docker.sock")
	if len(got) != 1 || got[0] != "unix:///run/user/1000/docker.sock" {
		t.Fatalf("--%s set the endpoint %q; want it once", containerkey.AgentFlag, got)
	}
	got = nil
	runAgentFlags(t)
	if len(got) != 0 {
		t.Fatalf("without the flag the endpoint was set to %q", got)
	}

	viper.Reset()
	cmd, _ := newAgentCmdForTest(t, config.New())
	if f := cmd.Flags().Lookup(containerkey.AgentFlag); f == nil || !f.Hidden {
		t.Fatalf("`keploy agent` has no hidden --%s flag: %+v", containerkey.AgentFlag, f)
	}
}

// An agent in keploy's container has no Docker socket, so it names container
// destinations from the list its keploy CLI pushes.
func TestDockerModeAgentTakesPushedContainers(t *testing.T) {
	calls := 0
	prev := usePushedContainers
	usePushedContainers = func() { calls++ }
	t.Cleanup(func() { usePushedContainers = prev })

	runAgentFlags(t, "--is-docker")
	if calls != 1 {
		t.Fatalf("a docker-mode agent took pushed containers %d times, want once", calls)
	}
	runAgentFlags(t)
	if calls != 1 {
		t.Fatal("a native agent took pushed containers")
	}
}

// CI's lanes run the agent's exact view in verify mode, which reaches the agent
// through --exact-view-verify: the agent turns the mode on from it, and makes
// no call without it.
func TestAgentExactViewVerifyFlagTurnsTheModeOn(t *testing.T) {
	var set []bool
	prev := setExactViewVerify
	setExactViewVerify = func(on bool) { set = append(set, on) }
	t.Cleanup(func() { setExactViewVerify = prev })

	t.Setenv(proxy.ExactViewVerifyEnv, "")
	runAgentFlags(t, "--"+proxy.ExactViewVerifyFlag)
	if !reflect.DeepEqual(set, []bool{true}) {
		t.Fatalf("`keploy agent --%s` set the verify mode %v, want [true]", proxy.ExactViewVerifyFlag, set)
	}
	set = nil
	t.Setenv(proxy.ExactViewVerifyEnv, "1")
	runAgentFlags(t)
	if len(set) != 0 {
		t.Fatalf("`keploy agent` without --%s set the verify mode %v, want no call: the flag alone decides", proxy.ExactViewVerifyFlag, set)
	}
}
