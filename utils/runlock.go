package utils

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// RunLockFileName is the lock file a record or test run holds in the keploy folder.
const RunLockFileName = ".keploy.lock"

// ErrRunLocked is returned by AcquireRunLock when another process holds the lock.
var ErrRunLocked = errors.New("another keploy record or test is already running on this keploy folder")

// errLockHeld is what tryLockFile returns when another open file holds the lock.
var errLockHeld = errors.New("lock held")

// AcquireRunLock stops two record/test runs from writing the same keploy folder at
// once. It takes an OS advisory lock on dir/.keploy.lock, which the kernel releases
// when the process exits, however it exits, so a crash never leaves a lock behind.
// The returned func releases the lock and is safe to call more than once.
//
// The file itself is left in place: removing it on release would let a run that
// opened the old file and a run that creates a new one both get a lock.
func AcquireRunLock(dir string) (func(), error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("failed to create keploy folder for the run lock: %w", err)
	}
	lockPath := filepath.Join(dir, RunLockFileName)

	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("failed to open the run lock %s: %w", lockPath, err)
	}
	if err := tryLockFile(f); err != nil {
		_ = f.Close()
		if errors.Is(err, errLockHeld) {
			return nil, fmt.Errorf("%w (%s is locked)", ErrRunLocked, lockPath)
		}
		return nil, fmt.Errorf("failed to lock %s: %w", lockPath, err)
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			_ = unlockFile(f)
			_ = f.Close()
		})
	}, nil
}
