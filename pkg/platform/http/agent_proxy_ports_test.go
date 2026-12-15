package http

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"runtime"
	"slices"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/sync/errgroup"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/utils"
)

// holdPort holds a free port, one the kernel picks (":0"), with a TCP
// listener until the test ends: no other process can take it once it is
// picked, and no two ports a row holds meet.
func holdPort(t *testing.T) (uint32, net.Listener) {
	t.Helper()
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatalf("hold a free port: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return uint32(ln.Addr().(*net.TCPAddr).Port), ln
}

// heldTCPPort is a free port this test then holds with a TCP listener, as
// another keploy run's agent would, until the test ends (holdPort).
func heldTCPPort(t *testing.T) uint32 {
	t.Helper()
	p, _ := holdPort(t)
	return p
}

func portsClient(proxy, dns uint32) (*AgentClient, *observer.ObservedLogs) {
	core, logs := observer.New(zapcore.WarnLevel)
	return &AgentClient{logger: zap.New(core), conf: &config.Config{ProxyPort: proxy, DNSPort: dns}}, logs
}

// Every agent — native on Linux, macOS or Windows, or in Docker — is handed
// the configured proxy and DNS ports unchecked even while another socket holds
// them: the agent binds and holds them itself without any CLI check-then-bind
// window (Proxy.bindOrMove on Linux/Docker, proxy.PreBindPorts before hook
// construction on macOS/Windows), and reports the final bound ports back on
// /agent/health.
func TestEveryAgentIsHandedTheConfiguredPortsUnchecked(t *testing.T) {
	for _, c := range []struct {
		name   string
		docker bool
	}{
		{"native (" + runtime.GOOS + ")", false},
		{"in Docker", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			proxy, dns := heldTCPPort(t), heldTCPPort(t)
			a, logs := portsClient(proxy, dns)
			agentPort, gotProxy, gotDNS, err := a.agentPorts(c.docker)
			if err != nil || gotProxy != proxy || gotDNS != dns || agentPort == proxy || agentPort == dns {
				t.Fatalf("agentPorts = %d, %d, %d, %v; want the configured %d, %d, as they are, and the agent elsewhere", agentPort, gotProxy, gotDNS, err, proxy, dns)
			}
			if n := logs.Len(); n != 0 {
				t.Fatalf("the CLI said %d lines (%v); the agent's bind says a move", n, logs.All())
			}
		})
	}
}

// waitForAgent reads the agent's bound proxy and DNS ports from /agent/health
// headers and records them in a.conf so the CLI always knows the actual ports
// the agent bound (including when the agent moved off a taken default port).
func TestWaitForAgentRecordsBoundProxyAndDNSPortsFromHealth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(provenswitch.HealthHeader, provenswitch.State())
		w.Header().Set(models.AgentProxyPortHeader, "61401")
		w.Header().Set(models.AgentDNSPortHeader, "61402")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`"OK"`))
	}))
	t.Cleanup(srv.Close)

	a := &AgentClient{
		logger: zap.NewNop(),
		conf: &config.Config{
			ProxyPort: 16789,
			DNSPort:   26789,
		},
	}
	a.conf.Agent.ProxyPort = 16789
	a.conf.Agent.DnsPort = 26789
	a.conf.SetAgentURI(srv.URL)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.waitForAgent(ctx, make(chan error, 1), false, models.SetupOptions{}); err != nil {
		t.Fatalf("waitForAgent: %v", err)
	}
	if a.conf.ProxyPort != 61401 || a.conf.Agent.ProxyPort != 61401 {
		t.Fatalf("proxy port = conf:%d agent:%d; want 61401", a.conf.ProxyPort, a.conf.Agent.ProxyPort)
	}
	if a.conf.DNSPort != 61402 || a.conf.Agent.DnsPort != 61402 {
		t.Fatalf("DNS port = conf:%d agent:%d; want 61402", a.conf.DNSPort, a.conf.Agent.DnsPort)
	}

	// Invalid or missing headers leave the existing ports untouched.
	a.recordBoundProxyPorts(http.Header{
		models.AgentProxyPortHeader: {"not-a-port"},
		models.AgentDNSPortHeader:   {"70000"},
	})
	if a.conf.ProxyPort != 61401 || a.conf.DNSPort != 61402 {
		t.Fatalf("invalid headers overwrote ports: %d / %d", a.conf.ProxyPort, a.conf.DNSPort)
	}
}

