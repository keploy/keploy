//go:build unix && !linux

package user

// sameMount has no mount id to compare off Linux. There a mount at a name
// (macOS has no bind mounts) shows as a different st_dev, which
// checkRootConfigTarget has already compared.
func sameMount(_, _ int) bool { return true }
