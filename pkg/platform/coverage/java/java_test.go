package java

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"go.uber.org/zap"
)

func TestBuildJavaCoverageCmd(t *testing.T) {
	tests := []struct {
		name            string
		cmd             string
		executable      string
		jacocoAgentPath string
		goos            string
		want            string
	}{
		{
			name:            "posix quotes javaagent with TESTSETID",
			cmd:             "java -jar app.jar",
			executable:      "java",
			jacocoAgentPath: "/opt/jacoco/agent.jar",
			goos:            "linux",
			want:            `java "-javaagent:/opt/jacoco/agent.jar=destfile=target/${TESTSETID}.exec" -jar app.jar`,
		},
		{
			name:            "posix escapes double-quote special characters in jacocoAgentPath",
			cmd:             "java -jar app.jar",
			executable:      "java",
			jacocoAgentPath: `/tmp/my dir/$HOME/"quoted"` + "`cmd`" + `\end/agent.jar`,
			goos:            "linux",
			want:            `java "-javaagent:/tmp/my dir/\$HOME/\"quoted\"` + "\\`cmd\\`" + `\\end/agent.jar=destfile=target/${TESTSETID}.exec" -jar app.jar`,
		},
		{
			name:            "windows avoids embedded double quotes for cmd /C",
			cmd:             "java -jar app.jar",
			executable:      "java",
			jacocoAgentPath: `C:\jacoco\agent.jar`,
			goos:            "windows",
			want:            `java -javaagent:C:\jacoco\agent.jar=destfile=target/${TESTSETID}.exec -jar app.jar`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := buildJavaCoverageCmd(tc.cmd, tc.executable, tc.jacocoAgentPath, tc.goos)
			if got != tc.want {
				t.Fatalf("buildJavaCoverageCmd() =\n  %q\nwant:\n  %q", got, tc.want)
			}
		})
	}
}

func TestGetCoverage_ReadsBranchAndFunctionCoverage(t *testing.T) {
	dir := t.TempDir()
	reportDir := filepath.Join(dir, "target", "site", "keployE2E")
	if err := os.MkdirAll(reportDir, 0o755); err != nil {
		t.Fatal(err)
	}
	csvBody := strings.Join([]string{
		"GROUP,PACKAGE,CLASS,INSTRUCTION_MISSED,INSTRUCTION_COVERED,BRANCH_MISSED,BRANCH_COVERED,LINE_MISSED,LINE_COVERED,COMPLEXITY_MISSED,COMPLEXITY_COVERED,METHOD_MISSED,METHOD_COVERED",
		"app,com.example,Calc,2,8,1,3,0,3,0,2,1,1",
		"app,com.example,Unused,5,0,2,0,3,0,2,0,1,0",
	}, "\n")
	if err := os.WriteFile(filepath.Join(reportDir, "e2e.csv"), []byte(csvBody), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	j := New(t.Context(), zap.NewNop(), nil, "java -jar app.jar", "", "java")
	got, err := j.GetCoverage()
	if err != nil {
		t.Fatalf("GetCoverage(): %v", err)
	}

	calcKey := filepath.Join("com", "example", "Calc")
	unusedKey := filepath.Join("com", "example", "Unused")
	if got.FileCov[calcKey] != "80.00%" {
		t.Fatalf("FileCov[%s] = %q, want 80.00%%", calcKey, got.FileCov[calcKey])
	}
	if got.FileBranchCov[calcKey] != "75.00%" || got.FileBranchCov[unusedKey] != "0.00%" {
		t.Fatalf("FileBranchCov = %v, want Calc 75.00%% and Unused 0.00%%", got.FileBranchCov)
	}
	if got.FileFunctionCov[calcKey] != "50.00%" || got.FileFunctionCov[unusedKey] != "0.00%" {
		t.Fatalf("FileFunctionCov = %v, want Calc 50.00%% and Unused 0.00%%", got.FileFunctionCov)
	}
	if got.TotalBranchCov != "50.00%" {
		t.Fatalf("TotalBranchCov = %q, want 50.00%%", got.TotalBranchCov)
	}
	if got.TotalFunctionCov != "33.33%" {
		t.Fatalf("TotalFunctionCov = %q, want 33.33%%", got.TotalFunctionCov)
	}
}

func TestBuildJavaCoverageCmdPOSIXShellSplitting(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh test")
	}

	tmpDir := t.TempDir()
	// Create a matching file under target/ so an unquoted glob in TESTSETID would expand.
	targetDir := filepath.Join(tmpDir, "target")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(targetDir, "test-set-0.exec"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	agentPath := `/opt/my agents/a$b"c` + "`d`" + `\agent.jar`
	cases := []struct {
		name      string
		testSetID string
	}{
		{name: "spaces", testSetID: "my test set"},
		{name: "glob", testSetID: "test-set-*"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmdStr := buildJavaCoverageCmd("printargs -jar app.jar", "printargs", agentPath, "linux")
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
				"-javaagent:" + agentPath + "=destfile=target/" + tc.testSetID + ".exec",
				"-jar",
				"app.jar",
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
