package proxy

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"syscall"

	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/utils/bindaddr"
)

// listenExactDNSTCP binds a plain-TCP (non-MPTCP) DNS listener on the exact
// concrete redirect target address on every OS (never wildcard 0.0.0.0 or ::).
// bindaddr.ListenTCP enforces IPV6_V6ONLY=1 on IPv6 and SO_EXCLUSIVEADDRUSE
// on Windows.
func listenExactDNSTCP(ctx context.Context, _ string, addr string) (net.Listener, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	sa, err := bindaddr.ParseSpecific(host)
	if err != nil {
		return nil, err
	}
	p, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		return nil, err
	}
	return bindaddr.ListenTCP(ctx, sa, uint16(p))
}

// listenFilteredDNSPacket binds a UDP DNS socket on the exact concrete redirect
// target address on every OS (never wildcard 0.0.0.0 or ::). When filter is
// non-nil, AttachDNSSlotFilter runs inside ListenConfig.Control BEFORE bind()
// so there is zero unfiltered receive window.
func listenFilteredDNSPacket(ctx context.Context, _ string, addr string, filter agent.DNSSlotFilterAttacher) (net.PacketConn, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	sa, err := bindaddr.ParseSpecific(host)
	if err != nil {
		return nil, err
	}
	p, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		return nil, err
	}
	var ctrl bindaddr.ControlFunc
	if filter != nil {
		ctrl = func(_, _ string, c syscall.RawConn) error {
			if err := filter.AttachDNSSlotFilter(c); err != nil {
				return fmt.Errorf("%w: %w", errDNSFilterAttach, err)
			}
			return nil
		}
	}
	return bindaddr.ListenPacket(ctx, sa, uint16(p), ctrl)
}
