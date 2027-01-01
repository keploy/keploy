package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// With HEAP_PROFILE set, start() logs "Heap profiling enabled"
// before cobra parses anything. On a machine-output run
// (`config schema` writes one JSON document to stdout) that line
// must land on stderr like every other startup log — runLogger
// moves the console sink at creation for exactly this — while
// profiling itself stays enabled (the heap file is still written).
func TestConfigSchemaStdoutCleanWithHeapProfile(t *testing.T) {
	if code := runCLI(t, "--help"); code != 0 {
		t.Skipf("keploy --help exited %d; CLI startup is unusable in this environment", code)
	}

	heapFile := filepath.Join(t.TempDir(), "heap.out")
	cmd := exec.Command(os.Args[0])
	cmd.Args = []string{"keploy", "config", "schema"}
	cmd.Env = append(os.Environ(), subprocessEnv+"=1", "HEAP_PROFILE="+heapFile)
	cmd.Dir = t.TempDir()
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			t.Fatalf("keploy config schema exit %d\nstdout:\n%s\nstderr:\n%s", exitErr.ExitCode(), stdout.String(), stderr.String())
		}
		t.Fatalf("running keploy config schema: %v", err)
	}

	var doc map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatalf("stdout is not exactly one JSON document (%v):\n%s", err, stdout.String())
	}
	if _, ok := doc["$schema"]; !ok {
		t.Fatalf("stdout JSON is not the config schema (no $schema key):\n%s", stdout.String()[:min(200, stdout.Len())])
	}
	if !strings.Contains(stderr.String(), "Heap profiling enabled") {
		t.Fatalf("heap-profile startup log missing from stderr:\n%s", stderr.String())
	}
	fi, err := os.Stat(heapFile)
	if err != nil || fi.Size() == 0 {
		t.Fatalf("heap profile not written (%v, size check): %v", err, fi)
	}
}
