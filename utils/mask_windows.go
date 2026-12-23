//go:build windows

package utils

// SetUmask is a no-op on Windows, paired with the Unix helper.
func SetUmask() int {
	return 0
}

// RestoreUmask is a no-op on Windows, paired with SetUmask.
func RestoreUmask(oldMask int) {
	// Do nothing
}
