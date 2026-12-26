//go:build !unix

package proxy

import "net"

func connHasBufferedBytes(c net.Conn) bool {
	for cur := c; cur != nil; {
		if b, ok := cur.(interface{ Buffered() int }); ok && b.Buffered() > 0 {
			return true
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
