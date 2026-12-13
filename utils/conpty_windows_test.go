//go:build windows

package utils

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	keployLog "go.keploy.io/server/v3/utils/log"
	"go.uber.org/zap"
	"golang.org/x/sys/windows"
)

const (
	conptyHelperRoleEnv = "KEPLOY_CONPTY_HELPER_ROLE"
	conptyHelperDirEnv  = "KEPLOY_CONPTY_HELPER_DIR"
)

// TestConPTYHelper is the subprocess dispatcher for ConPTY Windows tests. It
// exits immediately unless KEPLOY_CONPTY_HELPER_ROLE is set.
func TestConPTYHelper(t *testing.T) {
	role := os.Getenv(conptyHelperRoleEnv)
	if role == "" {
		return
	}
	dir := os.Getenv(conptyHelperDirEnv)
	switch role {
	case "console-check":
		h, err := windows.GetStdHandle(windows.STD_OUTPUT_HANDLE)
		if err != nil || h == 0 || h == windows.InvalidHandle {
			fmt.Fprintf(os.Stderr, "invalid stdout handle: h=%v err=%v\n", h, err)
			os.Exit(11)
		}
		var mode uint32
		if err := windows.GetConsoleMode(h, &mode); err != nil {
			fmt.Fprintf(os.Stderr, "GetConsoleMode failed: %v\n", err)
			os.Exit(12)
		}
		// Stdin must be NUL (immediate EOF) when no explicit stdin bytes were
		// passed, so interactive prompts (input(), npx) never hang forever.
		inBytes, inErr := io.ReadAll(os.Stdin)
		if inErr != nil || len(inBytes) != 0 {
			fmt.Fprintf(os.Stderr, "expected EOF on NUL stdin: len=%d err=%v\n", len(inBytes), inErr)
			os.Exit(13)
		}
		_ = os.WriteFile(filepath.Join(dir, "console-mode"), []byte(fmt.Sprintf("ok:%d:eof", mode)), 0o600)
		os.Exit(0)

	case "parent-ignore-ctrlc":
		// Explicitly force CONSOLE_IGNORE_CTRL_C on this stand-in keploy
		// process (matching sshd/CI/CREATE_NEW_PROCESS_GROUP parents), then
		// launch and stop a child inside ConPTY.
		_, _, _ = procSetConsoleCtrlHandler.Call(0, 1)
		out := standInOutcome{
			ConsoleBefore: consoleState(),
			Stops:         []stopRowOutcome{stopOne(dir)},
			ConsoleAfter:  consoleState(),
		}
		b, _ := json.Marshal(out)
		if err := os.WriteFile(filepath.Join(dir, "stop.json"), b, 0o600); err != nil {
			os.Exit(4)
		}
		os.Exit(0)

	case "env-marker":
		val := os.Getenv("KEPLOY_SEAM_TEST_VAR")
		_ = os.WriteFile(filepath.Join(dir, "marker"), []byte(val), 0o600)
		os.Exit(0)

	case "fast-lines":
		for i := 1; i <= 50; i++ {
			fmt.Printf("CONPTY-LINE-%02d\n", i)
		}
		os.Exit(0)

	case "orphan-parent":
		exe, err := os.Executable()
		if err != nil {
			os.Exit(21)
		}
		child := exec.Command(exe, "-test.run=TestConPTYHelper$")
		child.Env = append(os.Environ(), conptyHelperRoleEnv+"=orphan-sleeper", conptyHelperDirEnv+"="+dir)
		child.Stdout = os.Stdout
		child.Stderr = os.Stderr
		if err := child.Start(); err != nil {
			os.Exit(22)
		}
		_ = os.WriteFile(filepath.Join(dir, "grandchild.pid"), []byte(strconv.Itoa(child.Process.Pid)), 0o600)
		fmt.Println("PARENT-DONE")
		os.Exit(0)

	case "orphan-sleeper":
		time.Sleep(60 * time.Second)
		os.Exit(0)

	case "stdin-echo":
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			os.Exit(31)
		}
		_ = os.WriteFile(filepath.Join(dir, "stdin-got"), b, 0o600)
		fmt.Printf("STDIN-BYTES=%d\n", len(b))
		os.Exit(0)

	case "secret-ansi":
		fmt.Print("\x1b[2J\x1b[?25l\x1b[32mhello PERSISTED_SECRET\x1b[0m\x1b[?25h\nDONE-ANSI\n")
		os.Exit(0)

	case "ignore-ctrlc":
		signal.Ignore(os.Interrupt)
		_, _, _ = procSetConsoleCtrlHandler.Call(0, 1)
		_ = os.WriteFile(filepath.Join(dir, "ready"), []byte(strconv.Itoa(os.Getppid())), 0o600)
		time.Sleep(3 * time.Minute)
		os.Exit(0)

	case "exit-42":
		os.Exit(42)

	case "wait-resize":
		_ = os.WriteFile(filepath.Join(dir, "ready"), []byte(strconv.Itoa(os.Getppid())), 0o600)
		h, err := windows.GetStdHandle(windows.STD_OUTPUT_HANDLE)
		if err != nil || h == 0 || h == windows.InvalidHandle {
			os.Exit(51)
		}
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			var info windows.ConsoleScreenBufferInfo
			if err := windows.GetConsoleScreenBufferInfo(h, &info); err == nil {
				cols := info.Window.Right - info.Window.Left + 1
				rows := info.Window.Bottom - info.Window.Top + 1
				if cols == 100 && rows == 40 {
					_ = os.WriteFile(filepath.Join(dir, "resized"), []byte(fmt.Sprintf("%dx%d", cols, rows)), 0o600)
					os.Exit(0)
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
		os.Exit(52)

	case "vt-mode-refcount":
		conOut, err := os.OpenFile("CONOUT$", os.O_RDWR, 0)
		if err != nil {
			fmt.Fprintf(os.Stderr, "open CONOUT$: %v\n", err)
			os.Exit(61)
		}
		defer func() { _ = conOut.Close() }()
		h := windows.Handle(conOut.Fd())
		var origMode uint32
		if err := windows.GetConsoleMode(h, &origMode); err != nil {
			fmt.Fprintf(os.Stderr, "GetConsoleMode orig: %v\n", err)
			os.Exit(62)
		}
		// Force ENABLE_VIRTUAL_TERMINAL_PROCESSING off initially so we prove
		// acquireStdoutVTMode turns it on and restores the exact original mode.
		baseMode := origMode &^ windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING
		if err := windows.SetConsoleMode(h, baseMode); err != nil {
			fmt.Fprintf(os.Stderr, "SetConsoleMode base: %v\n", err)
			os.Exit(63)
		}
		defer func() { _ = windows.SetConsoleMode(h, origMode) }()

		keep1, rel1 := acquireStdoutVTMode(conOut)
		keep2, rel2 := acquireStdoutVTMode(conOut)
		if !keep1 || !keep2 {
			fmt.Fprintf(os.Stderr, "expected keepSGR=true for both acquires: %v %v\n", keep1, keep2)
			os.Exit(64)
		}
		var midMode uint32
		_ = windows.GetConsoleMode(h, &midMode)
		if midMode&windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING == 0 {
			fmt.Fprintf(os.Stderr, "VT flag not set while acquired: mode=%x\n", midMode)
			os.Exit(65)
		}
		rel1()
		var afterFirst uint32
		_ = windows.GetConsoleMode(h, &afterFirst)
		if afterFirst&windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING == 0 {
			fmt.Fprintf(os.Stderr, "VT flag cleared prematurely after first release: mode=%x\n", afterFirst)
			os.Exit(66)
		}
		rel2()
		var afterSecond uint32
		_ = windows.GetConsoleMode(h, &afterSecond)
		if afterSecond != baseMode {
			fmt.Fprintf(os.Stderr, "VT mode not restored after final release: got=%x want=%x\n", afterSecond, baseMode)
			os.Exit(67)
		}
		_ = os.WriteFile(filepath.Join(dir, "vt-ok"), []byte("ok"), 0o600)
		os.Exit(0)

	case "redraw-fidelity":
		fmt.Print("a\n\nb\n")
		fmt.Print("x          y\n")
		fmt.Print(strings.Repeat("W", 300) + "\n")
		fmt.Print("status1\n\x1b[1A\x1b[2Kstatus2\n")
		os.Exit(0)

	case "sleep-forever":
		_ = os.WriteFile(filepath.Join(dir, "ready"), []byte("1"), 0o600)
		time.Sleep(5 * time.Minute)
		os.Exit(0)

	default:
		t.Fatalf("unknown %s %q", conptyHelperRoleEnv, role)
	}
}

func conptyHelperCmd(t *testing.T) string {
	t.Helper()
	exe, err := stopRowExe()
	if err != nil {
		t.Fatal(err)
	}
	return exe + " -test.run=TestConPTYHelper$"
}

func noOpCancel(_ *exec.Cmd) func() error {
	return func() error { return nil }
}

func TestConPTYPre1809ErrorNoFallback(t *testing.T) {
	orig := conptyAvailable
	conptyAvailable = func() error {
		return errors.New("Windows Pseudo Console (ConPTY) is required; upgrade to Windows 10 version 1809")
	}
	t.Cleanup(func() { conptyAvailable = orig })

	res := ExecuteCommand(context.Background(), zap.NewNop(), "echo should-not-run", Native, noOpCancel, 5*time.Second, nil, nil)
	if res.Type != Init || res.Err == nil {
		t.Fatalf("expected Init error when ConPTY is unavailable, got Type=%v Err=%v", res.Type, res.Err)
	}
	if !strings.Contains(res.Err.Error(), "1809") || !strings.Contains(res.Err.Error(), "ConPTY") {
		t.Fatalf("unexpected pre-1809 error message: %v", res.Err)
	}
}

func TestConPTYChildGetsRealConsoleHandlesAndMode(t *testing.T) {
	dir := t.TempDir()
	// Bound the row with a 10s context timeout so a regression that leaves
	// stdin on CONIN$ instead of NUL fails fast instead of waiting for the
	// suite timeout.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stop := func(cmd *exec.Cmd) func() error {
		return func() error {
			if cmd.Process != nil {
				_, _ = InterruptProcessTreeKilled(zap.NewNop(), cmd.Process.Pid, syscall.SIGINT)
			}
			return nil
		}
	}
	res := ExecuteCommand(
		ctx,
		zap.NewNop(),
		conptyHelperCmd(t),
		Native,
		stop,
		2*time.Second,
		nil,
		[]string{conptyHelperRoleEnv + "=console-check", conptyHelperDirEnv + "=" + dir},
	)
	if res.Err != nil {
		t.Fatalf("ExecuteCommand failed: type=%v err=%v", res.Type, res.Err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "console-mode"))
	if err != nil {
		t.Fatalf("child did not confirm console mode: %v", err)
	}
	if !strings.HasPrefix(string(got), "ok:") || !strings.HasSuffix(string(got), ":eof") {
		t.Fatalf("unexpected console-mode output: %q", string(got))
	}
}

