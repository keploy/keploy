package utils

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestAcquireRunLock_SecondRunIsRefusedUntilReleased(t *testing.T) {
	dir := t.TempDir()

	release, err := AcquireRunLock(dir)
	if err != nil {
		t.Fatalf("first lock: %v", err)
	}
	if _, err := AcquireRunLock(dir); !errors.Is(err, ErrRunLocked) {
		t.Fatalf("second lock while the first is held: got %v, want ErrRunLocked", err)
	}

	release()
	release() // safe to call twice

	release2, err := AcquireRunLock(dir)
	if err != nil {
		t.Fatalf("lock after release: %v", err)
	}
	release2()
}

// A lock file left by a run that crashed, or committed with the keploy folder,
// holds no kernel lock, so it never blocks the next run.
func TestAcquireRunLock_LeftoverFileDoesNotBlock(t *testing.T) {
	testCases := []struct {
		name    string
		content string
	}{
		{"old pid file", "12345"},
		{"garbage", "not-a-pid"},
		{"empty", ""},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, RunLockFileName), []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}
			release, err := AcquireRunLock(dir)
			if err != nil {
				t.Fatalf("expected the leftover file not to block, got %v", err)
			}
			release()
		})
	}
}

// A record that fails before it writes anything must not leave a keploy folder
// behind: `keploy test` reads one as "there are recordings".
func TestAcquireRunLock_MissingFolderIsNotCreated(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "keploy")
	release, err := AcquireRunLock(dir)
	if err != nil {
		t.Fatalf("lock in a missing folder: %v", err)
	}
	release()
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat %s: got %v, want it not to exist", dir, err)
	}
}
