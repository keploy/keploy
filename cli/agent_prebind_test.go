package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/token"
	"go.keploy.io/server/v3/pkg/neterr"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

type preBindInspectFactory struct {
	onGetService func(ctx context.Context) (interface{}, error)
}

func (f preBindInspectFactory) GetService(ctx context.Context, _ string) (interface{}, error) {
	return f.onGetService(ctx)
}

type dockerFlagConfigurator struct{ noFlags }

func (dockerFlagConfigurator) AddFlags(cmd *cobra.Command) error {
	cmd.Flags().Bool("is-docker", false, "")
	return nil
}

type separateProviderConfigurator struct {
	cfg        *config.Config
	onValidate func(cmd *cobra.Command) error
}

func (c *separateProviderConfigurator) AddFlags(cmd *cobra.Command) error {
	cmd.Flags().Bool("is-docker", false, "")
	cmd.Flags().String("config-path", ".", "")
	cmd.Flags().Uint32("port", 0, "")
	cmd.Flags().Uint32("proxy-port", 16789, "")
	cmd.Flags().Uint32("dns-port", 26789, "")
	return nil
}

func (c *separateProviderConfigurator) ValidateFlags(context.Context, *cobra.Command) error {
	return nil
}

func (c *separateProviderConfigurator) Validate(_ context.Context, cmd *cobra.Command) error {
	if c.onValidate != nil {
		return c.onValidate(cmd)
	}
	p, err := cmd.Flags().GetUint32("proxy-port")
	if err != nil {
		return err
	}
	d, err := cmd.Flags().GetUint32("dns-port")
	if err != nil {
		return err
	}
	c.cfg.ProxyPort, c.cfg.Agent.ProxyPort = p, p
	c.cfg.DNSPort, c.cfg.Agent.DnsPort = d, d
	return nil
}