// Empirically proves that even when Keploy itself has CONSOLE_IGNORE_CTRL_C
// enabled (CREATE_NEW_PROCESS_GROUP + SetConsoleCtrlHandler(NULL, TRUE), as
// under sshd/CI), a child spawned inside ConPTY still receives 0x03 as
// CTRL_C_EVENT and exits cleanly with no force-kill.
func TestConPTYChildReceivesCtrlCEvenWhenParentIgnoresCtrlC(t *testing.T) {
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=TestConPTYHelper$")
	cmd.Env = append(os.Environ(), conptyHelperRoleEnv+"=parent-ignore-ctrlc", conptyHelperDirEnv+"="+dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP,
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
		<-ended
	})

	select {
	case <-ended:
		if waitErr != nil {
			t.Fatalf("stand-in keploy failed: %v", waitErr)
		}
	case <-time.After(2 * time.Minute):
		t.Fatal("stand-in keploy timed out")
	}

	b, err := os.ReadFile(filepath.Join(dir, "stop.json"))
	if err != nil {
		t.Fatal(err)
	}
	var out standInOutcome
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.ConsoleBefore, "attached") || !strings.HasPrefix(out.ConsoleAfter, "attached") {
		t.Fatalf("stand-in console changed: before=%q after=%q", out.ConsoleBefore, out.ConsoleAfter)
	}
	if len(out.Stops) != 1 {
		t.Fatalf("got %d stops, want 1", len(out.Stops))
	}
	checkTheStopReachedTheApp(t, out.Stops[0])
}

