package docker

import (
	"context"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"
)

// TestGetAlias_AgentExtraCapsAndSecurityOpts verifies that embedder-configured
// AgentExtraCaps and AgentExtraSecurityOpts are validated, deduplicated,
// safely quoted for sh -c, and omitted when unset.
// Not parallel: mutates package-global DockerConfig.
func TestGetAlias_AgentExtraCapsAndSecurityOpts(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("getAlias switches on runtime.GOOS; the linux arm only executes here")
	}
	prevCaps := DockerConfig.AgentExtraCaps
	prevOpts := DockerConfig.AgentExtraSecurityOpts
	t.Cleanup(func() {
		DockerConfig.AgentExtraCaps = prevCaps
		DockerConfig.AgentExtraSecurityOpts = prevOpts
	})

	opts := models.SetupOptions{KeployContainer: "keploy-test", AgentPort: 16790, Mode: models.MODE_RECORD}

	DockerConfig.AgentExtraCaps = nil
	DockerConfig.AgentExtraSecurityOpts = nil
	baseAlias, err := getAlias(context.Background(), zap.NewNop(), opts, &config.Config{})
	require.NoError(t, err)
	require.NotContains(t, baseAlias, "--cap-add=SYS_ADMIN")
	require.NotContains(t, baseAlias, "seccomp=unconfined")
	require.NotContains(t, baseAlias, "apparmor=unconfined")

	// Case-insensitive and CAP_-prefixed caps deduplicate; '=' vs ':' security
	// opts deduplicate; SELinux MCS colons after the first separator stay distinct.
	DockerConfig.AgentExtraCaps = []string{"BPF", "CAP_BPF", "bpf", "cap_sys_admin", "  ", "SYS_ADMIN"}
	DockerConfig.AgentExtraSecurityOpts = []string{
		"label:disable",
		"seccomp=unconfined",
		"seccomp:unconfined",
		"apparmor=unconfined",
		"label=level:s0:c1,c2",
		"label=level:s0:c1,c3",
		"",
	}
	extraAlias, err := getAlias(context.Background(), zap.NewNop(), opts, &config.Config{})
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(extraAlias, "--cap-add=BPF"), "baseline cap must not duplicate: %s", extraAlias)
	require.Equal(t, 1, strings.Count(extraAlias, "--cap-add=SYS_ADMIN"), "extra cap must appear once: %s", extraAlias)
	require.Equal(t, 1, strings.Count(extraAlias, "--security-opt label=disable"), "label:disable must dedup against engine label=disable: %s", extraAlias)
	require.NotContains(t, extraAlias, "label:disable", "duplicate colon form must not be emitted: %s", extraAlias)
	require.Equal(t, 1, strings.Count(extraAlias, "--security-opt seccomp=unconfined"), "extra seccomp opt must appear once: %s", extraAlias)
	require.NotContains(t, extraAlias, "seccomp:unconfined")
	require.Equal(t, 1, strings.Count(extraAlias, "--security-opt apparmor=unconfined"), "extra apparmor opt must appear once: %s", extraAlias)
	require.Contains(t, extraAlias, "--security-opt label=level:s0:c1,c2")
	require.Contains(t, extraAlias, "--security-opt label=level:s0:c1,c3")

	// Unsafe shell characters or whitespace in AgentExtraSecurityOpts must be
	// single-quoted via aliasWord so they never split or execute in sh -c.
	DockerConfig.AgentExtraCaps = nil
	DockerConfig.AgentExtraSecurityOpts = []string{"seccomp=/opt/my profiles/$HOME/p.json"}
	quotedAlias, err := getAlias(context.Background(), zap.NewNop(), opts, &config.Config{})
	require.NoError(t, err)
	require.Contains(t, quotedAlias, "--security-opt 'seccomp=/opt/my profiles/$HOME/p.json'")

	// Invalid capabilities (whitespace or shell metacharacters) must be rejected.
	for _, bad := range []string{"SYS_ADMIN --privileged", "SYS_ADMIN;id", "CAP_", "NET-ADMIN"} {
		DockerConfig.AgentExtraCaps = []string{bad}
		DockerConfig.AgentExtraSecurityOpts = nil
		_, err := getAlias(context.Background(), zap.NewNop(), opts, &config.Config{})
		require.Error(t, err, "invalid capability %q must be rejected", bad)
	}
}

