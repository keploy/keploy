//go:build windows

package csharp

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
	"testing"
	"time"

	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

const (
	csharpCovWinHelperEnv = "KEPLOY_CSHARP_COV_WIN_HELPER"
	csharpCovWinOutEnv    = "KEPLOY_CSHARP_COV_WIN_OUT"
)

func noopCancel(*exec.Cmd) func() error {
	return func() error { return nil }
}

func TestBuildCsharpCoverageCmdWindowsHelper(t *testing.T) {
	if os.Getenv(csharpCovWinHelperEnv) != "1" {
		return
	}
	outPath := os.Getenv(csharpCovWinOutEnv)
	if outPath == "" {
		t.Fatal("missing " + csharpCovWinOutEnv)
	}
	data, err := json.Marshal(flag.Args())
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	if err := os.WriteFile(outPath, data, 0o600); err != nil {
		t.Fatalf("write args: %v", err)
	}
}

func copyHelperBinary(t *testing.T, srcPath, dstPath string) {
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

// TestBuildCsharpCoverageCmdWindowsExecuteCommand verifies end-to-end on
// Windows that buildCsharpCoverageCmd's quoted --output path and quoted app
// path with spaces survive utils.ExecuteCommand (cmd /S /C + CmdLine) without
// stray quotes or backslash escaping.
func TestBuildCsharpCoverageCmdWindowsExecuteCommand(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	spacedExe := filepath.Join(t.TempDir(), "dir with spaces", "csharpcovhelper.exe")
	copyHelperBinary(t, exe, spacedExe)

	prefix := fmt.Sprintf(`"%s" -test.run "^TestBuildCsharpCoverageCmdWindowsHelper$" --`, spacedExe)
	rawCmd := fmt.Sprintf(`%s dotnet "C:\My App\My App.dll"`, prefix)
	userCmd := buildCsharpCoverageCmd(rawCmd, prefix)

	outPath := filepath.Join(t.TempDir(), "argv.json")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cmdErr := utils.ExecuteCommand(
		ctx,
		zap.NewNop(),
		userCmd,
		utils.Native,
		noopCancel,
		5*time.Second,
		nil,
		[]string{
			csharpCovWinHelperEnv + "=1",
			csharpCovWinOutEnv + "=" + outPath,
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

	want := []string{
		"collect",
		"--output",
		"target/${TESTSETID}.cobertura",
		"--output-format",
		"cobertura",
		"dotnet",
		`C:\My App\My App.dll`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("child argv mismatch:\n got: %#v\nwant: %#v", got, want)
	}
}
