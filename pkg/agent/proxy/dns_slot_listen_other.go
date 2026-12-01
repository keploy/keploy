//go:build !linux

package proxy

import (
	"context"
	"fmt"
	"net"
	"syscall"

	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/utils/plaintcp"
)

// listenExactDNSTCP preserves the wildcard dual-stack TCP bind on non-Linux
// platforms so a configured or ephemeral port held on the wildcard by another
// process fails with EADDRINUSE/WSAEADDRINUSE (macOS and Windows allow a
// specific-IP bind beside a wildcard listener). The single wildcard "tcp"
// listener covers both IPv4 and IPv6, so tcp6 returns (nil, nil).
func listenExactDNSTCP(ctx context.Context, network, addr string) (net.Listener, error) {
	if network == "tcp6" {
		return nil, nil
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	return plaintcp.Listen(ctx, "tcp", ":"+port)
}

func listenFilteredDNSPacket(ctx context.Context, network, addr string, filter agent.DNSSlotFilterAttacher) (net.PacketConn, error) {
	if filter == nil {
		return net.ListenPacket(network, addr)
	}
	lc := net.ListenConfig{
		Control: func(_, _ string, c syscall.RawConn) error {
			if err := filter.AttachDNSSlotFilter(c); err != nil {
				return fmt.Errorf("%w: %w", errDNSFilterAttach, err)
			}
			return nil
		},
	}
	return lc.ListenPacket(ctx, network, addr)
}
