//go:build windows

package utils

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// The whole file is locked by locking the largest possible byte range from offset 0.
const lockAllBytes = ^uint32(0)

func tryLockFile(f *os.File) error {
	err := windows.LockFileEx(windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, lockAllBytes, lockAllBytes, new(windows.Overlapped))
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return errLockHeld
	}
	return err
}

func unlockFile(f *os.File) error {
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, lockAllBytes, lockAllBytes, new(windows.Overlapped))
}