func TestConPTYEnterpriseStarterSeamCreateSuspendedResumeAndKill(t *testing.T) {
	t.Run("suspended spawn mutates cmd.Env and runs only after Resume", func(t *testing.T) {
		dir := t.TempDir()
		markerPath := filepath.Join(dir, "marker")
		var sawPID uint32

		SetNativeAppStarterWithSpawn(func(cmd *exec.Cmd, spawn NativeProcessSpawn) error {
			cmd.Env = append(cmd.Env, "KEPLOY_SEAM_TEST_VAR=injected-before-spawn")
			sp, err := spawn(cmd, windows.CREATE_SUSPENDED)
			if err != nil {
				return err
			}
			sawPID = sp.PID
			// Child must remain suspended until Resume is called.
			time.Sleep(150 * time.Millisecond)
			if _, statErr := os.Stat(markerPath); statErr == nil {
				_ = sp.Kill()
				return errors.New("child ran before Resume was called")
			}
			return sp.Resume()
		})
		t.Cleanup(func() { SetNativeAppStarterWithSpawn(nil) })

		res := ExecuteCommand(
			context.Background(),
			zap.NewNop(),
			conptyHelperCmd(t),
			Native,
			noOpCancel,
			15*time.Second,
			nil,
			[]string{conptyHelperRoleEnv + "=env-marker", conptyHelperDirEnv + "=" + dir},
		)
		if res.Err != nil {
			t.Fatalf("ExecuteCommand failed: type=%v err=%v", res.Type, res.Err)
		}
		if sawPID == 0 {
			t.Fatal("expected non-zero PID from NativeProcessSpawn")
		}
		got, err := os.ReadFile(markerPath)
		if err != nil {
			t.Fatalf("read marker: %v", err)
		}
		if string(got) != "injected-before-spawn" {
			t.Fatalf("child env var = %q, want %q", string(got), "injected-before-spawn")
		}
	})

	t.Run("Kill on setup failure cleans up process and ConPTY session", func(t *testing.T) {
		dir := t.TempDir()
		var killedPID uint32

		SetNativeAppStarterWithSpawn(func(cmd *exec.Cmd, spawn NativeProcessSpawn) error {
			sp, err := spawn(cmd, windows.CREATE_SUSPENDED)
			if err != nil {
				return err
			}
			killedPID = sp.PID
			if kerr := sp.Kill(); kerr != nil {
				return fmt.Errorf("Kill failed: %w", kerr)
			}
			return errors.New("simulated shim attach failure")
		})
		t.Cleanup(func() { SetNativeAppStarterWithSpawn(nil) })

		res := ExecuteCommand(
			context.Background(),
			zap.NewNop(),
			conptyHelperCmd(t),
			Native,
			noOpCancel,
			15*time.Second,
			nil,
			[]string{conptyHelperRoleEnv + "=env-marker", conptyHelperDirEnv + "=" + dir},
		)
		if res.Type != Init || res.Err == nil || !strings.Contains(res.Err.Error(), "simulated shim attach failure") {
			t.Fatalf("unexpected result after Kill: type=%v err=%v", res.Type, res.Err)
		}
		if killedPID == 0 {
			t.Fatal("expected non-zero PID")
		}
		if lookupConPTY(int(killedPID)) != nil {
			t.Fatalf("ConPTY session leaked for killed PID %d", killedPID)
		}
		if running, _ := isWindowsProcessRunning(int(killedPID)); running {
			t.Fatalf("killed suspended process %d is still running", killedPID)
		}
	})

	t.Run("suspended starter returning nil without Resume kills child with Init error", func(t *testing.T) {
		dir := t.TempDir()
		var leakedPID atomic.Uint32

		SetNativeAppStarterWithSpawn(func(cmd *exec.Cmd, spawn NativeProcessSpawn) error {
			sp, err := spawn(cmd, windows.CREATE_SUSPENDED)
			if err != nil {
				return err
			}
			leakedPID.Store(sp.PID)
			return nil
		})
		t.Cleanup(func() { SetNativeAppStarterWithSpawn(nil) })

		// Bound with a 10s deadline so dropping the resumed check fails fast
		// instead of hanging until the suite timeout.
		resCh := make(chan CmdError, 1)
		go func() {
			resCh <- ExecuteCommand(
				context.Background(),
				zap.NewNop(),
				conptyHelperCmd(t),
				Native,
				noOpCancel,
				5*time.Second,
				nil,
				[]string{conptyHelperRoleEnv + "=env-marker", conptyHelperDirEnv + "=" + dir},
			)
		}()

		var res CmdError
		select {
		case res = <-resCh:
		case <-time.After(10 * time.Second):
			if pid := leakedPID.Load(); pid != 0 {
				_ = exec.Command("taskkill", "/PID", strconv.Itoa(int(pid)), "/T", "/F").Run()
			}
			t.Fatal("ExecuteCommand hung on unresumed suspended starter (exceeded 10s bound)")
		}
		if res.Type != Init || res.Err == nil || !strings.Contains(res.Err.Error(), "Resume") {
			t.Fatalf("expected Init error naming Resume, got type=%v err=%v", res.Type, res.Err)
		}
		pid := leakedPID.Load()
		if pid == 0 {
			t.Fatal("expected non-zero PID")
		}
		if lookupConPTY(int(pid)) != nil {
			t.Fatalf("ConPTY session leaked for unresumed PID %d", pid)
		}
		if running, _ := isWindowsProcessRunning(int(pid)); running {
			t.Fatalf("unresumed suspended process %d is still running", pid)
		}
	})

	t.Run("non-Native kind bypasses registered starter", func(t *testing.T) {
		var called atomic.Bool
		SetNativeAppStarterWithSpawn(func(cmd *exec.Cmd, spawn NativeProcessSpawn) error {
			called.Store(true)
			_, err := spawn(cmd, 0)
			return err
		})
		t.Cleanup(func() { SetNativeAppStarterWithSpawn(nil) })

		res := ExecuteCommand(context.Background(), zap.NewNop(), "echo ok", Empty, noOpCancel, 10*time.Second, nil, nil)
		if res.Err != nil {
			t.Fatalf("ExecuteCommand(Empty) failed: %v", res.Err)
		}
		if called.Load() {
			t.Fatal("native starter must not be invoked for non-Native CmdType")
		}
	})
}

