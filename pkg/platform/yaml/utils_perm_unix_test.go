//go:build !windows

package yaml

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

	"go.uber.org/zap"
)

// TestYAMLFileAndDirModesUnderZeroUmask verifies that CreateDir, CopyDir, and
// CopyFile never create world-writable directories or files even under umask 0.
func TestYAMLFileAndDirModesUnderZeroUmask(t *testing.T) {
	old := syscall.Umask(0)
	t.Cleanup(func() { syscall.Umask(old) })

	root := t.TempDir()
	t.Chdir(root)

	// CreateDir creates 0755 (never 0777).
	created := filepath.Join(root, "keploy-created")
	if err := CreateDir(created, zap.NewNop()); err != nil {
		t.Fatalf("CreateDir: %v", err)
	}
	if st, err := os.Lstat(created); err != nil {
		t.Fatalf("lstat created dir: %v", err)
	} else if got := st.Mode().Perm(); got != 0o755 {
		t.Fatalf("CreateDir mode under umask 0 = %#o, want 0755", got)
	}

	// CopyDir creates destination directory 0755 (never 0777).
	srcRoot := filepath.Join(root, "src")
	if err := os.MkdirAll(srcRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	srcFile := filepath.Join(srcRoot, "item.yaml")
	if err := os.WriteFile(srcFile, []byte("kind: Http\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dstRoot := filepath.Join(root, "dst")
	if err := os.MkdirAll(dstRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	dstSub := filepath.Join(dstRoot, "copied")
	if err := CopyDir(srcRoot, srcRoot, dstRoot, dstSub, false, zap.NewNop()); err != nil {
		t.Fatalf("CopyDir: %v", err)
	}
	if st, err := os.Lstat(dstSub); err != nil {
		t.Fatalf("lstat CopyDir dest: %v", err)
	} else if got := st.Mode().Perm(); got != 0o755 {
		t.Fatalf("CopyDir dest mode under umask 0 = %#o, want 0755", got)
	}

	// Deterministic pre-Chmod creation mode check: pass a directory as src so
	// OpenInRecording succeeds, OpenFileInRecording creates dst with its
	// initial mode, and io.Copy fails with EISDIR before dstFile.Chmod runs.
	dirAsSrc := filepath.Join(srcRoot, "dir-as-src")
	if err := os.Mkdir(dirAsSrc, 0o755); err != nil {
		t.Fatal(err)
	}
	preChmodDst := filepath.Join(dstRoot, "pre-chmod-dst.yaml")
	if err := CopyFile(srcRoot, dirAsSrc, dstRoot, preChmodDst, false, zap.NewNop()); err == nil {
		t.Fatal("CopyFile with directory source succeeded; want EISDIR error")
	}
	if st, err := os.Lstat(preChmodDst); err != nil {
		t.Fatalf("lstat pre-chmod dst: %v", err)
	} else if got := st.Mode().Perm(); got != 0o600 {
		t.Fatalf("CopyFile initial creation mode under umask 0 = %#o, want 0600", got)
	}

	// CopyFile creates dst with 0600 before Chmod so a 0600 source file is
	// never exposed with 0666 during the copy window.
	secretSrc := filepath.Join(srcRoot, "secret.yaml")
	payload := bytes.Repeat([]byte("sensitive-recording-line\n"), 64*1024)
	if err := os.WriteFile(secretSrc, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	secretDst := filepath.Join(dstRoot, "secret-copy.yaml")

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
			if st, err := os.Lstat(secretDst); err == nil {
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
		_ = os.Remove(secretDst)
		if err := CopyFile(srcRoot, secretSrc, dstRoot, secretDst, false, zap.NewNop()); err != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("CopyFile iteration %d: %v", i, err)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for seenCount.Load() == 0 && time.Now().Before(deadline) {
		runtime.Gosched()
	}
	stop.Store(true)
	wg.Wait()

	if seenCount.Load() == 0 {
		t.Fatal("CopyFile watcher observed 0 stats of destination file")
	}
	if len(badModes) > 0 {
		t.Fatalf("CopyFile exposed overly permissive mode during copy under umask 0: %v", badModes[:min(len(badModes), 5)])
	}
	if st, err := os.Lstat(secretDst); err != nil {
		t.Fatalf("lstat secretDst: %v", err)
	} else if got := st.Mode().Perm(); got != 0o600 {
		t.Fatalf("CopyFile final mode = %#o, want 0600", got)
	}
}
