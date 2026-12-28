//go:build unix

package bindaddr

import (
	"errors"
	"fmt"
	"net/netip"
	"syscall"

	"golang.org/x/sys/unix"
)

// IsIPv6Unavailable reports whether err indicates that IPv6 is disabled or
// unavailable on this host/interface (not a port conflict like EADDRINUSE).
func IsIPv6Unavailable(err error) bool {
	return errors.Is(err, unix.EADDRNOTAVAIL) ||
		errors.Is(err, unix.EAFNOSUPPORT) ||
		errors.Is(err, unix.EPROTONOSUPPORT)
}

func applyInternalSocketOptions(c syscall.RawConn, isV6 bool) error {
	if !isV6 {
		return nil
	}
	return setV6Only(c, true)
}

func setV6Only(c syscall.RawConn, v6only bool) error {
	val := 0
	if v6only {
		val = 1
	}
	var sockErr error
	if err := c.Control(func(fd uintptr) {
		sockErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, val)
	}); err != nil {
		return err
	}
	return sockErr
}

// BindLoopbackFD binds a raw Unix socket descriptor to the loopback address
// for family (AF_INET -> 127.0.0.1:0, AF_INET6 -> [::1]:0).
func BindLoopbackFD(fd int, family int) error {
	switch family {
	case unix.AF_INET:
		return unix.Bind(fd, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}})
	case unix.AF_INET6:
		return unix.Bind(fd, &unix.SockaddrInet6{Addr: netip.IPv6Loopback().As16()})
	default:
		return fmt.Errorf("bindaddr: unsupported address family %d", family)
	}
}
