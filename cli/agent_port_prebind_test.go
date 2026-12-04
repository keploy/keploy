package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/token"
	"go.keploy.io/server/v3/pkg/service/agent"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

func TestPreBindAgentListener_MovesAtomicallyWhenPortTaken(t *testing.T) {
	// Hold a loopback port (simulating concurrent Agent A owning it).
	holder, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = holder.Close() }()
	takenPort := uint32(holder.Addr().(*net.TCPAddr).Port)

	ln, actualPort, err := preBindAgentListener(context.Background(), zap.NewNop(), takenPort, 16789, 26789)
	require.NoError(t, err)
	require.NotNil(t, ln)
	defer func() { _ = ln.Close() }()

	require.NotEqual(t, takenPort, actualPort, "must move off taken port")
	require.NotEqual(t, uint32(16789), actualPort)
	require.NotEqual(t, uint32(26789), actualPort)

	// The returned listener is genuinely held open by the kernel, so no other
	// process can claim actualPort during the agent's SetupCA/StartProxy window.
	dup, dupErr := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", actualPort))
	if dup != nil {
		_ = dup.Close()
	}
	require.Error(t, dupErr, "second bind on pre-bound actualPort %d must fail while listener is held", actualPort)
}

func TestPreBindAgentListener_ZeroAndFreePort(t *testing.T) {
	t.Run("zero desired port binds and holds a free port", func(t *testing.T) {
		ln, port, err := preBindAgentListener(context.Background(), zap.NewNop(), 0, 16789, 26789)
		require.NoError(t, err)
		defer func() { _ = ln.Close() }()
		require.NotZero(t, port)
		require.NotEqual(t, uint32(16789), port)
		require.NotEqual(t, uint32(26789), port)
		dup, dupErr := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if dup != nil {
			_ = dup.Close()
		}
		require.Error(t, dupErr)
	})

	t.Run("free desired port binds in place and holds it", func(t *testing.T) {
		// Find a port, release it briefly, and pre-bind it.
		probe, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		wantPort := uint32(probe.Addr().(*net.TCPAddr).Port)
		require.NoError(t, probe.Close())

		ln, gotPort, err := preBindAgentListener(context.Background(), zap.NewNop(), wantPort)
		require.NoError(t, err)
		defer func() { _ = ln.Close() }()
		require.Equal(t, wantPort, gotPort)
	})

	t.Run("desired port in exclude list moves to a different free port", func(t *testing.T) {
		probe, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		excludedPort := uint32(probe.Addr().(*net.TCPAddr).Port)
		require.NoError(t, probe.Close())

		ln, gotPort, err := preBindAgentListener(context.Background(), zap.NewNop(), excludedPort, excludedPort)
		require.NoError(t, err)
		defer func() { _ = ln.Close() }()
		require.NotEqual(t, excludedPort, gotPort, "must not bind a desiredPort that appears in exclude")
	})
}

type preBindValidateConfigurator struct {
	onValidate func(cmd *cobra.Command) error
}

func (c preBindValidateConfigurator) AddFlags(cmd *cobra.Command) error {
	cmd.Flags().Uint32("port", 0, "agent port")
	cmd.Flags().Uint32("proxy-port", 0, "proxy port")
	cmd.Flags().Uint32("dns-port", 0, "dns port")
	cmd.Flags().Uint32("client-pid", 0, "client pid")
	cmd.Flags().Bool("is-docker", false, "docker mode")
	cmd.Flags().String("teardown-progress-file", "", "progress file")
	cmd.Flags().String("config-path", "", "config path")
	return nil
}

func (c preBindValidateConfigurator) ValidateFlags(context.Context, *cobra.Command) error { return nil }
func (c preBindValidateConfigurator) Validate(_ context.Context, cmd *cobra.Command) error {
	if c.onValidate != nil {
		return c.onValidate(cmd)
	}
	return nil
}

