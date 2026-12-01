//go:build linux

package proxy

import (
	"context"
	"fmt"
	"net"
	"syscall"

	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/utils/plaintcp"
	"golang.org/x/sys/unix"
)

// listenExactDNSTCP binds a plain-TCP (non-MPTCP) DNS listener on the exact
// redirect target address. For tcp6 it explicitly sets IPV6_V6ONLY=1 so IPv6
// listeners never conflict with IPv4 listeners sharing DNSPort or accept IPv4
// traffic.
func listenExactDNSTCP(ctx context.Context, network, addr string) (net.Listener, error) {
	var control func(string, string, syscall.RawConn) error
	if network == "tcp6" {
		control = func(_, _ string, c syscall.RawConn) error {
			var sockErr error
			if err := c.Control(func(fd uintptr) {
				sockErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 1)
			}); err != nil {
				return err
			}
			return sockErr
		}
	}
	lc := plaintcp.Config(control)
	return lc.Listen(ctx, network, addr)
}

// listenFilteredDNSPacket binds a UDP socket on the exact redirect target
// address. For udp6 it explicitly sets IPV6_V6ONLY=1 so IPv6 listeners never
// conflict with IPv4 listeners sharing the same port (such as slot 0 on
// DNSPort) or accept IPv4 traffic. When filter is non-nil, AttachDNSSlotFilter
// runs inside ListenConfig.Control BEFORE bind() so there is zero unfiltered
// receive window.
func listenFilteredDNSPacket(ctx context.Context, network, addr string, filter agent.DNSSlotFilterAttacher) (net.PacketConn, error) {
	lc := net.ListenConfig{
		Control: func(_, _ string, c syscall.RawConn) error {
			if network == "udp6" {
				var sockErr error
				if err := c.Control(func(fd uintptr) {
					sockErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 1)
				}); err != nil {
					return err
				}
				if sockErr != nil {
					return sockErr
				}
			}
			if filter != nil {
				if err := filter.AttachDNSSlotFilter(c); err != nil {
					return fmt.Errorf("%w: %w", errDNSFilterAttach, err)
				}
			}
			return nil
		},
	}
	return lc.ListenPacket(ctx, network, addr)
}
