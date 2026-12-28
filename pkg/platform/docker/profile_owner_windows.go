//go:build windows

package docker

// profileCallerEnv returns nil on Windows, which has no POSIX UID/GID
// ownership model for host-mounted profile files.
func profileCallerEnv() []string {
	return nil
}