// TestAgentCommand_PreBindsHoldsPortAndCleansUpOnValidateFailure exercises the
// real cli.Agent PreRunE wiring: when started by a native client (--client-pid)
// against a taken candidate port, PreRunE atomically binds a free port, updates
// --port and conf.Agent.AgentPort, holds the socket open through Validate, and
// closes it cleanly if Validate fails.
func TestAgentCommand_PreBindsHoldsPortAndCleansUpOnValidateFailure(t *testing.T) {
	t.Cleanup(utils.StopTeardownReporting)

	holder, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = holder.Close() }()
	takenPort := uint32(holder.Addr().(*net.TCPAddr).Port)

	conf := config.New()
	conf.Agent.AgentPort = takenPort

	var boundDuringValidate uint32
	validateErr := errors.New("synthetic validate failure")
	cfg := preBindValidateConfigurator{
		onValidate: func(cmd *cobra.Command) error {
			gotFlagPort, ferr := cmd.Flags().GetUint32("port")
			require.NoError(t, ferr)
			require.NotEqual(t, takenPort, gotFlagPort, "PreRunE must update --port when candidate is taken")
			require.Equal(t, gotFlagPort, conf.Agent.AgentPort, "PreRunE must update conf.Agent.AgentPort")

			// Socket must actually be held open right now.
			dup, derr := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", gotFlagPort))
			if dup != nil {
				_ = dup.Close()
			}
			require.Error(t, derr, "PreRunE must hold the pre-bound listener open through Validate")
			boundDuringValidate = gotFlagPort
			return validateErr
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := Agent(ctx, zap.NewNop(), conf, agentSvcFactory{}, cfg)
	require.NoError(t, cmd.Flags().Set("client-pid", strconv.Itoa(os.Getpid())))
	require.NoError(t, cmd.Flags().Set("port", strconv.FormatUint(uint64(takenPort), 10)))
	require.NoError(t, cmd.Flags().Set("teardown-progress-file", filepath.Join(t.TempDir(), "teardown.json")))

	err = cmd.PreRunE(cmd, nil)
	require.ErrorIs(t, err, validateErr)
	require.NotZero(t, boundDuringValidate)

	// After Validate returns an error, PreRunE must have closed the pre-bound listener.
	rebound, rerr := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", boundDuringValidate))
	require.NoError(t, rerr, "PreRunE must close pre-bound listener on Validate failure")
	_ = rebound.Close()
}

type preBindRunAgentSvc struct {
	agent.Service
	onSetup func(ctx context.Context, startAgentCh chan int) error
}

func (s preBindRunAgentSvc) Setup(ctx context.Context, startAgentCh chan int) error {
	return s.onSetup(ctx, startAgentCh)
}

// TestAgentCommand_RunEServesOnPreBoundListenerAndWritesBootAgentPort exercises
// cli.Agent PreRunE + RunE end-to-end when the candidate port is already taken:
// the agent atomically moves to a free port, writes BootProgress.AgentPort into
// boot.json, and serves authenticated /agent/health on that exact pre-bound port.
func TestAgentCommand_RunEServesOnPreBoundListenerAndWritesBootAgentPort(t *testing.T) {
	t.Setenv(token.Env, testAgentToken)
	t.Cleanup(utils.StopTeardownReporting)
	utils.ErrCode = 0
	t.Cleanup(func() { utils.ErrCode = 0 })

	holder, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = holder.Close() }()
	takenPort := uint32(holder.Addr().(*net.TCPAddr).Port)

	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	teardownFile := filepath.Join(dir, "teardown.json")
	bootFile := filepath.Join(dir, utils.BootProgressFileName)

	conf := config.New()
	conf.Agent.AgentPort = takenPort

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	svc := preBindRunAgentSvc{
		onSetup: func(setupCtx context.Context, startAgentCh chan int) error {
			// Pass unusable port=1 on startAgentCh to prove StartAgentServer
			// serves on the pre-bound listener handed through routes.WithPreBoundListener.
			select {
			case startAgentCh <- 1:
			case <-setupCtx.Done():
				return setupCtx.Err()
			}
			<-setupCtx.Done()
			return context.Canceled
		},
	}

	cmd := Agent(ctx, zap.NewNop(), conf, agentSvcFactory{svc: svc}, preBindValidateConfigurator{})
	require.NoError(t, cmd.Flags().Set("client-pid", strconv.Itoa(os.Getpid())))
	require.NoError(t, cmd.Flags().Set("port", strconv.FormatUint(uint64(takenPort), 10)))
	require.NoError(t, cmd.Flags().Set("teardown-progress-file", teardownFile))

	require.NoError(t, cmd.PreRunE(cmd, nil))
	actualPort := conf.Agent.AgentPort
	require.NotZero(t, actualPort)
	require.NotEqual(t, takenPort, actualPort)

	runDone := make(chan error, 1)
	go func() {
		runDone <- cmd.RunE(cmd, nil)
	}()

	// boot.json must report the pre-bound AgentPort.
	require.Eventually(t, func() bool {
		raw, rerr := os.ReadFile(bootFile)
		if rerr != nil {
			return false
		}
		p, perr := utils.ParseBootProgress(raw)
		return perr == nil && p.AgentPort == actualPort
	}, 5*time.Second, 20*time.Millisecond, "RunE must write pre-bound AgentPort to boot.json")

	// /agent/health must answer 200 for testAgentToken on actualPort.
	healthURL := fmt.Sprintf("http://127.0.0.1:%d/agent/health", actualPort)
	client := &http.Client{Timeout: 2 * time.Second}
	require.Eventually(t, func() bool {
		req, rerr := http.NewRequestWithContext(context.Background(), http.MethodGet, healthURL, nil)
		if rerr != nil {
			return false
		}
		req.Header.Set("Authorization", "Bearer "+testAgentToken)
		resp, derr := client.Do(req)
		if derr != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 5*time.Second, 20*time.Millisecond, "RunE must serve authenticated /agent/health on pre-bound port")

	cancel()
	select {
	case err = <-runDone:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("RunE did not exit after cancel")
	}
	require.Equal(t, 0, utils.ErrCode)
}

// TestAgentCommand_PreBindExcludesYAMLProxyAndDNSPorts verifies that when
// --proxy-port/--dns-port flags are omitted, ensurePreBoundAgentListener reads
// proxyPort/dnsPort from keploy.yml and avoids binding the agent HTTP server
// onto either of them.
func TestAgentCommand_PreBindExcludesYAMLProxyAndDNSPorts(t *testing.T) {
	t.Cleanup(utils.StopTeardownReporting)

	probe, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	yamlProxyPort := uint32(probe.Addr().(*net.TCPAddr).Port)
	require.NoError(t, probe.Close())

	cfgDir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(cfgDir, "keploy.yml"),
		[]byte(fmt.Sprintf("proxyPort: %d\ndnsPort: 26789\n", yamlProxyPort)),
		0o600,
	))

	conf := config.New()
	conf.Agent.AgentPort = yamlProxyPort

	validateErr := errors.New("stop after PreRunE")
	var boundPort uint32
	cfg := preBindValidateConfigurator{
		onValidate: func(cmd *cobra.Command) error {
			got, ferr := cmd.Flags().GetUint32("port")
			require.NoError(t, ferr)
			boundPort = got
			return validateErr
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := Agent(ctx, zap.NewNop(), conf, agentSvcFactory{}, cfg)
	require.NoError(t, cmd.Flags().Set("client-pid", strconv.Itoa(os.Getpid())))
	require.NoError(t, cmd.Flags().Set("port", strconv.FormatUint(uint64(yamlProxyPort), 10)))
	require.NoError(t, cmd.Flags().Set("config-path", cfgDir))
	require.NoError(t, cmd.Flags().Set("teardown-progress-file", filepath.Join(t.TempDir(), "teardown.json")))

	err = cmd.PreRunE(cmd, nil)
	require.ErrorIs(t, err, validateErr)
	require.NotZero(t, boundPort)
	require.NotEqual(t, yamlProxyPort, boundPort, "pre-bound agent HTTP port must exclude keploy.yml proxyPort")
}
