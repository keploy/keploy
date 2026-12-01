//go:build windows

package java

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
	javaCovWinHelperEnv = "KEPLOY_JAVA_COV_WIN_HELPER"
	javaCovWinOutEnv    = "KEPLOY_JAVA_COV_WIN_OUT"
)

func noopCancel(*exec.Cmd) func() error {
	return func() error { return nil }
}

func TestBuildJavaCoverageCmdWindowsHelper(t *testing.T) {
	if os.Getenv(javaCovWinHelperEnv) != "1" {
		return
	}
	outPath := os.Getenv(javaCovWinOutEnv)
	if outPath == "" {
		t.Fatal("missing " + javaCovWinOutEnv)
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

// TestBuildJavaCoverageCmdWindowsExecuteCommand verifies end-to-end on Windows
// that buildJavaCoverageCmd produces a quoted -javaagent argument whose spaces
// and single backslashes survive utils.ExecuteCommand (cmd /S /C + CmdLine)
// intact as a single child argv element.
func TestBuildJavaCoverageCmdWindowsExecuteCommand(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	spacedExe := filepath.Join(t.TempDir(), "dir with spaces", "javacovhelper.exe")
	copyHelperBinary(t, exe, spacedExe)

	agentPath := `C:\Users\John Doe\My $Tools\jacoco agent.jar`
	prefix := fmt.Sprintf(`"%s" -test.run "^TestBuildJavaCoverageCmdWindowsHelper$" --`, spacedExe)
	rawCmd := fmt.Sprintf(`%s -jar "C:\My App\app.jar"`, prefix)
	userCmd := buildJavaCoverageCmd(rawCmd, prefix, agentPath, "windows")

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
			javaCovWinHelperEnv + "=1",
			javaCovWinOutEnv + "=" + outPath,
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
		`-javaagent:C:\Users\John Doe\My $Tools\jacoco agent.jar=destfile=target/${TESTSETID}.exec`,
		"-jar",
		`C:\My App\app.jar`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("child argv mismatch:\n got: %#v\nwant: %#v", got, want)
	}
}