// TestGenerateKeployAgentService_AgentExtraCapsAndSecurityOpts verifies that
// docker compose agent generation validates, deduplicates (including CAP_
// prefix and first-separator ':'/'='), escapes '$' for compose interpolation,
// and applies extras ONLY to the keploy-agent service (never to app services).
// Not parallel: mutates package-global DockerConfig and cgroupV2AvailableOnHost.
func TestGenerateKeployAgentService_AgentExtraCapsAndSecurityOpts(t *testing.T) {
	origCgroup := cgroupV2AvailableOnHost
	prevCaps := DockerConfig.AgentExtraCaps
	prevOpts := DockerConfig.AgentExtraSecurityOpts
	t.Cleanup(func() {
		cgroupV2AvailableOnHost = origCgroup
		DockerConfig.AgentExtraCaps = prevCaps
		DockerConfig.AgentExtraSecurityOpts = prevOpts
	})
	cgroupV2AvailableOnHost = func() bool { return true }

	gen := func() (*yaml.Node, error) {
		t.Helper()
		return (&Impl{
			logger: zap.NewNop(),
			conf:   &config.Config{},
		}).GenerateKeployAgentService(models.SetupOptions{
			KeployContainer: "keploy-agent",
			AgentPort:       16789,
			ProxyPort:       16790,
			DnsPort:         16791,
			Mode:            models.MODE_RECORD,
		})
	}

	DockerConfig.AgentExtraCaps = nil
	DockerConfig.AgentExtraSecurityOpts = nil
	base, err := gen()
	require.NoError(t, err)
	require.False(t, sequenceContains(mappingValue(base, "cap_add"), "SYS_ADMIN"))
	require.False(t, sequenceContains(mappingValue(base, "security_opt"), "seccomp=unconfined"))
	require.False(t, sequenceContains(mappingValue(base, "security_opt"), "apparmor=unconfined"))

	DockerConfig.AgentExtraCaps = []string{"CAP_BPF", "bpf", "cap_sys_admin", "  ", "SYS_ADMIN"}
	DockerConfig.AgentExtraSecurityOpts = []string{
		"label:disable",
		"seccomp=unconfined",
		"apparmor=unconfined",
		"seccomp:unconfined",
		"seccomp=/opt/$PROFILE/p.json",
		"label=level:s0:c1,c2",
		"label=level:s0:c1,c3",
		"",
	}
	extra, err := gen()
	require.NoError(t, err)
	caps := mappingValue(extra, "cap_add")
	sec := mappingValue(extra, "security_opt")
	require.True(t, sequenceContains(caps, "SYS_ADMIN"))
	require.True(t, sequenceContains(sec, "seccomp=unconfined"))
	require.True(t, sequenceContains(sec, "apparmor=unconfined"))
	require.True(t, sequenceContains(sec, "seccomp=/opt/$$PROFILE/p.json"), "compose '$' must be escaped: %s", formatSequence(sec))
	require.True(t, sequenceContains(sec, "label=level:s0:c1,c2"))
	require.True(t, sequenceContains(sec, "label=level:s0:c1,c3"))

	bpfCount, sysAdminCount := 0, 0
	for _, n := range caps.Content {
		switch n.Value {
		case "BPF":
			bpfCount++
		case "SYS_ADMIN":
			sysAdminCount++
		}
	}
	require.Equal(t, 1, bpfCount, "BPF must not duplicate across CAP_BPF/bpf: %s", formatSequence(caps))
	require.Equal(t, 1, sysAdminCount, "SYS_ADMIN must not duplicate: %s", formatSequence(caps))

	labelDisableCount, seccompCount := 0, 0
	for _, n := range sec.Content {
		if n.Value == "label=disable" || n.Value == "label:disable" {
			labelDisableCount++
		}
		if n.Value == "seccomp=unconfined" || n.Value == "seccomp:unconfined" {
			seccompCount++
		}
	}
	require.Equal(t, 1, labelDisableCount, "label:disable must dedup against engine label=disable: %s", formatSequence(sec))
	require.Equal(t, 1, seccompCount, "seccomp opt must not duplicate across = and :: %s", formatSequence(sec))

	// On cgroup v1 (which already adds apparmor:unconfined), apparmor=unconfined
	// must deduplicate instead of emitting both forms.
	cgroupV2AvailableOnHost = func() bool { return false }
	v1, err := gen()
	require.NoError(t, err)
	apparmorCount := 0
	for _, n := range mappingValue(v1, "security_opt").Content {
		if strings.HasPrefix(n.Value, "apparmor") {
			apparmorCount++
		}
	}
	require.Equal(t, 1, apparmorCount, "apparmor opt must deduplicate on cgroup v1")

	// Invalid capabilities must fail compose agent generation too.
	cgroupV2AvailableOnHost = func() bool { return true }
	DockerConfig.AgentExtraCaps = []string{"SYS_ADMIN --privileged"}
	_, err = gen()
	require.Error(t, err)

	// ModifyComposeForAgent must attach extras ONLY to keploy-agent, never to
	// the user's application service.
	DockerConfig.AgentExtraCaps = []string{"SYS_ADMIN"}
	DockerConfig.AgentExtraSecurityOpts = []string{"seccomp=unconfined", "apparmor=unconfined"}
	var compose Compose
	require.NoError(t, yaml.Unmarshal([]byte("services:\n  app:\n    image: example/app:1\n"), &compose))
	impl := &Impl{logger: zap.NewNop(), conf: &config.Config{}}
	require.NoError(t, impl.ModifyComposeForAgent(&compose, models.SetupOptions{
		KeployContainer: "keploy-agent",
		Container:       "app",
		AgentPort:       16789,
		ProxyPort:       16790,
		DnsPort:         16791,
		Mode:            models.MODE_RECORD,
	}, "app"))

	services := &compose.Services
	agentSvc := mappingValue(services, "keploy-agent")
	appSvc := mappingValue(services, "app")
	require.NotNil(t, agentSvc)
	require.NotNil(t, appSvc)
	require.True(t, sequenceContains(mappingValue(agentSvc, "cap_add"), "SYS_ADMIN"))
	require.True(t, sequenceContains(mappingValue(agentSvc, "security_opt"), "seccomp=unconfined"))
	require.True(t, sequenceContains(mappingValue(agentSvc, "security_opt"), "apparmor=unconfined"))
	require.Nil(t, mappingValue(appSvc, "cap_add"), "app service must never receive agent cap_add")
	require.Nil(t, mappingValue(appSvc, "security_opt"), "app service must never receive agent security_opt")
}
