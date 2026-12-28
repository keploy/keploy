//go:build !windows

package mock

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestBackUpSet_ModesUnderZeroUmask verifies that backUpSet creates backup
// directories with 0755 and regular files with 0644 (preserving execute bits),
// never world-writable 0777/0666 even under umask 0.
func TestBackUpSet_ModesUnderZeroUmask(t *testing.T) {
	old := syscall.Umask(0)
	t.Cleanup(func() { syscall.Umask(old) })

	root := t.TempDir()
	t.Chdir(root)

	srcDir := filepath.Join(root, "set-0", "nested")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	plainFile := filepath.Join(srcDir, "mocks.yaml")
	if err := os.WriteFile(plainFile, []byte("version: api.keploy.io/v1beta1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	execFile := filepath.Join(srcDir, "hook.sh")
	if err := os.WriteFile(execFile, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := backUpSet(root, "set-0", "backup-0"); err != nil {
		t.Fatalf("backUpSet: %v", err)
	}

	for p, want := range map[string]os.FileMode{
		filepath.Join(root, "backup-0"):                         0o755,
		filepath.Join(root, "backup-0", "nested"):               0o755,
		filepath.Join(root, "backup-0", "nested", "mocks.yaml"): 0o644,
		filepath.Join(root, "backup-0", "nested", "hook.sh"):    0o755,
	} {
		st, err := os.Lstat(p)
		if err != nil {
			t.Fatalf("lstat %s: %v", p, err)
		}
		if got := st.Mode().Perm(); got != want {
			t.Fatalf("%s mode under umask 0 = %#o, want %#o", p, got, want)
		}
	}
}
