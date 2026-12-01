//go:build windows

package utils

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
)

const (
	winCmdQuoteHelperEnv = "KEPLOY_WIN_CMDQUOTE_HELPER"
	winCmdQuoteOutEnv    = "KEPLOY_WIN_CMDQUOTE_OUT"
	winSkipRunFileEnv    = "KEPLOY_WIN_SKIP_RUN_FILE"
)

func noopCancel(*exec.Cmd) func() error {
	return func() error { return nil }
}

// TestWindowsExecuteCommandArgvHelper is the subprocess helper invoked by
// TestWindowsExecuteCommandPreservesQuotedArgv. It exits immediately unless
// KEPLOY_WIN_CMDQUOTE_HELPER=1 is set.
func TestWindowsExecuteCommandArgvHelper(t *testing.T) {
	if os.Getenv(winCmdQuoteHelperEnv) != "1" {
		return
	}
	outPath := os.Getenv(winCmdQuoteOutEnv)
	if outPath == "" {
		t.Fatal("missing " + winCmdQuoteOutEnv)
	}
	data, err := json.Marshal(flag.Args())
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	if err := os.WriteFile(outPath, data, 0o600); err != nil {
		t.Fatalf("write args: %v", err)
	}
}

func TestWindowsSkipTargetA(t *testing.T) {
	recordWindowsSkipTarget(t, "A")
}

func TestWindowsSkipTargetB(t *testing.T) {
	recordWindowsSkipTarget(t, "B")
}

func TestWindowsSkipTargetC(t *testing.T) {
	recordWindowsSkipTarget(t, "C")
}

func recordWindowsSkipTarget(t *testing.T, label string) {
	t.Helper()
	path := os.Getenv(winSkipRunFileEnv)
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open skip target record file: %v", err)
	}
	_, writeErr := f.WriteString(label + "\n")
	closeErr := f.Close()
	if writeErr != nil {
		t.Fatalf("write skip target record: %v", writeErr)
	}
	if closeErr != nil {
		t.Fatalf("close skip target record: %v", closeErr)
	}
}

func copyTestExecutable(t *testing.T, srcPath, dstPath string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(dstPath), err)
	}
	src, err := os.Open(srcPath)
	if err != nil {
		t.Fatalf("open %s: %v", srcPath, err)
	}
	defer func() { _ = src.Close() }()

	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		t.Fatalf("create %s: %v", dstPath, err)
	}
	_, copyErr := io.Copy(dst, src)
	closeErr := dst.Close()
	if copyErr != nil {
		t.Fatalf("copy %s -> %s: %v", srcPath, dstPath, copyErr)
	}
	if closeErr != nil {
		t.Fatalf("close %s: %v", dstPath, closeErr)
	}
}

// TestWindowsExecuteCommandPreservesQuotedArgv verifies that ExecuteCommand
// runs userCmd via cmd /S /C with SysProcAttr.CmdLine so embedded double quotes
// (such as -skip "^(TestSkipA|TestSkipB)$" or a quoted path containing spaces)
// reach the child process verbatim without stray quotes or backslash escapes,
// and quoted metacharacters such as '|' are not interpreted as shell pipes.
func TestWindowsExecuteCommandPreservesQuotedArgv(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	wantArgs := []string{"-skip", "^(TestSkipA|TestSkipB)$", "hello world", "a|b&c^d"}

	runAndReadArgs := func(t *testing.T, userCmd string) []string {
		t.Helper()
		outPath := filepath.Join(t.TempDir(), "argv.json")
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		cmdErr := ExecuteCommand(
			ctx,
			zap.NewNop(),
			userCmd,
			Native,
			noopCancel,
			5*time.Second,
			nil,
			[]string{
				winCmdQuoteHelperEnv + "=1",
				winCmdQuoteOutEnv + "=" + outPath,
			},
		)
		if cmdErr.Err != nil {
			t.Fatalf("ExecuteCommand(%q) failed: type=%v err=%v", userCmd, cmdErr.Type, cmdErr.Err)
		}
		raw, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatalf("read helper argv output: %v", err)
		}
		var got []string
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("unmarshal helper argv %q: %v", string(raw), err)
		}
		return got
	}

	t.Run("unquoted_exe_with_quoted_skip_and_metachars", func(t *testing.T) {
		if strings.Contains(exe, " ") {
			t.Skipf("test executable path %q contains spaces; covered by quoted_exe subtest", exe)
		}
		userCmd := fmt.Sprintf(
			`%s -test.run=TestWindowsExecuteCommandArgvHelper$ -- -skip "^(TestSkipA|TestSkipB)$" "hello world" "a|b&c^d"`,
			exe,
		)
		got := runAndReadArgs(t, userCmd)
		if !reflect.DeepEqual(got, wantArgs) {
			t.Fatalf("child argv mismatch:\n got: %#v\nwant: %#v", got, wantArgs)
		}
	})

	t.Run("quoted_exe_in_path_with_spaces", func(t *testing.T) {
		spacedExe := filepath.Join(t.TempDir(), "dir with spaces", "argvhelper.exe")
		copyTestExecutable(t, exe, spacedExe)

		userCmd := fmt.Sprintf(
			`"%s" -test.run "^TestWindowsExecuteCommandArgvHelper$" -- -skip "^(TestSkipA|TestSkipB)$" "hello world" "a|b&c^d"`,
			spacedExe,
		)
		got := runAndReadArgs(t, userCmd)
		if !reflect.DeepEqual(got, wantArgs) {
			t.Fatalf("child argv mismatch:\n got: %#v\nwant: %#v", got, wantArgs)
		}
	})
}

// TestWindowsExecuteCommandGoTestSkipRegex proves end-to-end that a quoted
// alternation -test.skip "^(TestWindowsSkipTargetA|TestWindowsSkipTargetB)$"
// executed through ExecuteCommand skips both A and B and runs C.
func TestWindowsExecuteCommandGoTestSkipRegex(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	runSkipCase := func(t *testing.T, userCmd string) {
		t.Helper()
		runFile := filepath.Join(t.TempDir(), "ran.txt")
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		cmdErr := ExecuteCommand(
			ctx,
			zap.NewNop(),
			userCmd,
			Native,
			noopCancel,
			5*time.Second,
			nil,
			[]string{winSkipRunFileEnv + "=" + runFile},
		)
		if cmdErr.Err != nil {
			t.Fatalf("ExecuteCommand(%q) failed: type=%v err=%v", userCmd, cmdErr.Type, cmdErr.Err)
		}
		raw, err := os.ReadFile(runFile)
		if err != nil {
			t.Fatalf("read skip target record file: %v", err)
		}
		got := strings.Fields(string(raw))
		want := []string{"C"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("executed targets = %v, want only %v (A and B must be skipped)", got, want)
		}
	}

	t.Run("unquoted_exe", func(t *testing.T) {
		if strings.Contains(exe, " ") {
			t.Skipf("test executable path %q contains spaces; covered by quoted_exe subtest", exe)
		}
		userCmd := fmt.Sprintf(
			`%s -test.v -test.run=TestWindowsSkipTarget -test.skip "^(TestWindowsSkipTargetA|TestWindowsSkipTargetB)$"`,
			exe,
		)
		runSkipCase(t, userCmd)
	})

	t.Run("quoted_exe", func(t *testing.T) {
		userCmd := fmt.Sprintf(
			`"%s" -test.v -test.run "^TestWindowsSkipTarget" -test.skip "^(TestWindowsSkipTargetA|TestWindowsSkipTargetB)$"`,
			exe,
		)
		runSkipCase(t, userCmd)
	})
}
