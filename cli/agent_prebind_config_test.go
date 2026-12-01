package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// handRunAgentPorts runs a hand-run native agent (it pre-binds, as on macOS
// and Windows) with args and returns the ports its provider's config was
// given, those it bound.
func handRunAgentPorts(t *testing.T, args ...string) (proxyPort, dnsPort uint32) {
	t.Helper()
	origPreBind := agentPreBindsProxyPorts
	agentPreBindsProxyPorts = func(isDocker bool) bool { return !isDocker }
	t.Cleanup(func() { agentPreBindsProxyPorts = origPreBind })
	utils.ErrCode = 0
	t.Cleanup(func() { utils.ErrCode = 0 })

	providerCfg := config.New()
	factory := preBindInspectFactory{onGetService: func(context.Context) (interface{}, error) {
		return nil, errors.New("stop after inspection")
	}}
	cmd := Agent(context.Background(), zap.NewNop(), config.New(), factory, &separateProviderConfigurator{cfg: providerCfg})
	cmd.SetArgs(args)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	return providerCfg.ProxyPort, providerCfg.DNSPort
}

// freePortPair returns a proxy and a DNS port free on this machine now.
func freePortPair(t *testing.T) (proxyPort, dnsPort uint32) {
	t.Helper()
	pb, err := proxy.PreBindPorts(context.Background(), zap.NewNop(), 0, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	defer pb.CloseUnused()
	return pb.ProxyPort, pb.DNSPort
}

func writePorts(t *testing.T, path string, proxyPort, dnsPort uint32) {
	t.Helper()
	if err := os.WriteFile(path, []byte(fmt.Sprintf("proxyPort: %d\ndnsPort: %d\n", proxyPort, dnsPort)), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A hand-run agent that omits --proxy-port and --dns-port binds the ports of
// the config the CLI reads (PreProcessFlags): the same file, keploy.yaml before
// keploy.yml (loader.Find), with the folder's <dir>.keploy.yml override over it;
// an explicit flag still wins.
func TestAHandRunAgentBindsThePortsOfTheConfigTheCLIReads(t *testing.T) {
	t.Run("keploy.yaml", func(t *testing.T) {
		yp, yd := freePortPair(t)
		dir := t.TempDir()
		writePorts(t, filepath.Join(dir, "keploy.yaml"), yp, yd)
		if p, d := handRunAgentPorts(t, "--config-path", dir); p != yp || d != yd {
			t.Fatalf("the agent bound (%d, %d); want keploy.yaml's (%d, %d)", p, d, yp, yd)
		}
	})
	t.Run("keploy.yaml before keploy.yml", func(t *testing.T) {
		ap, ad := freePortPair(t)
		bp, bd := freePortPair(t)
		dir := t.TempDir()
		writePorts(t, filepath.Join(dir, "keploy.yaml"), ap, ad)
		writePorts(t, filepath.Join(dir, "keploy.yml"), bp, bd)
		if p, d := handRunAgentPorts(t, "--config-path", dir); p != ap || d != ad {
			t.Fatalf("the agent bound (%d, %d); want keploy.yaml's (%d, %d), the file the CLI reads (keploy.yml has %d, %d)", p, d, ap, ad, bp, bd)
		}
	})
	t.Run("the folder's override", func(t *testing.T) {
		bp, bd := freePortPair(t)
		op, od := freePortPair(t)
		cfgDir := t.TempDir()
		writePorts(t, filepath.Join(cfgDir, "keploy.yml"), bp, bd)
		appDir := filepath.Join(t.TempDir(), "app")
		if err := os.Mkdir(appDir, 0o700); err != nil {
			t.Fatal(err)
		}
		writePorts(t, filepath.Join(appDir, "app.keploy.yml"), op, od)
		t.Chdir(appDir)
		if p, d := handRunAgentPorts(t, "--config-path", cfgDir); p != op || d != od {
			t.Fatalf("the agent bound (%d, %d); want the override's (%d, %d) (keploy.yml has %d, %d)", p, d, op, od, bp, bd)
		}
	})
	t.Run("an explicit flag wins", func(t *testing.T) {
		yp, yd := freePortPair(t)
		fp, fd := freePortPair(t)
		dir := t.TempDir()
		writePorts(t, filepath.Join(dir, "keploy.yml"), yp, yd)
		p, d := handRunAgentPorts(t, "--config-path", dir, "--proxy-port", fmt.Sprint(fp), "--dns-port", fmt.Sprint(fd))
		if p != fp || d != fd {
			t.Fatalf("the agent bound (%d, %d); want the flags' (%d, %d) over keploy.yml's (%d, %d)", p, d, fp, fd, yp, yd)
		}
	})
}
