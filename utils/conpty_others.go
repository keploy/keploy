//go:build !windows

package utils

import (
	"syscall"

	"go.uber.org/zap"
)

// stopWindowsProcessTree is only called when runtime.GOOS == "windows".
func stopWindowsProcessTree(_ *zap.Logger, _ int, _ syscall.Signal) (string, error) {
	return "", nil
}

// isWindowsProcessRunning is only called when runtime.GOOS == "windows".
func isWindowsProcessRunning(_ int) (bool, error) {
	return false, nil
}
