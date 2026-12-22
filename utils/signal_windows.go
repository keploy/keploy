//go:build windows

package utils

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"

	"go.uber.org/zap"
)

// SendSignal delivers SIGINT to a Windows child launched by ExecuteCommand by
// writing ASCII ETX (0x03) to its dedicated ConPTY input pipe. It never
// attaches to or mutates Keploy's own console.
func SendSignal(logger *zap.Logger, pid int, sig syscall.Signal) error {
	if sig != syscall.SIGINT {
		return fmt.Errorf("only SIGINT supported on Windows for console ctrl events")
	}
	if pid < 0 {
		pid = -pid
	}

	sess := lookupConPTY(pid)
	if sess == nil {
		err := fmt.Errorf("no active pseudo console for pid %d", pid)
		logger.Debug("ConPTY Ctrl+C send failed", zap.Int("pid", pid), zap.Error(err))
		return err
	}
	if err := sess.sendCtrlC(); err != nil {
		logger.Error("ConPTY Ctrl+C write failed", zap.Int("pid", pid), zap.Error(err))
		return err
	}
	logger.Debug("sent Ctrl+C (0x03) through application pseudo console", zap.Int("pid", pid))
	return nil
}

func ExecuteCommand(ctx context.Context, logger *zap.Logger, userCmd string, kind CmdType, cancel func(cmd *exec.Cmd) func() error, waitDelay time.Duration, stdin []byte, extraEnv []string, opts ...ExecOption) CmdError {
	if ctx != nil && ctx.Err() != nil {
		return CmdError{Type: Init, Err: ctx.Err()}
	}

	o := execOptionsOf(opts)
	// On Windows, commands are executed via 'cmd /S /C "..."' so complex
	// shell-like logic in userCmd works as typed. What starts is
	// SysProcAttr.CmdLine below; these arguments are what is logged.
	cmd := exec.CommandContext(ctx, "cmd", "/C", userCmd)
	cmd.Cancel = cancel(cmd)

	// Always seed cmd.Env with the inherited environment plus extraEnv so a
	// registered NativeAppStarter that appends to cmd.Env (e.g. JAVA_TOOL_OPTIONS)
	// never accidentally drops PATH/SystemRoot when extraEnv is empty.
	cmd.Env = append(os.Environ(), extraEnv...)

	cmd.WaitDelay = waitDelay
	cmd.SysProcAttr = &syscall.SysProcAttr{
		// As the user typed it, not escaped again by os/exec (windowsCommandLine).
		CmdLine: windowsCommandLine(userCmd, regularFileIn(cmd.Dir)),
	}

	logAppStart(logger, startingApplicationWindows, NewAppCommand(userCmd), "executing_cli", cmd.Args)

	// Start the command inside a dedicated Windows pseudo console (ConPTY).
	// On a native run with a registered starter (e.g. Enterprise shim),
	// startApplicationWithSpawn invokes the starter with NativeProcessSpawn so
	// the process can be created suspended inside the ConPTY, instrumented,
	// and resumed synchronously before we wait on it.
	conOut := os.Stdout
	tee := o.outputTee
	if ChildOutputSuppressed(ctx) {
		conOut = nil
		tee = CombineOutputTee(o.outputTee, ChildOutputCapture(ctx))
	}
	sess, osProc, err := startInConPTY(logger, cmd, kind, stdin, conOut, tee)
	if err != nil {
		return CmdError{Type: Init, Err: err}
	}

	type waitResult struct {
		ps  *os.ProcessState
		err error
	}
	waitCh := make(chan waitResult, 1)
	go func() {
		ps, werr := osProc.Wait()
		// Signal session exit BEFORE waking the cancel watcher so an in-flight
		// stopWindowsProcessTree waiting on <-sess.exited wakes immediately.
		sess.markExited()
		waitCh <- waitResult{ps: ps, err: werr}
	}()

	// Watch ctx.Done() and invoke cmd.Cancel, honouring waitDelay if the
	// cancel callback does not terminate the process tree.
	cancelDone := make(chan struct{})
	if ctx != nil && ctx.Done() != nil {
		go func() {
			defer close(cancelDone)
			select {
			case <-ctx.Done():
				if cmd.Cancel != nil {
					_ = cmd.Cancel()
				}
				if waitDelay > 0 && !sess.hasExited() {
					t := time.NewTimer(waitDelay)
					defer t.Stop()
					select {
					case <-sess.exited:
					case <-t.C:
						_ = exec.Command("taskkill", "/PID", strconv.Itoa(sess.pid), "/T", "/F").Run()
						_ = sess.forceTerminate()
					}
				}
			case <-sess.exited:
			}
		}()
	} else {
		close(cancelDone)
	}

	res := <-waitCh
	<-cancelDone
	// ClosePseudoConsole ONLY after process exit, flushing final output.
	sess.closeAfterExit()

	if res.err != nil {
		return CmdError{Type: Runtime, Err: res.err}
	}
	if res.ps != nil && !res.ps.Success() {
		return CmdError{Type: Runtime, Err: &exec.ExitError{ProcessState: res.ps}}
	}
	return CmdError{}
}
