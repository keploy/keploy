//go:build linux

package proxy

import (
	"net/netip"

	"go.keploy.io/server/v3/utils/bindaddr"
)

// probeIPv6Port binds [addr]:port with IPV6_V6ONLY, as Go's listeners do with
// SO_REUSEADDR, and closes the socket at once: it fails with EADDRINUSE when
// a listener holds the port on IPv6 where a bind of addr conflicts ([::1]:port
// or [::]:port, with IPV6_V6ONLY, for addr ::1; any IPv6 listener on the port
// for addr ::), which keploy's IPv4 forwarder's own bind does not find. It
// never listens, so no call can reach it.
func probeIPv6Port(addr netip.Addr, port uint16) error {
	return bindaddr.ProbeIPv6Port(addr, port)
}
