//go:build !windows

package replay

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
)

// TestReplayerCopyFile_NoWorldWritableWindowUnderZeroUmask verifies that
// Replayer.copyFile creates the destination with mode 0600 before applying the
// final mode, so a private file is never world-writable during copy under
// umask 0.
func TestReplayerCopyFile_NoWorldWritableWindowUnderZeroUmask(t *testing.T) {
	old := syscall.Umask(0)
	t.Cleanup(func() { syscall.Umask(old) })

	root := t.TempDir()
	t.Chdir(root)

	r := &Replayer{config: &config.Config{Path: root}}

	// Deterministic pre-Chmod creation mode check: pass a directory as src so
	// OpenInRecording succeeds, OpenFileInRecording creates dst with its
	// initial mode, and io.Copy fails with EISDIR before dstFile.Chmod runs.
	dirAsSrc := filepath.Join(root, "dir-as-src")
	if err := os.Mkdir(dirAsSrc, 0o755); err != nil {
		t.Fatal(err)
	}
	preChmodDst := filepath.Join(root, "pre-chmod-dst.yaml")
	if err := r.copyFile(dirAsSrc, preChmodDst, 0o644); err == nil {
		t.Fatal("copyFile with directory source succeeded; want EISDIR error")
	}
	if st, err := os.Lstat(preChmodDst); err != nil {
		t.Fatalf("lstat pre-chmod dst: %v", err)
	} else if got := st.Mode().Perm(); got != 0o600 {
		t.Fatalf("Replayer.copyFile initial creation mode under umask 0 = %#o, want 0600", got)
	}

	src := filepath.Join(root, "src.yaml")
	payload := bytes.Repeat([]byte("replay-backup-line\n"), 64*1024)
	if err := os.WriteFile(src, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(root, "dst.yaml")

	ready := make(chan struct{})
	var (
		stop      atomic.Bool
		seenCount atomic.Int64
		mu        sync.Mutex
		badModes  []string
		wg        sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		close(ready)
		for !stop.Load() {
			if st, err := os.Lstat(dst); err == nil {
				seenCount.Add(1)
				if perm := st.Mode().Perm(); perm&0o077 != 0 {
					mu.Lock()
					badModes = append(badModes, fmt.Sprintf("%#o", perm))
					mu.Unlock()
				}
			}
			runtime.Gosched()
		}
	}()
	<-ready

	for i := 0; i < 15; i++ {
		_ = os.Remove(dst)
		if err := r.copyFile(src, dst, 0o600); err != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("copyFile iteration %d: %v", i, err)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for seenCount.Load() == 0 && time.Now().Before(deadline) {
		runtime.Gosched()
	}
	stop.Store(true)
	wg.Wait()

	if seenCount.Load() == 0 {
		t.Fatal("Replayer.copyFile watcher observed 0 stats of destination file")
	}
	if len(badModes) > 0 {
		t.Fatalf("Replayer.copyFile exposed overly permissive mode under umask 0: %v", badModes[:min(len(badModes), 5)])
	}
	if st, err := os.Lstat(dst); err != nil {
		t.Fatalf("lstat dst: %v", err)
	} else if got := st.Mode().Perm(); got != 0o600 {
		t.Fatalf("copyFile final mode = %#o, want 0600", got)
	}
}
