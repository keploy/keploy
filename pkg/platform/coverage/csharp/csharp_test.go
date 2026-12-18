package csharp

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"go.uber.org/zap"
)

func TestGetCoverage_ReadsBranchCoverage(t *testing.T) {
	dir := t.TempDir()
	reportDir := filepath.Join(dir, "target", "site", "KeployE2E")
	if err := os.MkdirAll(reportDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cobertura := `<?xml version="1.0" encoding="utf-8"?>
<coverage line-rate="0.5" branch-rate="0.25">
  <packages>
    <package name="p" line-rate="0.5" branch-rate="0.25">
      <classes>
        <class name="Calc" filename="Calc.cs" line-rate="0.5" branch-rate="0.25"/>
      </classes>
    </package>
  </packages>
</coverage>`
	if err := os.WriteFile(filepath.Join(reportDir, "e2e.cobertura"), []byte(cobertura), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	cs := New(t.Context(), zap.NewNop(), nil, "dotnet test", "", "dotnet")
	got, err := cs.GetCoverage()
	if err != nil {
		t.Fatalf("GetCoverage(): %v", err)
	}
	if got.TotalBranchCov != "25.00%" {
		t.Fatalf("TotalBranchCov = %q, want 25.00%%", got.TotalBranchCov)
	}
	if got.FileBranchCov["Calc.cs"] != "25.00%" {
		t.Fatalf("FileBranchCov[Calc.cs] = %q, want 25.00%%", got.FileBranchCov["Calc.cs"])
	}
}

func TestBuildCsharpCoverageCmd(t *testing.T) {
	tests := []struct {
		name       string
		cmd        string
		executable string
		goos       string
		want       string
	}{
		{
			name:       "posix quotes output path with TESTSETID",
			cmd:        "dotnet-coverage dotnet MyApp.dll",
			executable: "dotnet-coverage",
			goos:       "linux",
			want:       `dotnet-coverage collect --output "target/${TESTSETID}.cobertura" --output-format cobertura dotnet MyApp.dll`,
		},
		{
			name:       "windows avoids embedded double quotes for cmd /C",
			cmd:        "dotnet-coverage dotnet MyApp.dll",
			executable: "dotnet-coverage",
			goos:       "windows",
			want:       `dotnet-coverage collect --output target/${TESTSETID}.cobertura --output-format cobertura dotnet MyApp.dll`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := buildCsharpCoverageCmd(tc.cmd, tc.executable, tc.goos)
			if got != tc.want {
				t.Fatalf("buildCsharpCoverageCmd() =\n  %q\nwant:\n  %q", got, tc.want)
			}
		})
	}
}

func TestBuildCsharpCoverageCmdPOSIXShellSplitting(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh test")
	}

	tmpDir := t.TempDir()
	targetDir := filepath.Join(tmpDir, "target")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(targetDir, "test-set-0.cobertura"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name      string
		testSetID string
	}{
		{name: "spaces", testSetID: "my test set"},
		{name: "glob", testSetID: "test-set-*"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmdStr := buildCsharpCoverageCmd("printargs dotnet MyApp.dll", "printargs", "linux")
			script := "printargs() { printf '%s\\n' \"$@\"; }; " + cmdStr
			cmd := exec.Command("sh", "-c", script)
			cmd.Dir = tmpDir
			cmd.Env = append(os.Environ(), "TESTSETID="+tc.testSetID)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("sh -c failed: %v\noutput: %s", err, out)
			}

			lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
			want := []string{
				"collect",
				"--output",
				"target/" + tc.testSetID + ".cobertura",
				"--output-format",
				"cobertura",
				"dotnet",
				"MyApp.dll",
			}
			if len(lines) != len(want) {
				t.Fatalf("argv len = %d (%q), want %d (%q)", len(lines), lines, len(want), want)
			}
			for i := range want {
				if lines[i] != want[i] {
					t.Fatalf("argv[%d] = %q, want %q", i, lines[i], want[i])
				}
			}
		})
	}
}
