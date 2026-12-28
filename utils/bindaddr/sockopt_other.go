//go:build !unix && !windows

package bindaddr

import "syscall"

// IsIPv6Unavailable reports whether err indicates IPv6 is unavailable on this host.
func IsIPv6Unavailable(_ error) bool {
	return false
}

func applyInternalSocketOptions(_ syscall.RawConn, _ bool) error {
	return nil
}

func setV6Only(_ syscall.RawConn, _ bool) error {
	return nil
}
