//go:build linux

package http

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"golang.org/x/sync/errgroup"
)

// A native agent that exits before it is ready with a PortTaken boot report
// leaves the caller's errgroup running (its exit reaches waitForAgent as
// utils.ErrPortTaken, which RetryAgentSetup starts again), on a PTY or not;
// any other failed boot report fails the group, as before.
func TestANativeAgentsPreReadyTakenPortExitLeavesTheGroupRunning(t *testing.T) {
	for _, c := range []struct {
		name      string
		onPTY     bool
		portTaken bool
	}{
		{"taken port", false, true},
		{"taken port, on a PTY", true, true},
		{"other failure", false, false},
		{"other failure, on a PTY", true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			cmdFn, ptyCmdFn, cachedFn, ptyFn, look := newNativeAgentCommand, newNativeAgentPTYCommand, sudoCredentialsCached, needsAgentPTY, bootLook
			t.Cleanup(func() {
				newNativeAgentCommand, newNativeAgentPTYCommand, sudoCredentialsCached, needsAgentPTY, bootLook = cmdFn, ptyCmdFn, cachedFn, ptyFn, look
			})
			bootLook = time.Hour // its exit reaches the wait first
			report, err := json.Marshal(utils.BootProgress{Failed: true, ExitCode: 1, Failure: "the proxy's port 16789 is taken", PortTaken: c.portTaken})
			if err != nil {
				t.Fatal(err)
			}
			run := newAgentRun()
			var started *exec.Cmd
			standIn := func(attr *syscall.SysProcAttr) *exec.Cmd {
				started = exec.Command("sh", "-c", `printf '%s' "$1" > "$2"; exit 1`, "sh", string(report), run.bootReport)
				started.SysProcAttr = attr
				return started
			}
			newNativeAgentCommand = func(string, []string, bool) *exec.Cmd { return standIn(&syscall.SysProcAttr{Setpgid: true}) }
			newNativeAgentPTYCommand = func(string, []string) *exec.Cmd { return standIn(&syscall.SysProcAttr{Setsid: true}) }
			sudoCredentialsCached = func() bool { return !c.onPTY }
			needsAgentPTY = func() bool { return c.onPTY }

			a := clientFor(newStandIn(t, drops).url)
			a.conf.Agent.AgentURI = ""
			a.agentCancel = func() {}
			a.run = run
			grp, gctx := errgroup.WithContext(context.Background())
			ctx, cancel := context.WithCancel(context.WithValue(gctx, models.ErrGroupKey, grp))
			exited := make(chan error, 1)
			if err := a.startNativeAgent(ctx, models.SetupOptions{AgentPort: 26795, ProxyPort: 16789, DnsPort: 26797}, exited, run); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = syscall.Kill(-started.Process.Pid, syscall.SIGKILL)
				cancel()
				_ = grp.Wait()
			})
			err = waitWithin(t, a, ctx, exited)
			if taken := errors.Is(err, utils.ErrPortTaken); taken != c.portTaken {
				t.Fatalf("waitForAgent = %v; a taken port %v, want %v", err, taken, c.portTaken)
			}
			if c.portTaken {
				select {
				case <-gctx.Done():
					t.Fatalf("a pre-ready taken-port exit failed the caller's group: %v", context.Cause(gctx))
				case <-time.After(time.Second):
				}
				return
			}
			select {
			case <-gctx.Done():
			case <-time.After(10 * time.Second):
				t.Fatal("a pre-ready exit with a failure other than a taken port left the caller's group running")
			}
		})
	}
}
