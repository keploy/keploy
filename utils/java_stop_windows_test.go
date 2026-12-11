//go:build windows

package utils

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"go.uber.org/zap"
	"golang.org/x/sys/windows"
)

const (
	javaStopRoleEnv  = "KEPLOY_JAVA_STOP_ROLE"
	javaStopDirEnv   = "KEPLOY_JAVA_STOP_DIR"
	javaStopCmdEnv   = "KEPLOY_JAVA_STOP_CMD"
	javaStopPidEnv   = "KEPLOY_JAVA_STOP_PID"
	javaStopReadyEnv = "KEPLOY_JAVA_STOP_READY"
	javaStopHookEnv  = "KEPLOY_JAVA_STOP_HOOK"
)

var (
	procReadConsoleOutputCharacterW = kernel32DLL.NewProc("ReadConsoleOutputCharacterW")
	procAllocConsole                = kernel32DLL.NewProc("AllocConsole")
)

const javaStopProbeSrc = `
import java.io.FileWriter;
import java.util.concurrent.CountDownLatch;

public class JavaStopProbe {
    public static void main(String[] args) throws Exception {
        String readyPath = args[0];
        String hookPath = args[1];
        CountDownLatch latch = new CountDownLatch(1);
        Runtime.getRuntime().addShutdownHook(new Thread(() -> {
            try {
                Thread.sleep(100);
                try (FileWriter fw = new FileWriter(hookPath)) {
                    fw.write("SHUTDOWN_HOOK_RAN");
                }
            } catch (Exception ignored) {
            } finally {
                latch.countDown();
            }
        }));
        try (FileWriter fw = new FileWriter(readyPath)) {
            fw.write("READY");
        }
        System.out.println("JAVA_PROBE_STARTED");
        System.out.flush();
        latch.await();
    }
}
`

const pythonStopProbeSrc = `
import atexit
import pathlib
import sys
import time

ready_path = pathlib.Path(sys.argv[1])
hook_path = pathlib.Path(sys.argv[2])

@atexit.register
def on_exit():
    hook_path.write_text("PYTHON_CLEAN_EXIT", encoding="utf-8")

ready_path.write_text("READY", encoding="utf-8")
print("PYTHON_PROBE_STARTED", flush=True)
try:
    while True:
        time.sleep(0.2)
except KeyboardInterrupt:
    pass
`

const nodeStopProbeSrc = `
const fs = require("fs");
const [readyPath, hookPath] = process.argv.slice(2);
process.on("SIGINT", () => {
  fs.writeFileSync(hookPath, "NODE_SIGINT_RAN");
  process.exit(0);
});
fs.writeFileSync(readyPath, "READY");
console.log("NODE_PROBE_STARTED");
setInterval(() => {}, 1000);
`

type appStopOutcome struct {
	ConsoleBefore string `json:"console_before"`
	ConsoleAfter  string `json:"console_after"`
	Killed        string `json:"killed"`
	StopErr       string `json:"stop_err"`
	ElapsedMs     int64  `json:"elapsed_ms"`
	Output        string `json:"output"`
	ShutdownHook  string `json:"shutdown_hook"`
}

type ownConsoleOutcome struct {
	SendErr           string `json:"send_err"`
	KeployInterrupted bool   `json:"keploy_interrupted"`
}

type ttyKeployOutcome struct {
	ParentStdoutTTY bool   `json:"parent_stdout_tty"`
	ParentStderrTTY bool   `json:"parent_stderr_tty"`
	ExecErr         string `json:"exec_err"`
	ScreenText      string `json:"screen_text"`
}

type syncCapBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncCapBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncCapBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func isTestConsoleHandle(f *os.File) bool {
	if f == nil {
		return false
	}
	var mode uint32
	return windows.GetConsoleMode(windows.Handle(f.Fd()), &mode) == nil
}