func TestConPTYFastExitDoesNotTruncateOutput(t *testing.T) {
	var tee syncTeeBuffer
	res := ExecuteCommand(
		context.Background(),
		zap.NewNop(),
		conptyHelperCmd(t),
		Native,
		noOpCancel,
		15*time.Second,
		nil,
		[]string{conptyHelperRoleEnv + "=fast-lines"},
		WithOutputTee(func() io.Writer { return &tee }),
	)
	if res.Err != nil {
		t.Fatalf("ExecuteCommand failed: %v", res.Err)
	}
	got := tee.String()
	for i := 1; i <= 50; i++ {
		want := fmt.Sprintf("CONPTY-LINE-%02d", i)
		if !strings.Contains(got, want) {
			t.Fatalf("missing line %q in fast-exit output:\n%s", want, got)
		}
	}
}

func TestConPTYOrphanGrandchildDoesNotHangExit(t *testing.T) {
	dir := t.TempDir()
	var tee syncTeeBuffer
	t.Cleanup(func() {
		if b, err := os.ReadFile(filepath.Join(dir, "grandchild.pid")); err == nil {
			if pid, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && pid > 0 {
				_ = exec.Command("taskkill", "/PID", strconv.Itoa(pid), "/T", "/F").Run()
			}
		}
	})

	start := time.Now()
	res := ExecuteCommand(
		context.Background(),
		zap.NewNop(),
		conptyHelperCmd(t),
		Native,
		noOpCancel,
		15*time.Second,
		nil,
		[]string{conptyHelperRoleEnv + "=orphan-parent", conptyHelperDirEnv + "=" + dir},
		WithOutputTee(func() io.Writer { return &tee }),
	)
	elapsed := time.Since(start)
	if res.Err != nil {
		t.Fatalf("ExecuteCommand failed: %v", res.Err)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("ExecuteCommand hung waiting for orphaned grandchild: took %s", elapsed)
	}
	if !strings.Contains(tee.String(), "PARENT-DONE") {
		t.Fatalf("missing parent output before exit: %q", tee.String())
	}
}

func TestConPTYStdinPipeDeliversRawBytesAndEOF(t *testing.T) {
	dir := t.TempDir()
	payload := []byte("services:\n  app:\n    image: alpine:latest\n    command: [\"echo\", \"hello\"]\n")
	var tee syncTeeBuffer

	res := ExecuteCommand(
		context.Background(),
		zap.NewNop(),
		conptyHelperCmd(t),
		Native,
		noOpCancel,
		15*time.Second,
		payload,
		[]string{conptyHelperRoleEnv + "=stdin-echo", conptyHelperDirEnv + "=" + dir},
		WithOutputTee(func() io.Writer { return &tee }),
	)
	if res.Err != nil {
		t.Fatalf("ExecuteCommand(stdin) failed: %v", res.Err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "stdin-got"))
	if err != nil {
		t.Fatalf("read stdin-got: %v", err)
	}
	if string(got) != string(payload) {
		t.Fatalf("stdin mismatch:\ngot:  %q\nwant: %q", string(got), string(payload))
	}
	wantLine := fmt.Sprintf("STDIN-BYTES=%d", len(payload))
	if !strings.Contains(tee.String(), wantLine) {
		t.Fatalf("stdout missing %q, got %q", wantLine, tee.String())
	}
}

func TestConPTYOutputTeeStripsVTAndRedactsSecrets(t *testing.T) {
	keployLog.SetRedactor(ttyAwarePersistedRedactor{})
	t.Cleanup(func() { keployLog.SetRedactor(nil) })

	var tee syncTeeBuffer
	res := ExecuteCommand(
		context.Background(),
		zap.NewNop(),
		conptyHelperCmd(t),
		Native,
		noOpCancel,
		15*time.Second,
		nil,
		[]string{conptyHelperRoleEnv + "=secret-ansi"},
		WithOutputTee(func() io.Writer { return &tee }),
	)
	if res.Err != nil {
		t.Fatalf("ExecuteCommand failed: %v", res.Err)
	}
	got := strings.ReplaceAll(tee.String(), "\r\n", "\n")
	if strings.ContainsRune(got, 0x1b) {
		t.Fatalf("persisted tee leaked ANSI escape sequences: %q", got)
	}
	if strings.Contains(got, "PERSISTED_SECRET") {
		t.Fatalf("persisted tee leaked secret: %q", got)
	}
	// Exact equality ensures clear-screen (ESC[2J) never leaves 2043
	// trailing padding spaces or 28 trailing blank lines in the tee.
	want := "hello [CUT]\nDONE-ANSI\n"
	if got != want {
		t.Fatalf("persisted tee exact mismatch (clear-screen padding leak?):\ngot:  %q\nwant: %q", got, want)
	}
}

