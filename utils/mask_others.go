//go:build !windows

package utils

import "syscall"

// SetUmask sets the process umask to 0 and returns the previous mask.
// Open-source CLI startup inherits the caller's umask; this helper remains
// available for compatibility and permission tests.
func SetUmask() int {
	return syscall.Umask(0)
}

// RestoreUmask restores a previous process umask returned by SetUmask.
func RestoreUmask(oldMask int) {
	syscall.Umask(oldMask)
}