func readOwnConsoleScreen() (string, error) {
	h, err := windows.GetStdHandle(windows.STD_OUTPUT_HANDLE)
	if err != nil {
		return "", err
	}
	var info windows.ConsoleScreenBufferInfo
	if err := windows.GetConsoleScreenBufferInfo(h, &info); err != nil {
		return "", err
	}
	width := int(info.Size.X)
	rows := int(info.CursorPosition.Y) + 1
	if width <= 0 || rows <= 0 {
		return "", nil
	}
	total := width * rows
	if total > 65536 {
		total = 65536
	}
	buf := make([]uint16, total)
	var read uint32
	r, _, callErr := procReadConsoleOutputCharacterW.Call(
		uintptr(h),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
		0, // COORD{X: 0, Y: 0}
		uintptr(unsafe.Pointer(&read)),
	)
	if r == 0 {
		return "", callErr
	}
	return windows.UTF16ToString(buf[:read]), nil
}

// TestWindowsJavaStopHelper drives the helper subprocesses for the Windows
// stop, terminal-preservation, and signal-isolation tests.
func TestWindowsJavaStopHelper(t *testing.T) {
	role := os.Getenv(javaStopRoleEnv)
	if role == "" {
		return
	}
	dir := os.Getenv(javaStopDirEnv)
	switch role {
	case "keploy":
		out := runAppStopStandIn(os.Getenv(javaStopCmdEnv), os.Getenv(javaStopReadyEnv), os.Getenv(javaStopHookEnv))
		b, _ := json.Marshal(out)
		if err := os.WriteFile(filepath.Join(dir, "app-stop.json"), b, 0o600); err != nil {
			os.Exit(4)
		}
		os.Exit(0)
	case "keploy-own-console":
		out := runOwnConsoleStandIn()
		b, _ := json.Marshal(out)
		if err := os.WriteFile(filepath.Join(dir, "own-console.json"), b, 0o600); err != nil {
			os.Exit(4)
		}
		os.Exit(0)
	case "tty-keploy":
		out := runTTYKeployStandIn(dir)
		b, _ := json.Marshal(out)
		if err := os.WriteFile(filepath.Join(dir, "tty-keploy.json"), b, 0o600); err != nil {
			os.Exit(4)
		}
		os.Exit(0)
	case "tty-child":
		_, _ = fmt.Fprintln(os.Stdout, "KEPLOY_TTY_STDOUT_MARKER")
		_, _ = fmt.Fprintln(os.Stderr, "KEPLOY_TTY_STDERR_MARKER")
		os.Exit(0)
	case "m7-target":
		// Hold a CREATE_NO_WINDOW console open (absorbing CTRL_C_EVENT) so
		// m7-helper can attach cleanly both inside sendCtrlCDetached and after.
		signal.Notify(make(chan os.Signal, 8), os.Interrupt)
		if err := os.WriteFile(filepath.Join(dir, "m7-ready"), []byte(consoleState()), 0o600); err != nil {
			os.Exit(4)
		}
		time.Sleep(30 * time.Second)
		os.Exit(0)
	case "m7-helper":
		pid, err := strconv.ParseUint(os.Getenv(javaStopPidEnv), 10, 32)
		if err != nil || pid == 0 {
			_, _ = fmt.Fprintf(os.Stderr, "invalid pid %q\n", os.Getenv(javaStopPidEnv))
			os.Exit(2)
		}
		if err := sendCtrlCDetached(uint32(pid)); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
		// Immediately allocate a fresh console and trigger CTRL_C_EVENT(0)
		// without calling SetConsoleCtrlHandler(0, 1) again: if
		// sendCtrlCDetached failed to enable CTRL_C ignore on itself, this
		// process is terminated with STATUS_CONTROL_C_EXIT (0xc000013a) during
		// the sleep.
		if r, _, aerr := procAllocConsole.Call(); r == 0 {
			_, _ = fmt.Fprintf(os.Stderr, "AllocConsole: %v\n", aerr)
			os.Exit(4)
		}
		defer func() { _, _, _ = procFreeConsole.Call() }()
		if err := windows.GenerateConsoleCtrlEvent(windows.CTRL_C_EVENT, 0); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "re-GenerateConsoleCtrlEvent: %v\n", err)
			os.Exit(5)
		}
		time.Sleep(400 * time.Millisecond)
		os.Exit(0)
	default:
		t.Fatalf("unknown %s %q", javaStopRoleEnv, role)
	}
}

