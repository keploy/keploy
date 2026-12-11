//go:build windows

package utils

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"go.uber.org/zap"
	"golang.org/x/sys/windows"
)

// The console calls golang.org/x/sys/windows does not wrap.
var (
	kernel32DLL               = windows.NewLazySystemDLL("kernel32.dll")
	procAttachConsole         = kernel32DLL.NewProc("AttachConsole")
	procFreeConsole           = kernel32DLL.NewProc("FreeConsole")
	procSetConsoleCtrlHandler = kernel32DLL.NewProc("SetConsoleCtrlHandler")
	procGetConsoleProcessList = kernel32DLL.NewProc("GetConsoleProcessList")
)

// winCtrlCPidEnv triggers the detached child helper mode in init() so keploy
// can attach to an application's private console and deliver CTRL_C_EVENT
// without detaching keploy's own console or delivering CTRL_C to keploy.
const winCtrlCPidEnv = "KEPLOY_WIN_SEND_CTRL_C_PID"

func init() {
	raw := os.Getenv(winCtrlCPidEnv)
	if raw == "" {
		return
	}
	pid, err := strconv.ParseUint(raw, 10, 32)
	if err != nil || pid == 0 {
		_, _ = fmt.Fprintf(os.Stderr, "invalid %s %q\n", winCtrlCPidEnv, raw)
		os.Exit(2)
	}
	if err := sendCtrlCDetached(uint32(pid)); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// sendCtrlCDetached runs inside a detached helper process (no console of its
// own). It attaches to pid's console, disables CTRL_C for itself, sends
// CTRL_C_EVENT to the entire attached console (dwProcessGroupId == 0), and
// detaches before the helper exits.
func sendCtrlCDetached(pid uint32) error {
	if r, _, err := procAttachConsole.Call(uintptr(pid)); r == 0 {
		return fmt.Errorf("AttachConsole: %w", err)
	}
	defer func() { _, _, _ = procFreeConsole.Call() }()
	if r, _, err := procSetConsoleCtrlHandler.Call(0, 1); r == 0 {
		return fmt.Errorf("SetConsoleCtrlHandler: %w", err)
	}
	if err := windows.GenerateConsoleCtrlEvent(windows.CTRL_C_EVENT, 0); err != nil {
		return fmt.Errorf("GenerateConsoleCtrlEvent(CTRL_C_EVENT): %w", err)
	}
	return nil
}

// sameConsoleAsSelf reports whether pid is attached to keploy's own console.
func sameConsoleAsSelf(pid uint32) bool {
	pids := make([]uint32, 64)
	for attempt := 0; attempt < 8; attempt++ {
		n, _, _ := procGetConsoleProcessList.Call(
			uintptr(unsafe.Pointer(&pids[0])),
			uintptr(len(pids)),
		)
		if n == 0 {
			return false
		}
		if int(n) <= len(pids) {
			for _, p := range pids[:n] {
				if p == pid {
					return true
				}
			}
			return false
		}
		pids = make([]uint32, n+16)
	}
	return false
}

// isConsoleHandle reports whether f refers to a Windows console handle.
func isConsoleHandle(f *os.File) bool {
	if f == nil {
		return false
	}
	var mode uint32
	return windows.GetConsoleMode(windows.Handle(f.Fd()), &mode) == nil
}

// consoleSends serializes console-interrupt sends to applications on their own
// consoles.
var consoleSends sync.Mutex

// whileOnTheAppsConsole, when a test sets it, runs while a send holds
// consoleSends before delivering the interrupt to the application's console.
var whileOnTheAppsConsole func()

func SendSignal(logger *zap.Logger, pid int, sig syscall.Signal) error {
	if sig != syscall.SIGINT {
		// For others you can fall back to TerminateProcess if you want
		return fmt.Errorf("only SIGINT supported on Windows for console ctrl events")
	}

	// Negative PID: treat as process group in your abstraction
	if pid < 0 {
		pid = -pid
	}
	if pid == 0 {
		return fmt.Errorf("invalid pid 0 for console ctrl event")
	}

	consoleSends.Lock()
	defer consoleSends.Unlock()

	// If the target shares keploy's own console (for example a process started
	// directly with CREATE_NEW_PROCESS_GROUP instead of ExecuteCommand's
	// private console), CTRL_C_EVENT(0) would interrupt keploy itself, so keep
	// targeting its process group with CTRL_BREAK_EVENT.
	if sameConsoleAsSelf(uint32(pid)) {
		if err := windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(pid)); err != nil {
			logger.Error("GenerateConsoleCtrlEvent failed", zap.Int("pid", pid), zap.Error(err))
			return err
		}
		return nil
	}

	// The target runs on its own private console (CREATE_NO_WINDOW from
	// ExecuteCommand, or keploy has no console). Deliver CTRL_C_EVENT(0) from a
	// detached helper so Java JVMs exit cleanly via SIGINT shutdown hooks
	// instead of printing a CTRL_BREAK thread dump, while keploy's own console
	// is never disturbed.
	if err := ctrlCFromItsConsole(uint32(pid)); err != nil {
		logger.Error("GenerateConsoleCtrlEvent failed", zap.Int("pid", pid), zap.Error(err))
		return err
	}
	logger.Debug("sent the application CTRL_C on its own console", zap.Int("pid", pid))
	return nil
}

