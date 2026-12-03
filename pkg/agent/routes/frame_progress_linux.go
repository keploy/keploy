//go:build linux

package routes

import (
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

// tcpBytesAcked returns the cumulative bytes acknowledged by the peer on a
// TCP connection (TCP_INFO.Bytes_acked). When a blocked Write sleeps waiting
// for Linux's send-buffer wake threshold (~1/3 of SO_SNDBUF) while a slow or
// bursty client continues reading, Bytes_acked still advances on every ACK so
// Phase 2 distinguishes active delivery from a stalled peer.
func tcpBytesAcked(c net.Conn) (uint64, bool) {
	sc, ok := c.(interface {
		SyscallConn() (syscall.RawConn, error)
	})
	if !ok {
		return 0, false
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		return 0, false
	}
	var (
		acked uint64
		got   bool
	)
	ctrlErr := raw.Control(func(fd uintptr) {
		info, gerr := unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO)
		if gerr == nil && info != nil {
			acked = info.Bytes_acked
			got = true
		}
	})
	if ctrlErr != nil || !got {
		return 0, false
	}
	return acked, true
}