func runAppStopStandIn(userCmd, readyPath, hookPath string) appStopOutcome {
	out := appStopOutcome{ConsoleBefore: consoleState()}

	var captured syncCapBuf
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	type stopRes struct {
		killed  string
		err     error
		elapsed time.Duration
	}
	stopped := make(chan stopRes, 1)
	ended := make(chan CmdError, 1)

	stop := func(cmd *exec.Cmd) func() error {
		return func() error {
			start := time.Now()
			killed, err := InterruptProcessTreeKilled(zap.NewNop(), cmd.Process.Pid, syscall.SIGINT)
			stopped <- stopRes{killed: killed, err: err, elapsed: time.Since(start)}
			return err
		}
	}

	go func() {
		ended <- ExecuteCommand(ctx, zap.NewNop(), userCmd, Native, stop, 30*time.Second, nil, nil,
			WithOutputTee(func() io.Writer { return &captured }))
	}()

	deadline := time.Now().Add(time.Minute)
	for {
		if b, err := os.ReadFile(readyPath); err == nil && strings.TrimSpace(string(b)) == "READY" {
			break
		}
		select {
		case res := <-ended:
			out.StopErr = fmt.Sprintf("app exited before ready: %v (out=%q)", res.Err, captured.String())
			out.ConsoleAfter = consoleState()
			return out
		case <-time.After(50 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			cancel()
			select {
			case <-ended:
			case <-time.After(15 * time.Second):
			}
			out.StopErr = "app did not become ready within 1m"
			out.Output = captured.String()
			out.ConsoleAfter = consoleState()
			return out
		}
	}

	cancel()
	select {
	case sr := <-stopped:
		out.Killed = sr.killed
		out.ElapsedMs = sr.elapsed.Milliseconds()
		if sr.err != nil {
			out.StopErr = sr.err.Error()
		}
	case <-time.After(2 * time.Minute):
		out.StopErr = "stop did not return within 2m"
		out.ConsoleAfter = consoleState()
		return out
	}

	select {
	case <-ended:
	case <-time.After(30 * time.Second):
		out.StopErr += "; ExecuteCommand did not return within 30s after stop"
	}

	out.Output = captured.String()
	if b, err := os.ReadFile(hookPath); err == nil {
		out.ShutdownHook = strings.TrimSpace(string(b))
	}
	out.ConsoleAfter = consoleState()
	return out
}

func runOwnConsoleStandIn() ownConsoleOutcome {
	// Ensure this stand-in keploy actually receives CTRL_C if anything
	// mistakenly broadcasts CTRL_C_EVENT(0) to keploy's own console.
	_, _, _ = procSetConsoleCtrlHandler.Call(0, 0)
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt)
	defer signal.Stop(sigCh)

	child := exec.Command("ping", "-t", "127.0.0.1")
	child.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP,
	}
	if err := child.Start(); err != nil {
		return ownConsoleOutcome{SendErr: fmt.Sprintf("start child: %v", err)}
	}
	reaped := make(chan struct{})
	go func() { _ = child.Wait(); close(reaped) }()
	defer func() {
		_ = child.Process.Kill()
		select {
		case <-reaped:
		case <-time.After(10 * time.Second):
		}
	}()

	waitDeadline := time.Now().Add(5 * time.Second)
	for !sameConsoleAsSelf(uint32(child.Process.Pid)) && time.Now().Before(waitDeadline) {
		time.Sleep(25 * time.Millisecond)
	}

	var out ownConsoleOutcome
	if err := SendSignal(zap.NewNop(), -child.Process.Pid, syscall.SIGINT); err != nil {
		out.SendErr = err.Error()
	}
	select {
	case <-sigCh:
		out.KeployInterrupted = true
	case <-time.After(500 * time.Millisecond):
	}
	return out
}

