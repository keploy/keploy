package utils

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"testing"

	keployLog "go.keploy.io/server/v3/utils/log"
	"go.uber.org/zap/zapcore"
)

type syncTeeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncTeeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncTeeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type ttyAwarePersistedRedactor struct{}

func (ttyAwarePersistedRedactor) RedactEntry(*zapcore.Entry) {}
func (ttyAwarePersistedRedactor) RedactField(*zapcore.Field) {}
func (ttyAwarePersistedRedactor) RedactEncoded(text string) string {
	return text
}
func (ttyAwarePersistedRedactor) CutsChildOutput() bool {
	return false
}
func (ttyAwarePersistedRedactor) CutsPersistedChildOutput() bool {
	return true
}
func (ttyAwarePersistedRedactor) RedactChildOutput(s string) string {
	return strings.ReplaceAll(s, "PERSISTED_SECRET", "[CUT]")
}
func (ttyAwarePersistedRedactor) HoldChildOutput(string) int {
	return 0
}

func (ttyAwarePersistedRedactor) NewChildOutputStream() (func(string, bool) string, func(string) int) {
	inPEM := false
	redact := func(line string, _ bool) string {
		if inPEM {
			if strings.Contains(line, "-----END PRIVATE KEY-----") {
				inPEM = false
			}
			return "[CUT-PEM]"
		}
		if strings.Contains(line, "-----BEGIN PRIVATE KEY-----") {
			inPEM = true
			return "[CUT-PEM]"
		}
		return strings.ReplaceAll(line, "PERSISTED_SECRET", "[CUT]")
	}
	return redact, func(string) int { return 0 }
}

func TestSetChildConsole_PreservesDirectFilesWhenConsoleCutOffAndCutsTee(t *testing.T) {
	keployLog.SetRedactor(ttyAwarePersistedRedactor{})
	t.Cleanup(func() { keployLog.SetRedactor(nil) })

	// SetChildConsole (no tee) must hand os.Stdout/os.Stderr directly when
	// CutsChildOutput is false (preserving the child's TTY).
	direct := exec.Command("true")
	dc, err := SetChildConsole(direct)
	if err != nil {
		t.Fatalf("SetChildConsole: %v", err)
	}
	dc.Started()
	dc.Exited()
	if direct.Stdout != os.Stdout || direct.Stderr != os.Stderr {
		t.Fatalf("SetChildConsole did not preserve os.Stdout/os.Stderr when CutsChildOutput=false")
	}

	if runtime.GOOS == "windows" {
		return
	}

	// SetChildConsoleTee (persisted tee) must still scrub both inline and
	// multi-line secrets written into the tee even when CutsChildOutput=false.
	var tee syncTeeBuffer
	cmd := exec.Command("sh", "-c", "printf 'token PERSISTED_SECRET\\n-----BEGIN PRIVATE KEY-----\\nMIIE_BODY_SECRET\\n-----END PRIVATE KEY-----\\ndone\\n'")
	tc, err := SetChildConsoleTee(cmd, func() io.Writer { return &tee })
	if err != nil {
		t.Fatalf("SetChildConsoleTee: %v", err)
	}
	startErr := cmd.Start()
	tc.Started()
	if startErr != nil {
		t.Fatalf("cmd.Start: %v", startErr)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("cmd.Wait: %v", err)
	}
	tc.Exited()

	got := tee.String()
	if strings.Contains(got, "PERSISTED_SECRET") || strings.Contains(got, "MIIE_BODY_SECRET") {
		t.Fatalf("SetChildConsoleTee leaked secret into persisted tee while CutsChildOutput=false:\n%s", got)
	}
	if !strings.Contains(got, "done\n") {
		t.Fatalf("SetChildConsoleTee dropped trailing line:\n%s", got)
	}
}
