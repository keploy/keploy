//go:build !linux

package proxy

import (
	"context"
	"fmt"
	"net"
	"syscall"

	"go.keploy.io/server/v3/pkg/agent"
)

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