func runTTYKeployStandIn(dir string) ttyKeployOutcome {
	// Go's os/exec binds nil Stdout/Stderr to NUL (os.DevNull) via
	// STARTF_USESTDHANDLES. Rebind this stand-in's stdout/stderr to its own
	// CONOUT$ console screen buffer to reproduce an interactive terminal.
	conout, err := os.OpenFile("CONOUT$", os.O_RDWR, 0)
	if err != nil {
		return ttyKeployOutcome{ExecErr: fmt.Sprintf("open CONOUT$: %v", err)}
	}
	defer func() { _ = conout.Close() }()
	if err := windows.SetStdHandle(windows.STD_OUTPUT_HANDLE, windows.Handle(conout.Fd())); err != nil {
		return ttyKeployOutcome{ExecErr: fmt.Sprintf("SetStdHandle(stdout): %v", err)}
	}
	if err := windows.SetStdHandle(windows.STD_ERROR_HANDLE, windows.Handle(conout.Fd())); err != nil {
		return ttyKeployOutcome{ExecErr: fmt.Sprintf("SetStdHandle(stderr): %v", err)}
	}
	os.Stdout = conout
	os.Stderr = conout

	out := ttyKeployOutcome{
		ParentStdoutTTY: isTestConsoleHandle(os.Stdout),
		ParentStderrTTY: isTestConsoleHandle(os.Stderr),
	}
	exe, err := stopRowExe()
	if err != nil {
		out.ExecErr = err.Error()
		return out
	}
	noCancel := func(*exec.Cmd) func() error { return func() error { return nil } }
	cmdErr := ExecuteCommand(
		context.Background(),
		zap.NewNop(),
		exe+" -test.run=^TestWindowsJavaStopHelper$",
		Native,
		noCancel,
		30*time.Second,
		nil,
		[]string{javaStopRoleEnv + "=tty-child", javaStopDirEnv + "=" + dir},
	)
	if cmdErr.Err != nil {
		out.ExecErr = cmdErr.Err.Error()
		return out
	}
	screen, err := readOwnConsoleScreen()
	if err != nil {
		out.ExecErr = fmt.Sprintf("read console screen: %v", err)
		return out
	}
	out.ScreenText = screen
	return out
}

func findWindowsJDK(t *testing.T) (javaBin, javacBin string) {
	t.Helper()
	if jh := os.Getenv("JAVA_HOME"); jh != "" {
		j := filepath.Join(jh, "bin", "java.exe")
		jc := filepath.Join(jh, "bin", "javac.exe")
		if _, err := os.Stat(j); err == nil {
			if _, err := os.Stat(jc); err == nil {
				return j, jc
			}
		}
	}
	j, jerr := exec.LookPath("java")
	jc, jcerr := exec.LookPath("javac")
	if jerr != nil || jcerr != nil {
		t.Fatalf("JDK required for Windows Java stop test (set JAVA_HOME or PATH): java=%v javac=%v", jerr, jcerr)
	}
	return j, jc
}

