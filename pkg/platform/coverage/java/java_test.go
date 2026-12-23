package java

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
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

func TestResolveJacocoAgentPath(t *testing.T) {
	// An explicit override wins when it exists and yields no agent when
	// it does not (coverage then proceeds without instrumentation).
	existing := filepath.Join(t.TempDir(), "agent.jar")
	if err := os.WriteFile(existing, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := resolveJacocoAgentPath(existing)
	if err != nil || got != existing {
		t.Fatalf("resolveJacocoAgentPath(existing) = %q, %v; want %q, nil", got, err, existing)
	}
	got, err = resolveJacocoAgentPath(filepath.Join(t.TempDir(), "missing.jar"))
	if err != nil || got != "" {
		t.Fatalf("resolveJacocoAgentPath(missing) = %q, %v; want empty, nil", got, err)
	}

	// Defaults probe ~/.m2, preferring 0.8.16 over 0.8.13 so Java 27 apps
	// get a new-enough agent while 0.8.13-only installs keep working.
	// getHomeDir reads the OS account (HOME cannot redirect it), so the
	// test seam points ~/ at a temp home instead.
	home := t.TempDir()
	restoreExpand := expandJacocoCandidate
	expandJacocoCandidate = func(p string) (string, error) {
		return strings.Replace(p, "~", home, 1), nil
	}
	t.Cleanup(func() { expandJacocoCandidate = restoreExpand })
	agentJar := func(version string) string {
		return filepath.Join(home, ".m2", "repository", "org", "jacoco", "org.jacoco.agent", version, "org.jacoco.agent-"+version+"-runtime.jar")
	}
	writeAgent := func(version string) {
		path := agentJar(version)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	got, err = resolveJacocoAgentPath("")
	if err != nil || got != "" {
		t.Fatalf("resolveJacocoAgentPath(no defaults) = %q, %v; want empty, nil", got, err)
	}
	// Candidate paths use forward slashes even on Windows (ExpandPath
	// only replaces the leading ~), so compare in slash form.
	slash := func(p string) string { return strings.ReplaceAll(p, "\\", "/") }
	writeAgent("0.8.13")
	got, err = resolveJacocoAgentPath("")
	if err != nil || !strings.HasSuffix(slash(got), "/0.8.13/org.jacoco.agent-0.8.13-runtime.jar") {
		t.Fatalf("resolveJacocoAgentPath(0.8.13 only) = %q, %v; want the 0.8.13 jar", got, err)
	}
	writeAgent("0.8.16")
	got, err = resolveJacocoAgentPath("")
	if err != nil || !strings.HasSuffix(slash(got), "/0.8.16/org.jacoco.agent-0.8.16-runtime.jar") {
		t.Fatalf("resolveJacocoAgentPath(both) = %q, %v; want the 0.8.16 jar preferred", got, err)
	}
}
