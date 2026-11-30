package docker

import (
	"context"
	"runtime"
	"strings"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestAgentPortAndNetworkFlagsQuoteThroughAliasWord(t *testing.T) {
	gotPorts, err := agentPortFlagsForOS("linux", []string{
		"-p [::1]:8080:80",
		"-p 127.0.0.1:9090:90/tcp",
		"--publish [::]:443:443",
		"-p ",
		"--publish",
		"",
	})
	if err != nil {
		t.Fatalf("agentPortFlagsForOS(linux): %v", err)
	}
	wantPorts := " -p '[::1]:8080:80' -p '127.0.0.1:9090:90/tcp' --publish '[::]:443:443'"
	if gotPorts != wantPorts {
		t.Fatalf("ports = %q, want %q", gotPorts, wantPorts)
	}

	gotNets, err := agentNetworkFlagsForOS("linux", []string{"shop", "net$(id)", ""})
	if err != nil {
		t.Fatalf("agentNetworkFlagsForOS(linux): %v", err)
	}
	wantNets := " --network 'shop' --network 'net$(id)'"
	if gotNets != wantNets {
		t.Fatalf("networks = %q, want %q", gotNets, wantNets)
	}

	if _, err := agentPortFlagsForOS("windows", []string{"-p 8080:80&calc"}); err == nil {
		t.Fatal("expected windows cmd operator refusal for AppPorts")
	}
	if _, err := agentNetworkFlagsForOS("windows", []string{"shop|evil"}); err == nil {
		t.Fatal("expected windows cmd operator refusal for AppNetworks")
	}
}

func TestGetAliasQuotesAppPortsAndNetworks(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("getAlias linux arm only runs on linux")
	}
	opts := models.SetupOptions{
		KeployContainer: "keploy-agent-test",
		AgentPort:       16789,
		ProxyPort:       16789,
		DnsPort:         26789,
		AppPorts:        []string{"-p [::1]:8080:80"},
		AppNetworks:     []string{"my-net"},
	}
	alias, err := getAlias(context.Background(), zap.NewNop(), opts, &config.Config{})
	if err != nil {
		t.Fatalf("getAlias: %v", err)
	}
	if !strings.Contains(alias, " -p '[::1]:8080:80'") {
		t.Fatalf("alias did not quote IPv6 port spec:\n%s", alias)
	}
	if !strings.Contains(alias, " --network 'my-net'") {
		t.Fatalf("alias did not quote network name:\n%s", alias)
	}
}