// ctrlCFromItsConsole spawns a short-lived detached copy of this executable to
// attach to pid's console and send CTRL_C_EVENT(0). The caller holds
// consoleSends.
func ctrlCFromItsConsole(pid uint32) error {
	if whileOnTheAppsConsole != nil {
		whileOnTheAppsConsole()
	}
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate helper executable: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.DETACHED_PROCESS,
	}
	env := []string{winCtrlCPidEnv + "=" + strconv.FormatUint(uint64(pid), 10)}
	for _, k := range []string{"SystemRoot", "WINDIR", "PATH"} {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("%s", msg)
		}
		return fmt.Errorf("send CTRL_C helper: %w", err)
	}
	return nil
}

//	func ExecuteCommand(ctx context.Context, logger *zap.Logger, userCmd string, cancel func(cmd *exec.Cmd) func() error, waitDelay time.Duration) CmdError {
//		return CmdError{Type: Init, Err: errors.New("not implemented")}
//	}

func ExecuteCommand(ctx context.Context, logger *zap.Logger, userCmd string, kind CmdType, cancel func(cmd *exec.Cmd) func() error, waitDelay time.Duration, stdin []byte, extraEnv []string, opts ...ExecOption) CmdError {
	o := execOptionsOf(opts)
	// On Windows, commands are typically executed via 'cmd /C' or 'powershell -Command'
	// to handle complex shell-like logic in 'userCmd'. 'cmd /C' is the most robust default.
	// What starts is SysProcAttr.CmdLine below; these arguments are what is logged.
	cmd := exec.CommandContext(ctx, "cmd", "/C", userCmd)

	// Set the custom cancel function for the command
	cmd.Cancel = cancel(cmd)

	// extraEnv is added to what the command inherits from keploy, for this
	// command alone — a secret that one child needs is not exported to every
	// other process keploy starts.
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}

	// cmd.WaitDelay is ignored on Windows, but we set it for consistency with the signature.
	cmd.WaitDelay = waitDelay

	// Use Windows-specific system call attributes.
	// CREATE_NO_WINDOW gives the child tree its own private hidden console
	// without setting CREATE_NEW_PROCESS_GROUP's implicit CTRL_C ignore flag:
	// Ctrl+C on keploy's terminal never leaks straight to the app, and
	// keploy's stop can deliver CTRL_C_EVENT to the app's private console so
	// Java JVMs exit cleanly via SIGINT shutdown hooks instead of dumping
	// threads on CTRL_BREAK.
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NO_WINDOW,
		// As the user typed it, not escaped again by os/exec
		// (windowsCommandLine).
		CmdLine: windowsCommandLine(userCmd, regularFileIn(cmd.Dir)),
	}

	// When in-memory compose content is provided, pipe it via stdin.
	if len(stdin) > 0 {
		cmd.Stdin = bytes.NewReader(stdin)
	}

	// Set the output of the command, cut of the values the redactor holds
	// when it holds any (ChildConsole). Windows ConDrv does not inherit a
	// parent's CONOUT$ handle across CREATE_NO_WINDOW's separate console, so
	// pipe stdout/stderr when keploy's own stdout or stderr is a console handle
	// so the child's output still reaches the user's terminal.
	tee := o.outputTee
	if tee == nil && (isConsoleHandle(os.Stdout) || isConsoleHandle(os.Stderr)) {
		tee = func() io.Writer { return nil }
	}
	console, err := SetChildConsoleTee(cmd, tee)
	if err != nil {
		return CmdError{Type: Init, Err: err}
	}

	logAppStart(logger, startingApplicationWindows, NewAppCommand(userCmd), "executing_cli", cmd.Args)

	// If keploy itself was started with CREATE_NEW_PROCESS_GROUP (for example
	// by a test harness, IDE, or CI runner), Windows set the inheritable
	// CONSOLE_IGNORE_CTRL_C flag on this process. Clear it before starting the
	// child so the application tree on its CREATE_NO_WINDOW console receives
	// CTRL_C_EVENT instead of silently ignoring it.
	_, _, _ = procSetConsoleCtrlHandler.Call(0, 0)

	// Start the command. On a native run this goes through the registered
	// starter, which creates the process suspended, loads the interception shim
	// into it and then resumes it — Windows has no DYLD_INSERT_LIBRARIES, so
	// that has to happen at process creation. With no starter registered (a
	// docker command, or interception disabled) this is exactly the cmd.Start()
	// it always was.
	err = startApplication(cmd, kind)
	console.Started()
	if err != nil {
		return CmdError{Type: Init, Err: err}
	}

	// Wait for the command to finish
	err = cmd.Wait()
	console.Exited()
	if err != nil {
		return CmdError{Type: Runtime, Err: err}
	}

	return CmdError{}
}
