//go:build windows

package bindaddr

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

// IsIPv6Unavailable reports whether err indicates that IPv6 is disabled or
// unavailable on this host/interface (not a port conflict like WSAEADDRINUSE).
func IsIPv6Unavailable(err error) bool {
	return errors.Is(err, windows.WSAEADDRNOTAVAIL) ||
		errors.Is(err, windows.WSAEAFNOSUPPORT) ||
		errors.Is(err, windows.WSAEPROTONOSUPPORT)
}

// soExclusiveAddrUse is WinSock2's SO_EXCLUSIVEADDRUSE ((int)(~SO_REUSEADDR) = -5).
// Setting it before bind() prevents any other process from silently hijacking
// a port held by Keploy on Windows (including wildcard co-binds).
const soExclusiveAddrUse = ^windows.SO_REUSEADDR

func applyInternalSocketOptions(c syscall.RawConn, isV6 bool) error {
	var sockErr error
	if err := c.Control(func(fd uintptr) {
		if err := windows.SetsockoptInt(windows.Handle(fd), windows.SOL_SOCKET, soExclusiveAddrUse, 1); err != nil {
			sockErr = err
			return
		}
		if isV6 {
			sockErr = windows.SetsockoptInt(windows.Handle(fd), windows.IPPROTO_IPV6, windows.IPV6_V6ONLY, 1)
		}
	}); err != nil {
		return err
	}
	return sockErr
}

func setV6Only(c syscall.RawConn, v6only bool) error {
	val := 0
	if v6only {
		val = 1
	}
	var sockErr error
	if err := c.Control(func(fd uintptr) {
		sockErr = windows.SetsockoptInt(windows.Handle(fd), windows.IPPROTO_IPV6, windows.IPV6_V6ONLY, val)
	}); err != nil {
		return err
	}
	return sockErr
}