// TestAgentPreBindsProxyPortsBeforeGetService verifies that on non-Linux
// native agents (macOS, Windows), cli.Agent atomically binds and holds its
// proxy TCP listener and DNS UDP+TCP sockets BEFORE calling GetService (where
// native hooks read cfg.ProxyPort / cfg.DNSPort), updates conf with the moved
// ports, and releases the sockets cleanly if startup fails before StartProxy.
func TestAgentPreBindsProxyPortsBeforeGetService(t *testing.T) {
	origPreBind := agentPreBindsProxyPorts
	agentPreBindsProxyPorts = func(isDocker bool) bool { return !isDocker }
	t.Cleanup(func() { agentPreBindsProxyPorts = origPreBind })

	// Hold the desired proxy and DNS ports so PreBindPorts must move both.
	proxyBlocker, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxyBlocker.Close() })
	takenProxy := uint32(proxyBlocker.Addr().(*net.TCPAddr).Port)

	dnsBlocker, err := net.ListenPacket("udp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dnsBlocker.Close() })
	takenDNS := uint32(dnsBlocker.LocalAddr().(*net.UDPAddr).Port)

	t.Run("native agent pre-binds and holds moved ports before GetService", func(t *testing.T) {
		utils.ErrCode = 0
		t.Cleanup(func() { utils.ErrCode = 0 })

		conf := &config.Config{
			ProxyPort: takenProxy,
			DNSPort:   takenDNS,
		}
		conf.Agent.ProxyPort = takenProxy
		conf.Agent.DnsPort = takenDNS

		var gotProxy, gotDNS uint32
		factory := preBindInspectFactory{
			onGetService: func(ctx context.Context) (interface{}, error) {
				gotProxy, gotDNS = conf.ProxyPort, conf.DNSPort
				if conf.Agent.ProxyPort != gotProxy || conf.Agent.DnsPort != gotDNS {
					t.Errorf("conf.Agent ports (%d, %d) != conf ports (%d, %d)",
						conf.Agent.ProxyPort, conf.Agent.DnsPort, gotProxy, gotDNS)
				}
				if gotProxy == takenProxy || gotProxy == 0 {
					t.Errorf("proxy port did not move off taken %d: got %d", takenProxy, gotProxy)
				}
				if gotDNS == takenDNS || gotDNS == 0 || gotDNS == gotProxy {
					t.Errorf("DNS port did not move off taken %d (proxy %d): got %d", takenDNS, gotProxy, gotDNS)
				}
				// Both ports MUST already be bound and held open by the kernel
				// when GetService (which constructs darwin/windows Hooks) runs.
				if ln, err := net.Listen("tcp", fmt.Sprintf(":%d", gotProxy)); err == nil {
					_ = ln.Close()
					t.Errorf("proxy port %d was NOT held open during GetService", gotProxy)
				} else if !neterr.IsAddrInUse(err) {
					t.Errorf("unexpected error probing held proxy port %d: %v", gotProxy, err)
				}
				if pc, err := net.ListenPacket("udp", fmt.Sprintf(":%d", gotDNS)); err == nil {
					_ = pc.Close()
					t.Errorf("DNS UDP port %d was NOT held open during GetService", gotDNS)
				} else if !neterr.IsAddrInUse(err) {
					t.Errorf("unexpected error probing held DNS UDP port %d: %v", gotDNS, err)
				}
				if ln, err := net.Listen("tcp", fmt.Sprintf(":%d", gotDNS)); err == nil {
					_ = ln.Close()
					t.Errorf("DNS TCP port %d was NOT held open during GetService", gotDNS)
				} else if !neterr.IsAddrInUse(err) {
					t.Errorf("unexpected error probing held DNS TCP port %d: %v", gotDNS, err)
				}
				return nil, errors.New("stop after inspection")
			},
		}

		cmd := Agent(context.Background(), zap.NewNop(), conf, factory, dockerFlagConfigurator{})
		if err := cmd.RunE(cmd, nil); err != nil {
			t.Fatalf("RunE: %v", err)
		}
		if gotProxy == 0 || gotDNS == 0 {
			t.Fatalf("GetService was not called with pre-bound ports: got %d, %d", gotProxy, gotDNS)
		}
		// After RunE returns on GetService failure, CloseUnused must have
		// released the sockets (zero fd leak).
		if ln, err := net.Listen("tcp", fmt.Sprintf(":%d", gotProxy)); err != nil {
			t.Fatalf("pre-bound proxy port %d leaked after RunE failure: %v", gotProxy, err)
		} else {
			_ = ln.Close()
		}
		if pc, err := net.ListenPacket("udp", fmt.Sprintf(":%d", gotDNS)); err != nil {
			t.Fatalf("pre-bound DNS UDP port %d leaked after RunE failure: %v", gotDNS, err)
		} else {
			_ = pc.Close()
		}
	})

	t.Run("Setup receives pre-bound sockets in ctx", func(t *testing.T) {
		t.Setenv(token.Env, testAgentToken)
		utils.ErrCode = 0
		t.Cleanup(func() { utils.ErrCode = 0 })

		conf := &config.Config{
			ProxyPort: takenProxy,
			DNSPort:   takenDNS,
		}
		conf.Agent.ProxyPort = takenProxy
		conf.Agent.DnsPort = takenDNS

		var setupSawSockets bool
		factory := preBindInspectFactory{
			onGetService: func(context.Context) (interface{}, error) {
				return agentSvc{
					setup: func(ctx context.Context) error {
						pb := proxy.PreBoundSocketsFromContext(ctx)
						if pb == nil {
							return errors.New("Setup ctx did not carry PreBoundSockets")
						}
						ln := pb.TakeProxyListener()
						pc, tcpLn := pb.TakeDNSSockets()
						if ln == nil || pc == nil || tcpLn == nil {
							return errors.New("PreBoundSockets in Setup ctx had nil sockets")
						}
						_ = ln.Close()
						_ = pc.Close()
						_ = tcpLn.Close()
						if pb.ProxyPort != conf.ProxyPort || pb.DNSPort != conf.DNSPort {
							return fmt.Errorf("PreBoundSockets ports (%d, %d) != conf (%d, %d)",
								pb.ProxyPort, pb.DNSPort, conf.ProxyPort, conf.DNSPort)
						}
						setupSawSockets = true
						return nil
					},
				}, nil
			},
		}

		cmd := Agent(context.Background(), zap.NewNop(), conf, factory, dockerFlagConfigurator{})
		if err := cmd.RunE(cmd, nil); err != nil {
			t.Fatalf("RunE: %v", err)
		}
		if utils.ErrCode != 0 || !setupSawSockets {
			t.Fatalf("ErrCode=%d setupSawSockets=%v; want 0 and true", utils.ErrCode, setupSawSockets)
		}
	})

	t.Run("separate provider config receives moved ports via PreRunE flags before Validate", func(t *testing.T) {
		utils.ErrCode = 0
		t.Cleanup(func() { utils.ErrCode = 0 })

		// Mirrors cli.Root: Agent receives its own config.New(), while
		// cmdConfigurator and serviceFactory share a separate providerCfg.
		cmdConf := config.New()
		providerCfg := config.New()
		cfgurator := &separateProviderConfigurator{cfg: providerCfg}

		var gotProxy, gotDNS uint32
		factory := preBindInspectFactory{
			onGetService: func(ctx context.Context) (interface{}, error) {
				gotProxy, gotDNS = providerCfg.ProxyPort, providerCfg.DNSPort
				if providerCfg.Agent.ProxyPort != gotProxy || providerCfg.Agent.DnsPort != gotDNS {
					t.Errorf("providerCfg.Agent (%d, %d) != providerCfg (%d, %d)",
						providerCfg.Agent.ProxyPort, providerCfg.Agent.DnsPort, gotProxy, gotDNS)
				}
				if gotProxy == takenProxy || gotProxy == 0 {
					t.Errorf("providerCfg proxy port did not move off taken %d: got %d", takenProxy, gotProxy)
				}
				if gotDNS == takenDNS || gotDNS == 0 || gotDNS == gotProxy {
					t.Errorf("providerCfg DNS port did not move off taken %d (proxy %d): got %d", takenDNS, gotProxy, gotDNS)
				}
				pb := proxy.PreBoundSocketsFromContext(ctx)
				if pb == nil || pb.ProxyPort != gotProxy || pb.DNSPort != gotDNS {
					t.Errorf("GetService ctx PreBoundSockets = %+v; want (%d, %d)", pb, gotProxy, gotDNS)
				}
				return nil, errors.New("stop after inspection")
			},
		}

		cmd := Agent(context.Background(), zap.NewNop(), cmdConf, factory, cfgurator)
		cmd.SetArgs([]string{
			"--proxy-port", fmt.Sprintf("%d", takenProxy),
			"--dns-port", fmt.Sprintf("%d", takenDNS),
		})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if gotProxy == 0 || gotDNS == 0 {
			t.Fatalf("GetService was not called: got %d, %d", gotProxy, gotDNS)
		}
	})

	t.Run("Validate error closes pre-bound sockets cleanly", func(t *testing.T) {
		utils.ErrCode = 0
		t.Cleanup(func() { utils.ErrCode = 0 })

		var boundProxy, boundDNS uint32
		valErr := errors.New("bad config")
		cfgurator := &separateProviderConfigurator{
			cfg: config.New(),
			onValidate: func(cmd *cobra.Command) error {
				boundProxy, _ = cmd.Flags().GetUint32("proxy-port")
				boundDNS, _ = cmd.Flags().GetUint32("dns-port")
				return valErr
			},
		}
		cmd := Agent(context.Background(), zap.NewNop(), config.New(), preBindInspectFactory{}, cfgurator)
		cmd.SetArgs([]string{
			"--proxy-port", fmt.Sprintf("%d", takenProxy),
			"--dns-port", fmt.Sprintf("%d", takenDNS),
		})
		if err := cmd.Execute(); !errors.Is(err, valErr) {
			t.Fatalf("Execute = %v, want %v", err, valErr)
		}
		if boundProxy == 0 || boundDNS == 0 {
			t.Fatalf("Validate did not observe pre-bound ports: %d, %d", boundProxy, boundDNS)
		}
		if ln, err := net.Listen("tcp", fmt.Sprintf(":%d", boundProxy)); err != nil {
			t.Fatalf("proxy port %d leaked after Validate failure: %v", boundProxy, err)
		} else {
			_ = ln.Close()
		}
		if pc, err := net.ListenPacket("udp", fmt.Sprintf(":%d", boundDNS)); err != nil {
			t.Fatalf("DNS UDP port %d leaked after Validate failure: %v", boundDNS, err)
		} else {
			_ = pc.Close()
		}
	})

	t.Run("hand-run agent honors keploy.yml proxyPort and dnsPort when flags omitted", func(t *testing.T) {
		utils.ErrCode = 0
		t.Cleanup(func() { utils.ErrCode = 0 })

		// Draw two free ports to place in keploy.yml.
		seed, err := proxy.PreBindPorts(context.Background(), zap.NewNop(), 0, 0, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		yamlProxy, yamlDNS := seed.ProxyPort, seed.DNSPort
		seed.CloseUnused()

		dir := t.TempDir()
		yamlBody := fmt.Sprintf("proxyPort: %d\ndnsPort: %d\n", yamlProxy, yamlDNS)
		if err := os.WriteFile(filepath.Join(dir, "keploy.yml"), []byte(yamlBody), 0o600); err != nil {
			t.Fatal(err)
		}

		providerCfg := config.New()
		cfgurator := &separateProviderConfigurator{cfg: providerCfg}
		var gotProxy, gotDNS uint32
		factory := preBindInspectFactory{
			onGetService: func(ctx context.Context) (interface{}, error) {
				gotProxy, gotDNS = providerCfg.ProxyPort, providerCfg.DNSPort
				return nil, errors.New("stop after inspection")
			},
		}

		cmd := Agent(context.Background(), zap.NewNop(), config.New(), factory, cfgurator)
		cmd.SetArgs([]string{"--config-path", dir})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if gotProxy != yamlProxy || gotDNS != yamlDNS {
			t.Fatalf("hand-run agent with keploy.yml got (%d, %d); want yaml (%d, %d) (not flag defaults 16789/26789)",
				gotProxy, gotDNS, yamlProxy, yamlDNS)
		}
	})

	t.Run("docker agent skips pre-bind", func(t *testing.T) {
		utils.ErrCode = 0
		t.Cleanup(func() { utils.ErrCode = 0 })

		conf := &config.Config{
			ProxyPort: takenProxy,
			DNSPort:   takenDNS,
		}
		conf.Agent.ProxyPort = takenProxy
		conf.Agent.DnsPort = takenDNS

		factory := preBindInspectFactory{
			onGetService: func(context.Context) (interface{}, error) {
				if conf.ProxyPort != takenProxy || conf.DNSPort != takenDNS {
					t.Errorf("docker agent pre-bound ports unexpectedly: got %d/%d, want %d/%d",
						conf.ProxyPort, conf.DNSPort, takenProxy, takenDNS)
				}
				return nil, errors.New("stop after inspection")
			},
		}

		cmd := Agent(context.Background(), zap.NewNop(), conf, factory, dockerFlagConfigurator{})
		if err := cmd.Flags().Set("is-docker", "true"); err != nil {
			t.Fatal(err)
		}
		if err := cmd.RunE(cmd, nil); err != nil {
			t.Fatalf("RunE: %v", err)
		}
	})
}

func TestAgentPreBindSkipPredicate(t *testing.T) {
	origPreBind := agentPreBindsProxyPorts
	agentPreBindsProxyPorts = func(isDocker bool) bool { return !isDocker }
	t.Cleanup(func() {
		agentPreBindsProxyPorts = origPreBind
		RegisterAgentPreBindSkip(nil)
	})

	modeFlagCfg := func(cfg *config.Config, onValidate func(cmd *cobra.Command) error) *modePreBindConfigurator {
		return &modePreBindConfigurator{
			separateProviderConfigurator: separateProviderConfigurator{
				cfg:        cfg,
				onValidate: onValidate,
			},
		}
	}

	t.Run("predicate true skips pre-bind on free ports in PreRunE and RunE", func(t *testing.T) {
		utils.ErrCode = 0
		t.Cleanup(func() { utils.ErrCode = 0 })

		// Discover free TCP and matched UDP+TCP ports, then release them so we
		// can prove PreRunE/RunE never binds them.
		pb, err := proxy.PreBindPorts(context.Background(), zap.NewNop(), 0, 0, 0, false)
		if err != nil {
			t.Fatalf("PreBindPorts: %v", err)
		}
		freeProxy, freeDNS := pb.ProxyPort, pb.DNSPort
		pb.CloseUnused()

		RegisterAgentPreBindSkip(func(cmd *cobra.Command) bool {
			mode, _ := cmd.Flags().GetString("mode")
			return mode == "record"
		})
		defer RegisterAgentPreBindSkip(nil)

		assertPortsUnbound := func(phase string) {
			if ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", freeProxy)); err != nil {
				t.Errorf("%s: proxy TCP port %d unexpectedly bound: %v", phase, freeProxy, err)
			} else {
				_ = ln.Close()
			}
			if pc, err := net.ListenPacket("udp", fmt.Sprintf("127.0.0.1:%d", freeDNS)); err != nil {
				t.Errorf("%s: DNS UDP port %d unexpectedly bound: %v", phase, freeDNS, err)
			} else {
				_ = pc.Close()
			}
			if ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", freeDNS)); err != nil {
				t.Errorf("%s: DNS TCP port %d unexpectedly bound: %v", phase, freeDNS, err)
			} else {
				_ = ln.Close()
			}
		}

		providerCfg := config.New()
		validated := false
		cfgurator := modeFlagCfg(providerCfg, func(cmd *cobra.Command) error {
			validated = true
			assertPortsUnbound("PreRunE/Validate")
			return nil
		})

		gotService := false
		factory := preBindInspectFactory{
			onGetService: func(ctx context.Context) (interface{}, error) {
				gotService = true
				if got := proxy.PreBoundSocketsFromContext(ctx); got != nil {
					t.Errorf("GetService ctx carried unexpected PreBoundSockets: %+v", got)
				}
				assertPortsUnbound("RunE/GetService")
				return nil, errors.New("stop after inspection")
			},
		}

		cmd := Agent(context.Background(), zap.NewNop(), config.New(), factory, cfgurator)
		cmd.SetArgs([]string{
			"--mode", "record",
			"--proxy-port", fmt.Sprintf("%d", freeProxy),
			"--dns-port", fmt.Sprintf("%d", freeDNS),
		})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("Execute(record): %v", err)
		}
		if !validated || !gotService {
			t.Fatalf("expected both Validate (%v) and GetService (%v) to run", validated, gotService)
		}
	})

	t.Run("predicate true succeeds when proxy and DNS ports are pre-occupied", func(t *testing.T) {
		utils.ErrCode = 0
		t.Cleanup(func() { utils.ErrCode = 0 })

		proxyBlocker, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = proxyBlocker.Close() })
		takenProxy := uint32(proxyBlocker.Addr().(*net.TCPAddr).Port)

		pb, err := proxy.PreBindPorts(context.Background(), zap.NewNop(), 0, 0, 0, true)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pb.CloseUnused)
		takenDNS := pb.DNSPort

		RegisterAgentPreBindSkip(func(cmd *cobra.Command) bool {
			mode, _ := cmd.Flags().GetString("mode")
			return mode == "record"
		})
		defer RegisterAgentPreBindSkip(nil)

		providerCfg := config.New()
		cfgurator := modeFlagCfg(providerCfg, nil)
		gotService := false
		factory := preBindInspectFactory{
			onGetService: func(ctx context.Context) (interface{}, error) {
				gotService = true
				if got := proxy.PreBoundSocketsFromContext(ctx); got != nil {
					t.Errorf("pre-occupied passive record attached PreBoundSockets: %+v", got)
				}
				if providerCfg.ProxyPort != takenProxy || providerCfg.DNSPort != takenDNS {
					t.Errorf("ports mutated despite skip: got (%d, %d), want (%d, %d)",
						providerCfg.ProxyPort, providerCfg.DNSPort, takenProxy, takenDNS)
				}
				return nil, errors.New("stop after inspection")
			},
		}

		cmd := Agent(context.Background(), zap.NewNop(), config.New(), factory, cfgurator)
		cmd.SetArgs([]string{
			"--mode", "record",
			"--proxy-port", fmt.Sprintf("%d", takenProxy),
			"--dns-port", fmt.Sprintf("%d", takenDNS),
		})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("Execute(record with occupied ports): %v", err)
		}
		if !gotService {
			t.Fatal("GetService did not run when proxy/DNS ports were pre-occupied")
		}
	})

	t.Run("predicate false preserves pre-bind for replay", func(t *testing.T) {
		utils.ErrCode = 0
		t.Cleanup(func() { utils.ErrCode = 0 })

		RegisterAgentPreBindSkip(func(cmd *cobra.Command) bool {
			mode, _ := cmd.Flags().GetString("mode")
			return mode == "record"
		})
		defer RegisterAgentPreBindSkip(nil)

		providerCfg := config.New()
		cfgurator := modeFlagCfg(providerCfg, nil)
		gotPreBound := false
		factory := preBindInspectFactory{
			onGetService: func(ctx context.Context) (interface{}, error) {
				if pb := proxy.PreBoundSocketsFromContext(ctx); pb != nil {
					gotPreBound = true
				}
				return nil, errors.New("stop after inspection")
			},
		}

		cmd := Agent(context.Background(), zap.NewNop(), config.New(), factory, cfgurator)
		cmd.SetArgs([]string{"--mode", "test", "--proxy-port", "0", "--dns-port", "0"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("Execute(test): %v", err)
		}
		if !gotPreBound {
			t.Fatal("replay (--mode test) must still pre-bind proxy and DNS sockets")
		}
	})
}

type modePreBindConfigurator struct {
	separateProviderConfigurator
}

func (c *modePreBindConfigurator) AddFlags(cmd *cobra.Command) error {
	if err := c.separateProviderConfigurator.AddFlags(cmd); err != nil {
		return err
	}
	cmd.Flags().String("mode", "", "")
	return nil
}
