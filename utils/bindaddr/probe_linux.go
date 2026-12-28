//go:build linux

package bindaddr

import (
	"net/netip"

	"golang.org/x/sys/unix"
)

// ProbeIPv6Port binds [addr]:port with IPV6_V6ONLY=1 and SO_REUSEADDR=1
// without calling listen(), then closes the socket immediately. It returns
// EADDRINUSE when another IPv6 listener conflicts with addr on port.
func ProbeIPv6Port(addr netip.Addr, port uint16) error {
	fd, err := unix.Socket(unix.AF_INET6, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1); err != nil {
		return err
	}
	if err := unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 1); err != nil {
		return err
	}
	return unix.Bind(fd, &unix.SockaddrInet6{Port: int(port), Addr: addr.As16()})
}
