//go:build unix

package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/token"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// pipeClientEnv, set to a directory, makes TestAnAgentOutlivesTheConsoleOfItsKilledClient
// a stand-in for the keploy client that starts a native agent as
// pkg/platform/http's startNativeAgent does: through a ChildConsole with a tee,
// so the agent's stdout and stderr are pipes this stand-in reads. It writes
// the agent's pid in the directory, and runs until it is killed.
// pipeAgentEnv, set to a directory, makes it that agent: the agent command
// (PreRunE, then RunE) on NewCtx's context, --client-pid pipeAgentClientEnv,
// logging to its stderr as an agent does; it marks "ready" once its setup
// runs and "ended" once RunE has returned.
const (
	pipeClientEnv       = "KEPLOY_TEST_PIPE_CLIENT"
	pipeAgentEnv        = "KEPLOY_TEST_PIPE_AGENT"
	pipeAgentClientEnv  = "KEPLOY_TEST_PIPE_AGENT_CLIENT"
	pipeConsoleTestName = "^TestAnAgentOutlivesTheConsoleOfItsKilledClient$"
)

func runPipeHelper() {
	if dir := os.Getenv(pipeClientEnv); dir != "" {
		self, err := os.Executable()
		if err != nil {
			os.Exit(3)
		}
		agent := exec.Command(self, "-test.run="+pipeConsoleTestName)
		agent.Env = append(os.Environ(), pipeClientEnv+"=", pipeAgentEnv+"="+dir, pipeAgentClientEnv+"="+strconv.Itoa(os.Getpid()))
		console, err := utils.SetChildConsoleTee(agent, func() io.Writer { return io.Discard })
		if err != nil {
			os.Exit(3)
		}
		err = agent.Start()
		console.Started()
		if err != nil {
			os.Exit(3)
		}
		if err := os.WriteFile(filepath.Join(dir, "agent.pid"), []byte(strconv.Itoa(agent.Process.Pid)), 0o600); err != nil {
			os.Exit(3)
		}
		time.Sleep(10 * time.Minute)
		os.Exit(0)
	}
	dir := os.Getenv(pipeAgentEnv)
	if dir == "" {
		return
	}
	ctx := utils.NewCtx()
	logger := zap.New(zapcore.NewCore(zapcore.NewConsoleEncoder(zap.NewDevelopmentEncoderConfig()), zapcore.AddSync(os.Stderr), zap.DebugLevel))
	cmd := Agent(ctx, logger, &config.Config{}, agentSvcFactory{svc: agentSvc{setup: func(ctx context.Context) error {
		if err := os.WriteFile(filepath.Join(dir, "ready"), nil, 0o600); err != nil {
			os.Exit(3)
		}
		<-ctx.Done()
		logger.Info("tearing down")
		return ctx.Err()
	}}}, watchFlags{})
	if err := cmd.Flags().Set("client-pid", os.Getenv(pipeAgentClientEnv)); err != nil {
		os.Exit(3)
	}
	if err := cmd.PreRunE(cmd, nil); err != nil {
		os.Exit(3)
	}
	if err := cmd.RunE(cmd, nil); err != nil {
		os.Exit(3)
	}
	if err := os.WriteFile(filepath.Join(dir, "ended"), nil, 0o600); err != nil {
		os.Exit(3)
	}
	os.Exit(0)
}

// A native agent's client reads the agent's stdout and stderr through pipes
// (a tee keeps its last lines for an agent that exits before it is ready).
// Killed, the client reads them no more; the agent's watchdog then ends the
// agent, and that end -- the teardown that removes what it attached to the
// kernel -- logs. A write to a pipe no one reads kills a Go process with
// SIGPIPE on stdout and stderr, so the agent must not die of its first line
// there: it ends through its teardown, as one on keploy's own terminal does.
func TestAnAgentOutlivesTheConsoleOfItsKilledClient(t *testing.T) {
	runPipeHelper()

	dir := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	client := exec.Command(self, "-test.run="+pipeConsoleTestName)
	// The agent this stand-in client starts inherits its environment, and an
	// agent with no control-plane token does not start.
	client.Env = append(os.Environ(), token.Env+"="+testAgentToken, pipeClientEnv+"="+dir)
	if err := client.Start(); err != nil {
		t.Fatal(err)
	}
	reaped := make(chan struct{})
	go func() {
		_ = client.Wait()
		close(reaped)
	}()
	agentPid := 0
	t.Cleanup(func() {
		_ = client.Process.Kill()
		<-reaped
		if agentPid > 0 {
			_ = syscall.Kill(agentPid, syscall.SIGKILL)
		}
	})

	deadline := time.Now().Add(30 * time.Second)
	for agentPid == 0 || !exists(filepath.Join(dir, "ready")) {
		if b, err := os.ReadFile(filepath.Join(dir, "agent.pid")); err == nil {
			agentPid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
		if time.Now().After(deadline) {
			t.Fatal("the agent's setup did not run within 30s")
		}
		time.Sleep(20 * time.Millisecond)
	}

	if err := client.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-reaped
	deadline = time.Now().Add(30 * time.Second)
	for !exists(filepath.Join(dir, "ended")) {
		if errors.Is(syscall.Kill(agentPid, 0), syscall.ESRCH) {
			// Gone without marking its end: it died, as a SIGPIPE kills.
			time.Sleep(200 * time.Millisecond) // its last write may be landing
			if !exists(filepath.Join(dir, "ended")) {
				t.Fatal("the agent died once its client was killed, before its command returned: a write to the console pipe the client no longer read killed it (SIGPIPE)")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the agent did not end within 30s of its client's kill")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
