//go:build linux || darwin

package http

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	keployLog "go.keploy.io/server/v3/utils/log"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// plantedAgentValue is what agentCutter cuts; never a real secret.
const plantedAgentValue = "planted-agent-s3cr3t"

type agentCutter struct{}

func (agentCutter) RedactEntry(*zapcore.Entry)       {}
func (agentCutter) RedactField(*zapcore.Field)       {}
func (agentCutter) RedactEncoded(text string) string { return text }
func (agentCutter) CutsChildOutput() bool            { return true }
func (agentCutter) HoldChildOutput(string) int       { return 0 }
func (agentCutter) RedactChildOutput(line string) string {
	return strings.ReplaceAll(line, plantedAgentValue, "***")
}

// TestStartWithConsoleCutsTheAgentsLines: the native agent starts through
// startWithConsoleTee, so what it prints reaches keploy's console cut, its
// last unended line too, and so does the tail kept of it.
func TestStartWithConsoleCutsTheAgentsLines(t *testing.T) {
	keployLog.SetRedactor(agentCutter{})
	t.Cleanup(func() { keployLog.SetRedactor(nil) })
	for _, stream := range []string{"stdout", "stderr"} {
		t.Run(stream, func(t *testing.T) {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = r.Close() }()
			target := &os.Stdout
			redirect := ""
			if stream == "stderr" {
				target, redirect = &os.Stderr, " >&2"
			}
			old := *target
			*target = w
			defer func() { *target = old }()
			cmd := exec.Command("sh", "-c", `printf 'agent %s\nlast %s' '`+plantedAgentValue+`' '`+plantedAgentValue+`'`+redirect)
			said := &outputTail{}
			console, err := startWithConsoleTee(cmd, (*exec.Cmd).Start, func() io.Writer { return said })
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Wait(); err != nil {
				t.Fatal(err)
			}
			console.Exited()
			*target = old
			_ = w.Close()
			got, err := io.ReadAll(r)
			if err != nil {
				t.Fatal(err)
			}
			if want := "agent ***\nlast ***"; string(got) != want {
				t.Fatalf("the agent's %s reached keploy's console as %q, want %q", stream, got, want)
			}
			if want := "agent ***\nlast ***"; said.String() != want {
				t.Fatalf("the tail kept of the agent's %s is %q, want %q", stream, said.String(), want)
			}
		})
	}
}

func TestStartWithConsoleReportsAFailedStart(t *testing.T) {
	keployLog.SetRedactor(agentCutter{})
	t.Cleanup(func() { keployLog.SetRedactor(nil) })
	cmd := exec.Command("/nonexistent/keploy-agent")
	if console, err := startWithConsoleTee(cmd, (*exec.Cmd).Start, nil); err == nil || console != nil {
		t.Fatalf("startWithConsoleTee = %v, %v; want the start's error", console, err)
	}
}

// TestStartWithConsoleSplitsTheAgentsLinesUnderARunLog: under keploy mock
// replay's run log, the agent's info line goes to keploy.log and its warning
// to the console, each cut, its last unended line too.
func TestStartWithConsoleSplitsTheAgentsLinesUnderARunLog(t *testing.T) {
	keployLog.SetRedactor(agentCutter{})
	t.Cleanup(func() { keployLog.SetRedactor(nil) })
	runLog, err := os.Create(filepath.Join(t.TempDir(), "keploy.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = runLog.Close() }()
	_, undo := keployLog.RouteToRunLog(zap.NewNop(), runLog, true)
	defer undo()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = w, w
	defer func() { os.Stdout, os.Stderr = oldOut, oldErr }()
	cmd := exec.Command("sh", "-c", `printf 'agent\tINFO\tproxy %s\nagent\tWARN\tslow %s\nlast %s' '`+plantedAgentValue+`' '`+plantedAgentValue+`' '`+plantedAgentValue+`'`)
	console, err := startWithConsoleTee(cmd, (*exec.Cmd).Start, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	console.Exited()
	os.Stdout, os.Stderr = oldOut, oldErr
	_ = w.Close()
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if want := "agent\tWARN\tslow ***\nlast ***\n"; string(got) != want {
		t.Fatalf("keploy's console got %q, want %q", got, want)
	}
	logged, err := os.ReadFile(runLog.Name())
	if err != nil {
		t.Fatal(err)
	}
	if want := "agent\tINFO\tproxy ***\n"; string(logged) != want {
		t.Fatalf("the run log got %q, want %q", logged, want)
	}
}
