//go:build unix

package proxy

import (
	"net"
	"syscall"
)

// connHasBufferedBytes reports whether at least one byte is already waiting to
// be read on c without blocking or consuming any data. Used on the first Read
// of a freshly accepted connection to distinguish already-queued pre-response
// calls from idle pooled connections dialled inside a test and first written
// after the response.
func connHasBufferedBytes(c net.Conn) bool {
	for cur := c; cur != nil; {
		if b, ok := cur.(interface{ Buffered() int }); ok && b.Buffered() > 0 {
			return true
		}
		if sc, ok := cur.(syscall.Conn); ok {
			rc, err := sc.SyscallConn()
			if err != nil {
				return false
			}
			ready := false
			_ = rc.Control(func(fd uintptr) {
				var buf [1]byte
				n, _, rerr := syscall.Recvfrom(int(fd), buf[:], syscall.MSG_PEEK|syscall.MSG_DONTWAIT)
				ready = rerr == nil && n > 0
			})
			return ready
		}
		switch u := cur.(type) {
		case interface{ Unwrap() net.Conn }:
			cur = u.Unwrap()
		case interface{ NetConn() net.Conn }:
			cur = u.NetConn()
		default:
			return false
		}
	}
	return false
}