func TestConPTYStdinPipeLargeBinaryCRLFControlAndUTF8(t *testing.T) {
	dir := t.TempDir()
	// Build > 72 KiB payload containing CRLF, bare LF, 0x03 (Ctrl+C), 0x1a
	// (DOS EOF), and multi-byte UTF-8 to prove raw binary/compose stdin is
	// delivered verbatim without interruption, truncation, or translation.
	chunk := []byte("services:\r\n  app:\n    env: \"ctrl=\x03 sub=\x1a utf8=\U0001f430-\u00e9-\xd0\x9b-\u4e2d\u6587\"\r\n")
	var payload []byte
	for len(payload) < 72*1024 {
		payload = append(payload, chunk...)
	}

	var tee syncTeeBuffer
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res := ExecuteCommand(
		ctx,
		zap.NewNop(),
		conptyHelperCmd(t),
		Native,
		noOpCancel,
		5*time.Second,
		payload,
		[]string{conptyHelperRoleEnv + "=stdin-echo", conptyHelperDirEnv + "=" + dir},
		WithOutputTee(func() io.Writer { return &tee }),
	)
	if res.Err != nil {
		t.Fatalf("ExecuteCommand(large stdin) failed: %v", res.Err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "stdin-got"))
	if err != nil {
		t.Fatalf("read stdin-got: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("large stdin mismatch: got %d bytes, want %d bytes", len(got), len(payload))
	}
	wantLine := fmt.Sprintf("STDIN-BYTES=%d", len(payload))
	if !strings.Contains(tee.String(), wantLine) {
		t.Fatalf("stdout missing %q, got %q", wantLine, tee.String())
	}
}

func TestConPTYStopKillsUnstoppableChildAndReportsKilled(t *testing.T) {
	origGrace := windowsInterruptGrace
	windowsInterruptGrace = 1 * time.Second
	t.Cleanup(func() { windowsInterruptGrace = origGrace })

	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	killedCh := make(chan string, 1)
	endedCh := make(chan CmdError, 1)
	stop := func(cmd *exec.Cmd) func() error {
		return func() error {
			killed, err := InterruptProcessTreeKilled(zap.NewNop(), cmd.Process.Pid, syscall.SIGINT)
			killedCh <- killed
			return err
		}
	}

	go func() {
		endedCh <- ExecuteCommand(
			ctx,
			zap.NewNop(),
			conptyHelperCmd(t),
			Native,
			stop,
			15*time.Second,
			nil,
			[]string{conptyHelperRoleEnv + "=ignore-ctrlc", conptyHelperDirEnv + "=" + dir},
		)
	}()

	readyDeadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
			break
		}
		select {
		case res := <-endedCh:
			t.Fatalf("ignore-ctrlc child exited prematurely: %v", res.Err)
		case <-time.After(50 * time.Millisecond):
		}
		if time.Now().After(readyDeadline) {
			cancel()
			t.Fatal("ignore-ctrlc child never became ready")
		}
	}

	cancel()
	var killed string
	select {
	case killed = <-killedCh:
	case <-time.After(30 * time.Second):
		t.Fatal("stop did not complete in 30s")
	}
	select {
	case <-endedCh:
	case <-time.After(30 * time.Second):
		t.Fatal("ExecuteCommand did not return after forced kill")
	}
	if !strings.Contains(killed, "so keploy killed it") || !strings.Contains(killed, "CTRL_C") {
		t.Fatalf("killed = %q; want CTRL_C grace expiry + 'so keploy killed it'", killed)
	}
}

func TestConPTYExitErrorPreservesExitCode(t *testing.T) {
	res := ExecuteCommand(
		context.Background(),
		zap.NewNop(),
		conptyHelperCmd(t),
		Native,
		noOpCancel,
		15*time.Second,
		nil,
		[]string{conptyHelperRoleEnv + "=exit-42"},
	)
	if res.Type != Runtime || res.Err == nil {
		t.Fatalf("expected Runtime error, got type=%v err=%v", res.Type, res.Err)
	}
	var exitErr *exec.ExitError
	if !errors.As(res.Err, &exitErr) {
		t.Fatalf("expected *exec.ExitError, got %T (%v)", res.Err, res.Err)
	}
	if exitErr.ExitCode() != 42 {
		t.Fatalf("exit code = %d, want 42", exitErr.ExitCode())
	}
}