// When a native agent exits before ready with a taken-port boot report,
// startNativeAgent must not fail the caller's errgroup (which would cancel
// setupCtx before RetryAgentSetup can start the next attempt).
func TestNativeAgentTakenPortExitAllowsRetryAgentSetup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in uses /bin/sh")
	}
	cmdFn, cachedFn, ptyFn, look := newNativeAgentCommand, sudoCredentialsCached, needsAgentPTY, bootLook
	t.Cleanup(func() {
		newNativeAgentCommand, sudoCredentialsCached, needsAgentPTY, bootLook = cmdFn, cachedFn, ptyFn, look
	})
	bootLook = time.Hour
	sudoCredentialsCached = func() bool { return true }
	needsAgentPTY = func() bool { return false }

	const failure = "the proxy's port 16789 is taken: bind: address already in use"
	report, err := json.Marshal(utils.BootProgress{Failed: true, ExitCode: 1, Failure: failure, PortTaken: true})
	if err != nil {
		t.Fatal(err)
	}

	grp, gctx := errgroup.WithContext(context.Background())
	ctx, cancel := context.WithCancel(context.WithValue(gctx, models.ErrGroupKey, grp))
	defer func() {
		cancel()
		_ = grp.Wait()
	}()

	attempts := 0
	err = pkg.RetryAgentSetup(ctx, zap.NewNop(), func(c context.Context, attempt int) error {
		attempts = attempt
		if attempt == 1 {
			run := newAgentRun()
			newNativeAgentCommand = func(string, []string, bool) *exec.Cmd {
				return exec.Command("sh", "-c", `printf '%s' "$1" > "$2"; exit 1`, "sh", string(report), run.bootReport)
			}
			a := clientFor(newStandIn(t, drops).url)
			a.conf.Agent.AgentURI = ""
			a.agentCancel = func() {}
			a.run = run
			exited := make(chan error, 1)
			if err := a.startNativeAgent(c, models.SetupOptions{AgentPort: 26795, ProxyPort: 16789, DnsPort: 26797}, exited, run); err != nil {
				return err
			}
			return waitWithin(t, a, c, exited)
		}
		// Second attempt must see an uncancelled context.
		if c.Err() != nil {
			t.Fatalf("attempt 2 received cancelled context: %v", c.Err())
		}
		return nil
	})
	if err != nil || attempts != 2 {
		t.Fatalf("RetryAgentSetup = %v after %d attempt(s); want nil on attempt 2", err, attempts)
	}
}

// agentPorts draws the agent's port off the configured proxy's and DNS
// server's, and fails with what failed.
func TestAgentPortsKeepTheConfiguredPortsForTheProxyAndTheDNSServer(t *testing.T) {
	defer func(h func(...uint32) (uint32, error)) { hostPort = h }(hostPort)
	var excluded []uint32
	hostPort = func(exclude ...uint32) (uint32, error) {
		excluded = exclude
		return 40000, nil
	}
	a, _ := portsClient(16789, 26789)
	if agentPort, proxy, dns, err := a.agentPorts(false); err != nil || agentPort != 40000 || proxy != 16789 || dns != 26789 {
		t.Fatalf("agentPorts = %d, %d, %d, %v; want the agent on 40000, the picker's port, and the configured ones", agentPort, proxy, dns, err)
	}
	if !slices.Equal(excluded, []uint32{16789, 26789}) {
		t.Fatalf("the agent's port was drawn excluding %v; want the configured proxy's and DNS server's, 16789 and 26789", excluded)
	}

	stop := errors.New("no port")
	hostPort = func(...uint32) (uint32, error) { return 0, stop }
	if _, _, _, err := a.agentPorts(false); !errors.Is(err, stop) {
		t.Fatalf("agentPorts: %v; want the agent's picker's error", err)
	}
}

// The agent's own port is never one its proxy or DNS server is handed: those
// are not bound when it is drawn, so its picker's search skips them. In a band
// whose free ports are the proxy's and one other, it is the other, for a
// native agent and a Docker one. It drew again while it got a kept port, 16
// times, and then failed, the other port free all along: in such a band most
// draws return the kept one, and here every draw that may does.
func TestAgentPortForSkipsTheProxysAndDNSServersPorts(t *testing.T) {
	defer func(h, c func(...uint32) (uint32, error)) { hostPort, containerPort = h, c }(hostPort, containerPort)
	const proxy, dns, other uint32 = 65532, 26789, 65534
	band := func(exclude ...uint32) (uint32, error) {
		for _, port := range []uint32{proxy, other} {
			if !slices.Contains(exclude, port) {
				return port, nil
			}
		}
		return 0, errors.New("every free port of the band excluded")
	}
	for _, docker := range []bool{false, true} {
		hostPort, containerPort = band, band
		if got, err := agentPortFor(docker, proxy, dns); err != nil || got != other {
			t.Fatalf("docker %v: agentPortFor = %d, %v; want %d, the band's free port that is not the proxy's", docker, got, err, other)
		}
	}
	stop := errors.New("no port")
	hostPort = func(...uint32) (uint32, error) { return 0, stop }
	if _, err := agentPortFor(false, proxy, dns); !errors.Is(err, stop) {
		t.Fatalf("agentPortFor: %v; want the picker's error", err)
	}
}
