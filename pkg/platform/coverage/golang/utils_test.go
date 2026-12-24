package golang

import (
	"fmt"
	"go/build"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// keploy test's Go coverage check reads the command's binary, and its lines
// name that binary, never the command: the command's assignments and
// arguments carry what the user passes the app. The binary here is an ELF
// with a symbol table and no coverage symbols (Go's own debug/elf test
// file), as a Go binary built without -cover has.
func TestTheCoverCheckNamesTheBinaryNotTheCommand(t *testing.T) {
	fixture := filepath.Join(build.Default.GOROOT, "src", "debug", "elf", "testdata", "gcc-amd64-linux-exec")
	data, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatalf("the ELF file this test reads: %v", err)
	}
	// Copy the fixture out of GOROOT: checkForCoverFlag splits the
	// command on whitespace, so a GOROOT under a path with a space
	// (C:\Program Files\Go on Windows) would name only the first
	// word as the binary and fail for a reason unrelated to what
	// this test pins. A temp copy keeps the bytes — and therefore
	// the no-coverage-symbols property — identical.
	binary := filepath.Join(t.TempDir(), "gcc-amd64-linux-exec")
	if err := os.WriteFile(binary, data, 0o644); err != nil {
		t.Fatalf("staging the ELF fixture: %v", err)
	}
	if strings.ContainsAny(binary, " \t") {
		t.Skipf("temp dir %q contains whitespace, which the whitespace-splitting cover check cannot name as a binary path", binary)
	}
	core, logs := observer.New(zapcore.DebugLevel)
	if checkForCoverFlag(zap.New(core), "PORT=8080 DB_PASSWORD=S3CR3T "+binary+" --db-password S3CR3T") {
		t.Fatal("a binary with no coverage symbols read as built with -cover")
	}
	named := false
	for _, e := range logs.All() {
		line := e.Message + " " + fmt.Sprint(e.ContextMap())
		if strings.Contains(line, "S3CR3T") || strings.Contains(line, "PORT") {
			t.Errorf("a %v line names the command: %s", e.Level, line)
		}
		if e.Message == "go binary was not build with -cover flag" {
			named = e.ContextMap()["file"] == binary
		}
	}
	if !named {
		t.Errorf("no line named the binary %s: %v", binary, logs.All())
	}
}

// The go-subcommand and degenerate branches of checkForCoverFlag need
// no ELF fixture: they decide from the command words alone. The empty
// and whitespace-only rows pin the len guard — without it Fields
// yields no words and the cmdFields[i] index panics.
func TestCheckForCoverFlagCommandWords(t *testing.T) {
	for _, c := range []struct {
		name string
		cmd  string
		want bool
	}{
		{name: "empty command", cmd: "", want: false},
		{name: "whitespace only", cmd: "   \t ", want: false},
		{name: "go test with -cover", cmd: "go test -cover ./...", want: true},
		{name: "go run with -cover", cmd: "go run -cover .", want: true},
		{name: "go test without -cover", cmd: "go test ./...", want: false},
		{name: "env assignment before go test -cover", cmd: "PORT=8080 go test -cover ./...", want: true},
		{name: "env assignment before go test", cmd: "PORT=8080 go test ./...", want: false},
		{name: "binary that does not exist", cmd: "./keploy-covercheck-missing-binary", want: false},
		{name: "assignment only, no binary", cmd: "PORT=8080", want: false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := checkForCoverFlag(zap.NewNop(), c.cmd); got != c.want {
				t.Errorf("checkForCoverFlag(%q) = %v, want %v", c.cmd, got, c.want)
			}
		})
	}
}