func TestConPTYLiveResize(t *testing.T) {
	// Drive the actual startResizeWatcher polling loop by hooking
	// consoleWindowSizeFn and resizePollInterval so a mutant that skips
	// starting the watcher fails immediately.
	var resized atomic.Bool
	origSizeFn := consoleWindowSizeFn
	origInterval := resizePollInterval
	consoleWindowSizeFn = func(_ *os.File) (windows.Coord, bool) {
		if resized.Load() {
			return windows.Coord{X: 100, Y: 40}, true
		}
		return windows.Coord{X: 80, Y: 25}, true
	}
	resizePollInterval = 25 * time.Millisecond
	t.Cleanup(func() {
		consoleWindowSizeFn = origSizeFn
		resizePollInterval = origInterval
	})

	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ended := make(chan CmdError, 1)
	go func() {
		ended <- ExecuteCommand(
			ctx,
			zap.NewNop(),
			conptyHelperCmd(t),
			Native,
			noOpCancel,
			15*time.Second,
			nil,
			[]string{conptyHelperRoleEnv + "=wait-resize", conptyHelperDirEnv + "=" + dir},
		)
	}()

	var ppid int
	deadline := time.Now().Add(20 * time.Second)
	for {
		if b, err := os.ReadFile(filepath.Join(dir, "ready")); err == nil && len(b) > 0 {
			var perr error
			ppid, perr = strconv.Atoi(strings.TrimSpace(string(b)))
			if perr != nil {
				t.Fatalf("invalid ready pid %q: %v", string(b), perr)
			}
			break
		}
		select {
		case res := <-ended:
			t.Fatalf("wait-resize child exited early: %v", res.Err)
		case <-time.After(50 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("wait-resize child never became ready")
		}
	}

	sess := lookupConPTY(ppid)
	if sess == nil {
		t.Fatalf("expected active ConPTY session for pid %d", ppid)
	}
	// Trigger the resize in the hooked console size; startResizeWatcher must
	// pick it up on its poll tick and call ResizePseudoConsole(hPC, 100x40).
	resized.Store(true)

	select {
	case res := <-ended:
		if res.Err != nil {
			t.Fatalf("wait-resize child failed: %v", res.Err)
		}
	case <-time.After(20 * time.Second):
		cancel()
		t.Fatal("wait-resize child did not observe resized window from watcher")
	}

	got, err := os.ReadFile(filepath.Join(dir, "resized"))
	if err != nil {
		t.Fatalf("read resized marker: %v", err)
	}
	if string(got) != "100x40" {
		t.Fatalf("child observed %q, want 100x40", string(got))
	}
	// Resize after close must be a safe no-op.
	if err := sess.resize(windows.Coord{X: 80, Y: 25}); err != nil {
		t.Fatalf("resize after close returned error: %v", err)
	}
}

func TestConPTYBatchWrapperStopsCleanlyUnder3s(t *testing.T) {
	dir := t.TempDir()
	exe, err := stopRowExe()
	if err != nil {
		t.Fatal(err)
	}
	bat := filepath.Join(dir, "wrap.cmd")
	script := fmt.Sprintf("@echo off\r\n%s -test.run=TestWindowsStopRowHelper$\r\n", exe)
	if err := os.WriteFile(bat, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	said := make(chan stopRowOutcome, 1)
	ended := make(chan CmdError, 1)
	stop := func(cmd *exec.Cmd) func() error {
		return func() error {
			killed, serr := InterruptProcessTreeKilled(zap.NewNop(), cmd.Process.Pid, syscall.SIGINT)
			o := stopRowOutcome{Killed: killed}
			if serr != nil {
				o.StopErr = serr.Error()
			}
			said <- o
			return serr
		}
	}

	go func() {
		ended <- ExecuteCommand(
			ctx,
			zap.NewNop(),
			bat,
			Native,
			stop,
			30*time.Second,
			nil,
			[]string{stopRowRoleEnv + "=app", stopRowDirEnv + "=" + dir},
		)
	}()

	readyDeadline := time.Now().Add(30 * time.Second)
	for {
		if b, rerr := os.ReadFile(filepath.Join(dir, "ready")); rerr == nil && len(b) > 0 {
			break
		}
		select {
		case res := <-ended:
			t.Fatalf("wrap.cmd exited before stop: %v", res.Err)
		case <-time.After(50 * time.Millisecond):
		}
		if time.Now().After(readyDeadline) {
			cancel()
			select {
			case <-ended:
			case <-time.After(30 * time.Second):
			}
			t.Fatal("wrap.cmd app never became ready")
		}
	}

	stopStart := time.Now()
	cancel()
	var out stopRowOutcome
	select {
	case out = <-said:
	case <-time.After(30 * time.Second):
		t.Fatal("wrap.cmd stop timed out")
	}
	select {
	case <-ended:
	case <-time.After(30 * time.Second):
		t.Fatal("wrap.cmd ExecuteCommand did not return after stop")
	}
	elapsed := time.Since(stopStart)

	if out.StopErr != "" || out.Killed != "" {
		t.Fatalf("wrap.cmd stop had to kill or errored: killed=%q err=%q elapsed=%s", out.Killed, out.StopErr, elapsed)
	}
	if elapsed >= 3*time.Second {
		t.Fatalf("wrap.cmd stop took %s, want < 3s (hung on Terminate batch job prompt?)", elapsed)
	}
	gotApp, err := os.ReadFile(filepath.Join(dir, "app"))
	if err != nil || string(gotApp) != "interrupted" {
		t.Fatalf("wrap.cmd child app marker = %q (err=%v), want interrupted", string(gotApp), err)
	}
}

// warmNpmToolchain pages node.exe and npm's run-script modules into the OS
// page cache before the subtests start their 30s readiness timers. On fresh
// Windows VMs (such as GitHub-hosted windows-2025 runners), the very first
// npm.cmd invocation spawns node.exe twice (npm-prefix.js + npm-cli.js) and
// reads ~588 cold files (~800 KB) plus the 82 MB node.exe image from
// demand-paged storage; under storage contention that one-time cold load can
// take 18-50s, while subsequent invocations complete in ~0.3-0.5s. Mirroring
// TestConPTYMvnwWrapperStopsCleanly's upfront javac step keeps the 30s
// readiness bound measuring ConPTY/wrapper startup rather than cold VM disk
// hydration.
func warmNpmToolchain(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	pkgJSON := `{"name":"conpty-npm-warmup","version":"1.0.0","scripts":{"warmup":"node -e \"\""}}`
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(pkgJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	start := time.Now()
	cmd := exec.CommandContext(ctx, "cmd", "/C", "npm run warmup")
	cmd.Dir = dir
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("npm toolchain warmup failed after %s: %v\noutput:\n%s", time.Since(start), err, string(out))
	}
	t.Logf("npm toolchain warmed in %s", time.Since(start).Round(time.Millisecond))
}

func TestConPTYNpmWrappersStopCleanly(t *testing.T) {
	if _, err := exec.LookPath("npm"); err != nil {
		t.Skip("npm not installed in PATH")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed in PATH")
	}
	warmNpmToolchain(t)

	for _, scriptName := range []string{"start", "test"} {
		t.Run("npm "+scriptName, func(t *testing.T) {
			dir := t.TempDir()
			pkgJSON := `{"name":"conpty-npm-test","version":"1.0.0","scripts":{"start":"node app.js","test":"node app.js"}}`
			appJS := `const fs = require('fs');
fs.writeFileSync('ready', String(process.pid));
process.on('SIGINT', () => {
  fs.writeFileSync('stopped', 'interrupted');
  process.exit(0);
});
setInterval(() => {}, 1000);
`
			if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(pkgJSON), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "app.js"), []byte(appJS), 0o600); err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var tee syncTeeBuffer
			said := make(chan stopRowOutcome, 1)
			ended := make(chan CmdError, 1)
			stop := func(cmd *exec.Cmd) func() error {
				return func() error {
					killed, serr := InterruptProcessTreeKilled(zap.NewNop(), cmd.Process.Pid, syscall.SIGINT)
					o := stopRowOutcome{Killed: killed}
					if serr != nil {
						o.StopErr = serr.Error()
					}
					said <- o
					return serr
				}
			}

			userCmd := fmt.Sprintf(`cd /d "%s" && npm %s`, dir, scriptName)
			go func() {
				ended <- ExecuteCommand(
					ctx,
					zap.NewNop(),
					userCmd,
					Native,
					stop,
					30*time.Second,
					nil,
					nil,
					WithOutputTee(func() io.Writer { return &tee }),
				)
			}()

			readyDeadline := time.Now().Add(30 * time.Second)
			for {
				if _, rerr := os.Stat(filepath.Join(dir, "ready")); rerr == nil {
					break
				}
				select {
				case res := <-ended:
					t.Fatalf("npm %s exited before ready: %v\noutput:\n%s", scriptName, res.Err, tee.String())
				case <-time.After(50 * time.Millisecond):
				}
				if time.Now().After(readyDeadline) {
					descendants := listWindowsDescendants(uint32(os.Getpid()))
					cancel()
					select {
					case <-ended:
					case <-time.After(30 * time.Second):
					}
					t.Fatalf("npm %s never became ready (descendants=%q)\noutput:\n%s", scriptName, descendants, tee.String())
				}
			}

			stopStart := time.Now()
			cancel()
			var out stopRowOutcome
			select {
			case out = <-said:
			case <-time.After(30 * time.Second):
				t.Fatalf("npm %s stop timed out", scriptName)
			}
			select {
			case <-ended:
			case <-time.After(30 * time.Second):
				t.Fatalf("npm %s ExecuteCommand did not return after stop", scriptName)
			}
			elapsed := time.Since(stopStart)

			if out.StopErr != "" || out.Killed != "" {
				t.Fatalf("npm %s stop had to kill or errored: killed=%q err=%q elapsed=%s", scriptName, out.Killed, out.StopErr, elapsed)
			}
			if elapsed >= 3*time.Second {
				t.Fatalf("npm %s stop took %s, want < 3s", scriptName, elapsed)
			}
			got, err := os.ReadFile(filepath.Join(dir, "stopped"))
			if err != nil || string(got) != "interrupted" {
				t.Fatalf("npm %s node app marker = %q (err=%v), want interrupted", scriptName, string(got), err)
			}
		})
	}
}