func findWindowsPython(t *testing.T) string {
	t.Helper()
	for _, name := range []string{"python", "python3"} {
		if p, err := exec.LookPath(name); err == nil {
			// Skip the Microsoft Store alias stub in WindowsApps.
			if !strings.Contains(strings.ToLower(p), `\microsoft\windowsapps\`) {
				return p
			}
		}
	}
	if os.Getenv("CI") != "" {
		t.Fatalf("python not available on PATH in CI")
	}
	t.Skip("python not available on PATH")
	return ""
}

func findWindowsNode(t *testing.T) string {
	t.Helper()
	if p, err := exec.LookPath("node"); err == nil {
		return p
	}
	if os.Getenv("CI") != "" {
		t.Fatalf("node not available on PATH in CI")
	}
	t.Skip("node not available on PATH")
	return ""
}

// Stopping a Java app on Windows must send CTRL_C on the app's private console
// so the JVM runs its shutdown hooks and exits cleanly without printing a
// CTRL_BREAK thread dump or falling back to taskkill /F.
func TestWindowsJavaAppStopsCleanlyWithoutThreadDump(t *testing.T) {
	javaBin, javacBin := findWindowsJDK(t)

	cpDir := t.TempDir()
	srcPath := filepath.Join(cpDir, "JavaStopProbe.java")
	if err := os.WriteFile(srcPath, []byte(javaStopProbeSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(javacBin, "-d", cpDir, srcPath).CombinedOutput(); err != nil {
		t.Fatalf("javac failed: %v\n%s", err, out)
	}

	for _, tc := range []struct {
		name    string
		flags   uint32
		console string
	}{
		{name: "keploy_on_console", flags: windows.CREATE_NO_WINDOW, console: "attached"},
		{name: "keploy_on_console_new_group", flags: windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP, console: "attached"},
		{name: "keploy_detached", flags: windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP, console: "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			readyPath := filepath.Join(dir, "ready")
			hookPath := filepath.Join(dir, "hook")
			userCmd := fmt.Sprintf(`"%s" -cp "%s" JavaStopProbe "%s" "%s"`, javaBin, cpDir, readyPath, hookPath)

			out := runStandInAppStopWithPaths(t, tc.flags, tc.console, userCmd, readyPath, hookPath)
			if out.StopErr != "" || out.Killed != "" {
				t.Fatalf("Java app was not stopped cleanly: killed=%q err=%q elapsed=%dms output=%q",
					out.Killed, out.StopErr, out.ElapsedMs, out.Output)
			}
			if strings.Contains(out.Output, "Full thread dump") {
				t.Fatalf("Java app printed a thread dump on stop (CTRL_BREAK instead of CTRL_C):\n%s", out.Output)
			}
			if out.ShutdownHook != "SHUTDOWN_HOOK_RAN" {
				t.Fatalf("JVM shutdown hook did not run: got %q (elapsed=%dms output=%q)",
					out.ShutdownHook, out.ElapsedMs, out.Output)
			}
		})
	}
}

// Stopping a target that shares keploy's own console must never broadcast
// CTRL_C_EVENT(0) to keploy's console.
func TestWindowsSendSignalDoesNotCtrlCKeploysOwnConsole(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cmd := exec.Command(exe, "-test.run=^TestWindowsJavaStopHelper$")
	cmd.Env = append(os.Environ(),
		javaStopRoleEnv+"=keploy-own-console",
		javaStopDirEnv+"="+dir,
	)
	var standInOut syncCapBuf
	cmd.Stdout = &standInOut
	cmd.Stderr = &standInOut
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	if err := cmd.Run(); err != nil {
		t.Fatalf("stand-in failed: %v\noutput:\n%s", err, standInOut.String())
	}
	b, err := os.ReadFile(filepath.Join(dir, "own-console.json"))
	if err != nil {
		t.Fatal(err)
	}
	var out ownConsoleOutcome
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if out.SendErr != "" {
		t.Fatalf("SendSignal failed: %s", out.SendErr)
	}
	if out.KeployInterrupted {
		t.Fatal("SendSignal interrupted keploy's own console instead of targeting the child's process group")
	}
}

// When keploy runs on a real terminal with no output tee or redactor, child
// stdout and stderr started by ExecuteCommand must still reach keploy's
// console screen buffer (even though the child runs on its own CREATE_NO_WINDOW
// console where CONOUT$ cannot be inherited directly).
func TestWindowsExecuteCommandReachesKeploysTerminal(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cmd := exec.Command(exe, "-test.run=^TestWindowsJavaStopHelper$")
	cmd.Env = append(os.Environ(),
		javaStopRoleEnv+"=tty-keploy",
		javaStopDirEnv+"="+dir,
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	if err := cmd.Run(); err != nil {
		t.Fatalf("terminal stand-in failed: %v", err)
	}
	kb, err := os.ReadFile(filepath.Join(dir, "tty-keploy.json"))
	if err != nil {
		t.Fatal(err)
	}
	var kout ttyKeployOutcome
	if err := json.Unmarshal(kb, &kout); err != nil {
		t.Fatal(err)
	}
	if !kout.ParentStdoutTTY || !kout.ParentStderrTTY {
		t.Fatalf("stand-in keploy did not start with real console handles: stdout=%v stderr=%v",
			kout.ParentStdoutTTY, kout.ParentStderrTTY)
	}
	if kout.ExecErr != "" {
		t.Fatalf("ExecuteCommand failed: %s", kout.ExecErr)
	}
	if !strings.Contains(kout.ScreenText, "KEPLOY_TTY_STDOUT_MARKER") {
		t.Fatalf("child stdout did not reach keploy's console screen buffer: %q", kout.ScreenText)
	}
	if !strings.Contains(kout.ScreenText, "KEPLOY_TTY_STDERR_MARKER") {
		t.Fatalf("child stderr did not reach keploy's console screen buffer: %q", kout.ScreenText)
	}
}

// sendCtrlCDetached must disable CTRL_C on the helper process itself before
// generating CTRL_C_EVENT(0) so the helper never races with STATUS_CONTROL_C_EXIT.
func TestWindowsCtrlCHelperIgnoresOwnCtrlC(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	target := exec.Command(exe, "-test.run=^TestWindowsJavaStopHelper$")
	target.Env = append(os.Environ(),
		javaStopRoleEnv+"=m7-target",
		javaStopDirEnv+"="+dir,
	)
	target.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	if err := target.Start(); err != nil {
		t.Fatal(err)
	}
	reaped := make(chan struct{})
	go func() { _ = target.Wait(); close(reaped) }()
	t.Cleanup(func() {
		_ = target.Process.Kill()
		select {
		case <-reaped:
		case <-time.After(10 * time.Second):
		}
	})

	readyDeadline := time.Now().Add(15 * time.Second)
	for {
		if b, rerr := os.ReadFile(filepath.Join(dir, "m7-ready")); rerr == nil && len(b) > 0 {
			break
		}
		if time.Now().After(readyDeadline) {
			t.Fatal("m7-target console did not become ready within 15s")
		}
		time.Sleep(25 * time.Millisecond)
	}

	helper := exec.Command(exe, "-test.run=^TestWindowsJavaStopHelper$")
	helper.Env = append(os.Environ(),
		javaStopRoleEnv+"=m7-helper",
		javaStopPidEnv+"="+strconv.Itoa(target.Process.Pid),
	)
	helper.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.DETACHED_PROCESS}
	if out, err := helper.CombinedOutput(); err != nil {
		t.Fatalf("sendCtrlCDetached did not leave CTRL_C ignored on helper: %v\noutput:\n%s", err, out)
	}
}

// A Python app waiting on a normal sleep/request loop must stop cleanly via
// KeyboardInterrupt (running atexit hooks) within the grace window on Windows.
func TestWindowsPythonAppStopsCleanly(t *testing.T) {
	pythonBin := findWindowsPython(t)
	scriptDir := t.TempDir()
	scriptPath := filepath.Join(scriptDir, "stop_probe.py")
	if err := os.WriteFile(scriptPath, []byte(pythonStopProbeSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	readyPath := filepath.Join(scriptDir, "ready")
	hookPath := filepath.Join(scriptDir, "hook")
	userCmd := fmt.Sprintf(`"%s" "%s" "%s" "%s"`, pythonBin, scriptPath, readyPath, hookPath)

	out := runStandInAppStopWithPaths(t, windows.CREATE_NO_WINDOW|windows.CREATE_NEW_PROCESS_GROUP, "attached", userCmd, readyPath, hookPath)
	if out.StopErr != "" || out.Killed != "" {
		t.Fatalf("Python app was not stopped cleanly: killed=%q err=%q elapsed=%dms output=%q",
			out.Killed, out.StopErr, out.ElapsedMs, out.Output)
	}
	if out.ShutdownHook != "PYTHON_CLEAN_EXIT" {
		t.Fatalf("Python atexit hook did not run: got %q (elapsed=%dms output=%q)",
			out.ShutdownHook, out.ElapsedMs, out.Output)
	}
}

// A Node.js app listening for SIGINT must stop cleanly within the grace window
// when keploy stops it on Windows.
func TestWindowsNodeAppStopsCleanly(t *testing.T) {
	nodeBin := findWindowsNode(t)
	scriptDir := t.TempDir()
	scriptPath := filepath.Join(scriptDir, "node_probe.js")
	if err := os.WriteFile(scriptPath, []byte(nodeStopProbeSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	readyPath := filepath.Join(scriptDir, "ready")
	hookPath := filepath.Join(scriptDir, "hook")
	userCmd := fmt.Sprintf(`"%s" "%s" "%s" "%s"`, nodeBin, scriptPath, readyPath, hookPath)

	out := runStandInAppStopWithPaths(t, windows.CREATE_NO_WINDOW|windows.CREATE_NEW_PROCESS_GROUP, "attached", userCmd, readyPath, hookPath)
	if out.StopErr != "" || out.Killed != "" {
		t.Fatalf("Node app was not stopped cleanly: killed=%q err=%q elapsed=%dms output=%q",
			out.Killed, out.StopErr, out.ElapsedMs, out.Output)
	}
	if out.ShutdownHook != "NODE_SIGINT_RAN" {
		t.Fatalf("Node SIGINT handler did not run: got %q (elapsed=%dms output=%q)",
			out.ShutdownHook, out.ElapsedMs, out.Output)
	}
}

func runStandInAppStopWithPaths(t *testing.T, flags uint32, console, userCmd, readyPath, hookPath string) appStopOutcome {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cmd := exec.Command(exe, "-test.run=^TestWindowsJavaStopHelper$")
	cmd.Env = append(os.Environ(),
		javaStopRoleEnv+"=keploy",
		javaStopDirEnv+"="+dir,
		javaStopCmdEnv+"="+userCmd,
		javaStopReadyEnv+"="+readyPath,
		javaStopHookEnv+"="+hookPath,
	)
	var standInOut syncCapBuf
	cmd.Stdout = &standInOut
	cmd.Stderr = &standInOut
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: flags}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var waitErr error
	ended := make(chan struct{})
	go func() {
		waitErr = cmd.Wait()
		close(ended)
	}()
	t.Cleanup(func() {
		select {
		case <-ended:
			return
		default:
		}
		_ = exec.Command("taskkill", "/PID", strconv.Itoa(cmd.Process.Pid), "/T", "/F").Run()
		select {
		case <-ended:
		case <-time.After(30 * time.Second):
		}
	})
	select {
	case <-ended:
		if waitErr != nil {
			t.Fatalf("stand-in keploy failed: %v\noutput:\n%s", waitErr, standInOut.String())
		}
	case <-time.After(2 * time.Minute):
		t.Fatalf("stand-in keploy timed out after 2m\noutput:\n%s", standInOut.String())
	}
	b, err := os.ReadFile(filepath.Join(dir, "app-stop.json"))
	if err != nil {
		t.Fatal(err)
	}
	var out appStopOutcome
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.ConsoleBefore, console) {
		t.Fatalf("console before=%q; want prefix %q", out.ConsoleBefore, console)
	}
	if !strings.HasPrefix(out.ConsoleAfter, console) {
		t.Fatalf("stop changed keploy console: before=%q after=%q", out.ConsoleBefore, out.ConsoleAfter)
	}
	return out
}
