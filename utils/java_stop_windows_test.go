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
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sys/windows"
)

const (
	javaStopRoleEnv  = "KEPLOY_JAVA_STOP_ROLE"
	javaStopDirEnv   = "KEPLOY_JAVA_STOP_DIR"
	javaStopJavaEnv  = "KEPLOY_JAVA_STOP_BIN"
	javaStopClassDir = "KEPLOY_JAVA_STOP_CP"
)

const javaStopProbeSrc = `
import java.io.FileWriter;
import java.io.IOException;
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

type javaStopOutcome struct {
	ConsoleBefore string `json:"console_before"`
	ConsoleAfter  string `json:"console_after"`
	Killed        string `json:"killed"`
	StopErr       string `json:"stop_err"`
	ElapsedMs     int64  `json:"elapsed_ms"`
	Output        string `json:"output"`
	ShutdownHook  string `json:"shutdown_hook"`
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

// TestWindowsJavaStopHelper drives the stand-in keploy process for
// TestWindowsJavaAppStopsCleanlyWithoutThreadDump.
func TestWindowsJavaStopHelper(t *testing.T) {
	if os.Getenv(javaStopRoleEnv) != "keploy" {
		return
	}
	dir := os.Getenv(javaStopDirEnv)
	javaBin := os.Getenv(javaStopJavaEnv)
	cpDir := os.Getenv(javaStopClassDir)
	out := runJavaStopStandIn(dir, javaBin, cpDir)
	b, _ := json.Marshal(out)
	if err := os.WriteFile(filepath.Join(dir, "java-stop.json"), b, 0o600); err != nil {
		os.Exit(4)
	}
	os.Exit(0)
}

func runJavaStopStandIn(dir, javaBin, cpDir string) javaStopOutcome {
	out := javaStopOutcome{ConsoleBefore: consoleState()}
	readyPath := filepath.Join(dir, "ready")
	hookPath := filepath.Join(dir, "hook")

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

	userCmd := fmt.Sprintf(`"%s" -cp "%s" JavaStopProbe "%s" "%s"`, javaBin, cpDir, readyPath, hookPath)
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
			out.StopErr = fmt.Sprintf("java exited before ready: %v (out=%q)", res.Err, captured.String())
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
			out.StopErr = "java did not become ready within 1m"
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
		t.Skipf("java/javac not available on PATH or JAVA_HOME: java=%v javac=%v", jerr, jcerr)
	}
	return j, jc
}

// Stopping a Java app on Windows must send CTRL_C on the app's private console
// so the JVM runs its shutdown hooks and exits cleanly without printing a
// CTRL_BREAK thread dump or waiting 10 s for taskkill /F.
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

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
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
			cmd := exec.Command(exe, "-test.run=^TestWindowsJavaStopHelper$")
			cmd.Env = append(os.Environ(),
				javaStopRoleEnv+"=keploy",
				javaStopDirEnv+"="+dir,
				javaStopJavaEnv+"="+javaBin,
				javaStopClassDir+"="+cpDir,
			)
			var standInOut syncCapBuf
			cmd.Stdout = &standInOut
			cmd.Stderr = &standInOut
			cmd.SysProcAttr = &syscall.SysProcAttr{
				CreationFlags: tc.flags,
			}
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

			b, err := os.ReadFile(filepath.Join(dir, "java-stop.json"))
			if err != nil {
				t.Fatal(err)
			}
			var out javaStopOutcome
			if err := json.Unmarshal(b, &out); err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(out.ConsoleBefore, tc.console) {
				t.Fatalf("console before=%q; want prefix %q", out.ConsoleBefore, tc.console)
			}
			if !strings.HasPrefix(out.ConsoleAfter, tc.console) {
				t.Fatalf("stop changed keploy console: before=%q after=%q", out.ConsoleBefore, out.ConsoleAfter)
			}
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
			if out.ElapsedMs >= 5000 {
				t.Fatalf("Java app stop took %dms, want < 5000ms (no 10s grace hang)", out.ElapsedMs)
			}
		})
	}
}
