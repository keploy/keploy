//go:build !windows

package cli

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A keploy.yml that is a FIFO is refused at once by the CLI's config read
// (loader.Read: not a regular file); a hand-run agent's pre-bind, which reads
// the config before Validate does, must not block on it either.
func TestAHandRunAgentDoesNotBlockOnAFIFOKeployYml(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "keploy.yml")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		handRunAgentPorts(t, "--config-path", dir)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		// Open the FIFO's other end so the blocked read ends with the test.
		if w, err := os.OpenFile(fifo, os.O_WRONLY, 0); err == nil {
			_ = w.Close()
		}
		<-done
		t.Fatal("the hand-run agent blocked reading a FIFO keploy.yml before Validate")
	}
}