func TestConPTYMvnwWrapperStopsCleanly(t *testing.T) {
	dir := t.TempDir()
	mvnw := filepath.Join(dir, "mvnw.cmd")

	var wantMarker string
	var markerFile string
	var tee syncTeeBuffer

	javacPath, javacErr := exec.LookPath("javac")
	javaPath, javaErr := exec.LookPath("java")
	if javacErr != nil || javaErr != nil {
		if jh := os.Getenv("JAVA_HOME"); jh != "" {
			jc := filepath.Join(jh, "bin", "javac.exe")
			jv := filepath.Join(jh, "bin", "java.exe")
			if _, err1 := os.Stat(jc); err1 == nil {
				if _, err2 := os.Stat(jv); err2 == nil {
					javacPath, javaPath = jc, jv
					javacErr, javaErr = nil, nil
				}
			}
		}
	}

	var extraEnv []string
	if javacErr == nil && javaErr == nil {
		// Real JVM launched through a Maven-Wrapper-style @setlocal/call mvnw.cmd.
		src := `import java.nio.file.*;
public class MvnwApp {
  public static void main(String[] args) throws Exception {
    Path dir = Paths.get(args[0]);
    Runtime.getRuntime().addShutdownHook(new Thread(() -> {
      try { Files.write(dir.resolve("stopped"), "java-shutdown-hook".getBytes()); } catch (Exception ignored) {}
    }));
    Files.write(dir.resolve("ready"), "1".getBytes());
    System.out.println("MVNW_JAVA_READY");
    System.out.flush();
    Thread.sleep(180000);
  }
}
`
		srcPath := filepath.Join(dir, "MvnwApp.java")
		if err := os.WriteFile(srcPath, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(javacPath, srcPath).CombinedOutput(); err != nil {
			t.Fatalf("javac failed: %v\n%s", err, string(out))
		}
		script := fmt.Sprintf("@echo off\r\n@setlocal\r\ncall :run\r\nexit /b %%ERRORLEVEL%%\r\n:run\r\n\"%s\" -cp \"%s\" MvnwApp \"%s\"\r\nexit /b %%ERRORLEVEL%%\r\n", javaPath, dir, dir)
		if err := os.WriteFile(mvnw, []byte(script), 0o600); err != nil {
			t.Fatal(err)
		}
		markerFile = filepath.Join(dir, "stopped")
		wantMarker = "java-shutdown-hook"
		t.Logf("testing real mvnw.cmd + JVM (%s)", javaPath)
	} else {
		exe, err := stopRowExe()
		if err != nil {
			t.Fatal(err)
		}
		script := fmt.Sprintf("@echo off\r\n@setlocal\r\ncall :run\r\nexit /b %%ERRORLEVEL%%\r\n:run\r\n%s -test.run=TestWindowsStopRowHelper$\r\nexit /b %%ERRORLEVEL%%\r\n", exe)
		if err := os.WriteFile(mvnw, []byte(script), 0o600); err != nil {
			t.Fatal(err)
		}
		markerFile = filepath.Join(dir, "app")
		wantMarker = "interrupted"
		extraEnv = []string{stopRowRoleEnv + "=app", stopRowDirEnv + "=" + dir}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	said := make(chan stopRowOutcome, 1)
	ended := make(chan CmdError, 1)
	stop := func(cmd *exec.Cmd) func() error {
		return func() error {
			killed, serr := InterruptProcessTreeKilled(zap.NewNop(), cmd.Process.Pid, syscall.SIGINT)
			o := stopRowOutcome{Killed: killed}
			if serr != nil {
				o.StopErr = serr.Error()
			}
			said <- o
			return serr
		}
	}

	go func() {
		ended <- ExecuteCommand(
			ctx,
			zap.NewNop(),
			mvnw,
			Native,
			stop,
			30*time.Second,
			nil,
			extraEnv,
			WithOutputTee(func() io.Writer { return &tee }),
		)
	}()

	readyDeadline := time.Now().Add(30 * time.Second)
	for {
		if _, rerr := os.Stat(filepath.Join(dir, "ready")); rerr == nil {
			break
		}
		select {
		case res := <-ended:
			t.Fatalf("mvnw.cmd exited before ready: %v\noutput:\n%s", res.Err, tee.String())
		case <-time.After(50 * time.Millisecond):
		}
		if time.Now().After(readyDeadline) {
			cancel()
			select {
			case <-ended:
			case <-time.After(30 * time.Second):
			}
			t.Fatalf("mvnw.cmd never became ready\noutput:\n%s", tee.String())
		}
	}

	stopStart := time.Now()
	cancel()
	var out stopRowOutcome
	select {
	case out = <-said:
	case <-time.After(30 * time.Second):
		t.Fatal("mvnw.cmd stop timed out")
	}
	select {
	case <-ended:
	case <-time.After(30 * time.Second):
		t.Fatal("mvnw.cmd ExecuteCommand did not return after stop")
	}
	elapsed := time.Since(stopStart)

	if out.StopErr != "" || out.Killed != "" {
		t.Fatalf("mvnw.cmd stop had to kill or errored: killed=%q err=%q elapsed=%s", out.Killed, out.StopErr, elapsed)
	}
	if elapsed >= 3*time.Second {
		t.Fatalf("mvnw.cmd stop took %s, want < 3s", elapsed)
	}
	if strings.Contains(tee.String(), "Full thread dump") {
		t.Fatalf("mvnw.cmd JVM printed a thread dump (CTRL_BREAK instead of CTRL_C):\n%s", tee.String())
	}
	got, err := os.ReadFile(markerFile)
	if err != nil || string(got) != wantMarker {
		t.Fatalf("mvnw.cmd shutdown marker = %q (err=%v), want %q", string(got), err, wantMarker)
	}
}

func TestConPTYOutputFidelityRedrawsBlankLinesWideLineSpaces(t *testing.T) {
	var tee syncTeeBuffer
	res := ExecuteCommand(
		context.Background(),
		zap.NewNop(),
		conptyHelperCmd(t),
		Native,
		noOpCancel,
		15*time.Second,
		nil,
		[]string{conptyHelperRoleEnv + "=redraw-fidelity"},
		WithOutputTee(func() io.Writer { return &tee }),
	)
	if res.Err != nil {
		t.Fatalf("ExecuteCommand failed: %v", res.Err)
	}
	// Normalize CRLF -> LF for exact line-by-line comparison.
	got := strings.ReplaceAll(tee.String(), "\r\n", "\n")
	if strings.ContainsRune(got, 0x1b) {
		t.Fatalf("tee leaked ESC: %q", got)
	}
	want := "a\n\nb\nx          y\n" + strings.Repeat("W", 300) + "\nstatus2\n"
	if got != want {
		t.Fatalf("ConPTY redraw/layout fidelity mismatch:\ngot:  %q\nwant: %q", got, want)
	}
}

func TestConPTYWaitDelayForceKillsAfterCancel(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ended := make(chan CmdError, 1)
	go func() {
		ended <- ExecuteCommand(
			ctx,
			zap.NewNop(),
			conptyHelperCmd(t),
			Native,
			noOpCancel, // Deliberately does NOT stop the process.
			300*time.Millisecond,
			nil,
			[]string{conptyHelperRoleEnv + "=sleep-forever", conptyHelperDirEnv + "=" + dir},
		)
	}()

	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
			break
		}
		select {
		case res := <-ended:
			t.Fatalf("sleep-forever exited prematurely: %v", res.Err)
		case <-time.After(50 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("sleep-forever never became ready")
		}
	}

	start := time.Now()
	cancel()
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("ExecuteCommand hung after cancel despite WaitDelay=300ms")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("WaitDelay force-kill took %s, expected < 5s", elapsed)
	}
}

func TestConPTYAcquireStdoutVTModeRefCounting(t *testing.T) {
	// Pipe handle must return keepSGR=false.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = r.Close()
		_ = w.Close()
	})
	if keep, rel := acquireStdoutVTMode(w); keep {
		rel()
		t.Fatal("expected keepSGR=false on pipe handle")
	}

	// Real console handle (inside a ConPTY child) must enable VT processing
	// while ref-counted and restore the exact saved mode on the final release.
	dir := t.TempDir()
	res := ExecuteCommand(
		context.Background(),
		zap.NewNop(),
		conptyHelperCmd(t),
		Native,
		noOpCancel,
		15*time.Second,
		nil,
		[]string{conptyHelperRoleEnv + "=vt-mode-refcount", conptyHelperDirEnv + "=" + dir},
	)
	if res.Err != nil {
		t.Fatalf("vt-mode-refcount helper failed: %v", res.Err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "vt-ok"))
	if err != nil || string(got) != "ok" {
		t.Fatalf("vt-mode-refcount did not confirm restore: got=%q err=%v", string(got), err)
	}
}
